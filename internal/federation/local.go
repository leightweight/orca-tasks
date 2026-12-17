package federation

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5"

	"github.com/leightweight/orca-tasks/internal/auth"
	"github.com/leightweight/orca-tasks/internal/store/db"
)

// A serve --local server listens only on 127.0.0.1, so no other server can
// reach it. It connects to a public server with a host token, which a site
// administrator there makes and the local server's owner pastes in. The
// public server knows it as a peer whose base URL is under its own, at
// /federation/local/{name}. Requests the local server makes go to the public
// server as usual. Requests the public server makes to it travel over a
// WebSocket the local server keeps open, and it answers them through its
// usual federation routes.
const (
	localPath = "/federation/local/"

	// HostInvitePrefix starts every host token, so nobody mistakes one for a
	// link.
	HostInvitePrefix = "orca-tasks-host:"

	// HostInviteLifetime is how long a host token works if nobody uses it.
	HostInviteLifetime = 7 * 24 * time.Hour

	// pingInterval keeps proxies between the servers from closing an idle
	// connection.
	pingInterval = 30 * time.Second

	// tunnelLimit is the largest message on the connection: a request or
	// response with a body up to maxBody, base64-encoded inside JSON.
	tunnelLimit = maxBody*2 + 64<<10

	reconnectMin = time.Second
	reconnectMax = time.Minute
)

// ErrLocalOffline is a request to a local server that isn't connected.
type ErrLocalOffline struct{ Name string }

func (e *ErrLocalOffline) Error() string {
	return e.Name + " isn't connected right now; it connects whenever its server is running"
}

// errDisconnected is a request to a local server whose connection closed
// before it answered.
var errDisconnected = errors.New("the local server disconnected")

var localNamePattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,38}[a-z0-9])?$`)

// localIdentity is how a local server is known once it connects to the
// public server at hostURL.
func localIdentity(hostURL, name string) *identity {
	return &identity{base: hostURL + localPath + name, host: name, hostURL: hostURL}
}

// Fingerprint is a short form of a public key, for people to compare.
func Fingerprint(key ed25519.PublicKey) string {
	sum := sha256.Sum256(key)
	return base64.RawStdEncoding.EncodeToString(sum[:])
}

// hostToken is what a host token holds: where to connect, the name the
// local server gets there, the one-time code that approves it, and the
// fingerprint of the key the public server signs with.
type hostToken struct {
	URL         string `json:"url"`
	Name        string `json:"name"`
	Code        string `json:"code"`
	Fingerprint string `json:"fingerprint"`
}

func (t hostToken) encode() string {
	data, _ := json.Marshal(t)
	return HostInvitePrefix + base64.RawURLEncoding.EncodeToString(data)
}

func decodeHostToken(s string) (hostToken, error) {
	bad := errors.New("that isn't a host token; ask the public server's site administrator for a new one")

	rest, ok := strings.CutPrefix(strings.Join(strings.Fields(s), ""), HostInvitePrefix)
	if !ok {
		return hostToken{}, bad
	}

	data, err := base64.RawURLEncoding.DecodeString(rest)
	if err != nil {
		return hostToken{}, bad
	}

	var t hostToken
	if err := json.Unmarshal(data, &t); err != nil || t.URL == "" || t.Code == "" || t.Fingerprint == "" || !localNamePattern.MatchString(t.Name) {
		return hostToken{}, bad
	}

	return t, nil
}

// CreateHostInvite makes a host token that lets one local server connect,
// under the name given. The token holds the only copy of its code.
func (f *Federation) CreateHostInvite(ctx context.Context, creator int64, name string) (string, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if !localNamePattern.MatchString(name) {
		return "", errors.New("a name is lowercase letters, digits, and hyphens, such as dans-laptop")
	}

	if f.IsLocalServer() {
		return "", errors.New("a local server can't host other local servers")
	}

	if _, err := f.Store.GetPeerByHost(ctx, name); err == nil {
		return "", fmt.Errorf("a server named %s is already approved", name)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}

	code, hash := auth.NewToken("")

	if _, err := f.Store.CreateHostInvite(ctx, db.CreateHostInviteParams{
		Name: name, CodeHash: hash, CreatedBy: creator, ExpiresAt: f.Now().Add(HostInviteLifetime),
	}); err != nil {
		return "", err
	}

	return hostToken{URL: f.base(), Name: name, Code: code, Fingerprint: Fingerprint(f.PublicKey())}.encode(), nil
}

// redeemRequest is what a local server sends to use a host token.
type redeemRequest struct {
	Code      string `json:"code"`
	PublicKey []byte `json:"publicKey"`
}

// redeem approves the local server that holds a host token's code. The
// request isn't signed, since this server doesn't know its key yet; the
// code is what proves it.
func (f *Federation) redeem(w http.ResponseWriter, r *http.Request) {
	if !f.enabledFor(w, r) {
		return
	}

	var req redeemRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, maxBody)).Decode(&req); err != nil || req.Code == "" || len(req.PublicKey) != ed25519.PublicKeySize {
		f.fail(w, r, badRequest("a redemption has a code and an Ed25519 public key"))
		return
	}

	var name string

	err := f.Store.InTx(r.Context(), func(q *db.Queries, _ pgx.Tx) error {
		invite, err := q.LockHostInvite(r.Context(), auth.HashToken(req.Code))
		if errors.Is(err, pgx.ErrNoRows) {
			return forbidden("that host token isn't valid; it may have been used, deleted, or expired")
		}

		if err != nil {
			return err
		}

		peer, err := q.InsertPeer(r.Context(), db.InsertPeerParams{
			Kind: "local", Host: invite.Name, BaseUrl: f.base() + localPath + invite.Name, PublicKey: req.PublicKey,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return &clientError{http.StatusConflict, "a server named " + invite.Name + " is already connected"}
		}

		if err != nil {
			return err
		}

		name = invite.Name

		return q.UseHostInvite(r.Context(), db.UseHostInviteParams{ID: invite.ID, PeerID: &peer.ID})
	})
	if err != nil {
		f.fail(w, r, err)
		return
	}

	f.Log.Info("approved a local server", "name", name)
	writeJSON(w, http.StatusOK, struct{}{})
}

// IsLocalServer is whether this server connected to a public one.
func (f *Federation) IsLocalServer() bool { return f.hostURL() != "" }

// HostLinked is whether this server connected to a public one and still
// trusts it. A local server whose administrator removed its public server
// can connect again with a new host token.
func (f *Federation) HostLinked(ctx context.Context) (bool, error) {
	if !f.IsLocalServer() {
		return false, nil
	}

	_, err := f.Store.GetPeerByBaseURL(ctx, f.hostURL())
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}

	return err == nil, err
}

// Disconnect ends a local server's link to its public server: it stops
// trusting it, closes the connection, turns federation off, and drops the
// name the public server gave it, so a new host token can connect it again.
// Copies of the public server's projects stay, and stop receiving changes.
func (f *Federation) Disconnect(ctx context.Context) error {
	if !f.IsLocalServer() {
		return nil
	}

	err := f.Store.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		peer, err := q.GetPeerByBaseURL(ctx, f.hostURL())
		if err == nil {
			if err := q.RemovePeer(ctx, peer.ID); err != nil {
				return err
			}

			if err := q.UnfollowPeer(ctx, peer.ID); err != nil {
				return err
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		return q.ClearLocalIdentity(ctx)
	})
	if err != nil {
		return err
	}

	f.identity.Store(f.own)
	f.Reconnect()

	return nil
}

// Reconnect closes a local server's connection, if it has one, and has it
// decide straight away whether to open a new one, such as after federation
// was turned on or off.
func (f *Federation) Reconnect() {
	f.dropMu.Lock()
	if f.dropHost != nil {
		f.dropHost()
	}
	f.dropMu.Unlock()

	select {
	case f.reconnect <- struct{}{}:
	default:
	}
}

// HostURL is, on a local server, the public server it connected to.
func (f *Federation) HostURL() string { return f.hostURL() }

// HostConnected is, on a local server, whether its connection to its public
// server is open.
func (f *Federation) HostConnected() bool { return f.hostUp.Load() }

// Connect uses a host token: it checks the public server's key against the
// token, redeems the code, approves the public server, and takes the name
// the token gives this server. The connection opens straight away.
func (f *Federation) Connect(ctx context.Context, token string) error {
	if linked, err := f.HostLinked(ctx); err != nil || linked {
		return cmp.Or(err, fmt.Errorf("this server is already connected to %s; disconnect it first", f.hostURL()))
	}

	t, err := decodeHostToken(token)
	if err != nil {
		return err
	}

	base, err := NormalizeAddress(t.URL)
	if err != nil {
		return err
	}

	key, err := f.fetchServerKey(ctx, base)
	if err != nil {
		return err
	}

	if Fingerprint(key) != t.Fingerprint {
		return fmt.Errorf("the server at %s signs with a different key than the token names, so this server won't trust it", base)
	}

	body, _ := json.Marshal(redeemRequest{Code: t.Code, PublicKey: f.PublicKey()})

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+localPath+"redeem", bytes.NewReader(body))
	if err != nil {
		return err
	}

	req.Header.Set("Content-Type", ContentType)

	res, err := f.Client.Do(req)
	if err != nil {
		return fmt.Errorf("couldn't reach %s: %w", base, err)
	}
	defer func() { _ = res.Body.Close() }()

	if res.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(res.Body, maxBody))
		return &RemoteError{Status: res.StatusCode, Message: remoteMessage(data)}
	}

	u, _ := url.Parse(base)

	err = f.Store.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		_, err := q.InsertPeer(ctx, db.InsertPeerParams{Kind: "server", Host: u.Host, BaseUrl: base, PublicKey: key})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		return q.SetLocalIdentity(ctx, db.SetLocalIdentityParams{LocalName: &t.Name, HostUrl: &base})
	})
	if err != nil {
		return err
	}

	f.identity.Store(localIdentity(base, t.Name))
	f.Reconnect()

	return nil
}

// tunnelRequest is a request the public server sends a local server over
// the connection, and tunnelResponse its answer.
type tunnelRequest struct {
	ID     uint64      `json:"id"`
	Method string      `json:"method"`
	URL    string      `json:"url"`
	Header http.Header `json:"header"`
	Body   []byte      `json:"body,omitempty"`
}

type tunnelResponse struct {
	ID     uint64      `json:"id"`
	Status int         `json:"status"`
	Header http.Header `json:"header"`
	Body   []byte      `json:"body,omitempty"`
}

// tunnels are the local servers connected to this one, by name.
type tunnels struct {
	mu     sync.Mutex
	byName map[string]*tunnel
}

func (ts *tunnels) get(name string) *tunnel {
	ts.mu.Lock()
	defer ts.mu.Unlock()

	return ts.byName[name]
}

// add records a local server's connection, closing any older one.
func (ts *tunnels) add(name string, t *tunnel) {
	ts.mu.Lock()
	old := ts.byName[name]

	if ts.byName == nil {
		ts.byName = map[string]*tunnel{}
	}

	ts.byName[name] = t
	ts.mu.Unlock()

	if old != nil {
		_ = old.conn.Close(websocket.StatusPolicyViolation, "replaced by a newer connection")
	}
}

func (ts *tunnels) remove(name string, t *tunnel) {
	ts.mu.Lock()
	defer ts.mu.Unlock()

	if ts.byName[name] == t {
		delete(ts.byName, name)
	}
}

func (ts *tunnels) closeAll() {
	ts.mu.Lock()
	all := ts.byName
	ts.byName = nil
	ts.mu.Unlock()

	for _, t := range all {
		_ = t.conn.Close(websocket.StatusGoingAway, "the server is stopping")
	}
}

// Connected is whether the local server with that name has its connection
// open.
func (f *Federation) Connected(name string) bool { return f.tunnels.get(name) != nil }

// tunnel is one local server's connection, on the public server.
type tunnel struct {
	conn *websocket.Conn

	mu      sync.Mutex
	next    uint64
	waiting map[uint64]chan tunnelResponse
}

// do sends a request over the connection and waits for the answer.
func (t *tunnel) do(req *http.Request) (*http.Response, error) {
	var body []byte

	if req.Body != nil {
		var err error
		if body, err = io.ReadAll(io.LimitReader(req.Body, maxBody+1)); err != nil {
			return nil, err
		}

		if len(body) > maxBody {
			return nil, errors.New("the request is too large to send to a local server")
		}
	}

	answer := make(chan tunnelResponse, 1)

	t.mu.Lock()
	t.next++
	id := t.next

	if t.waiting == nil {
		t.waiting = map[uint64]chan tunnelResponse{}
	}

	t.waiting[id] = answer
	t.mu.Unlock()

	defer func() {
		t.mu.Lock()
		delete(t.waiting, id)
		t.mu.Unlock()
	}()

	frame, err := json.Marshal(tunnelRequest{ID: id, Method: req.Method, URL: req.URL.String(), Header: req.Header, Body: body})
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(req.Context(), RequestTimeout)
	defer cancel()

	if err := t.conn.Write(ctx, websocket.MessageText, frame); err != nil {
		return nil, err
	}

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res, ok := <-answer:
		if !ok {
			return nil, errDisconnected
		}

		return &http.Response{
			StatusCode: res.Status,
			Header:     res.Header,
			Body:       io.NopCloser(bytes.NewReader(res.Body)),
			Request:    req,
		}, nil
	}
}

// read passes the local server's answers to the requests waiting for them,
// until the connection ends.
func (t *tunnel) read(ctx context.Context) error {
	defer func() {
		t.mu.Lock()
		for id, ch := range t.waiting {
			close(ch)
			delete(t.waiting, id)
		}
		t.mu.Unlock()
	}()

	for {
		_, data, err := t.conn.Read(ctx)
		if err != nil {
			return err
		}

		var res tunnelResponse
		if err := json.Unmarshal(data, &res); err != nil {
			return err
		}

		t.mu.Lock()
		ch := t.waiting[res.ID]
		t.mu.Unlock()

		if ch != nil {
			ch <- res
		}
	}
}

// localTarget is the name of the local server a URL is on, if it is on one
// connected to this server.
func (f *Federation) localTarget(target string) (string, bool) {
	rest, ok := strings.CutPrefix(target, f.base()+localPath)
	if !ok {
		return "", false
	}

	name, _, _ := strings.Cut(rest, "/")

	return name, localNamePattern.MatchString(name)
}

// roundTrip sends a request to another server, over a local server's
// connection when it is for one.
func (f *Federation) roundTrip(req *http.Request) (*http.Response, error) {
	if name, ok := f.localTarget(req.URL.String()); ok {
		t := f.tunnels.get(name)
		if t == nil {
			return nil, &ErrLocalOffline{Name: name}
		}

		return t.do(req)
	}

	return f.Client.Do(req)
}

// acceptTunnel is a local server opening its connection. The opening
// request is signed like any other.
func (f *Federation) acceptTunnel(w http.ResponseWriter, r *http.Request) {
	if !f.enabledFor(w, r) {
		return
	}

	peer, _, err := f.Verify(r)
	if err != nil {
		f.fail(w, r, err)
		return
	}

	name := r.PathValue("name")
	if peer.Kind != "local" || peer.Host != name {
		f.fail(w, r, forbidden("only "+name+" can open its connection"))
		return
	}

	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}

	conn.SetReadLimit(tunnelLimit)

	t := &tunnel{conn: conn}
	f.tunnels.add(name, t)
	defer f.tunnels.remove(name, t)

	f.Log.Info("local server connected", "name", name)
	f.homeBack(context.WithoutCancel(r.Context()), peer)

	err = t.read(context.WithoutCancel(r.Context()))
	f.Log.Info("local server disconnected", "name", name, "reason", websocket.CloseStatus(err))
}

// keepConnected keeps a local server's connection to its public server
// open until the context ends. It waits longer after each failed attempt, up
// to reconnectMax, and starts at once when Connect succeeds.
func (f *Federation) keepConnected(ctx context.Context, handler http.Handler) {
	delay := reconnectMin

	for {
		wait := reconnectMin

		if f.shouldConnect(ctx) {
			started := time.Now()
			err := f.serveTunnel(ctx, handler)

			if ctx.Err() != nil {
				return
			}

			f.Log.Warn("the connection to the public server ended", "host", f.hostURL(), "error", err)

			if time.Since(started) > reconnectMax {
				delay = reconnectMin
			}

			wait = delay
			delay = min(delay*2, reconnectMax)
		}

		select {
		case <-ctx.Done():
			return
		case <-f.reconnect:
		case <-time.After(wait):
		}
	}
}

// shouldConnect is whether a local server should have its connection open.
func (f *Federation) shouldConnect(ctx context.Context) bool {
	enabled, err := f.Enabled(ctx)
	if err != nil || !enabled {
		return false
	}

	linked, err := f.HostLinked(ctx)

	return err == nil && linked
}

// serveTunnel opens the connection and answers the public server's
// requests through handler until it ends.
func (f *Federation) serveTunnel(ctx context.Context, handler http.Handler) error {
	target := f.base() + "/connect"

	signed, err := f.newRequest(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}

	conn, res, err := websocket.Dial(ctx, target, &websocket.DialOptions{HTTPClient: f.Client, HTTPHeader: signed.Header})
	if res != nil && res.Body != nil {
		_ = res.Body.Close()
	}

	if err != nil {
		return err
	}
	defer func() { _ = conn.CloseNow() }()

	conn.SetReadLimit(tunnelLimit)
	f.Log.Info("connected to the public server", "host", f.hostURL(), "name", f.Host())

	f.hostUp.Store(true)
	defer f.hostUp.Store(false)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	f.dropMu.Lock()
	f.dropHost = cancel
	f.dropMu.Unlock()

	go func() {
		ticker := time.NewTicker(pingInterval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				pingCtx, done := context.WithTimeout(ctx, RequestTimeout)
				err := conn.Ping(pingCtx)

				done()

				if err != nil {
					_ = conn.CloseNow()
					return
				}
			}
		}
	}()

	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return err
		}

		var req tunnelRequest
		if err := json.Unmarshal(data, &req); err != nil {
			return err
		}

		go func() {
			res := f.answerTunnel(ctx, handler, req)

			frame, err := json.Marshal(res)
			if err != nil {
				return
			}

			writeCtx, done := context.WithTimeout(ctx, RequestTimeout)
			defer done()

			_ = conn.Write(writeCtx, websocket.MessageText, frame)
		}()
	}
}

// answerTunnel runs one of the public server's requests through this
// server's federation routes.
func (f *Federation) answerTunnel(ctx context.Context, handler http.Handler, req tunnelRequest) tunnelResponse {
	path, ok := strings.CutPrefix(req.URL, f.base())
	if !ok || !strings.HasPrefix(path, "/") {
		return tunnelResponse{ID: req.ID, Status: http.StatusNotFound}
	}

	r, err := http.NewRequestWithContext(ctx, req.Method, "http://local"+path, bytes.NewReader(req.Body))
	if err != nil {
		return tunnelResponse{ID: req.ID, Status: http.StatusBadRequest}
	}

	r.Header = req.Header
	r.RequestURI = path

	rec := &recorder{header: http.Header{}, status: http.StatusOK}
	handler.ServeHTTP(rec, r)

	return tunnelResponse{ID: req.ID, Status: rec.status, Header: rec.header, Body: rec.body.Bytes()}
}

// recorder keeps a handler's response, for answering over the connection.
type recorder struct {
	header http.Header
	status int
	body   bytes.Buffer
	wrote  bool
}

func (r *recorder) Header() http.Header { return r.header }

func (r *recorder) WriteHeader(status int) {
	if !r.wrote {
		r.status, r.wrote = status, true
	}
}

func (r *recorder) Write(p []byte) (int, error) {
	r.wrote = true

	if r.body.Len()+len(p) > maxBody {
		return 0, errors.New("the response is too large")
	}

	return r.body.Write(p)
}

// Wake makes Run send changes and fetch attachments now rather than at its
// next check.
func (f *Federation) Wake() {
	select {
	case f.wake <- struct{}{}:
	default:
	}
}
