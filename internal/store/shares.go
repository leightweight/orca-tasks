package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/leightweight/orca-tasks/internal/store/db"
)

// MaxShareName is the longest name a share can have.
const MaxShareName = 100

// ShareValid reports whether a share's link still works: it hasn't been
// revoked, and it hasn't expired.
func ShareValid(s db.Share, now time.Time) bool {
	return s.RevokedAt == nil && (s.ExpiresAt == nil || now.Before(*s.ExpiresAt))
}

// AddGuestComment adds a comment from a share's guest to its issue and records
// it, with the share as the author. On a replica it goes to the home.
func (s *Store) AddGuestComment(ctx context.Context, share db.Share, issue db.Issue, body string) (db.Comment, error) {
	project, err := s.remoteHome(ctx, issue.ProjectID)
	if err != nil {
		return db.Comment{}, err
	}

	if project != nil {
		return s.Remote.AddGuestComment(ctx, *project, share, issue, body)
	}

	return s.addGuestComment(ctx, share, issue, body, nil)
}

// AddRemoteGuestComment is a guest's comment that came from a replica, with
// the replica's URL for it.
func (s *Store) AddRemoteGuestComment(ctx context.Context, share db.Share, issue db.Issue, body, objectURL string) (db.Comment, error) {
	return s.addGuestComment(ctx, share, issue, body, &objectURL)
}

func (s *Store) addGuestComment(ctx context.Context, share db.Share, issue db.Issue, body string, objectURL *string) (db.Comment, error) {
	var comment db.Comment

	err := s.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		var err error

		comment, err = q.InsertGuestComment(ctx, db.InsertGuestCommentParams{
			ProjectID: issue.ProjectID, IssueID: issue.ID, ShareID: share.ID, Body: body, ObjectUrl: objectURL,
		})
		if err != nil {
			return err
		}

		if err := q.TouchIssue(ctx, issue.ID); err != nil {
			return err
		}

		if _, err = q.InsertHistory(ctx, []db.InsertHistoryParams{{
			ProjectID: issue.ProjectID, IssueID: issue.ID, ShareID: &share.ID, Field: "comment", NewValue: &body,
		}}); err != nil {
			return err
		}

		return logEvent(ctx, q, issue.ProjectID, Event{
			Type: EventCommentAdded, Guest: share.Name, At: comment.CreatedAt, Number: issue.Number,
			Comment: &CommentState{
				ID: comment.ID, ObjectURL: objectURL, Guest: share.Name, Share: &share.ID, ShareURL: share.ObjectUrl,
				Body: body, Created: comment.CreatedAt,
			},
		})
	})

	return comment, err
}

// ShareChange is replacing a share's link or revoking it.
type ShareChange struct {
	Replace bool
	Revoke  bool
	At      time.Time
}

// CreateShare makes a share link for an issue and logs it. On a replica it
// goes to the home, which makes the share.
func (s *Store) CreateShare(ctx context.Context, issue db.Issue, p db.InsertShareParams) (db.Share, error) {
	project, err := s.remoteHome(ctx, issue.ProjectID)
	if err != nil {
		return db.Share{}, err
	}

	if project != nil {
		return s.Remote.CreateShare(ctx, *project, issue, p)
	}

	var share db.Share

	err = s.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		if share, err = q.InsertShare(ctx, p); err != nil {
			return err
		}

		return logShare(ctx, q, share, issue.Number, p.CreatorID)
	})

	return share, err
}

// ChangeShare replaces a share's link or revokes it, and logs it. On a
// replica it goes to the home.
func (s *Store) ChangeShare(ctx context.Context, actor int64, share db.Share, change ShareChange) error {
	project, issue, err := s.remoteHomeOfIssue(ctx, share.IssueID)
	if err != nil {
		return err
	}

	if project != nil {
		return s.Remote.ChangeShare(ctx, *project, actor, share, change)
	}

	return s.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		if change.Replace {
			if _, err := q.NewShareGeneration(ctx, share.ID); err != nil {
				return err
			}
		}

		if change.Revoke {
			if err := q.RevokeShare(ctx, db.RevokeShareParams{ID: share.ID, RevokedAt: change.At}); err != nil {
				return err
			}
		}

		current, err := q.GetShareByID(ctx, share.ID)
		if err != nil {
			return err
		}

		return logShare(ctx, q, current, issue.Number, actor)
	})
}

func logShare(ctx context.Context, q *db.Queries, share db.Share, number int32, actor int64) error {
	return logEvent(ctx, q, share.ProjectID, Event{
		Type: EventShareSaved, Actor: &actor, Number: number,
		Share: &ShareState{
			ID: share.ID, ObjectURL: share.ObjectUrl, Creator: share.CreatorID, Name: share.Name, Generation: share.Generation,
			Created: share.CreatedAt, Expires: share.ExpiresAt, Revoked: share.RevokedAt,
		},
	})
}
