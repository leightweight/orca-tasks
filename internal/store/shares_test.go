package store_test

import (
	"strconv"
	"testing"
	"time"

	"github.com/leightweight/orca-tasks/internal/store"
	"github.com/leightweight/orca-tasks/internal/store/db"
	"github.com/leightweight/orca-tasks/internal/testutil"
)

// share shares an issue with Tyler, with no expiry.
func (f *fixture) share(t *testing.T, issue db.Issue, creator db.Principal) db.Share {
	t.Helper()

	share, err := f.s.InsertShare(testutil.Context(t), db.InsertShareParams{
		ProjectID: issue.ProjectID,
		IssueID:   issue.ID,
		CreatorID: f.membership(t, f.projectOf(issue), creator),
		Name:      "Tyler",
		CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}

	return share
}

func (f *fixture) projectOf(issue db.Issue) db.Project {
	if issue.ProjectID == f.other.ID {
		return f.other
	}

	return f.ops
}

func TestGuestCommentsShowTheShareName(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	issue := f.createIssue(t, f.ops, f.alice, "Backfill")
	share := f.share(t, issue, f.bob)

	if _, err := f.s.AddGuestComment(testutil.Context(t), share, issue, "Looks good."); err != nil {
		t.Fatal(err)
	}

	comments, err := f.s.ListComments(testutil.Context(t), issue.ID)
	if err != nil {
		t.Fatal(err)
	}

	if len(comments) != 1 {
		t.Fatalf("got %d comments, want 1", len(comments))
	}

	c := comments[0]
	if c.AuthorName != "Tyler (Guest)" || c.AuthorUsername != "share:"+strconv.FormatInt(share.ID, 10) || !c.AuthorGuest || !c.AuthorActive {
		t.Errorf("author = %q %q guest=%v active=%v", c.AuthorName, c.AuthorUsername, c.AuthorGuest, c.AuthorActive)
	}

	history, err := f.s.ListHistory(testutil.Context(t), issue.ID)
	if err != nil {
		t.Fatal(err)
	}

	last := history[len(history)-1]
	if last.Field != "comment" || last.ActorID != nil || last.ShareID == nil || *last.ShareID != share.ID {
		t.Errorf("history entry = %+v, want a comment by the share", last)
	}
}

func TestRevokedGuestCommentsKeepTheirName(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	issue := f.createIssue(t, f.ops, f.alice, "Backfill")
	share := f.share(t, issue, f.alice)

	if _, err := f.s.AddGuestComment(testutil.Context(t), share, issue, "Hi."); err != nil {
		t.Fatal(err)
	}

	if err := f.s.RevokeShare(testutil.Context(t), db.RevokeShareParams{ID: share.ID, RevokedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	comments, err := f.s.ListComments(testutil.Context(t), issue.ID)
	if err != nil {
		t.Fatal(err)
	}

	if comments[0].AuthorName != "Tyler (Guest)" || comments[0].AuthorActive {
		t.Errorf("author = %q active=%v, want the name kept and inactive", comments[0].AuthorName, comments[0].AuthorActive)
	}

	shares, err := f.s.ListShares(testutil.Context(t), issue.ID)
	if err != nil {
		t.Fatal(err)
	}

	if len(shares) != 0 {
		t.Errorf("got %d shares, want the revoked one left out", len(shares))
	}
}

func TestAShareCantCommentOnAnotherIssue(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	shared := f.createIssue(t, f.ops, f.alice, "Shared")
	other := f.createIssue(t, f.ops, f.alice, "Not shared")
	share := f.share(t, shared, f.alice)

	if _, err := f.s.AddGuestComment(testutil.Context(t), share, other, "Sneaky."); err == nil {
		t.Error("a share commented on an issue it wasn't made for")
	}
}

func TestNewShareGenerationSkipsRevokedShares(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	issue := f.createIssue(t, f.ops, f.alice, "Backfill")
	share := f.share(t, issue, f.alice)

	generation, err := f.s.NewShareGeneration(testutil.Context(t), share.ID)
	if err != nil || generation != share.Generation+1 {
		t.Fatalf("generation = %d, %v; want %d", generation, err, share.Generation+1)
	}

	if err := f.s.RevokeShare(testutil.Context(t), db.RevokeShareParams{ID: share.ID, RevokedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	if _, err := f.s.NewShareGeneration(testutil.Context(t), share.ID); err == nil {
		t.Error("a revoked share got a new link")
	}
}

func TestTouchShareWritesAtMostOnceAMinute(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	issue := f.createIssue(t, f.ops, f.alice, "Backfill")
	share := f.share(t, issue, f.alice)
	start := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

	for _, at := range []time.Time{start, start.Add(30 * time.Second)} {
		if err := f.s.TouchShare(testutil.Context(t), db.TouchShareParams{ID: share.ID, Now: at}); err != nil {
			t.Fatal(err)
		}
	}

	got, err := f.s.GetShare(testutil.Context(t), share.ID)
	if err != nil {
		t.Fatal(err)
	}

	if !got.Share.LastUsedAt.Equal(start) {
		t.Errorf("last used = %v, want %v", got.Share.LastUsedAt, start)
	}

	if err := f.s.TouchShare(testutil.Context(t), db.TouchShareParams{ID: share.ID, Now: start.Add(2 * time.Minute)}); err != nil {
		t.Fatal(err)
	}

	if got, _ = f.s.GetShare(testutil.Context(t), share.ID); !got.Share.LastUsedAt.Equal(start.Add(2 * time.Minute)) {
		t.Errorf("last used = %v, want it moved on", got.Share.LastUsedAt)
	}
}

func TestDeletingAnIssueDeletesItsShares(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	issue := f.createIssue(t, f.ops, f.alice, "Backfill")
	share := f.share(t, issue, f.alice)

	if _, err := f.s.AddGuestComment(testutil.Context(t), share, issue, "Hi."); err != nil {
		t.Fatal(err)
	}

	if err := f.s.DeleteIssue(testutil.Context(t), f.alice.ID, issue.ID); err != nil {
		t.Fatal(err)
	}

	if _, err := f.s.GetShare(testutil.Context(t), share.ID); err == nil {
		t.Error("the share outlived its issue")
	}
}

func TestShareValid(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	later, earlier := now.Add(time.Hour), now.Add(-time.Hour)

	for _, tc := range []struct {
		name  string
		share db.Share
		want  bool
	}{
		{"no expiry", db.Share{}, true},
		{"expires later", db.Share{ExpiresAt: &later}, true},
		{"expired", db.Share{ExpiresAt: &earlier}, false},
		{"revoked", db.Share{RevokedAt: &earlier}, false},
	} {
		if got := store.ShareValid(tc.share, now); got != tc.want {
			t.Errorf("%s: valid = %v, want %v", tc.name, got, tc.want)
		}
	}
}
