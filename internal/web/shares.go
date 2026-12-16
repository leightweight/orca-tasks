package web

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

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

	// Link is the share's link, for the people who can manage it.
	Link string
}

// sharedTask is a task the signed-in user can see, with their membership in
// its project, for the pages that manage its shares. Local mode has no
// sharing, so its share pages don't exist.
func (w *Web) sharedTask(rw http.ResponseWriter, r *http.Request) (db.VisibleIssuesRow, db.Membership, bool) {
	if w.ShareLinks == nil {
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

// shareLink is the URL a guest opens.
func (w *Web) shareLink(s db.Share) string {
	return w.BaseURL + "/s/" + strconv.FormatInt(s.ID, 10) + "/" + w.ShareLinks.Token(s.ID, s.Generation)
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
			v.Link = w.shareLink(s.Share)
		}

		page.Shares = append(page.Shares, v)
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

	share, err := w.Store.InsertShare(r.Context(), db.InsertShareParams{
		ProjectID: row.Issue.ProjectID,
		IssueID:   row.Issue.ID,
		CreatorID: membership.ID,
		Name:      name,
		ExpiresAt: expires,
		CreatedAt: now,
	})
	if err != nil {
		w.serverError(rw, r, err)
		return
	}

	w.redirect(rw, r, back+"#share-"+strconv.FormatInt(share.ID, 10), "Created a link for "+name+". Copy it and send it to them.")
}

// managedShare finds the share the path names on the path's task, if the
// signed-in user can manage it.
func (w *Web) managedShare(rw http.ResponseWriter, r *http.Request) (db.VisibleIssuesRow, db.ListSharesRow, bool) {
	row, membership, ok := w.sharedTask(rw, r)
	if !ok {
		return row, db.ListSharesRow{}, false
	}

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		w.notFound(rw, r)
		return row, db.ListSharesRow{}, false
	}

	shares, err := w.Store.ListShares(r.Context(), row.Issue.ID)
	if err != nil {
		w.serverError(rw, r, err)
		return row, db.ListSharesRow{}, false
	}

	for _, s := range shares {
		if s.Share.ID == id && mayManageShare(s, currentUser(r.Context()), membership) {
			return row, s, true
		}
	}

	w.notFound(rw, r)

	return row, db.ListSharesRow{}, false
}

func (w *Web) confirmShareChange(rw http.ResponseWriter, r *http.Request) {
	row, s, ok := w.managedShare(rw, r)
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
	row, s, ok := w.managedShare(rw, r)
	if !ok {
		return
	}

	back := "/browse/" + issueKey(row) + "/shares"

	switch r.PathValue("action") {
	case "replace":
		if _, err := w.Store.NewShareGeneration(r.Context(), s.Share.ID); err != nil {
			w.serverError(rw, r, err)
			return
		}

		w.redirect(rw, r, back+"#share-"+strconv.FormatInt(s.Share.ID, 10),
			"Replaced "+s.Share.Name+"'s link. The old one no longer works, so send them the new one.")
	case "revoke":
		if err := w.Store.RevokeShare(r.Context(), db.RevokeShareParams{ID: s.Share.ID, RevokedAt: w.Now()}); err != nil {
			w.serverError(rw, r, err)
			return
		}

		w.redirect(rw, r, back, "Revoked "+s.Share.Name+"'s link.")
	default:
		w.notFound(rw, r)
	}
}
