package web

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"strconv"

	"github.com/jackc/pgx/v5"

	"github.com/leightweight/orca-tasks/internal/store/db"
)

type federationPage struct {
	Enabled     bool
	Host        string
	Fingerprint string
	Peers       []db.ListPeersRow
}

// federationAdmin shows whether federation is on, this server's key, and the
// servers it trusts.
func (w *Web) federationAdmin(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	enabled, err := w.Federation.Enabled(ctx)
	if err != nil {
		w.serverError(rw, r, err)
		return
	}

	peers, err := w.Store.ListPeers(ctx)
	if err != nil {
		w.serverError(rw, r, err)
		return
	}

	sum := sha256.Sum256(w.Federation.PublicKey())

	w.render(rw, r, http.StatusOK, "admin_federation", "Federation", federationPage{
		Enabled:     enabled,
		Host:        w.Federation.Host(),
		Fingerprint: base64.RawStdEncoding.EncodeToString(sum[:]),
		Peers:       peers,
	})
}

func (w *Web) setFederation(rw http.ResponseWriter, r *http.Request) {
	action := r.PathValue("action")
	if action != "enable" && action != "disable" {
		w.notFound(rw, r)
		return
	}

	enabled := action == "enable"

	if err := w.Store.SetFederationEnabled(r.Context(), enabled); err != nil {
		w.serverError(rw, r, err)
		return
	}

	flash := "Federation is off. Other servers can't reach this one's projects or users."
	if enabled {
		flash = "Federation is on. Approve the servers you want to share projects with."
	}

	w.redirect(rw, r, "/admin/federation", flash)
}

func (w *Web) addPeer(rw http.ResponseWriter, r *http.Request) {
	peer, err := w.Federation.AddPeer(r.Context(), r.PostFormValue("address"))
	if err != nil {
		w.redirectError(rw, r, "/admin/federation", capitalize(err.Error())+".")
		return
	}

	w.redirect(rw, r, "/admin/federation", "Approved "+peer.Host+". Its site administrators need to approve "+w.Federation.Host()+" too.")
}

func (w *Web) peerFromPath(rw http.ResponseWriter, r *http.Request) (db.Peer, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		w.notFound(rw, r)
		return db.Peer{}, false
	}

	peer, err := w.Store.GetPeer(r.Context(), id)
	if err != nil {
		w.notFound(rw, r)
		return db.Peer{}, false
	}

	return peer, true
}

func (w *Web) confirmRemovePeer(rw http.ResponseWriter, r *http.Request) {
	peer, ok := w.peerFromPath(rw, r)
	if !ok {
		return
	}

	w.confirm(rw, r, "Stop trusting "+peer.Host+"?", confirmPage{
		Detail: "This server stops accepting requests from " + peer.Host + " and stops sending it changes. " +
			"Projects it holds copies of keep their copies there, and its users' past work here keeps their names.",
		Button: "Stop trusting",
		Cancel: "/admin/federation",
	})
}

func (w *Web) removePeer(rw http.ResponseWriter, r *http.Request) {
	peer, ok := w.peerFromPath(rw, r)
	if !ok {
		return
	}

	err := w.Store.InTx(r.Context(), func(q *db.Queries, _ pgx.Tx) error {
		if err := q.RemovePeer(r.Context(), peer.ID); err != nil {
			return err
		}

		return q.UnfollowPeer(r.Context(), peer.ID)
	})
	if err != nil {
		w.serverError(rw, r, err)
		return
	}

	w.redirect(rw, r, "/admin/federation", "Stopped trusting "+peer.Host+".")
}

// inviteRemote invites a user on another server, by name@host, to a project.
func (w *Web) inviteRemote(rw http.ResponseWriter, r *http.Request, page formPage, address, role string) {
	ctx := r.Context()

	if w.Federation == nil {
		w.fail(rw, r, "member_new", "Add a member", "This server can't share projects with other servers.", page)
		return
	}

	enabled, err := w.Federation.Enabled(ctx)
	if err != nil {
		w.serverError(rw, r, err)
		return
	}

	if !enabled {
		w.fail(rw, r, "member_new", "Add a member", "Federation is off, so people on other servers can't join. A site administrator can turn it on.", page)
		return
	}

	invitee, err := w.Federation.Invite(ctx, page.Project, *currentUser(ctx), address, role)
	if err != nil {
		w.fail(rw, r, "member_new", "Add a member", capitalize(err.Error())+".", page)
		return
	}

	w.redirect(rw, r, page.Cancel, "Invited "+invitee.Username+" as "+role+". They join once they accept on their server.")
}

// answerInvite accepts or declines an invitation to a project on another
// server.
func (w *Web) answerInvite(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		w.notFound(rw, r)
		return
	}

	action := r.PathValue("action")
	if action != "accept" && action != "decline" {
		w.notFound(rw, r)
		return
	}

	user := currentUser(ctx)

	project, err := w.Federation.AnswerInvite(ctx, *user, id, action == "accept")
	if errors.Is(err, pgx.ErrNoRows) {
		w.notFound(rw, r)
		return
	}

	if err != nil {
		w.redirectError(rw, r, "/projects", "Couldn't join the project: "+err.Error()+".")
		return
	}

	if action == "decline" {
		w.redirect(rw, r, "/projects", "Declined the invitation.")
		return
	}

	membership, err := w.Store.GetMembership(ctx, db.GetMembershipParams{ProjectID: project.ID, PrincipalID: user.ID})
	if err != nil {
		w.redirect(rw, r, "/projects", "Joined "+project.Name+". It shows up here once its home confirms.")
		return
	}

	w.redirect(rw, r, "/projects/"+membership.Key+"/tasks", "Joined "+project.Name+". Its home is "+homeHost(project)+", and this server keeps a copy.")
}
