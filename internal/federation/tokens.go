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
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/leightweight/orca-tasks/internal/auth"
	"github.com/leightweight/orca-tasks/internal/store/db"
)

// Servers connect with a federation token. A site administrator of one
// server makes a token and sends it to an administrator of the other, who
// pastes it in. The token holds the first server's address, the fingerprint
// of its key, and a one-time code. The second server checks that the first
// signs with that key, then redeems the code with its own key. A public
// server also sends its address, and the first server checks that the
// address serves that key. Each then approves the other, so a token can't
// leave the two half connected. A local server, which nobody can reach,
// takes a name instead, and keeps a connection open, as local.go describes.
const (
	// Prefix starts every federation token, so nobody mistakes one for a
	// link.
	Prefix = "orca-tasks-federation:"

	// TokenLifetime is how long a token works if nobody uses it.
	TokenLifetime = 7 * 24 * time.Hour
)

// Fingerprint is a short form of a public key, for people to compare.
func Fingerprint(key ed25519.PublicKey) string {
	sum := sha256.Sum256(key)
	return base64.RawStdEncoding.EncodeToString(sum[:])
}

// token is what a federation token holds. Name is the name a local server
// that uses it gets, if the administrator chose one.
type token struct {
	URL         string `json:"url"`
	Name        string `json:"name,omitempty"`
	Code        string `json:"code"`
	Fingerprint string `json:"fingerprint"`
}

func (t token) encode() string {
	data, _ := json.Marshal(t)
	return Prefix + base64.RawURLEncoding.EncodeToString(data)
}

func decodeToken(s string) (token, error) {
	bad := errors.New("that isn't a federation token; ask the other server's site administrators for a new one")

	rest, ok := strings.CutPrefix(strings.Join(strings.Fields(s), ""), Prefix)
	if !ok {
		return token{}, bad
	}

	data, err := base64.RawURLEncoding.DecodeString(rest)
	if err != nil {
		return token{}, bad
	}

	var t token
	if err := json.Unmarshal(data, &t); err != nil || t.URL == "" || t.Code == "" || t.Fingerprint == "" {
		return token{}, bad
	}

	if t.Name != "" && !localNamePattern.MatchString(t.Name) {
		return token{}, bad
	}

	return t, nil
}

var errTokenInvalid = forbidden("that token isn't valid; it may have been used, deleted, or expired")

// ErrLocalCantInvite is a local server that isn't connected to a public one
// asked to make a token, which no other server could redeem, since none can
// reach it.
var ErrLocalCantInvite = errors.New("other servers can't reach this server until it connects to a public server; " +
	"paste a token from a public server instead")

// CreateToken makes a federation token that connects one other server, and
// turns federation on. The name is for a local server that uses it, and can
// be empty, so the local server suggests its own. The token holds the only
// copy of its code.
func (f *Federation) CreateToken(ctx context.Context, creator int64, name string) (string, error) {
	// A local server is reachable once it connects to a public server,
	// through that server.
	if linked, err := f.HostLinked(ctx); err != nil || (f.Local && !linked) {
		return "", cmpErr(err, ErrLocalCantInvite)
	}

	// Only a public server gives local servers names.
	if f.Local {
		name = ""
	}

	name = strings.ToLower(strings.TrimSpace(name))

	if name != "" {
		if !localNamePattern.MatchString(name) {
			return "", errors.New("a name is lowercase letters, digits, and hyphens, such as dans-laptop")
		}

		if _, err := f.Store.GetPeerByHost(ctx, name); err == nil {
			return "", fmt.Errorf("a server named %s is already approved", name)
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
	}

	// The other server redeems it here, which only answers while federation
	// is on.
	if err := f.Store.SetFederationEnabled(ctx, true); err != nil {
		return "", err
	}

	code, hash := auth.NewToken("")

	var stored *string
	if name != "" {
		stored = &name
	}

	if _, err := f.Store.CreateFederationToken(ctx, db.CreateFederationTokenParams{
		Name: stored, CodeHash: hash, CreatedBy: creator, ExpiresAt: f.Now().Add(TokenLifetime),
	}); err != nil {
		return "", err
	}

	return token{URL: f.base(), Name: name, Code: code, Fingerprint: Fingerprint(f.PublicKey())}.encode(), nil
}

// redeemRequest is what a server sends to use a token: a public server's
// address, or a local server's suggested name.
type redeemRequest struct {
	Code      string `json:"code"`
	PublicKey []byte `json:"publicKey"`
	BaseURL   string `json:"baseUrl,omitempty"`
	Name      string `json:"name,omitempty"`
}

// redeemAnswer tells a local server the name it got.
type redeemAnswer struct {
	Name string `json:"name,omitempty"`
}

// redeem approves the server that holds a token's code. The request isn't
// signed, since this server doesn't know its key yet; the code is what
// proves it.
func (f *Federation) redeem(w http.ResponseWriter, r *http.Request) {
	if !f.enabledFor(w, r) {
		return
	}

	var req redeemRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, maxBody)).Decode(&req); err != nil || req.Code == "" || len(req.PublicKey) != ed25519.PublicKeySize {
		f.fail(w, r, badRequest("a redemption has a code and an Ed25519 public key"))
		return
	}

	answer, err := f.approveRedeemer(r.Context(), req)
	if err != nil {
		f.fail(w, r, err)
		return
	}

	writeJSON(w, http.StatusOK, answer)
}

