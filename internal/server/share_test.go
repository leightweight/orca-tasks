package server_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/leightweight/orca-tasks/internal/server"
)

var shareLinkPattern = regexpFor(`(/s/(\d+)/[A-Za-z0-9_-]{43})"`)

// invite has alice create a user, who sets a password and enrolls, and adds
// them to OPS as a member.
func invite(t *testing.T, s *site, alice *browser, username string) *browser {
	t.Helper()

	alice.expectRedirect(alice.post("/admin/users", url.Values{"username": {username}}), "/admin/users")
	link := find(t, linkPattern, alice.get("/admin/users").body)

	b := s.browser()
	b.expectRedirect(b.post(link, url.Values{"password": {"a long enough password"}, "confirm": {"a long enough password"}}), "/enroll")
	b.enroll()

	alice.expectRedirect(alice.post("/projects/OPS/members", url.Values{"username": {username}}), "/projects/OPS/members")

	return b
}

// shareSite has alice administering OPS with one task, OPS-1, and bob as a
// member.
func shareSite(t *testing.T) (s *site, alice, bob *browser) {
	t.Helper()

	s = newSite(t)
	alice, _ = signUp(t, s)
	alice.expectRedirect(alice.post("/projects", url.Values{"key": {"OPS"}}), "/projects/OPS/tasks")
	createIssue(t, s, "Backfill the orders model", "To Do", nil)
	bob = invite(t, s, alice, "bob")

	return s, alice, bob
}

// createShare makes a share link for OPS-1 and returns its path.
func createShare(t *testing.T, b *browser, name, expires string) string {
	t.Helper()

	b.expectRedirect(b.post("/browse/OPS-1/shares", url.Values{"name": {name}, "expires": {expires}}), "/browse/OPS-1/shares#share-")

	matches := shareLinkPattern.FindAllStringSubmatch(b.get("/browse/OPS-1/shares").body, -1)
	if len(matches) == 0 {
		t.Fatal("the share page shows no link")
	}

	return matches[len(matches)-1][1]
}

func TestManagingShareLinks(t *testing.T) {
	t.Parallel()

	_, alice, bob := shareSite(t)

	if page := alice.get("/browse/OPS-1").body; !strings.Contains(page, `href="/browse/OPS-1/shares"`) {
		t.Errorf("the task page has no Share button: %.2000s", page)
	}

	if page := alice.get("/browse/OPS-1/shares").body; !strings.Contains(page, "Not shared with anyone") {
		t.Errorf("a task with no shares: %.2000s", page)
	}

	if r := alice.post("/browse/OPS-1/shares", url.Values{"name": {"   "}, "expires": {"30"}}); r.status != http.StatusBadRequest {
		t.Errorf("a share with no name: status %d, want 400", r.status)
	}

	if r := alice.post("/browse/OPS-1/shares", url.Values{"name": {"Tyler"}, "expires": {"12"}}); r.status != http.StatusBadRequest {
		t.Errorf("a share with an unknown expiry: status %d, want 400", r.status)
	}

	link := createShare(t, alice, "  Tyler  ", "30")
	page := alice.get("/browse/OPS-1/shares").body
	if !strings.Contains(page, "<strong>Tyler</strong>") {
		t.Errorf("the share's name wasn't trimmed: %.3000s", page)
	}

	// bob sees who the task is shared with, but not alice's link, and can't
	// change it.
	shareID := shareLinkPattern.FindStringSubmatch(page)[2]

	bobs := bob.get("/browse/OPS-1/shares").body
	if !strings.Contains(bobs, "<strong>Tyler</strong>") || strings.Contains(bobs, link) {
		t.Errorf("bob's view of the shares: %.3000s", bobs)
	}

	for _, action := range []string{"replace", "revoke"} {
		if r := bob.get("/browse/OPS-1/shares/" + shareID + "/" + action); r.status != http.StatusNotFound {
			t.Errorf("bob asking to %s alice's share: status %d, want 404", action, r.status)
		}

		if r := bob.post("/browse/OPS-1/shares/"+shareID+"/"+action, nil); r.status != http.StatusNotFound {
			t.Errorf("bob trying to %s alice's share: status %d, want 404", action, r.status)
		}
	}

	// A share bob makes is his to manage, and alice can manage it too as the
	// project's administrator.
	bobsLink := createShare(t, bob, "Dana", "0")
	if !strings.Contains(alice.get("/browse/OPS-1/shares").body, bobsLink) {
		t.Error("the project administrator can't see bob's link")
	}

	// Replacing a link changes it.
	if page := alice.get("/browse/OPS-1/shares/" + shareID + "/replace"); !strings.Contains(page.body, "Replace Tyler&#39;s link?") {
		t.Errorf("the replace confirmation: %.1500s", page.body)
	}

	alice.expectRedirect(alice.post("/browse/OPS-1/shares/"+shareID+"/replace", nil), "/browse/OPS-1/shares#share-"+shareID)

	if page := alice.get("/browse/OPS-1/shares").body; strings.Contains(page, link) {
		t.Error("the old link still shows after replacing it")
	}

	// Revoking a share removes it from the list.
	alice.expectRedirect(alice.post("/browse/OPS-1/shares/"+shareID+"/revoke", nil), "/browse/OPS-1/shares")

	if page := alice.get("/browse/OPS-1/shares").body; strings.Contains(page, "<strong>Tyler</strong>") {
		t.Errorf("a revoked share still shows: %.3000s", page)
	}
}

func TestLocalModeHasNoSharing(t *testing.T) {
	t.Parallel()

	s := newSiteWith(t, func(cfg *server.Config) { cfg.Socket = "/nonexistent/agent.sock" })
	alice, _ := signUp(t, s)
	alice.expectRedirect(alice.post("/projects", url.Values{"key": {"OPS"}}), "/projects/OPS/tasks")
	createIssue(t, s, "Backfill the orders model", "To Do", nil)

	if page := alice.get("/browse/OPS-1").body; strings.Contains(page, "/shares") {
		t.Errorf("the task page offers sharing in local mode: %.2000s", page)
	}

	if r := alice.get("/browse/OPS-1/shares"); r.status != http.StatusNotFound {
		t.Errorf("the share page in local mode: status %d, want 404", r.status)
	}

	if r := alice.post("/browse/OPS-1/shares", url.Values{"name": {"Tyler"}, "expires": {"30"}}); r.status != http.StatusNotFound {
		t.Errorf("creating a share in local mode: status %d, want 404", r.status)
	}
}
