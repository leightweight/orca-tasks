package store

import (
	"context"
	"io"

	"github.com/jackc/pgx/v5"

	"github.com/leightweight/orca-tasks/internal/store/db"
)

// AddAttachment records an attachment on an issue. The caller moves the file
// into place once this returns the attachment's ID. On a replica the file
// goes to the project's home first, so content reads it.
func (s *Store) AddAttachment(ctx context.Context, actor int64, issue db.Issue, a db.InsertAttachmentParams,
	content func() (io.ReadCloser, error),
) (db.Attachment, error) {
	if home, err := s.remoteHome(ctx, issue.ProjectID); err != nil || home != nil {
		if err != nil {
			return db.Attachment{}, err
		}

		return s.Remote.AddAttachment(ctx, *home, actor, issue, a, content)
	}

	var attachment db.Attachment

	err := s.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		a.ProjectID, a.IssueID, a.UploaderID = issue.ProjectID, issue.ID, actor

		var err error
		if attachment, err = q.InsertAttachment(ctx, a); err != nil {
			return err
		}

		if err := q.TouchIssue(ctx, issue.ID); err != nil {
			return err
		}

		if _, err = q.InsertHistory(ctx, []db.InsertHistoryParams{{
			ProjectID: issue.ProjectID, IssueID: issue.ID, ActorID: &actor, Field: "attachment", NewValue: &a.Filename,
		}}); err != nil {
			return err
		}

		return logEvent(ctx, q, issue.ProjectID, Event{
			Type: EventAttachmentAdded, Actor: &actor, At: attachment.CreatedAt, Number: issue.Number,
			Attachment: &AttachmentState{
				ID: attachment.ID, ObjectURL: attachment.ObjectUrl, Uploader: actor, Filename: attachment.Filename,
				MimeType: attachment.MimeType, Size: attachment.Size, SHA256: attachment.Sha256, Created: attachment.CreatedAt,
			},
		})
	})

	return attachment, err
}

// RemoveAttachment deletes an attachment's row and records it. The caller
// removes the file.
func (s *Store) RemoveAttachment(ctx context.Context, actor int64, a db.Attachment) error {
	if home, err := s.remoteHome(ctx, a.ProjectID); err != nil || home != nil {
		if err != nil {
			return err
		}

		return s.Remote.RemoveAttachment(ctx, *home, actor, a)
	}

	return s.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		issue, err := q.GetIssue(ctx, a.IssueID)
		if err != nil {
			return err
		}

		if err := q.DeleteAttachment(ctx, a.ID); err != nil {
			return err
		}

		if _, err := q.InsertHistory(ctx, []db.InsertHistoryParams{{
			ProjectID: a.ProjectID, IssueID: a.IssueID, ActorID: &actor, Field: "attachment", OldValue: &a.Filename,
		}}); err != nil {
			return err
		}

		return logEvent(ctx, q, a.ProjectID, Event{
			Type: EventAttachmentRemoved, Actor: &actor, Number: issue.Number,
			Attachment: &AttachmentState{ID: a.ID, ObjectURL: a.ObjectUrl, Uploader: a.UploaderID, Filename: a.Filename},
		})
	})
}
