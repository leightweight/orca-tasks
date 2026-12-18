package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/leightweight/orca-tasks/internal/store"
	"github.com/leightweight/orca-tasks/internal/store/db"
)

// shareCookiePrefix starts the name of the cookie that holds a share link's
// token, which ends with the share's ID. Each share has its own, so a guest
// with links to several tasks keeps them all.
const shareCookiePrefix = "orca_tasks_share_"

// maxShareCookies is how many share cookies an attachment download checks,
// so a request stuffed with cookies can't make it run many queries.
const maxShareCookies = 20

// registerGuest adds the pages a share link's guest uses. They don't use
// sessions, since a guest has no account, and the signed-in user, if any,
// doesn't matter to them.
func (w *Web) registerGuest(mux *http.ServeMux, protect *http.CrossOriginProtection) {
	guest := func(pattern string, h http.HandlerFunc) {
		mux.Handle(pattern, protect.Handler(w.headers(noReferrer(h))))
	}

	guest("GET /s/{id}/{token}", w.openShare)
	guest("GET /shared/{id}", w.guestTask)
	guest("POST /shared/{id}/comments", w.guestComment)
	guest("POST /shared/{id}/waiting/{change}/dismiss", w.guestDismissWaiting)
}

// noReferrer keeps a guest page's address out of the Referer header that
// links in the task send.
func noReferrer(next http.HandlerFunc) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Referrer-Policy", "no-referrer")
		next(rw, r)
	}
}

// validShare finds a share whose token matches and that hasn't expired or
// been revoked.
func (w *Web) validShare(ctx context.Context, id int64, token string) (db.GetShareRow, bool, error) {
	row, err := w.Store.GetShare(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return row, false, nil
	}

	if err != nil {
		return row, false, err
	}

	ok := w.ShareLinks.Valid(id, row.Share.Generation, token) && store.ShareValid(row.Share, w.Now())

	return row, ok, nil
}

// shareFromPath is the share a guest URL names: by its random public ID, or
// by its row ID in a link made before shares had one.
func (w *Web) shareFromPath(ctx context.Context, idText string) (int64, bool, error) {
	if id, err := strconv.ParseInt(idText, 10, 64); err == nil {
		return id, true, nil
	}

	id, err := w.Store.ShareIDByPublicID(ctx, idText)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}

	return id, err == nil, err
}

// guestPath is a share's guest page.
func guestPath(share db.Share) string { return "/shared/" + share.PublicID }

func shareCookieName(id int64) string {
	return shareCookiePrefix + strconv.FormatInt(id, 10)
}

// guestWrite shows a guest page, which has no sidebar and links nowhere else
// on the server.
func (w *Web) guestWrite(rw http.ResponseWriter, r *http.Request, status int, name, title, problem string, data any) {
	w.write(rw, status, name, view{Title: title, Path: r.URL.Path, BaseURL: w.BaseURL, Guest: true, Error: problem, Data: data})
}

// linkGone says a share link doesn't work, without saying anything about the
// task, since chat apps keep the preview of a link after it's revoked.
func (w *Web) linkGone(rw http.ResponseWriter, r *http.Request) {
	w.guestWrite(rw, r, http.StatusNotFound, "share_gone", "This link no longer works", "", nil)
}

type openSharePage struct {
	Key      string
	Summary  string
	Name     string
	URL      string
	Continue string
}

