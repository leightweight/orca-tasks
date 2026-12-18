package web

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/leightweight/orca-tasks/internal/text"

	"github.com/leightweight/orca-tasks/internal/store"
	"github.com/leightweight/orca-tasks/internal/store/db"
)

// shareExpiries are the choices for how long a new share link works, in days.
// Zero is never.
var shareExpiries = map[string]int{"0": 0, "7": 7, "30": 30, "90": 90, "365": 365}

type sharesPage struct {
	Key     string
	Summary string
	Shares  []shareView

	// Hosts is whether links come from more than one server, so the page
	// names the server each one is on.
	Hosts bool

	// HostURL is, on a local server, the public server that could host the
	// project, for a share no server serves links for yet.
	HostURL string
}

type shareView struct {
	ID        int64
	Name      string
	Creator   string
	Created   time.Time
	Expires   *time.Time
	Expired   bool
	LastUsed  *time.Time
	CanManage bool

	// Links are the share's links, one for each server that serves it, for
	// the people who can manage it.
	Links []shareLink
}

// shareLink is one server's link for a share, or why it has none.
type shareLink struct {
	Host     string
	URL      string
	LastUsed *time.Time
	Problem  string
}

// sharedTask is a task the signed-in user can see, with their membership in
// its project, for the pages that manage its shares. A local server serves
// no links, so its share pages exist only once it connects to a public
// server, which can.
func (w *Web) sharedTask(rw http.ResponseWriter, r *http.Request) (db.VisibleIssuesRow, db.Membership, bool) {
	if w.ShareLinks == nil && !w.Federation.IsLocalServer() {
		w.notFound(rw, r)
		return db.VisibleIssuesRow{}, db.Membership{}, false
	}

	row, ok := w.visibleIssue(rw, r)
	if !ok {
		return row, db.Membership{}, false
	}

	m, err := w.Store.GetMembershipByKey(r.Context(), db.GetMembershipByKeyParams{PrincipalID: currentUser(r.Context()).ID, Key: row.ProjectKey})
	if err != nil {
		w.serverError(rw, r, err)
		return row, db.Membership{}, false
	}

	return row, m.Membership, true
}

// shareLinks are a share's links: this server's, if it serves links, then
// the other servers' that keep the project.
func (w *Web) shareLinks(r *http.Request, project db.Project, share db.Share, user *db.Principal) ([]shareLink, error) {
	var links []shareLink

	if w.ShareLinks != nil {
		links = append(links, shareLink{Host: w.Federation.Host(), URL: w.Federation.ShareLink(share), LastUsed: share.LastUsedAt})
	}

	remote, err := w.Federation.RemoteShareLinks(r.Context(), project, share, *user)
	if err != nil {
		return nil, err
	}

	for _, l := range remote {
		links = append(links, shareLink{Host: l.Host, URL: l.Link, LastUsed: l.LastUsed, Problem: l.Problem})
	}

	return links, nil
}

// mayManageShare reports whether a member can see a share's link, replace it,
// or revoke it: its creator and the project's administrators can.
func mayManageShare(s db.ListSharesRow, user *db.Principal, m db.Membership) bool {
	return s.CreatorAccount == user.ID || m.Role == store.RoleAdmin
}

func (w *Web) shares(rw http.ResponseWriter, r *http.Request) {
	row, membership, ok := w.sharedTask(rw, r)
	if !ok {
		return
	}

	shares, err := w.Store.ListShares(r.Context(), row.Issue.ID)
	if err != nil {
		w.serverError(rw, r, err)
		return
	}

	user := currentUser(r.Context())
	now := w.Now()
	page := sharesPage{Key: issueKey(row), Summary: row.Issue.Summary}

	project, err := w.Store.GetProject(r.Context(), row.Issue.ProjectID)
	if err != nil {
		w.serverError(rw, r, err)
		return
	}

	for _, s := range shares {
		v := shareView{
			ID:        s.Share.ID,
			Name:      s.Share.Name,
			Creator:   s.CreatorName,
			Created:   s.Share.CreatedAt,
			Expires:   s.Share.ExpiresAt,
			Expired:   !store.ShareValid(s.Share, now),
			LastUsed:  s.Share.LastUsedAt,
			CanManage: mayManageShare(s, user, membership),
		}

		if v.CanManage && !v.Expired {
			if v.Links, err = w.shareLinks(r, project, s.Share, user); err != nil {
				w.serverError(rw, r, err)
				return
			}

			for _, l := range v.Links {
				if l.LastUsed != nil && (v.LastUsed == nil || l.LastUsed.After(*v.LastUsed)) {
					v.LastUsed = l.LastUsed
				}
			}

			page.Hosts = page.Hosts || len(v.Links) > 1 || (len(v.Links) == 1 && w.ShareLinks == nil)
		}

		page.Shares = append(page.Shares, v)
	}

	if w.ShareLinks == nil {
		page.HostURL = w.Federation.HostURL()
	}

	w.render(rw, r, http.StatusOK, "shares", "Share "+page.Key, page)
}

func (w *Web) newShareForm(rw http.ResponseWriter, r *http.Request) {
	row, _, ok := w.sharedTask(rw, r)
	if !ok {
		return
	}

	w.render(rw, r, http.StatusOK, "share_new", "New share link", formPage{Action: "/browse/" + issueKey(row) + "/shares", Form: url.Values{"expires": {"30"}}})
}

