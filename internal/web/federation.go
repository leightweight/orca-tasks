package web

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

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

	// On a public server, the host tokens nobody has used, and one just made,
	// which is the only time it shows.
	HostInvites []db.HostInvite
	NewToken    string
	NewName     string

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
		if page.HostInvites, err = w.Store.ListHostInvites(ctx); err != nil {
			w.serverError(rw, r, err)
			return
		}
	}

	w.render(rw, r, http.StatusOK, "admin_federation", "Federation", page)
}

// createHostInvite makes a host token and shows it once.
func (w *Web) createHostInvite(rw http.ResponseWriter, r *http.Request) {
	name := r.PostFormValue("name")

	token, err := w.Federation.CreateHostInvite(r.Context(), currentUser(r.Context()).ID, name)
	if err != nil {
		w.redirectError(rw, r, "/admin/federation", capitalize(err.Error())+".")
		return
	}

	w.renderFederation(rw, r, federationPage{NewToken: token, NewName: strings.ToLower(strings.TrimSpace(name))})
}

func (w *Web) deleteHostInvite(rw http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		w.notFound(rw, r)
		return
	}

	if err := w.Store.DeleteHostInvite(r.Context(), id); err != nil {
		w.serverError(rw, r, err)
		return
	}

	w.redirect(rw, r, "/admin/federation", "Deleted the host token. Nobody can connect with it now.")
}

// connectToHost uses a host token on a local server.
func (w *Web) connectToHost(rw http.ResponseWriter, r *http.Request) {
	if !w.LocalAgent {
		w.notFound(rw, r)
		return
	}

	if err := w.Federation.Connect(r.Context(), r.PostFormValue("token")); err != nil {
		w.redirectError(rw, r, "/admin/federation", capitalize(err.Error())+".")
		return
	}

	address := currentUser(r.Context()).Username + "@" + w.Federation.Host()
	w.redirect(rw, r, "/admin/federation", "Connected to "+w.Federation.HostURL()+". People there can invite you to their projects as "+address+".")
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
			"To connect again, you need a new host token from its site administrators.",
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

	w.redirect(rw, r, "/admin/federation", "Disconnected from "+host+". Paste a new host token to connect again.")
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
		w.renderMemberForm(rw, r, capitalize(err.Error())+".", page)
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
