package jira

import (
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/leightweight/orca-tasks/internal/attachments"
	"github.com/leightweight/orca-tasks/internal/store"
	"github.com/leightweight/orca-tasks/internal/store/db"
)

// attachmentsOf loads the attachments of several issues in one query.
func (s *Server) attachmentsOf(r *http.Request, issueIDs []int64) (map[int64][]attachmentPayload, error) {
	if len(issueIDs) == 0 {
		return nil, nil
	}

	rows, err := s.Store.ListAttachments(r.Context(), issueIDs)
	if err != nil {
		return nil, err
	}

	byIssue := make(map[int64][]attachmentPayload, len(issueIDs))
	for _, row := range rows {
		uploader := &person{row.UploaderUsername, row.UploaderName, row.UploaderEmail, row.UploaderActive}
		byIssue[row.Attachment.IssueID] = append(byIssue[row.Attachment.IssueID], s.mapAttachment(row.Attachment, uploader))
	}

	return byIssue, nil
}

// uploadAttachments takes multipart file parts named "file", as Jira does. It
// streams each to disk rather than buffering the request.
func (s *Server) uploadAttachments(w http.ResponseWriter, r *http.Request, c *Caller) error {
	// Jira's CSRF guard, which a cross-site form can't send.
	if !strings.EqualFold(r.Header.Get("X-Atlassian-Token"), "no-check") {
		return forbidden("Uploads need the header X-Atlassian-Token: no-check.")
	}

	row, err := s.issue(r.Context(), c, r.PathValue("key"))
	if err != nil {
		return err
	}

	actor, err := s.actor(r.Context(), c, row.Issue.ProjectID)
	if err != nil {
		return err
	}

	// One request holds at most one file's worth, plus room for the form.
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxUpload+1<<20)

	parts, err := r.MultipartReader()
	if err != nil {
		return badRequest("Uploads must be multipart/form-data: %s", err)
	}

	me := &person{c.Username, c.DisplayName, c.Email, true}
	payloads := []attachmentPayload{}

	for {
		part, err := parts.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}

		if tooLarge(err) {
			return errRequestTooLarge
		}

		if err != nil {
			return badRequest("Malformed upload: %s", err)
		}

		if part.FormName() != "file" || part.FileName() == "" {
			continue
		}

		attachment, err := s.saveAttachment(r, actor, row.Issue, part)
		if err != nil {
			return err
		}

		payloads = append(payloads, s.mapAttachment(attachment, me))
	}

	if len(payloads) == 0 {
		return badRequest("The upload has no parts named \"file\".")
	}

	writeJSON(w, http.StatusOK, payloads)

	return nil
}

func (s *Server) saveAttachment(r *http.Request, actor int64, issue db.Issue, part *multipart.Part) (db.Attachment, error) {
	attachment, err := s.Files.Save(r.Context(), s.Store, actor, issue, part.FileName(), part, part.Header.Get("Content-Type"), s.MaxUpload)
	if errors.Is(err, attachments.ErrTooLarge) {
		return db.Attachment{}, &httpError{status: http.StatusRequestEntityTooLarge, message: "The file is over the upload limit."}
	}

	if tooLarge(err) {
		return db.Attachment{}, errRequestTooLarge
	}

	return attachment, err
}

// errRequestTooLarge is an upload whose files together pass the request's cap.
// Files before the one that passed it are already saved.
var errRequestTooLarge = &httpError{
	status:  http.StatusRequestEntityTooLarge,
	message: "The upload is over the size limit. Files before the one that went over it were saved; send the rest separately.",
}

// tooLarge reports whether reading the request hit its size cap.
func tooLarge(err error) bool {
	var maxBytes *http.MaxBytesError
	return errors.As(err, &maxBytes)
}