func (w *Web) createShare(rw http.ResponseWriter, r *http.Request) {
	row, membership, ok := w.sharedTask(rw, r)
	if !ok {
		return
	}

	back := "/browse/" + issueKey(row) + "/shares"

	if err := r.ParseForm(); err != nil {
		w.redirectError(rw, r, back+"/new", "The form didn't arrive whole. Try again.")
		return
	}

	again := func(problem string) {
		w.fail(rw, r, "share_new", "New share link", problem, formPage{Action: back, Form: r.PostForm})
	}

	name := strings.Join(strings.Fields(r.PostFormValue("name")), " ")
	if name == "" {
		again("A share link needs the name of the person it's for.")
		return
	}

	if utf8.RuneCountInString(name) > store.MaxShareName {
		again("The name can be at most " + strconv.Itoa(store.MaxShareName) + " characters.")
		return
	}

	days, ok := shareExpiries[r.PostFormValue("expires")]
	if !ok {
		again("Choose when the link expires.")
		return
	}

	now := w.Now()

	var expires *time.Time
	if days > 0 {
		expires = new(now.Add(time.Duration(days) * 24 * time.Hour))
	}

	share, err := w.Store.CreateShare(r.Context(), row.Issue, db.InsertShareParams{
		ProjectID: row.Issue.ProjectID,
		IssueID:   row.Issue.ID,
		CreatorID: membership.ID,
		Name:      name,
		ExpiresAt: expires,
		CreatedAt: now,
	})
	if store.IsFederationError(err) {
		again(text.Capitalize(err.Error()) + ".")
		return
	}

	if err != nil {
		w.serverError(rw, r, err)
		return
	}

	w.sendShare(r, row.Issue.ProjectID)
	w.redirect(rw, r, back+"#share-"+strconv.FormatInt(share.ID, 10), "Created a link for "+name+". Copy it and send it to them.")
}

// managedShare finds the share the path names on the path's task, if the
// signed-in user can manage it.
func (w *Web) managedShare(rw http.ResponseWriter, r *http.Request) (db.VisibleIssuesRow, db.ListSharesRow, db.Membership, bool) {
	row, membership, ok := w.sharedTask(rw, r)
	if !ok {
		return row, db.ListSharesRow{}, membership, false
	}

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		w.notFound(rw, r)
		return row, db.ListSharesRow{}, membership, false
	}

	shares, err := w.Store.ListShares(r.Context(), row.Issue.ID)
	if err != nil {
		w.serverError(rw, r, err)
		return row, db.ListSharesRow{}, membership, false
	}

	for _, s := range shares {
		if s.Share.ID == id && mayManageShare(s, currentUser(r.Context()), membership) {
			return row, s, membership, true
		}
	}

	w.notFound(rw, r)

	return row, db.ListSharesRow{}, membership, false
}

func (w *Web) confirmShareChange(rw http.ResponseWriter, r *http.Request) {
	row, s, _, ok := w.managedShare(rw, r)
	if !ok {
		return
	}

	back := "/browse/" + issueKey(row) + "/shares"

	switch r.PathValue("action") {
	case "replace":
		w.confirm(rw, r, "Replace "+s.Share.Name+"'s link?", confirmPage{
			Detail: "The link you sent " + s.Share.Name + " stops working, and you get a new one to send instead. " +
				"Their comments stay. Do this if the link reached someone it shouldn't have.",
			Button: "Replace link",
			Cancel: back,
		})
	case "revoke":
		w.confirm(rw, r, "Revoke "+s.Share.Name+"'s link?", confirmPage{
			Detail: s.Share.Name + " can't open " + issueKey(row) + " or comment on it anymore. " +
				"Their comments stay. A revoked link can't be restored; you'd make a new one.",
			Button: "Revoke link",
			Cancel: back,
		})
	default:
		w.notFound(rw, r)
	}
}

func (w *Web) changeShare(rw http.ResponseWriter, r *http.Request) {
	row, s, membership, ok := w.managedShare(rw, r)
	if !ok {
		return
	}

	back := "/browse/" + issueKey(row) + "/shares"
	change := store.ShareChange{At: w.Now()}

	var done string

	switch r.PathValue("action") {
	case "replace":
		change.Replace = true
		done = "Replaced " + s.Share.Name + "'s link. The old one no longer works, so send them the new one."
	case "revoke":
		change.Revoke = true
		done = "Revoked " + s.Share.Name + "'s link."
	default:
		w.notFound(rw, r)
		return
	}

	err := w.Store.ChangeShare(r.Context(), membership.ID, s.Share, change)
	if store.IsFederationError(err) {
		w.redirectError(rw, r, back, text.Capitalize(err.Error())+".")
		return
	}

	if err != nil {
		w.serverError(rw, r, err)
		return
	}

	w.sendShare(r, row.Issue.ProjectID)

	if change.Replace {
		back += "#share-" + strconv.FormatInt(s.Share.ID, 10)
	}

	w.redirect(rw, r, back, done)
}

// sendShare sends a project's new or changed share to the other servers
// that keep the project, before the Share page asks them for their links,
// so the page shows them rather than saying they don't have it yet.
func (w *Web) sendShare(r *http.Request, projectID int64) {
	project, err := w.Store.GetProject(r.Context(), projectID)
	if err != nil {
		return
	}

	w.Federation.SendShare(r.Context(), project)
}
