package federation

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/leightweight/orca-tasks/internal/store/db"
)

// handler is a route other servers call. It returns the status and the
// document to answer with, or an error.
type handler func(r *http.Request, peer db.Peer, body []byte) (int, any, error)

// Register adds the routes other servers call. Every route except this
// server's own actor needs a signed request from an approved peer, so a
// stranger can't list users or read projects. All of them answer 404 while
// federation is off.
func (f *Federation) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /federation/actor", func(w http.ResponseWriter, r *http.Request) {
		if !f.enabledFor(w, r) {
			return
		}

		actor, err := f.serverActor()
		if err != nil {
			f.fail(w, r, err)
			return
		}

		writeJSON(w, http.StatusOK, actor)
	})

	signed := func(pattern string, h handler) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if !f.enabledFor(w, r) {
				return
			}

			peer, body, err := f.Verify(r)
			if err != nil {
				f.fail(w, r, err)
				return
			}

			status, doc, err := h(r, peer, body)
			if err != nil {
				f.fail(w, r, err)
				return
			}

			writeJSON(w, status, doc)
		})
	}

	signed("GET /.well-known/webfinger", f.webFinger)
	signed("GET /federation/users/{username...}", f.getUser)
	signed("POST /federation/inbox", f.inbox)
	signed("GET /federation/projects/{id}/snapshot", f.snapshot)
	signed("GET /federation/projects/{id}/log", f.log)
	signed("GET /federation/shares/link", f.serveShareLink)
	signed("GET /federation/directory", f.directory)

	// Another server redeems a federation token, and a local server then
	// keeps a connection open.
	mux.HandleFunc("POST /federation/redeem", f.redeem)
	mux.HandleFunc("GET /federation/local/{name}/connect", f.acceptTunnel)

	// Other servers reach a local server connected here through this server.
	mux.HandleFunc("/federation/local/{name}/{rest...}", f.relay)

	// Files travel as raw bytes rather than inside an activity.
	mux.HandleFunc("GET /federation/attachments/{id}", f.serveAttachment)
	mux.HandleFunc("GET /federation/projects/{id}/attachment", f.serveProjectAttachment)
	mux.HandleFunc("POST /federation/projects/{id}/attachments", f.receiveAttachment)
}

// inbox receives every activity another server sends.
func (f *Federation) inbox(r *http.Request, peer db.Peer, body []byte) (int, any, error) {
	ctx := r.Context()

	var a Activity
	if err := json.Unmarshal(body, &a); err != nil || a.ID == "" || a.Actor == "" {
		return 0, nil, badRequest("the body isn't an activity")
	}

	// A server speaks only for its own users and projects.
	if !under(a.Actor, peer.BaseUrl) || !under(a.ID, peer.BaseUrl) {
		return 0, nil, forbidden("an activity's actor must be on the server that sends it")
	}

	switch a.Type {
	case "Invite":
		return f.receiveInvite(ctx, peer, a)
	case "Accept":
		return f.acceptInvite(ctx, peer, a)
	case "Undo":
		return f.receiveUndo(ctx, peer, a)
	case "Reject":
		return f.declineInvite(ctx, peer, a)
	case "Announce":
		return f.receiveAnnounce(ctx, peer, a)
	case "Delete":
		if a.Actor == peer.BaseUrl+"/federation/actor" {
			return f.receiveDelete(ctx, peer, a)
		}

		return f.change(ctx, peer, a)
	case "Offer", "Update", "Create", "Remove", "Leave":
		return f.change(ctx, peer, a)
	case "Host", "Unhost":
		return f.receiveHosting(ctx, peer, a)
	case "Move":
		return f.receiveMove(ctx, peer, a)
	}

	return 0, nil, badRequest("this server doesn't handle " + a.Type + " activities")
}

