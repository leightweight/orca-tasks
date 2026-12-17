package federation

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/leightweight/orca-tasks/internal/store"
	"github.com/leightweight/orca-tasks/internal/store/db"
)

// A comment or edit made on a replica in the web interface while its home
// can't be reached waits here. The replica doesn't apply it to its copy: the
// issue's page shows it as waiting, and the delivery loop sends it when the
// home answers, then applies the home's answer like any other. A project's
// changes go in the order they were made, and stop at the first one the home
// still can't take, so a later change never overtakes an earlier one.
const (
	// queueLifetime is how long a change waits before it counts as not
	// delivered.
	queueLifetime = 7 * 24 * time.Hour

	// queueBatch is the most waiting changes one round sends.
	queueBatch = 100

	queueRetryMin = 30 * time.Second
	queueRetryMax = 15 * time.Minute
)

// SendQueued sends the waiting changes whose time to try again has come.
// Run calls it each round; tests call it directly.
func (f *Federation) SendQueued(ctx context.Context) {
	changes, err := f.Store.QueuedChanges(ctx, db.QueuedChangesParams{Now: f.Now(), MaxChanges: queueBatch})
	if err != nil {
		if ctx.Err() == nil {
			f.Log.Error("finding waiting changes", "error", err)
		}

		return
	}

	for len(changes) > 0 {
		project := changes[0].ProjectID

		n := 1
		for n < len(changes) && changes[n].ProjectID == project {
			n++
		}

		if err := f.sendProjectQueue(ctx, changes[:n]); err != nil && ctx.Err() == nil {
			f.Log.Warn("sending waiting changes", "project", project, "error", err)
		}

		changes = changes[n:]
	}
}

// sendProjectQueue sends one project's waiting changes in order.
func (f *Federation) sendProjectQueue(ctx context.Context, changes []db.PendingChange) error {
	now := f.Now()

	for _, c := range changes {
		if !c.ExpiresAt.After(now) {
			if err := f.Store.RejectQueuedChange(ctx, db.RejectQueuedChangeParams{
				ID: c.ID, Reason: new("Its home server couldn't be reached for a week, so it was never delivered."),
			}); err != nil {
				return err
			}

			continue
		}

		// The project's sequence number moves with each answer, and the next
		// change asks for the entries after it.
		project, err := f.Store.GetProject(ctx, c.ProjectID)
		if err != nil {
			return err
		}

		if project.DetachedAt != nil {
			if err := f.Store.RejectQueuedChange(ctx, db.RejectQueuedChangeParams{
				ID: c.ID, Reason: new("This copy stopped following the project's home, so it was never delivered."),
			}); err != nil {
				return err
			}

			continue
		}

		var a Activity
		if err := json.Unmarshal(c.Activity, &a); err != nil {
			return err
		}

		_, err = f.postChange(ctx, project, a)

		switch {
		case errors.Is(err, store.ErrHomeUnreachable):
			wait := min(queueRetryMin<<min(c.Attempts, 10), queueRetryMax)

			return f.Store.DeferQueuedChanges(ctx, db.DeferQueuedChangesParams{ProjectID: c.ProjectID, NextAttemptAt: now.Add(wait)})
		case store.IsFederationError(err):
			if err := f.Store.RejectQueuedChange(ctx, db.RejectQueuedChangeParams{ID: c.ID, Reason: new(rejectionReason(err))}); err != nil {
				return err
			}
		case err != nil:
			return err
		default:
			if err := f.Store.DeleteQueuedChange(ctx, c.ID); err != nil {
				return err
			}
		}
	}

	return nil
}

// rejectionReason says why the home refused a waiting change, as a sentence.
func rejectionReason(err error) string {
	if errors.Is(err, store.ErrStale) {
		return "Someone changed this text on the project's home while this edit was waiting."
	}

	return capitalize(err.Error()) + "."
}

// homeBack is a project's home answering again: its projects' waiting
// changes go now.
func (f *Federation) homeBack(ctx context.Context, peer db.Peer) {
	if err := f.Store.ReadyQueuedChanges(ctx, &peer.ID); err != nil {
		f.Log.Warn("readying waiting changes", "peer", peer.Host, "error", err)
		return
	}

	f.Wake()
}

func capitalize(s string) string {
	if s == "" {
		return s
	}

	return strings.ToUpper(s[:1]) + s[1:]
}

// Queued is what a waiting change does, for showing it: a new issue's
// summary, a comment's text, and the fields an edit changes.
type Queued struct {
	Summary string
	Comment string
	Fields  []string
}

// DescribeQueued says what a waiting change does.
func DescribeQueued(activity []byte) Queued {
	var a Activity
	if err := json.Unmarshal(activity, &a); err != nil {
		return Queued{}
	}

	switch a.Type {
	case "Offer":
		var t Ticket
		_ = json.Unmarshal(a.Object, &t)

		return Queued{Summary: t.Summary}
	case "Create":
		var n Note
		_ = json.Unmarshal(a.Object, &n)

		return Queued{Comment: n.Content}
	}

	var e Edit
	if json.Unmarshal(a.Object, &e) != nil {
		return Queued{}
	}

	q := Queued{Comment: e.Comment}

	for _, f := range []struct {
		name string
		set  bool
	}{
		{"summary", e.Summary != nil},
		{"description", e.Content != nil},
		{"status", e.StatusID != nil},
		{"type", e.TypeID != nil},
		{"priority", e.SetPriority},
		{"assignee", e.SetAssignee},
		{"parent", e.SetParent},
		{"labels", len(e.AddLabels) > 0 || len(e.RemoveLabels) > 0},
	} {
		if f.set {
			q.Fields = append(q.Fields, f.name)
		}
	}

	return q
}
