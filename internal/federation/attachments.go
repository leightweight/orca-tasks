package federation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/leightweight/orca-tasks/internal/attachments"
	"github.com/leightweight/orca-tasks/internal/store"
	"github.com/leightweight/orca-tasks/internal/store/db"
)

// Attachment IDs belong to the server that numbered them, so a description
// that embeds the home's /secure/attachment/42/diagram.png means a different
// file on a replica. A replica stores text with links to its own copies, and
// turns them back into the home's links when it sends text home.

// downloadPaths are the paths an attachment link can use, before the ID.
var downloadPaths = []string{"/secure/attachment/", "/rest/api/2/attachment/content/"}

// homeBase is the base URL of a replica's home.
func homeBase(p db.Project) string {
	if p.HomeUrl == nil {
		return ""
	}

	base, _, _ := strings.Cut(*p.HomeUrl, "/federation/projects/")

	return base
}

// linkPattern matches attachment links on a server, capturing the path and
// the ID. The ID can't be followed by another digit.
func linkPattern(base string) *regexp.Regexp {
	paths := make([]string, len(downloadPaths))
	for i, p := range downloadPaths {
		paths[i] = regexp.QuoteMeta(p)
	}

	return regexp.MustCompile(regexp.QuoteMeta(base) + "(" + strings.Join(paths, "|") + `)(\d+)\b`)
}

// relink replaces each attachment link a pattern finds with what to returns,
// leaving links it returns false for alone.
func relink(text string, pattern *regexp.Regexp, to func(path string, id int64) (string, bool)) string {
	if !strings.Contains(text, "/attachment/") {
		return text
	}

	return pattern.ReplaceAllStringFunc(text, func(link string) string {
		m := pattern.FindStringSubmatch(link)

		id, err := strconv.ParseInt(m[2], 10, 64)
		if err != nil {
			return link
		}

		if replacement, ok := to(m[1], id); ok {
			return replacement
		}

		return link
	})
}

// localize points text from a replica's home at the replica's copies of the
// attachments it links to. Links to attachments the replica doesn't have yet
// stay, and relinkAttachment fixes them when the attachment arrives.
func (a *applier) localize(ctx context.Context, text string) string {
	base := homeBase(a.project)
	if base == "" {
		return text
	}

	return relink(text, linkPattern(base), func(path string, id int64) (string, bool) {
		objectURL := base + "/federation/attachments/" + strconv.FormatInt(id, 10)

		local, err := a.q.GetAttachmentByObjectURL(ctx, &objectURL)
		if err != nil || local.ProjectID != a.project.ID {
			return "", false
		}

		return a.f.BaseURL + path + strconv.FormatInt(local.ID, 10), true
	})
}

// globalize is localize in reverse: it points text a replica sends home at
// the home's attachments.
func (f *Federation) globalize(ctx context.Context, project db.Project, text string) string {
	base := homeBase(project)
	if base == "" {
		return text
	}

	prefix := base + "/federation/attachments/"

	return relink(text, linkPattern(f.BaseURL), func(path string, id int64) (string, bool) {
		local, err := f.Store.GetAttachmentByID(ctx, id)
		if err != nil || local.ProjectID != project.ID || local.ObjectUrl == nil {
			return "", false
		}

		homeID, ok := strings.CutPrefix(*local.ObjectUrl, prefix)
		if !ok {
			return "", false
		}

		return base + path + homeID, true
	})
}

// relinkAttachment points the text that already links to the home's copy of
// an attachment at the replica's.
func (a *applier) relinkAttachment(ctx context.Context, homeURL string, local db.Attachment) error {
	base := homeBase(a.project)

	homeID, ok := strings.CutPrefix(homeURL, base+"/federation/attachments/")
	if !ok || base == "" {
		return nil
	}

	for _, path := range downloadPaths {
		params := db.RelinkDescriptionsParams{
			ProjectID:   a.project.ID,
			Pattern:     regexp.QuoteMeta(base+path+homeID) + `(?![0-9])`,
			Replacement: a.f.BaseURL + path + strconv.FormatInt(local.ID, 10),
		}

		if err := a.q.RelinkDescriptions(ctx, params); err != nil {
			return err
		}

		if err := a.q.RelinkComments(ctx, db.RelinkCommentsParams(params)); err != nil {
			return err
		}
	}

	return nil
}