func (s *Server) visibleAttachment(r *http.Request, c *Caller) (db.VisibleAttachmentRow, error) {
	attachmentID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return db.VisibleAttachmentRow{}, notFound("Attachment %s doesn't exist.", r.PathValue("id"))
	}

	row, err := s.Store.VisibleAttachment(r.Context(), db.VisibleAttachmentParams{
		ID:          attachmentID,
		PrincipalID: c.PrincipalID,
		ProjectIds:  c.ProjectIDs,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return row, notFound("Attachment %d doesn't exist or you can't see it.", attachmentID)
	}

	return row, err
}

func (s *Server) attachment(w http.ResponseWriter, r *http.Request, c *Caller) error {
	row, err := s.visibleAttachment(r, c)
	if err != nil {
		return err
	}

	files, err := s.attachmentsOf(r, []int64{row.Attachment.IssueID})
	if err != nil {
		return err
	}

	for _, payload := range files[row.Attachment.IssueID] {
		if payload.ID == id(row.Attachment.ID) {
			writeJSON(w, http.StatusOK, payload)
			return nil
		}
	}

	return notFound("Attachment %d doesn't exist.", row.Attachment.ID)
}

// deleteAttachment lets the uploader or a project administrator delete an
// attachment. An agent acts for its owner, so an owner can delete what their
// agents uploaded, and an agent has its owner's role. The file goes now; the
// sweep catches it if that fails.
func (s *Server) deleteAttachment(w http.ResponseWriter, r *http.Request, c *Caller) error {
	row, err := s.visibleAttachment(r, c)
	if err != nil {
		return err
	}

	if row.UploaderAccount != row.CallerAccount && row.AccountRole != store.RoleAdmin {
		return forbidden("Only the uploader or a project administrator can delete an attachment.")
	}

	if err := s.Store.RemoveAttachment(r.Context(), row.Membership.ID, row.Attachment); err != nil {
		return err
	}

	if err := s.Files.Remove(row.Attachment.ID); err != nil {
		s.Log.Warn("removing an attachment's file failed; the sweep will retry", "id", row.Attachment.ID, "error", err)
	}

	writeJSON(w, http.StatusNoContent, nil)

	return nil
}

// download serves an attachment's contents to an API key, a web session, or
// a guest with a share link for its issue.
func (s *Server) download(w http.ResponseWriter, r *http.Request) error {
	a, err := s.downloadable(r)
	if err != nil {
		return err
	}

	f, err := s.Files.Open(a.ID)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	disposition := "attachment"
	if attachments.InlineTypes[a.MimeType] {
		disposition = "inline"
	}

	h := w.Header()
	h.Set("Content-Type", a.MimeType)
	h.Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": a.Filename}))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox")
	h.Set("Cache-Control", "private, max-age=3600")

	http.ServeContent(w, r, "", a.CreatedAt, f)

	return nil
}

// downloadable finds the attachment a download asks for, if the request can
// see it. A browser sends cookies and no Authorization header, so a session
// or a share link's cookie is tried first. That keeps image loads from
// counting as failed API key checks against the address.
func (s *Server) downloadable(r *http.Request) (db.Attachment, error) {
	if r.Header.Get("Authorization") == "" {
		// A signed-in user who can't see the attachment may still hold a share
		// link for its issue, and otherwise gets the session's answer.
		var sessionErr error

		if c := s.sessionCaller(r); c != nil {
			row, err := s.visibleAttachment(r, c)
			if err == nil {
				return row.Attachment, nil
			}

			sessionErr = err
		}

		if s.GuestDownload != nil {
			if attachmentID, err := strconv.ParseInt(r.PathValue("id"), 10, 64); err == nil {
				if a, ok := s.GuestDownload(r, attachmentID); ok {
					return a, nil
				}
			}
		}

		if sessionErr != nil {
			return db.Attachment{}, sessionErr
		}
	}

	c, err := s.authenticate(r)
	if err != nil {
		return db.Attachment{}, err
	}

	row, err := s.visibleAttachment(r, c)

	return row.Attachment, err
}

func (s *Server) sessionCaller(r *http.Request) *Caller {
	if s.SessionCaller == nil {
		return nil
	}

	return s.SessionCaller(r)
}
