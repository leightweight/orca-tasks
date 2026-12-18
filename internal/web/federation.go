package web

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/leightweight/orca-tasks/internal/text"

	"github.com/jackc/pgx/v5"

	"github.com/leightweight/orca-tasks/internal/federation"
	"github.com/leightweight/orca-tasks/internal/store/db"
)

type federationPage struct {
	Enabled     bool
	Host        string
	Fingerprint string
	Peers       []db.ListPeersRow

	// Connected names the local servers whose connections are open.
	Connected map[string]bool

	// On a public server, the federation tokens nobody has used.
	Tokens []db.FederationToken

	// On a local server, whether it is one, the public server it connected to,
	// and whether that connection is open.
	Local         bool
	HostURL       string
	HostConnected bool
}

// federationAdmin shows whether federation is on, this server's key, and the
// servers it trusts.
func (w *Web) federationAdmin(rw http.ResponseWriter, r *http.Request) {
	w.renderFederation(rw, r, federationPage{})
}

func (w *Web) renderFederation(rw http.ResponseWriter, r *http.Request, page federationPage) {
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

	page.Enabled = enabled
	page.Host = w.Federation.Host()
	page.Fingerprint = federation.Fingerprint(w.Federation.PublicKey())
	page.Peers = peers
	page.Connected = map[string]bool{}
	page.Local = w.LocalAgent
	page.HostConnected = w.Federation.HostConnected()

	linked, err := w.Federation.HostLinked(ctx)
	if err != nil {
		w.serverError(rw, r, err)
		return
	}

	if linked {
		page.HostURL = w.Federation.HostURL()
	}

	for _, p := range peers {
		if p.Kind == "local" && w.Federation.Connected(p.Host) {
			page.Connected[p.Host] = true
		}
	}

	if !page.Local {
		if page.Tokens, err = w.Store.ListFederationTokens(ctx); err != nil {
			w.serverError(rw, r, err)
			return
		}
	}

	w.render(rw, r, http.StatusOK, "admin_federation", "Federation", page)
}

// createToken makes a federation token and shows it once.
func (w *Web) createToken(rw http.ResponseWriter, r *http.Request) {
	name := strings.ToLower(strings.TrimSpace(r.PostFormValue("name")))

	token, err := w.Federation.CreateToken(r.Context(), currentUser(r.Context()).ID, name)
	if err != nil {
		w.redirectError(rw, r, "/admin/federation", text.Capitalize(err.Error())+".")
		return
	}

	note := "Send this to a site administrator of the other server. They paste it on their server's Federation page, and the two servers approve each other. "
	if name != "" {
		note += "A local server that uses it is known here as " + name + ". "
	}

	// The token shows once, on the page the redirect lands on, so reloading
	// that page doesn't make another.
	w.putSealed(r.Context(), sessionReveal, reveal{
		Title: "Federation token",
		Note:  note + "It works once, within a week, and this is the only time it shows.",
		Lines: []string{token},
	})
	http.Redirect(rw, r, "/admin/federation", http.StatusSeeOther)
}

func (w *Web) deleteToken(rw http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		w.notFound(rw, r)
		return
	}

	if err := w.Store.DeleteFederationToken(r.Context(), id); err != nil {
		w.serverError(rw, r, err)
		return
	}

	w.redirect(rw, r, "/admin/federation", "Deleted the token. Nobody can connect with it now.")
}

// redeemToken uses a federation token from another server.
func (w *Web) redeemToken(rw http.ResponseWriter, r *http.Request) {
	linked, err := w.Federation.HostLinked(r.Context())
	if err != nil {
		w.serverError(rw, r, err)
		return
	}

	if err := w.Federation.Redeem(r.Context(), r.PostFormValue("token")); err != nil {
		w.redirectError(rw, r, "/admin/federation", text.Capitalize(err.Error())+".")
		return
	}

	if w.LocalAgent && !linked {
		address := currentUser(r.Context()).Username + "@" + w.Federation.Host()
		w.redirect(rw, r, "/admin/federation", "Connected to "+w.Federation.HostURL()+". People there can invite you to their projects as "+address+".")

		return
	}

	w.redirect(rw, r, "/admin/federation", "Connected. The two servers approve each other now, and their people can invite each other to projects.")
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

	w.Federation.Reconnect()

	flash := "Federation is off. Other servers can't reach this one's projects or users."
	if enabled {
		flash = "Federation is on. Connect another server with a federation token."
	}

	w.redirect(rw, r, "/admin/federation", flash)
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

	// On a local server, removing its public server disconnects from it.
	if w.LocalAgent && peer.BaseUrl == w.Federation.HostURL() {
		w.disconnectFromHost(rw, r)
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

	w.Federation.Removed(peer)

	w.redirect(rw, r, "/admin/federation", "Stopped trusting "+peer.Host+".")
}

func (w *Web) confirmDisconnect(rw http.ResponseWriter, r *http.Request) {
	if !w.LocalAgent || !w.Federation.IsLocalServer() {
		w.notFound(rw, r)
		return
	}

	host := w.Federation.HostURL()

	w.confirm(rw, r, "Disconnect from "+host+"?", confirmPage{
		Detail: "This server stops trusting " + host + ", closes its connection, and turns federation off. " +
			"Copies of projects from there stay here, but stop receiving changes. " +
			"To connect again, you need a new federation token from its site administrators.",
		Button: "Disconnect",
		Cancel: "/admin/federation",
	})
}

func (w *Web) disconnectFromHost(rw http.ResponseWriter, r *http.Request) {
	if !w.LocalAgent {
		w.notFound(rw, r)
		return
	}

	host := w.Federation.HostURL()

	if err := w.Federation.Disconnect(r.Context()); err != nil {
		w.serverError(rw, r, err)
		return
	}

	w.redirect(rw, r, "/admin/federation", "Disconnected from "+host+". Paste a new federation token to connect again.")
}

// inviteRemote invites a user on another server, by name@host, to a project.
func (w *Web) inviteRemote(rw http.ResponseWriter, r *http.Request, page formPage, address, role string) {
	ctx := r.Context()

	if w.Federation == nil {
		w.renderMemberForm(rw, r, "This server can't share projects with other servers.", page)
		return
	}

	enabled, err := w.Federation.Enabled(ctx)
	if err != nil {
		w.serverError(rw, r, err)
		return
	}

	if !enabled {
		w.renderMemberForm(rw, r, "Federation is off, so people on other servers can't join. A site administrator can turn it on.", page)
		return
	}

	invitee, err := w.Federation.Invite(ctx, page.Project, *currentUser(ctx), address, role)
	if err != nil {
		w.renderMemberForm(rw, r, text.Capitalize(err.Error())+".", page)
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