// serveProjectAttachment sends a follower the file of one of a project's
// attachments, named by its URL.
func (f *Federation) serveProjectAttachment(w http.ResponseWriter, r *http.Request) {
	if !f.enabledFor(w, r) {
		return
	}

	peer, _, err := f.Verify(r)
	if err != nil {
		f.fail(w, r, err)
		return
	}

	ctx := r.Context()

	project, err := f.followedProject(ctx, peer, r.PathValue("id"))
	if err != nil {
		f.fail(w, r, err)
		return
	}

	objectURL := r.URL.Query().Get("object")

	var a db.Attachment

	if rest, ok := strings.CutPrefix(objectURL, f.base()+"/federation/attachments/"); ok {
		id, perr := strconv.ParseInt(rest, 10, 64)
		if perr != nil {
			f.fail(w, r, errNotFound)
			return
		}

		a, err = f.Store.GetAttachmentByID(ctx, id)
	} else {
		a, err = f.Store.GetAttachmentByObjectURL(ctx, &objectURL)
	}

	if err != nil || a.ProjectID != project.ID {
		f.fail(w, r, errNotFound)
		return
	}

	f.sendFile(w, a)
}

// sendFile writes an attachment's file.
func (f *Federation) sendFile(w http.ResponseWriter, a db.Attachment) {
	file, err := f.Files.Open(a.ID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, errorBody{Error: "not found"})
		return
	}
	defer func() { _ = file.Close() }()

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(a.Size, 10))
	_, _ = io.Copy(w, file)
}

// serveAttachment sends a follower an attachment's file.
func (f *Federation) serveAttachment(w http.ResponseWriter, r *http.Request) {
	if !f.enabledFor(w, r) {
		return
	}

	peer, _, err := f.Verify(r)
	if err != nil {
		f.fail(w, r, err)
		return
	}

	ctx := r.Context()

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		f.fail(w, r, errNotFound)
		return
	}

	a, err := f.Store.GetAttachmentByID(ctx, id)
	if err != nil {
		f.fail(w, r, err)
		return
	}

	if _, err := f.followedProject(ctx, peer, strconv.FormatInt(a.ProjectID, 10)); err != nil {
		f.fail(w, r, err)
		return
	}

	f.sendFile(w, a)
}

// fetchRetry is how long a download that failed waits before the next try.
const fetchRetry = 10 * time.Minute

// FetchAttachments downloads the files of attachments a replica has the rows
// of, checking each against its digest.
func (f *Federation) FetchAttachments(ctx context.Context) {
	missing, err := f.Store.UnfetchedAttachments(ctx, db.UnfetchedAttachmentsParams{RetryBefore: f.Now().Add(-fetchRetry), MaxAttachments: 20})
	if err != nil {
		if ctx.Err() == nil {
			f.Log.Error("finding attachments to download", "error", err)
		}

		return
	}

	for _, row := range missing {
		if err := f.fetchAttachment(ctx, row); err != nil && ctx.Err() == nil {
			f.Log.Warn("downloading an attachment from its home", "attachment", row.ID, "error", err)

			if err := f.Store.SetAttachmentFetchFailed(ctx, db.SetAttachmentFetchFailedParams{ID: row.ID, Now: f.Now()}); err != nil {
				f.Log.Warn("recording a failed download", "attachment", row.ID, "error", err)
			}
		}
	}
}