// openShare is the page a share link opens. It carries the link's preview
// tags for chat apps, which don't keep cookies, so it answers itself rather
// than redirecting. It saves the token in a cookie and moves the browser on
// to the task, so the token leaves the address bar and the history.
func (w *Web) openShare(rw http.ResponseWriter, r *http.Request) {
	id, found, err := w.shareFromPath(r.Context(), r.PathValue("id"))
	if err != nil {
		w.guestError(rw, r, err)
		return
	}

	if !found {
		w.linkGone(rw, r)
		return
	}

	token := r.PathValue("token")

	row, ok, err := w.validShare(r.Context(), id, token)
	if err != nil {
		w.guestError(rw, r, err)
		return
	}

	if !ok {
		w.linkGone(rw, r)
		return
	}

	cookie := &http.Cookie{
		Name:     shareCookieName(id),
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
		// Browsers keep a cookie for at most 400 days, so a link that never
		// expires sets it again each time it's opened.
		MaxAge: 400 * 24 * 60 * 60,
	}

	if row.Share.ExpiresAt != nil {
		cookie.MaxAge = min(cookie.MaxAge, int(row.Share.ExpiresAt.Sub(w.Now()).Seconds())+1)
	}

	// Like the session cookie, it needs HTTPS only when the base URL uses it.
	cookie.Secure = w.Sessions.Cookie.Secure

	http.SetCookie(rw, cookie)

	key := fmt.Sprintf("%s-%d", row.ProjectKey, row.Issue.Number)
	page := openSharePage{
		Key:      key,
		Summary:  row.Issue.Summary,
		Name:     row.Share.Name,
		URL:      w.BaseURL + r.URL.Path,
		Continue: guestPath(row.Share),
	}

	w.guestWrite(rw, r, http.StatusOK, "share_open", key+": "+row.Issue.Summary, "", page)
}

type guestPage struct {
	issuePage

	Name    string
	ShareID string
	Action  string
	Body    string
}

// guestShare finds the share a guest page's path names, from its cookie.
func (w *Web) guestShare(rw http.ResponseWriter, r *http.Request) (db.GetShareRow, bool) {
	id, found, err := w.shareFromPath(r.Context(), r.PathValue("id"))
	if err != nil {
		w.guestError(rw, r, err)
		return db.GetShareRow{}, false
	}

	if !found {
		w.linkGone(rw, r)
		return db.GetShareRow{}, false
	}

	cookie, err := r.Cookie(shareCookieName(id))
	if err != nil {
		w.linkGone(rw, r)
		return db.GetShareRow{}, false
	}

	row, ok, err := w.validShare(r.Context(), id, cookie.Value)
	if err != nil {
		w.guestError(rw, r, err)
		return row, false
	}

	if !ok {
		w.linkGone(rw, r)
		return row, false
	}

	return row, true
}

func (w *Web) guestTask(rw http.ResponseWriter, r *http.Request) {
	row, ok := w.guestShare(rw, r)
	if !ok {
		return
	}

	// Preview fetchers only open /s/ links, so a visit here is the guest.
	if err := w.Store.TouchShare(r.Context(), db.TouchShareParams{ID: row.Share.ID, Now: w.Now()}); err != nil {
		w.guestError(rw, r, err)
		return
	}

	w.showGuestTask(rw, r, row, http.StatusOK, "", "")
}

func (w *Web) showGuestTask(rw http.ResponseWriter, r *http.Request, row db.GetShareRow, status int, problem, body string) {
	ctx := r.Context()
	i := row.Issue

	comments, err := w.Store.ListComments(ctx, i.ID)
	if err != nil {
		w.guestError(rw, r, err)
		return
	}

	files, err := w.Store.ListAttachments(ctx, []int64{i.ID})
	if err != nil {
		w.guestError(rw, r, err)
		return
	}

	st := w.Catalog.StatusByID(i.StatusID)
	key := fmt.Sprintf("%s-%d", row.ProjectKey, i.Number)

	page := guestPage{
		Key:         key,
		Status:      st.Name,
		Category:    st.Category,
		Type:        w.Catalog.IssueTypeByID(i.TypeID).Name,
		Reporter:    row.ReporterName,
		Labels:      i.Labels,
		Created:     i.CreatedAt,
		Updated:     i.UpdatedAt,
		Description: markdown(i.Description),
		Name:        row.Share.Name,
		ShareID:     row.Share.PublicID,
		Action:      guestPath(row.Share) + "/comments",
		Body:        body,
	}

	if p := w.Catalog.PriorityByID(i.PriorityID); p != nil {
		page.Priority = p.Name
	}

	if row.AssigneeName != nil {
		page.Assignee = *row.AssigneeName
	}

	for _, f := range files {
		page.Attachments = append(page.Attachments, attachmentLink{
			Name: f.Attachment.Filename,
			URL:  fmt.Sprintf("/secure/attachment/%d/%s", f.Attachment.ID, url.PathEscape(f.Attachment.Filename)),
			Size: f.Attachment.Size,
		})
	}

	for _, c := range comments {
		page.Comments = append(page.Comments, commentView{
			ID: c.Comment.ID, Author: c.AuthorName, Created: c.Comment.CreatedAt, Body: markdown(c.Comment.Body),
		})
	}

	// The guest sees their own comments that wait for the project's home.
	waiting, err := w.Store.ShareQueuedChanges(ctx, &row.Share.ID)
	if err != nil {
		w.guestError(rw, r, err)
		return
	}

	if len(waiting) > 0 {
		project, err := w.Store.GetProject(ctx, i.ProjectID)
		if err != nil {
			w.guestError(rw, r, err)
			return
		}

		page.Home = homeHost(project)
		page.Waiting = waitingViews(waiting,
			func(db.PendingChange) string { return row.Share.Name + " (Guest)" },
			func(db.PendingChange) bool { return true })
	}

	w.guestWrite(rw, r, status, "shared", key+": "+i.Summary, problem, page)
}

