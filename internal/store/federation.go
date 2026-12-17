package store

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/leightweight/orca-tasks/internal/store/db"
)

// A federated project's home logs every change to it, in the same transaction
// as the change, for the servers that keep a replica. A project is federated
// once another server follows it; until then nothing is logged.

// Event types.
const (
	EventIssueCreated      = "issue.created"
	EventIssueUpdated      = "issue.updated"
	EventIssueDeleted      = "issue.deleted"
	EventCommentAdded      = "comment.added"
	EventAttachmentAdded   = "attachment.added"
	EventAttachmentRemoved = "attachment.removed"
	EventMemberJoined      = "member.joined"
	EventMemberLeft        = "member.left"
	EventProjectRenamed    = "project.renamed"
	EventShareSaved        = "share.saved"
)

// Event is one logged change. People are memberships, which are stable for
// the life of the project, and the federation package turns them into actors
// when it sends the event. Statuses, types, and priorities are IDs, which
// every server seeds the same.
type Event struct {
	Type string `json:"type"`

	// Actor is the membership that made the change, or nil for a guest.
	Actor *int64 `json:"actor,omitempty"`

	// Guest is the name of the share link's guest who made the change.
	Guest string `json:"guest,omitempty"`

	At time.Time `json:"at"`

	Number     int32            `json:"number,omitempty"`
	Issue      *IssueState      `json:"issue,omitempty"`
	History    []HistoryEntry   `json:"history,omitempty"`
	Comment    *CommentState    `json:"comment,omitempty"`
	Attachment *AttachmentState `json:"attachment,omitempty"`
	Member     *MemberState     `json:"member,omitempty"`
	Share      *ShareState      `json:"share,omitempty"`
	Name       string           `json:"name,omitempty"`
}

// IssueState is everything about an issue but its comments, attachments, and
// history.
type IssueState struct {
	Number      int32     `json:"number"`
	Summary     string    `json:"summary"`
	Description string    `json:"description"`
	StatusID    int32     `json:"status"`
	TypeID      int32     `json:"type"`
	PriorityID  *int32    `json:"priority,omitempty"`
	Reporter    int64     `json:"reporter"`
	Assignee    *int64    `json:"assignee,omitempty"`
	Parent      *int32    `json:"parent,omitempty"`
	Labels      []string  `json:"labels"`
	Created     time.Time `json:"created"`
	Updated     time.Time `json:"updated"`
}

// HistoryEntry is one changed field, as the issue's history records it.
type HistoryEntry struct {
	Field string  `json:"field"`
	Old   *string `json:"old,omitempty"`
	New   *string `json:"new,omitempty"`
}

// CommentState is a comment. ID is this server's ID for it, and ObjectURL its
// URL on the server that made it, for a comment from another server. A
// guest's comment has its share, and the share's URL if another server made
// it.
type CommentState struct {
	ID        int64     `json:"id"`
	ObjectURL *string   `json:"objectUrl,omitempty"`
	Author    *int64    `json:"author,omitempty"`
	Guest     string    `json:"guest,omitempty"`
	Share     *int64    `json:"share,omitempty"`
	ShareURL  *string   `json:"shareUrl,omitempty"`
	Body      string    `json:"body"`
	Created   time.Time `json:"created"`
}

// AttachmentState is an attachment's metadata.
type AttachmentState struct {
	ID        int64     `json:"id"`
	ObjectURL *string   `json:"objectUrl,omitempty"`
	Uploader  int64     `json:"uploader"`
	Filename  string    `json:"filename"`
	MimeType  string    `json:"mimeType"`
	Size      int64     `json:"size"`
	SHA256    []byte    `json:"sha256"`
	Created   time.Time `json:"created"`
}

// ShareState is a share link as it is now: made, replaced, or revoked.
// ObjectURL is its URL on the server that made it, for a share from before
// the project moved here.
type ShareState struct {
	ID         int64      `json:"id"`
	ObjectURL  *string    `json:"objectUrl,omitempty"`
	Creator    int64      `json:"creator"`
	Name       string     `json:"name"`
	Generation int32      `json:"generation"`
	Created    time.Time  `json:"created"`
	Expires    *time.Time `json:"expires,omitempty"`
	Revoked    *time.Time `json:"revoked,omitempty"`
}

// MemberState is a membership and its role.
type MemberState struct {
	Membership int64  `json:"membership"`
	Role       string `json:"role"`
}

type originKey struct{}

// WithOrigin marks the changes made with a context as coming from an activity
// another server sent, so the log can name it and the sender can match the
// change to its pending copy.
func WithOrigin(ctx context.Context, activityID string) context.Context {
	return context.WithValue(ctx, originKey{}, activityID)
}

type queueKey struct{}

// WithQueue lets a change to a replica wait for its home, when the home
// can't be reached, rather than fail. The change then returns ErrQueued. The
// web interface allows it, since its pages show what's waiting; the API
// doesn't, so a caller like Orca never holds a key for an issue that doesn't
// exist yet.
func WithQueue(ctx context.Context) context.Context {
	return context.WithValue(ctx, queueKey{}, true)
}