func (f *Federation) fetchAttachment(ctx context.Context, row db.UnfetchedAttachmentsRow) error {
	if row.HomeUrl == nil {
		return nil
	}

	// The file comes from the project's home, which names the attachment by
	// its URL. That URL is the home's own, or another server's for an
	// attachment from before the project moved, so this server never fetches
	// a URL a home chose.
	target := *row.HomeUrl + "/attachment?object=" + url.QueryEscape(*row.ObjectUrl)

	req, err := f.newRequest(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}

	res, err := f.roundTrip(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()

	if res.StatusCode != http.StatusOK {
		return &RemoteError{Status: res.StatusCode}
	}

	upload, err := f.Files.Receive(res.Body, row.MimeType, row.Size)
	if err != nil {
		return err
	}

	if !bytes.Equal(upload.SHA256, row.Sha256) {
		f.Files.Discard(upload)
		return errors.New("the file doesn't match its digest")
	}

	if err := f.Files.Keep(upload, row.ID); err != nil {
		f.Files.Discard(upload)
		return err
	}

	return f.Store.SetAttachmentFetched(ctx, row.ID)
}

// uploadObject is the object of an Add that uploads a file: the issue it
// goes on, and the file's name and type. The request's body is the file.
type uploadObject struct {
	Number    int32  `json:"number"`
	Name      string `json:"name"`
	MediaType string `json:"mediaType"`
}

// AddAttachment uploads a file to a replica's home, then keeps it here too,
// so the replica doesn't download it back.
func (f *Federation) AddAttachment(ctx context.Context, project db.Project, actor int64, issue db.Issue, a db.InsertAttachmentParams,
	content func() (io.ReadCloser, error),
) (db.Attachment, error) {
	if project.HomeUrl == nil || project.HomePeerID == nil {
		return db.Attachment{}, store.ErrReplica
	}

	principal, err := f.membershipPrincipal(ctx, actor)
	if err != nil {
		return db.Attachment{}, err
	}

	file, err := content()
	if err != nil {
		return db.Attachment{}, err
	}

	data, err := io.ReadAll(io.LimitReader(file, a.Size+1))
	_ = file.Close()

	if err != nil {
		return db.Attachment{}, err
	}

	if sum := sha256.Sum256(data); !bytes.Equal(sum[:], a.Sha256) {
		return db.Attachment{}, errors.New("the upload changed while it was being sent")
	}

	activity, err := f.newActivity(project, f.UserActor(principal.Username), "Add",
		uploadObject{Number: issue.Number, Name: a.Filename, MediaType: a.MimeType})
	if err != nil {
		return db.Attachment{}, err
	}

	activity.Since = project.LogSeq

	encoded, err := json.Marshal(activity)
	if err != nil {
		return db.Attachment{}, err
	}

	// The body is the file, so the activity goes in the query, which the
	// signature covers.
	target := *project.HomeUrl + "/attachments?" + url.Values{"activity": {string(encoded)}}.Encode()

	answer, err := f.post(ctx, project, target, data)
	if err != nil {
		return db.Attachment{}, err
	}

	if answer.Result == "" {
		return db.Attachment{}, errors.New("the home didn't say which attachment it made")
	}

	local, err := f.Store.GetAttachmentByObjectURL(ctx, &answer.Result)
	if err != nil {
		return db.Attachment{}, err
	}

	// The caller moves the file into place under this ID.
	return local, f.Store.SetAttachmentFetched(ctx, local.ID)
}

// RemoveAttachment asks a replica's home to delete an attachment.
func (f *Federation) RemoveAttachment(ctx context.Context, project db.Project, actor int64, a db.Attachment) error {
	if a.ObjectUrl == nil {
		return store.ErrReplica
	}

	_, err := f.send(ctx, project, actor, "Remove", *a.ObjectUrl)

	return err
}

// post sends raw bytes to a replica's home and applies its answer, as send
// does for activities.
func (f *Federation) post(ctx context.Context, project db.Project, target string, body []byte) (Answer, error) {
	ctx, cancel := context.WithTimeout(ctx, RequestTimeout)
	defer cancel()

	req, err := f.newRawRequest(ctx, target, body)
	if err != nil {
		return Answer{}, err
	}

	res, err := f.roundTrip(req)
	if err != nil {
		return Answer{}, store.ErrHomeUnreachable
	}
	defer func() { _ = res.Body.Close() }()

	data, err := io.ReadAll(io.LimitReader(res.Body, maxBody))
	if err != nil {
		return Answer{}, store.ErrHomeUnreachable
	}

	if res.StatusCode >= 500 {
		return Answer{}, store.ErrHomeUnreachable
	}

	if res.StatusCode != http.StatusOK {
		return Answer{}, &store.RejectedError{Reason: remoteMessage(data)}
	}

	var answer Answer
	if err := json.Unmarshal(data, &answer); err != nil {
		return Answer{}, err
	}

	return f.finish(ctx, project, answer)
}

// receiveAttachment is a replica's member uploading a file to an issue on
// this server, the project's home.
func (f *Federation) receiveAttachment(w http.ResponseWriter, r *http.Request) {
	if !f.enabledFor(w, r) {
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, f.MaxUpload+1)

	peer, body, err := f.verify(r, f.MaxUpload)
	if err != nil {
		f.fail(w, r, err)
		return
	}

	ctx := r.Context()

	project, err := f.followedProject(ctx, peer, r.PathValue("id"))
	if err != nil {
		f.fail(w, r, err)
		return
	}

	var (
		a      Activity
		upload uploadObject
	)

	if json.Unmarshal([]byte(r.URL.Query().Get("activity")), &a) != nil || a.Type != "Add" || json.Unmarshal(a.Object, &upload) != nil {
		f.fail(w, r, badRequest("an upload names its activity"))
		return
	}

	if !under(a.ID, peer.BaseUrl) {
		f.fail(w, r, forbidden("an upload's ID must be on the server that sends it"))
		return
	}

	// Like any change, an agent's first upload introduces it.
	_, membership, err := f.member(ctx, peer, project, a.Actor)
	if err != nil {
		f.fail(w, r, err)
		return
	}

	answer := Answer{Type: "Accept", Object: a.ID}

	issue, err := f.issueByNumber(ctx, project, upload.Number)
	if err == nil {
		var saved db.Attachment

		saved, err = f.Files.Save(store.WithOrigin(ctx, a.ID), f.Store, membership.ID, issue, upload.Name,
			bytes.NewReader(body), upload.MediaType, f.MaxUpload)
		if err == nil {
			answer.Result = f.attachmentURL(saved.ID, nil)
		}
	}

	if err != nil {
		if errors.Is(err, attachments.ErrTooLarge) {
			err = refuse("the file is over this server's upload limit")
		}

		if _, ok := rejection(err); !ok {
			f.fail(w, r, err)
			return
		}

		answer = Answer{Type: "Reject", Object: a.ID, Reason: err.Error()}
	}

	if answer.Entries, err = f.entries(ctx, f.Store.Queries, project.ID, a.Since); err != nil {
		f.fail(w, r, err)
		return
	}

	writeJSON(w, http.StatusOK, answer)
}

// removeAttachment is a replica's member deleting an attachment.
func (f *Federation) removeAttachment(ctx context.Context, project db.Project, principal db.Principal, membership db.Membership, a Activity) error {
	var objectURL string
	if err := json.Unmarshal(a.Object, &objectURL); err != nil {
		return badRequest("a Remove names the attachment")
	}

	rest, ok := strings.CutPrefix(objectURL, f.base()+"/federation/attachments/")
	if !ok {
		return refuse("that attachment isn't on this server")
	}

	id, err := strconv.ParseInt(rest, 10, 64)
	if err != nil {
		return refuse("that attachment isn't on this server")
	}

	attachment, err := f.Store.GetAttachmentByID(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && attachment.ProjectID != project.ID) {
		return nil
	}

	if err != nil {
		return err
	}

	// Like the API, the uploader or a project administrator, with an agent
	// counting as its owner.
	uploader, err := f.Store.MembershipPeople(ctx, []int64{attachment.UploaderID})
	if err != nil {
		return err
	}

	account := func(p db.Principal) int64 {
		if p.OwnerID != nil {
			return *p.OwnerID
		}

		return p.ID
	}

	if len(uploader) == 0 || (account(uploader[0].Principal) != account(principal) && membership.Role != store.RoleAdmin) {
		return refuse("only the uploader or a project administrator can delete an attachment")
	}

	if err := f.Store.RemoveAttachment(ctx, membership.ID, attachment); err != nil {
		return err
	}

	if err := f.Files.Remove(attachment.ID); err != nil {
		f.Log.Warn("removing an attachment's file failed; the sweep will retry", "id", attachment.ID, "error", err)
	}

	return nil
}