func (w *Web) guestComment(rw http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(rw, r.Body, 1<<20)

	row, ok := w.guestShare(rw, r)
	if !ok {
		return
	}

	body := strings.ReplaceAll(r.PostFormValue("body"), "\r\n", "\n")
	if strings.TrimSpace(body) == "" {
		w.showGuestTask(rw, r, row, http.StatusBadRequest, "A comment can't be empty.", body)
		return
	}

	comment, err := w.Store.AddGuestComment(store.WithQueue(r.Context()), row.Share, row.Issue, body)
	if errors.Is(err, store.ErrQueued) {
		http.Redirect(rw, r, guestPath(row.Share)+"#waiting", http.StatusSeeOther)
		return
	}

	if store.IsFederationError(err) {
		w.showGuestTask(rw, r, row, http.StatusServiceUnavailable,
			"Your comment wasn't saved, because the server this task lives on can't be reached right now. Try again later.", body)

		return
	}

	if err != nil {
		w.guestError(rw, r, err)
		return
	}

	http.Redirect(rw, r, guestPath(row.Share)+"#comment-"+strconv.FormatInt(comment.ID, 10), http.StatusSeeOther)
}

// guestDismissWaiting withdraws a guest's comment that waits for the
// project's home, or clears one it never took.
func (w *Web) guestDismissWaiting(rw http.ResponseWriter, r *http.Request) {
	row, ok := w.guestShare(rw, r)
	if !ok {
		return
	}

	id, err := strconv.ParseInt(r.PathValue("change"), 10, 64)
	if err != nil {
		w.linkGone(rw, r)
		return
	}

	if _, err := w.Store.DismissQueuedChange(r.Context(), db.DismissQueuedChangeParams{ID: id, ShareID: &row.Share.ID}); err != nil {
		w.guestError(rw, r, err)
		return
	}

	http.Redirect(rw, r, guestPath(row.Share)+"#comments", http.StatusSeeOther)
}

// guestError logs an error and shows a generic page that links nowhere.
func (w *Web) guestError(rw http.ResponseWriter, r *http.Request, err error) {
	w.Log.Error("request failed", "method", r.Method, "route", r.Pattern, "error", err)
	w.guestWrite(rw, r, http.StatusInternalServerError, "message", "Something went wrong", "",
		"The server failed to handle the request. Try again in a moment.")
}

// GuestDownload returns an attachment when the request has a valid share
// link's cookie for the attachment's issue, for jira.Server's downloads.
func (w *Web) GuestDownload(r *http.Request, attachmentID int64) (db.Attachment, bool) {
	if w.ShareLinks == nil {
		return db.Attachment{}, false
	}

	ctx := r.Context()

	var cookies []*http.Cookie

	for _, c := range r.Cookies() {
		if strings.HasPrefix(c.Name, shareCookiePrefix) && len(cookies) < maxShareCookies {
			cookies = append(cookies, c)
		}
	}

	if len(cookies) == 0 {
		return db.Attachment{}, false
	}

	a, err := w.Store.GetAttachment(ctx, attachmentID)
	if err != nil {
		return a, false
	}

	for _, c := range cookies {
		id, err := strconv.ParseInt(strings.TrimPrefix(c.Name, shareCookiePrefix), 10, 64)
		if err != nil {
			continue
		}

		row, ok, err := w.validShare(ctx, id, c.Value)
		if err == nil && ok && row.Share.IssueID == a.IssueID {
			return a, true
		}
	}

	return db.Attachment{}, false
}
