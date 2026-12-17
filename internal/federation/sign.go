package federation

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yaronf/httpsign"

	"github.com/leightweight/orca-tasks/internal/store/db"
)

// Every request between servers carries an RFC 9421 signature named
// signatureName, over the method, the full URL the sender meant, and the
// body's digest. The URL goes in targetHeader rather than coming from the
// request line, because a proxy in front of the receiver can change the
// scheme and host it sees. The receiver checks the header against its own
// base URL, so a request signed for one server can't be replayed at another.
const (
	signatureName = "orca"
	targetHeader  = "Orca-Tasks-Target"

	// ContentType is what activities are sent as.
	ContentType = "application/activity+json"

	// maxBody is the largest activity or response a server reads. Attachments
	// travel separately.
	maxBody = 4 << 20

	// Signatures expire, so a captured request can't be replayed later. The
	// window allows for clocks that disagree a little.
	signatureMaxAge = 5 * time.Minute
	clockSkew       = time.Minute
)

// ErrUnknownPeer is a signed request from a server no site administrator
// approved.
var ErrUnknownPeer = errors.New("the request isn't from an approved server")

// ErrBadSignature is a request whose signature doesn't check out.
var ErrBadSignature = errors.New("the request's signature isn't valid")

func signedFields(withBody bool) httpsign.Fields {
	if withBody {
		return httpsign.Headers("@method", strings.ToLower(targetHeader), "content-digest")
	}

	return httpsign.Headers("@method", strings.ToLower(targetHeader))
}

// Do sends a signed request to another server. A non-nil body goes as JSON,
// and a 2xx response's JSON goes into out, unless out is nil.
func (f *Federation) Do(ctx context.Context, method, target string, body, out any) error {
	var payload []byte

	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return err
		}
	}

	req, err := f.newRequest(ctx, method, target, payload)
	if err != nil {
		return err
	}

	res, err := f.roundTrip(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()

	data, err := io.ReadAll(io.LimitReader(res.Body, maxBody))
	if err != nil {
		return err
	}

	if res.StatusCode < 200 || res.StatusCode > 299 {
		var body errorBody
		_ = json.Unmarshal(data, &body)

		return &RemoteError{Status: res.StatusCode, Message: remoteMessage(data), SplitWith: body.SplitWith}
	}

	if out == nil || len(data) == 0 {
		return nil
	}

	return json.Unmarshal(data, out)
}

// RemoteError is a request another server answered with an error.
type RemoteError struct {
	Status  int
	Message string

	// SplitWith is the other server's project, when it refused because the
	// project has two homes.
	SplitWith string
}

func (e *RemoteError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("the other server answered %d", e.Status)
	}

	return fmt.Sprintf("the other server answered %d: %s", e.Status, e.Message)
}

// remoteMessage is the error text from another server's response, kept short
// enough to show.
func remoteMessage(data []byte) string {
	var e struct {
		Error string `json:"error"`
	}

	if json.Unmarshal(data, &e) == nil && e.Error != "" {
		data = []byte(e.Error)
	}

	text := strings.TrimSpace(string(data))
	if len(text) > 200 {
		text = text[:200]
	}

	return text
}

func (f *Federation) newRequest(ctx context.Context, method, target string, body []byte) (*http.Request, error) {
	return f.signedRequest(ctx, method, target, body, ContentType)
}

// newRawRequest is a signed POST of a file's bytes.
func (f *Federation) newRawRequest(ctx context.Context, target string, body []byte) (*http.Request, error) {
	return f.signedRequest(ctx, http.MethodPost, target, body, "application/octet-stream")
}

func (f *Federation) signedRequest(ctx context.Context, method, target string, body []byte, contentType string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Accept", ContentType)
	req.Header.Set(targetHeader, target)

	if body != nil {
		req.Header.Set("Content-Type", contentType)

		rc := io.NopCloser(bytes.NewReader(body))

		digest, err := httpsign.GenerateContentDigestHeader(&rc, []string{httpsign.DigestSha256})
		if err != nil {
			return nil, err
		}

		req.Header.Set("Content-Digest", digest)
	}

	signer, err := httpsign.NewEd25519Signer(f.key, httpsign.NewSignConfig().SetKeyID(f.ServerActor()), signedFields(body != nil))
	if err != nil {
		return nil, err
	}

	input, signature, err := httpsign.SignRequest(signatureName, *signer, req)
	if err != nil {
		return nil, err
	}

	req.Header.Set("Signature-Input", input)
	req.Header.Set("Signature", signature)

	return req, nil
}

// Verify checks that a request comes from an approved peer and was meant for
// this server, and returns the peer and the request's body.
func (f *Federation) Verify(r *http.Request) (db.Peer, []byte, error) {
	return f.verify(r, maxBody)
}

// verify is Verify with a limit on the body's size.
func (f *Federation) verify(r *http.Request, limit int64) (db.Peer, []byte, error) {
	ctx := r.Context()

	details, err := httpsign.RequestDetails(signatureName, r)
	if err != nil || details.KeyID == nil {
		return db.Peer{}, nil, ErrBadSignature
	}

	keyID := *details.KeyID

	peer, err := f.peerForKey(ctx, keyID)
	if err != nil {
		return db.Peer{}, nil, err
	}

	if r.Header.Get(targetHeader) != f.base()+r.URL.RequestURI() {
		return db.Peer{}, nil, ErrBadSignature
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return db.Peer{}, nil, err
	}

	if int64(len(body)) > limit {
		return db.Peer{}, nil, errors.New("the request is too large")
	}

	withBody := len(body) > 0
	if withBody {
		rc := io.NopCloser(bytes.NewReader(body))
		if err := httpsign.ValidateContentDigestHeader(r.Header.Values("Content-Digest"), &rc, []string{httpsign.DigestSha256}); err != nil {
			return db.Peer{}, nil, ErrBadSignature
		}
	}

	config := httpsign.NewVerifyConfig().
		SetKeyID(keyID).
		SetNotOlderThan(signatureMaxAge).
		SetNotNewerThan(clockSkew).
		SetAllowedAlgs([]string{"ed25519"})

	verifier, err := httpsign.NewEd25519Verifier(ed25519.PublicKey(peer.PublicKey), config, signedFields(withBody))
	if err != nil {
		return db.Peer{}, nil, err
	}

	if err := httpsign.VerifyRequest(signatureName, *verifier, r); err != nil {
		return db.Peer{}, nil, ErrBadSignature
	}

	if err := f.Store.TouchPeer(ctx, peer.ID); err != nil {
		f.Log.Warn("recording contact from a peer", "peer", peer.Host, "error", err)
	}

	return peer, body, nil
}

// peerForKey finds the approved peer a signing key ID belongs to. A server's
// key ID is its actor URL, at its base URL.
func (f *Federation) peerForKey(ctx context.Context, keyID string) (db.Peer, error) {
	base, ok := strings.CutSuffix(keyID, "/federation/actor")
	if !ok {
		return db.Peer{}, ErrUnknownPeer
	}

	peer, err := f.Store.GetPeerByBaseURL(ctx, base)
	if errors.Is(err, pgx.ErrNoRows) {
		return db.Peer{}, ErrUnknownPeer
	}

	return peer, err
}
