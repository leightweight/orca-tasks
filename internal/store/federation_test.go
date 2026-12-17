package store_test

import (
	"errors"
	"testing"
	"time"

	"github.com/leightweight/orca-tasks/internal/store"
	"github.com/leightweight/orca-tasks/internal/store/db"
	"github.com/leightweight/orca-tasks/internal/testutil"
)

// followed makes another server follow a project, so changes to it log.
func (f *fixture) followed(t *testing.T, project db.Project) db.Peer {
	t.Helper()

	ctx := testutil.Context(t)

	peer, err := f.s.InsertPeer(ctx, db.InsertPeerParams{
		Kind: "server", Host: "tasks.example.org", BaseUrl: "https://tasks.example.org", PublicKey: make([]byte, 32),
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := f.s.AddFollower(ctx, db.AddFollowerParams{ProjectID: project.ID, PeerID: peer.ID}); err != nil {
		t.Fatal(err)
	}

	return peer
}

// A change that waits for a project's lock while the project moves to
// another server finds it moved and fails, rather than landing on what is
// now a replica.
func TestAChangeWaitingOnAMoveFindsItMoved(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	issue := f.createIssue(t, f.ops, f.alice, "Rotate the keys")
	peer := f.followed(t, f.ops)

	tx, err := f.s.Pool.Begin(testutil.Context(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(testutil.Context(t)) }()

	moving := f.s.WithTx(tx)

	if _, err := moving.LockHomeProject(testutil.Context(t), f.ops.ID); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)

	go func() {
		_, err := f.s.AddComment(testutil.Context(t), f.membership(t, f.ops, f.alice), issue, "Written during the move.")
		done <- err
	}()

	// Wait until the comment waits for the lock. Postgres has no
	// notification for that, so this polls, bounded by the step's deadline,
	// rather than sleeping a fixed time as the testing rules forbid.
	deadline := testutil.Context(t)

	for {
		waiting, err := f.s.LockWaiters(deadline)
		if err != nil {
			t.Fatal(err)
		}

		if waiting > 0 {
			break
		}

		select {
		case <-deadline.Done():
			t.Fatal("the comment never waited for the project's lock")
		case <-time.After(10 * time.Millisecond):
		}
	}

	homeURL := "https://tasks.example.org/federation/projects/1"
	if err := moving.BecomeReplica(testutil.Context(t), db.BecomeReplicaParams{ID: f.ops.ID, HomePeerID: &peer.ID, HomeUrl: &homeURL}); err != nil {
		t.Fatal(err)
	}

	if err := tx.Commit(testutil.Context(t)); err != nil {
		t.Fatal(err)
	}

	if err := <-done; !errors.Is(err, store.ErrReplica) {
		t.Errorf("the comment that waited on the move: %v, want ErrReplica", err)
	}
}

// Changes waiting for a project's home show only to the project's members.
func TestWaitingChangesShowOnlyToMembers(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	issue := f.createIssue(t, f.ops, f.alice, "Rotate the keys")
	carol := createUser(t, f.s, "carol")
	ctx := testutil.Context(t)

	for i, kind := range []string{"comment", "issue"} {
		var issueID *int64
		if kind == "comment" {
			issueID = &issue.ID
		}

		if _, err := f.s.InsertPendingChange(ctx, db.InsertPendingChangeParams{
			ActivityID: "https://tasks.example.com/federation/activities/" + kind, ProjectID: f.ops.ID, IssueID: issueID,
			PrincipalID: &f.alice.ID, Kind: kind, Activity: []byte(`{}`), ExpiresAt: time.Now().Add(time.Hour),
		}); err != nil {
			t.Fatalf("change %d: %v", i, err)
		}
	}

	for _, viewer := range []struct {
		who  db.Principal
		want int
	}{{f.bob, 1}, {carol, 0}} {
		changes, err := f.s.IssueQueuedChanges(ctx, db.IssueQueuedChangesParams{IssueID: &issue.ID, PrincipalID: viewer.who.ID})
		if err != nil || len(changes) != viewer.want {
			t.Errorf("%s sees %d of the issue's waiting changes, %v; want %d", viewer.who.Username, len(changes), err, viewer.want)
		}

		issues, err := f.s.ProjectQueuedIssues(ctx, db.ProjectQueuedIssuesParams{ProjectID: f.ops.ID, PrincipalID: viewer.who.ID})
		if err != nil || len(issues) != viewer.want {
			t.Errorf("%s sees %d of the project's waiting issues, %v; want %d", viewer.who.Username, len(issues), err, viewer.want)
		}
	}
}