func (f *Federation) approveRedeemer(ctx context.Context, req redeemRequest) (redeemAnswer, error) {
	// Checking the code first means a stranger can't make this server fetch
	// an address of their choosing.
	usable, err := f.Store.UsableFederationToken(ctx, auth.HashToken(req.Code))
	if err != nil {
		return redeemAnswer{}, err
	}

	if !usable {
		return redeemAnswer{}, errTokenInvalid
	}

	// A public server proves it has its address by serving its key there.
	var base string

	if req.BaseURL != "" {
		var err error
		if base, err = NormalizeAddress(req.BaseURL); err != nil || base == f.base() {
			return redeemAnswer{}, badRequest("that isn't another server's address")
		}

		key, err := f.fetchServerKey(ctx, base)
		if err != nil {
			return redeemAnswer{}, forbidden("couldn't read the key at " + base)
		}

		if !bytes.Equal(key, req.PublicKey) {
			return redeemAnswer{}, forbidden("the server at " + base + " signs with another key")
		}
	}

	var answer redeemAnswer

	err = f.Store.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		t, err := q.LockFederationToken(ctx, auth.HashToken(req.Code))
		if errors.Is(err, pgx.ErrNoRows) {
			return errTokenInvalid
		}

		if err != nil {
			return err
		}

		var peer db.Peer

		if base != "" {
			peer, err = f.approveServer(ctx, q, base, req.PublicKey)
		} else {
			answer.Name = cmp.Or(deref(t.Name), req.Name)
			peer, err = f.approveLocal(ctx, q, answer.Name, req.PublicKey, t.Name != nil)
		}

		if err != nil {
			return err
		}

		if err := q.RefollowPeer(ctx, peer.ID); err != nil {
			return err
		}

		return q.UseFederationToken(ctx, db.UseFederationTokenParams{ID: t.ID, PeerID: &peer.ID})
	})
	if err != nil {
		return redeemAnswer{}, err
	}

	f.Log.Info("approved a server with a federation token", "server", cmp.Or(answer.Name, base))
	f.Wake()

	return answer, nil
}

// approveServer approves a server that proved its address: a public server,
// or a local server connected to another public server, reached through it.
// One approved already with the same key stays approved, so redeeming twice
// does no harm.
func (f *Federation) approveServer(ctx context.Context, q *db.Queries, base string, key []byte) (db.Peer, error) {
	host, kind := peerIdentity(base)

	peer, err := q.InsertPeer(ctx, db.InsertPeerParams{Kind: kind, Host: host, BaseUrl: base, PublicKey: key})
	if !errors.Is(err, pgx.ErrNoRows) {
		return peer, err
	}

	existing, err := q.GetPeerByBaseURL(ctx, base)
	if err == nil && bytes.Equal(existing.PublicKey, key) {
		return existing, nil
	}

	return db.Peer{}, &clientError{http.StatusConflict, host + " is already approved here, with another address or key; remove it first"}
}

// approveLocal approves a local server under a name, under this server's
// address. A local server has no address to prove who it is, so taking the
// name of one a site administrator removed, which brings back its people and
// their projects, takes a token that names it.
func (f *Federation) approveLocal(ctx context.Context, q *db.Queries, name string, key []byte, named bool) (db.Peer, error) {
	if !localNamePattern.MatchString(name) {
		return db.Peer{}, badRequest("a local server's name is lowercase letters, digits, and hyphens")
	}

	if old, err := q.GetAnyPeerByHost(ctx, name); err == nil && !named && !bytes.Equal(old.PublicKey, key) {
		return db.Peer{}, &clientError{http.StatusConflict, "the name " + name + " belonged to another server here; ask for a token that names this one"}
	} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return db.Peer{}, err
	}

	peer, err := q.InsertPeer(ctx, db.InsertPeerParams{Kind: "local", Host: name, BaseUrl: f.base() + localPath + name, PublicKey: key})
	if errors.Is(err, pgx.ErrNoRows) {
		return db.Peer{}, &clientError{http.StatusConflict, "a server named " + name + " is already connected; ask for a token that names this one"}
	}

	return peer, err
}