// QueueAllowed is whether a change made with ctx may wait for its home.
func QueueAllowed(ctx context.Context) bool {
	allowed, _ := ctx.Value(queueKey{}).(bool)
	return allowed
}

// ErrQueued is a change to a replica that is waiting for its home, which
// couldn't be reached. The replica sends it when the home answers.
var ErrQueued = errors.New("the project's home server can't be reached right now, so this change is waiting here and goes there when it's back")

func origin(ctx context.Context) *string {
	if id, ok := ctx.Value(originKey{}).(string); ok {
		return &id
	}

	return nil
}

// logEvent appends an event to a project's log if the project is federated
// and this server is its home. It does nothing otherwise.
func logEvent(ctx context.Context, q *db.Queries, projectID int64, e Event) error {
	if e.At.IsZero() {
		e.At = time.Now().UTC()
	}

	payload, err := json.Marshal(e)
	if err != nil {
		return err
	}

	row, err := q.AppendProjectLog(ctx, db.AppendProjectLogParams{ProjectID: projectID, Origin: origin(ctx), Event: payload})
	if err != nil {
		return err
	}

	// The project moved to another server while this change waited for its
	// lock, so the change belongs there now.
	if row.Replica {
		return ErrReplica
	}

	if row.Logged == 0 {
		return nil
	}

	return q.NotifyFederation(ctx)
}

// issueState reads an issue's state for the log.
func issueState(ctx context.Context, q *db.Queries, issueID int64) (*IssueState, error) {
	row, err := q.IssueState(ctx, issueID)
	if err != nil {
		return nil, err
	}

	i := row.Issue

	return &IssueState{
		Number:      i.Number,
		Summary:     i.Summary,
		Description: i.Description,
		StatusID:    i.StatusID,
		TypeID:      i.TypeID,
		PriorityID:  i.PriorityID,
		Reporter:    i.ReporterID,
		Assignee:    i.AssigneeID,
		Parent:      row.ParentNumber,
		Labels:      i.Labels,
		Created:     i.CreatedAt,
		Updated:     i.UpdatedAt,
	}, nil
}

// Remote sends changes to a project whose home is another server. The
// federation package implements it.
type Remote interface {
	CreateIssue(ctx context.Context, project db.Project, n NewIssue) (db.Issue, error)
	UpdateIssue(ctx context.Context, project db.Project, actor int64, issue db.Issue, change IssueChange) error
	AddComment(ctx context.Context, project db.Project, actor int64, issue db.Issue, body string) (db.Comment, error)
	DeleteIssue(ctx context.Context, project db.Project, principalID int64, issue db.Issue) error
	AddAttachment(ctx context.Context, project db.Project, actor int64, issue db.Issue, a db.InsertAttachmentParams,
		content func() (io.ReadCloser, error)) (db.Attachment, error)
	RemoveAttachment(ctx context.Context, project db.Project, actor int64, a db.Attachment) error
	CreateShare(ctx context.Context, project db.Project, issue db.Issue, p db.InsertShareParams) (db.Share, error)
	ChangeShare(ctx context.Context, project db.Project, actor int64, share db.Share, change ShareChange) error
	AddGuestComment(ctx context.Context, project db.Project, share db.Share, issue db.Issue, body string) (db.Comment, error)
	Leave(ctx context.Context, project db.Project, userID int64) error
}

// ErrReplica is a change that only the project's home can make, such as
// adding a member, tried on a replica.
var ErrReplica = errors.New("this project's home is another server, so it's managed there")

// ErrDetached is a change to a replica that no longer follows its home,
// because its member left or the home deleted the project.
var ErrDetached = errors.New("this copy of the project is read-only, because it no longer follows its home server")

// remoteHome returns the project if its home is another server, or nil if
// this server is its home. A detached replica can't be changed at all.
func (s *Store) remoteHome(ctx context.Context, projectID int64) (*db.Project, error) {
	project, err := s.GetProject(ctx, projectID)
	if err != nil {
		return nil, err
	}

	if project.DetachedAt != nil {
		return nil, ErrDetached
	}

	if project.HomePeerID == nil {
		return nil, nil
	}

	if s.Remote == nil {
		return nil, ErrReplica
	}

	return &project, nil
}

// remoteHomeOfIssue is remoteHome for an issue's project.
func (s *Store) remoteHomeOfIssue(ctx context.Context, issueID int64) (*db.Project, db.Issue, error) {
	issue, err := s.GetIssue(ctx, issueID)
	if err != nil {
		return nil, db.Issue{}, err
	}

	project, err := s.remoteHome(ctx, issue.ProjectID)

	return project, issue, err
}

// IsReplica is whether a project's home is another server.
func IsReplica(p db.Project) bool { return p.HomePeerID != nil }