func (f *Federation) enabledFor(w http.ResponseWriter, r *http.Request) bool {
	enabled, err := f.Enabled(r.Context())
	if err != nil {
		f.fail(w, r, err)
		return false
	}

	if !enabled {
		writeJSON(w, http.StatusNotFound, errorBody{Error: ErrDisabled.Error()})
		return false
	}

	return true
}

type errorBody struct {
	Error string `json:"error"`

	// SplitWith is, for a project with two homes, this server's project, so
	// the other home can record the split.
	SplitWith string `json:"splitWith,omitempty"`
}

// splitError refuses a change from the other home of a project with two
// homes, naming this server's project.
type splitError struct {
	message string
	project string
}

func (e *splitError) Error() string { return e.message }

// clientError is an error the caller caused, with the status to answer with.
type clientError struct {
	status  int
	message string
}

func (e *clientError) Error() string { return e.message }

func badRequest(message string) error { return &clientError{http.StatusBadRequest, message} }

func forbidden(message string) error { return &clientError{http.StatusForbidden, message} }

var errNotFound = &clientError{http.StatusNotFound, "not found"}

// errWithdrawn is an Accept of an invitation the project's administrators
// withdrew. It is 410 rather than 404, which a server with federation off
// answers, so the invited server can tell it to drop the invitation.
var errWithdrawn = &clientError{http.StatusGone, "that invitation was withdrawn"}

func (f *Federation) fail(w http.ResponseWriter, r *http.Request, err error) {
	var (
		ce    *clientError
		split *splitError
	)

	switch {
	case errors.As(err, &split):
		writeJSON(w, http.StatusConflict, errorBody{Error: split.message, SplitWith: split.project})
	case errors.As(err, &ce):
		writeJSON(w, ce.status, errorBody{Error: ce.message})
	case errors.Is(err, pgx.ErrNoRows):
		writeJSON(w, http.StatusNotFound, errorBody{Error: "not found"})
	case errors.Is(err, ErrUnknownPeer), errors.Is(err, ErrBadSignature):
		writeJSON(w, http.StatusUnauthorized, errorBody{Error: err.Error()})
	default:
		f.Log.Error("federation request failed", "method", r.Method, "path", r.URL.Path, "error", err)
		writeJSON(w, http.StatusInternalServerError, errorBody{Error: "the server failed to handle the request"})
	}
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", ContentType)
	w.WriteHeader(status)

	if body != nil && status != http.StatusNoContent {
		_ = json.NewEncoder(w).Encode(body)
	}
}

// webFinger finds a local user's actor from acct:name@host.
func (f *Federation) webFinger(r *http.Request, _ db.Peer, _ []byte) (int, any, error) {
	resource := r.URL.Query().Get("resource")

	name, host, ok := strings.Cut(strings.TrimPrefix(resource, "acct:"), "@")
	if !ok || !strings.EqualFold(host, f.Host()) {
		return 0, nil, errNotFound
	}

	p, err := f.Store.GetPrincipalByUsername(r.Context(), name)
	if err != nil {
		return 0, nil, err
	}

	if p.PeerID != nil || p.OwnerID != nil || p.DisabledAt != nil {
		return 0, nil, errNotFound
	}

	return http.StatusOK, webFinger{
		Subject: "acct:" + p.Username + "@" + f.Host(),
		Links:   []webFingerLink{{Rel: "self", Type: ContentType, Href: f.UserActor(p.Username)}},
	}, nil
}

// getUser answers with a local user's or agent's actor.
func (f *Federation) getUser(r *http.Request, _ db.Peer, _ []byte) (int, any, error) {
	p, err := f.Store.GetPrincipalByUsername(r.Context(), r.PathValue("username"))
	if err != nil {
		return 0, nil, err
	}

	if p.PeerID != nil {
		return 0, nil, errNotFound
	}

	actor, err := f.userActor(r.Context(), p)
	if err != nil {
		return 0, nil, err
	}

	return http.StatusOK, actor, nil
}