// Redeem uses a federation token: it checks the other server's key against
// the token, redeems the code, and approves the other server. A local server
// takes the name it gets and opens its connection; a public server turns
// federation on, since the other server reads its key.
func (f *Federation) Redeem(ctx context.Context, tokenText string) (err error) {
	t, err := decodeToken(tokenText)
	if err != nil {
		return err
	}

	base, err := NormalizeAddress(t.URL)
	if err != nil {
		return err
	}

	if base == f.base() {
		return errors.New("that token is this server's own; paste it on the other server")
	}

	// A local server's first token connects it to its public server. Once
	// connected, it redeems others' tokens like a public server, at the
	// address it has through that server.
	connecting := false

	if f.Local {
		linked, err := f.HostLinked(ctx)
		if err != nil {
			return err
		}

		connecting = !linked
	}

	key, err := f.fetchServerKey(ctx, base)
	if err != nil {
		return err
	}

	if Fingerprint(key) != t.Fingerprint {
		return fmt.Errorf("the server at %s signs with a different key than the token names, so this server won't trust it", base)
	}

	req := redeemRequest{Code: t.Code, PublicKey: f.PublicKey()}

	if connecting {
		req.Name = cmp.Or(t.Name, localName())
	} else {
		// The other server reads this one's key, which only answers while
		// federation is on.
		enabled, enabledErr := f.Enabled(ctx)
		if enabledErr != nil {
			return enabledErr
		}

		// If redeeming fails, federation goes back off. The deferred check
		// reads Redeem's own error.
		if !enabled {
			if err := f.Store.SetFederationEnabled(ctx, true); err != nil {
				return err
			}

			defer func() {
				if err != nil {
					_ = f.Store.SetFederationEnabled(context.WithoutCancel(ctx), false)
				}
			}()
		}

		req.BaseURL = f.base()
	}

	answer, err := f.sendRedemption(ctx, base, req)
	if err != nil {
		return err
	}

	host, kind := peerIdentity(base)

	err = f.Store.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		peer, err := q.InsertPeer(ctx, db.InsertPeerParams{Kind: kind, Host: host, BaseUrl: base, PublicKey: key})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		if err == nil {
			if err := q.RefollowPeer(ctx, peer.ID); err != nil {
				return err
			}
		}

		if connecting {
			return q.SetLocalIdentity(ctx, db.SetLocalIdentityParams{LocalName: &answer.Name, HostUrl: &base})
		}

		return nil
	})
	if err != nil {
		return err
	}

	if connecting {
		f.identity.Store(localIdentity(base, answer.Name))
		f.Reconnect()
	}

	f.Wake()

	return nil
}

func (f *Federation) sendRedemption(ctx context.Context, base string, req redeemRequest) (redeemAnswer, error) {
	body, _ := json.Marshal(req)

	r, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/federation/redeem", bytes.NewReader(body))
	if err != nil {
		return redeemAnswer{}, err
	}

	r.Header.Set("Content-Type", ContentType)

	res, err := f.Client.Do(r)
	if err != nil {
		return redeemAnswer{}, fmt.Errorf("couldn't reach %s: %w", base, err)
	}
	defer func() { _ = res.Body.Close() }()

	data, err := io.ReadAll(io.LimitReader(res.Body, maxBody))
	if err != nil {
		return redeemAnswer{}, err
	}

	// The other server's reason is the one to show, such as a token that
	// was already used.
	if res.StatusCode != http.StatusOK {
		if message := remoteMessage(data); message != "" {
			return redeemAnswer{}, errors.New(message)
		}

		return redeemAnswer{}, &RemoteError{Status: res.StatusCode}
	}

	var answer redeemAnswer
	if err := json.Unmarshal(data, &answer); err != nil {
		return redeemAnswer{}, err
	}

	if req.Name != "" && !localNamePattern.MatchString(answer.Name) {
		return redeemAnswer{}, errors.New("the other server didn't say what name it gave this one")
	}

	return answer, nil
}

var notNameChars = regexp.MustCompile(`[^a-z0-9-]+`)

// localName is the name a local server suggests for itself when the token
// doesn't give it one: its machine's host name, such as dans-macbook-pro.
func localName() string {
	host, _ := os.Hostname()
	host = strings.ToLower(strings.TrimSuffix(strings.ToLower(host), ".local"))
	host = strings.Trim(notNameChars.ReplaceAllString(host, "-"), "-")

	if len(host) > 40 {
		host = strings.Trim(host[:40], "-")
	}

	if !localNamePattern.MatchString(host) {
		return "local"
	}

	return host
}

func deref(s *string) string {
	if s == nil {
		return ""
	}

	return *s
}
