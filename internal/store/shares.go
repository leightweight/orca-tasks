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
// it, with the share as the author.
func (s *Store) AddGuestComment(ctx context.Context, share db.Share, issue db.Issue, body string) (db.Comment, error) {
	var comment db.Comment

	err := s.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		var err error

		comment, err = q.InsertGuestComment(ctx, db.InsertGuestCommentParams{
			ProjectID: issue.ProjectID, IssueID: issue.ID, ShareID: share.ID, Body: body,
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
			Comment: &CommentState{ID: comment.ID, Guest: share.Name, Body: body, Created: comment.CreatedAt},
		})
	})

	return comment, err
}
