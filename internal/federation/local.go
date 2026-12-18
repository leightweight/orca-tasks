package federation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5"

	"github.com/leightweight/orca-tasks/internal/store/db"
)

// A serve --local server listens only on 127.0.0.1, so no other server can
// reach it. It connects to a public server with a federation token, which a
// site administrator there makes and the local server's owner pastes in. The
// public server knows it as a peer whose base URL is under its own, at
// /federation/local/{name}. Requests the local server makes go to the public
// server as usual. Requests the public server makes to it travel over a
// WebSocket the local server keeps open, and it answers them through its
// usual federation routes.
const (
	localPath = "/federation/local/"

	// pingInterval keeps proxies between the servers from closing an idle
	// connection.
	pingInterval = 30 * time.Second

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

// bodyLimit is the largest body a request or response on a local server's
// connection carries: an activity, or an attachment up to the upload limit.
func (f *Federation) bodyLimit() int64 { return max(maxBody, f.MaxUpload) }

// tunnelLimit is the largest message on the connection: a body up to
// bodyLimit, base64-encoded inside JSON with its headers.
func (f *Federation) tunnelLimit() int64 { return f.bodyLimit()*4/3 + 64<<10 }

// localIdentity is how a local server is known once it connects to the
// public server at hostURL.
func localIdentity(hostURL, name string) *identity {
	return &identity{base: hostURL + localPath + name, host: name, hostURL: hostURL}
}

// IsLocalServer is whether this server connected to a public one.
func (f *Federation) IsLocalServer() bool { return f.hostURL() != "" }

// HostLinked is whether this server connected to a public one and still
// trusts it. A local server whose administrator removed its public server
// can connect again with a new federation token.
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
// name the public server gave it, so a new federation token can connect it again.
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

// drop closes a local server's connection, if it has one.
func (ts *tunnels) drop(name, reason string) {
	ts.mu.Lock()
	t := ts.byName[name]
	delete(ts.byName, name)
	ts.mu.Unlock()

	if t != nil {
		_ = t.conn.Close(websocket.StatusPolicyViolation, reason)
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

// Removed closes the connection of a local server this server no longer
// trusts, so nothing more reaches it through this server.
func (f *Federation) Removed(peer db.Peer) {
	if peer.Kind == "local" {
		f.tunnels.drop(peer.Host, "this server no longer trusts this one")
	}
}

// tunnel is one local server's connection, on the public server.
type tunnel struct {
	conn  *websocket.Conn
	limit int64

	mu      sync.Mutex
	next    uint64
	waiting map[uint64]chan tunnelResponse
}

// do sends a request over the connection and waits for the answer.
func (t *tunnel) do(req *http.Request) (*http.Response, error) {
	var body []byte

	if req.Body != nil {
		var err error
		if body, err = io.ReadAll(io.LimitReader(req.Body, t.limit+1)); err != nil {
			return nil, err
		}
	}

	res, err := t.send(req.Context(), tunnelRequest{Method: req.Method, URL: req.URL.String(), Header: req.Header, Body: body})
	if err != nil {
		return nil, err
	}

	return &http.Response{
		StatusCode: res.Status,
		Header:     res.Header,
		Body:       io.NopCloser(bytes.NewReader(res.Body)),
		Request:    req,
	}, nil
}

// send sends a request over the connection and waits for the answer.
func (t *tunnel) send(ctx context.Context, req tunnelRequest) (tunnelResponse, error) {
	if int64(len(req.Body)) > t.limit {
		return tunnelResponse{}, errors.New("the request is too large to send to a local server")
	}

	answer := make(chan tunnelResponse, 1)

	t.mu.Lock()
	t.next++
	req.ID = t.next

	if t.waiting == nil {
		t.waiting = map[uint64]chan tunnelResponse{}
	}

	t.waiting[req.ID] = answer
	t.mu.Unlock()

	defer func() {
		t.mu.Lock()
		delete(t.waiting, req.ID)
		t.mu.Unlock()
	}()

	frame, err := json.Marshal(req)
	if err != nil {
		return tunnelResponse{}, err
	}

	ctx, cancel := context.WithTimeout(ctx, RequestTimeout)
	defer cancel()

	if err := t.conn.Write(ctx, websocket.MessageText, frame); err != nil {
		return tunnelResponse{}, err
	}

	select {
	case <-ctx.Done():
		return tunnelResponse{}, ctx.Err()
	case res, ok := <-answer:
		if !ok {
			return tunnelResponse{}, errDisconnected
		}

		return res, nil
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

	conn.SetReadLimit(f.tunnelLimit())

	t := &tunnel{conn: conn, limit: f.bodyLimit()}
	f.tunnels.add(name, t)
	defer f.tunnels.remove(name, t)

	f.Log.Info("local server connected", "name", name)
	f.homeBack(context.WithoutCancel(r.Context()), peer)

	err = t.read(context.WithoutCancel(r.Context()))
	f.Log.Info("local server disconnected", "name", name, "reason", websocket.CloseStatus(err))
}

// relay passes another server's request for a local server connected here
// over its connection, and the answer back. The local server checks the
// request's signature itself, and answers only through its federation
// routes, so this server doesn't need to know the sender.
func (f *Federation) relay(w http.ResponseWriter, r *http.Request) {
	if !f.enabledFor(w, r) {
		return
	}

	t := f.tunnels.get(r.PathValue("name"))
	if t == nil {
		writeJSON(w, http.StatusServiceUnavailable, errorBody{Error: (&ErrLocalOffline{Name: r.PathValue("name")}).Error()})
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, f.bodyLimit()+1))
	if err != nil || int64(len(body)) > f.bodyLimit() {
		f.fail(w, r, badRequest("the request is too large"))
		return
	}

	header := http.Header{}

	for _, name := range []string{"Accept", "Content-Type", "Content-Digest", "Signature", "Signature-Input", targetHeader} {
		if values := r.Header.Values(name); len(values) > 0 {
			header[name] = values
		}
	}

	res, err := t.send(r.Context(), tunnelRequest{Method: r.Method, URL: f.base() + r.URL.RequestURI(), Header: header, Body: body})
	if err != nil {
		writeJSON(w, http.StatusBadGateway, errorBody{Error: "the local server didn't answer"})
		return
	}

	for _, name := range []string{"Content-Type", "Content-Length", "Content-Disposition"} {
		if v := res.Header.Get(name); v != "" {
			w.Header().Set(name, v)
		}
	}

	w.WriteHeader(res.Status)
	_, _ = w.Write(res.Body)
}

// peerIdentity is how this server knows another by its base URL: by its
// host, or for a local server, whose URLs are under its public server's, by
// its name.
func peerIdentity(base string) (host, kind string) {
	u, err := url.Parse(base)
	if err != nil {
		return "", ""
	}

	if rest, ok := strings.CutPrefix(u.Path, localPath); ok {
		name, _, _ := strings.Cut(rest, "/")
		return name, "local"
	}

	return u.Host, "server"
}

// keepConnected keeps a local server's connection to its public server
// open until the context ends. It waits longer after each failed attempt, up
// to reconnectMax. While it has nothing to connect to, it waits for Reconnect,
// which connecting, disconnecting, and turning federation on or off call.
func (f *Federation) keepConnected(ctx context.Context, handler http.Handler) {
	delay := reconnectMin

	for {
		var retry <-chan time.Time

		connect, err := f.shouldConnect(ctx)
		if err != nil && ctx.Err() == nil {
			f.Log.Warn("checking whether to connect to the public server", "error", err)
			retry = time.After(reconnectMax)
		}

		if connect {
			started := time.Now()
			err := f.serveTunnel(ctx, handler)

			if ctx.Err() != nil {
				return
			}

			f.Log.Warn("the connection to the public server ended", "host", f.hostURL(), "error", err)

			if time.Since(started) > reconnectMax {
				delay = reconnectMin
			}

			retry = time.After(delay)
			delay = min(delay*2, reconnectMax)
		}

		select {
		case <-ctx.Done():
			return
		case <-f.reconnect:
		case <-retry:
		}
	}
}

// shouldConnect is whether a local server should have its connection open.
func (f *Federation) shouldConnect(ctx context.Context) (bool, error) {
	enabled, err := f.Enabled(ctx)
	if err != nil || !enabled {
		return false, err
	}

	return f.HostLinked(ctx)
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

	conn.SetReadLimit(f.tunnelLimit())
	f.Log.Info("connected to the public server", "host", f.hostURL(), "name", f.Host())

	f.hostUp.Store(true)
	defer f.hostUp.Store(false)

	// Every home answers again, so the changes that waited for one go now.
	if err := f.Store.ReadyAllQueuedChanges(ctx); err != nil {
		f.Log.Warn("readying waiting changes", "error", err)
	} else {
		f.Wake()
	}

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

	rec := &recorder{header: http.Header{}, status: http.StatusOK, limit: f.bodyLimit()}
	handler.ServeHTTP(rec, r)

	return tunnelResponse{ID: req.ID, Status: rec.status, Header: rec.header, Body: rec.body.Bytes()}
}

// recorder keeps a handler's response, for answering over the connection.
type recorder struct {
	header http.Header
	status int
	body   bytes.Buffer
	wrote  bool
	limit  int64
}

func (r *recorder) Header() http.Header { return r.header }

func (r *recorder) WriteHeader(status int) {
	if !r.wrote {
		r.status, r.wrote = status, true
	}
}

func (r *recorder) Write(p []byte) (int, error) {
	r.wrote = true

	if int64(r.body.Len()+len(p)) > r.limit {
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