// SetProjectName renames a project and logs it.
func (s *Store) SetProjectName(ctx context.Context, actor int64, projectID int64, name string) error {
	if err := s.localHome(ctx, projectID); err != nil {
		return err
	}

	return s.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		if err := q.RenameProject(ctx, db.RenameProjectParams{ID: projectID, Name: name}); err != nil {
			return err
		}

		return logEvent(ctx, q, projectID, Event{Type: EventProjectRenamed, Actor: &actor, Name: name})
	})
}

// localHome returns ErrReplica for a replica, for changes only the home makes.
func (s *Store) localHome(ctx context.Context, projectID int64) error {
	project, err := s.GetProject(ctx, projectID)
	if err != nil {
		return err
	}

	if project.DetachedAt != nil {
		return ErrDetached
	}

	if project.HomePeerID != nil {
		return ErrReplica
	}

	return nil
}

// ErrStale is an edit to an issue's summary or description that started from
// text someone has changed since.
var ErrStale = errors.New("someone changed this text since you started editing it")

// ErrHomeUnreachable is a change to a replica whose home didn't answer.
var ErrHomeUnreachable = errors.New("the project's home server can't be reached right now; try again later")

// RejectedError is a change a project's home refused, with its reason.
type RejectedError struct{ Reason string }

func (e *RejectedError) Error() string {
	return "the project's home server refused the change: " + e.Reason
}

// IsFederationError is whether an error is about a federated project, with a
// message the person who made the change can act on.
func IsFederationError(err error) bool {
	var rejected *RejectedError

	return errors.Is(err, ErrReplica) || errors.Is(err, ErrDetached) || errors.Is(err, ErrStale) ||
		errors.Is(err, ErrHomeUnreachable) || errors.As(err, &rejected)
}

// ErrNotForkable is forking a project that isn't a replica whose home
// deleted it or is no longer approved.
var ErrNotForkable = errors.New("only a copy whose home deleted the project, or whose home server is no longer approved, can become a project of its own")

// Forkable is whether a replica can become a project of this server's own:
// its home deleted it, or its home server is no longer approved.
func (s *Store) Forkable(ctx context.Context, project db.Project) (bool, error) {
	return forkable(ctx, s.Queries, project)
}

func forkable(ctx context.Context, q *db.Queries, project db.Project) (bool, error) {
	if project.HomePeerID == nil {
		return false, nil
	}

	if project.DetachedReason != nil && *project.DetachedReason == "deleted" {
		return true, nil
	}

	peer, err := q.GetPeer(ctx, *project.HomePeerID)
	if err != nil {
		return false, err
	}

	return peer.RemovedAt != nil, nil
}

// ForkProject makes a replica a project of this server's own, with its
// tasks, numbers, comments, and history, when its home deleted it or is
// gone. People on other servers leave it, since it isn't shared with them,
// and the user who forks it becomes an administrator.
func (s *Store) ForkProject(ctx context.Context, projectID, userID int64) error {
	return s.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		project, err := q.GetProject(ctx, projectID)
		if err != nil {
			return err
		}

		ok, err := forkable(ctx, q, project)
		if err != nil {
			return err
		}

		if !ok {
			return ErrNotForkable
		}

		if err := q.ForkReplica(ctx, projectID); err != nil {
			return err
		}

		if err := q.RemoveRemoteMembers(ctx, projectID); err != nil {
			return err
		}

		if err := q.LocalizeShares(ctx, projectID); err != nil {
			return err
		}

		if err := q.DropQueuedChanges(ctx, projectID); err != nil {
			return err
		}

		return setRole(ctx, q, projectID, userID, RoleAdmin)
	})
}

// SwapKeys gives this server's users the keys they had for one project in
// another, and the other's keys in the first: when a fresh copy replaces an
// old one, or a project's two versions trade places, the version that is
// the project keeps the keys people and Orca's worktrees know it by.
func (s *Store) SwapKeys(ctx context.Context, fromID, toID int64) error {
	return s.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		from, err := q.ListMembers(ctx, fromID)
		if err != nil {
			return err
		}

		for _, row := range from {
			user := row.Principal
			if user.PeerID != nil {
				continue
			}

			to, err := q.GetMembership(ctx, db.GetMembershipParams{ProjectID: toID, PrincipalID: user.ID})
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && (to.RemovedAt != nil || to.Key == row.Membership.Key)) {
				continue
			}

			if err != nil {
				return err
			}

			// A user's active keys are unique, so one steps aside first.
			taken, err := q.ActiveKeys(ctx, user.ID)
			if err != nil {
				return err
			}

			for _, step := range []struct {
				project int64
				key     string
			}{{toID, freeKey(taken, "MOVING")}, {fromID, to.Key}, {toID, row.Membership.Key}} {
				if _, err := q.SetMembershipKey(ctx, db.SetMembershipKeyParams{ProjectID: step.project, UserID: user.ID, Key: step.key}); err != nil {
					return err
				}
			}

			for _, project := range []int64{fromID, toID} {
				if err := q.SyncAgentMemberships(ctx, db.SyncAgentMembershipsParams{UserID: user.ID, ProjectID: &project}); err != nil {
					return err
				}
			}
		}

		return nil
	})
}
