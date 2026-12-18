package server_test

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/leightweight/orca-tasks/internal/server"
	"github.com/leightweight/orca-tasks/internal/testutil"
)

// shareLinkPattern matches a share link and its share's public ID.
var shareLinkPattern = regexpFor(`(/s/([0-9a-f]{16})/[A-Za-z0-9_-]{43})"`)

// shareRowPattern matches the ID the Share page's buttons use.
var shareRowPattern = regexpFor(`id="share-(\d+)"`)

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

// createShare makes a share link for OPS-1 and returns its path on the
// browser's server.
func createShare(t *testing.T, b *browser, name, expires string) string {
	t.Helper()

	b.expectRedirect(b.post("/browse/OPS-1/shares", url.Values{"name": {name}, "expires": {expires}}), "/browse/OPS-1/shares#share-")

	// The page lists a link for each server that keeps the project; this is
	// the browser's own server's.
	own := regexpFor(`value="` + regexp.QuoteMeta(b.site.url) + `(/s/[0-9a-f]{16}/[A-Za-z0-9_-]{43})"`)

	matches := own.FindAllStringSubmatch(b.get("/browse/OPS-1/shares").body, -1)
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
	shareID := shareRowPattern.FindStringSubmatch(page)[1]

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

// attach uploads a file to a task from its page, and returns the path that
// downloads it.
func attach(t *testing.T, s *site, b *browser, key, name string) string {
	t.Helper()

	var body bytes.Buffer

	parts := multipart.NewWriter(&body)

	part, err := parts.CreateFormFile("file", name)
	if err != nil {
		t.Fatal(err)
	}

	_, _ = part.Write([]byte("contents of " + name))
	_ = parts.Close()

	request, err := http.NewRequestWithContext(testutil.Context(t), "POST", s.url+"/browse/"+key+"/attachments", &body)
	if err != nil {
		t.Fatal(err)
	}

	request.Header.Set("Content-Type", parts.FormDataContentType())
	b.expectRedirect(b.do(request), "/browse/"+key)

	return find(t, regexpFor(`href="(/secure/attachment/\d+/`+name+`)"`), b.get("/browse/"+key).body)
}

func TestAGuestReadsAndComments(t *testing.T) {
	t.Parallel()

	s, alice, _ := shareSite(t)
	createIssue(t, s, "Something the guest can't see", "To Do", nil)
	notes := attach(t, s, alice, "OPS-1", "notes.txt")
	secret := attach(t, s, alice, "OPS-2", "secret.txt")
	link := createShare(t, alice, "Tyler", "7")
	shareID := shareLinkPattern.FindStringSubmatch(`"` + link + `"`)[2]

	// A chat app fetching a preview gets the task's key, summary, and the
	// guest's name, and its fetch doesn't count as the guest opening it.
	preview := s.browser().get(link)
	for _, want := range []string{
		`<meta property="og:title" content="OPS-1: Backfill the orders model">`,
		`<meta property="og:description" content="Shared with Tyler">`,
		`<meta property="og:url" content="` + s.url + link + `">`,
		`<meta http-equiv="refresh" content="0;url=/shared/` + shareID + `">`,
	} {
		if !strings.Contains(preview.body, want) {
			t.Errorf("the link's page has no %s: %.1500s", want, preview.body)
		}
	}

	if used := lastUsed(t, s, shareID); used != nil {
		t.Errorf("a preview counted as a visit at %v", used)
	}

	// The guest opens the link, then the task.
	tyler := s.browser()
	if r := tyler.get(link); r.status != http.StatusOK {
		t.Fatalf("opening the link: status %d", r.status)
	}

	task := tyler.get("/shared/" + shareID)
	if task.status != http.StatusOK || !strings.Contains(task.body, "Backfill the orders model") || !strings.Contains(task.body, ">notes.txt</a>") {
		t.Fatalf("the guest's task page: status %d: %.3000s", task.status, task.body)
	}

	for _, leak := range []string{`href="/projects`, `href="/browse/`, "Something the guest can&#39;t see", "secret.txt"} {
		if strings.Contains(task.body, leak) {
			t.Errorf("the guest's page has %s: %.3000s", leak, task.body)
		}
	}

	if task.header.Get("Referrer-Policy") != "no-referrer" {
		t.Errorf("Referrer-Policy = %q, want no-referrer", task.header.Get("Referrer-Policy"))
	}

	// The guest downloads the task's attachments and no others.
	if r := tyler.get(notes); r.status != http.StatusOK || r.body != "contents of notes.txt" {
		t.Errorf("the guest downloading the task's attachment: status %d", r.status)
	}

	if r := tyler.get(secret); r.status == http.StatusOK {
		t.Error("the guest downloaded another task's attachment")
	}

	// The guest can't reach the rest of the server.
	tyler.expectRedirect(tyler.get("/browse/OPS-1"), "/login")

	// The guest comments, and the comment shows under their name.
	if r := tyler.post("/shared/"+shareID+"/comments", url.Values{"body": {"  "}}); r.status != http.StatusBadRequest {
		t.Errorf("an empty comment: status %d, want 400", r.status)
	}

	tyler.expectRedirect(tyler.post("/shared/"+shareID+"/comments", url.Values{"body": {"Looks **right**."}}), "/shared/"+shareID+"#comment-")

	for _, page := range []string{tyler.get("/shared/" + shareID).body, alice.get("/browse/OPS-1").body} {
		if !strings.Contains(page, "<strong>Tyler (Guest)</strong>") || !strings.Contains(page, "<strong>right</strong>") {
			t.Errorf("the comment doesn't show as the guest's: %.4000s", page)
		}
	}

	if used := lastUsed(t, s, shareID); used == nil || !used.Equal(s.clock.Now()) {
		t.Errorf("last used = %v, want the guest's visit at %v", used, s.clock.Now())
	}

	// After the link expires, neither the link nor the guest's cookie works,
	// and the link's page says nothing about the task.
	s.clock.mu.Lock()
	s.clock.now = s.clock.now.Add(8 * 24 * time.Hour)
	s.clock.mu.Unlock()

	gone := s.browser().get(link)
	if gone.status != http.StatusNotFound || strings.Contains(gone.body, "Backfill") ||
		!strings.Contains(gone.body, `<meta property="og:title" content="orca-tasks">`) {
		t.Errorf("an expired link: status %d: %.1500s", gone.status, gone.body)
	}

	if r := tyler.get("/shared/" + shareID); r.status != http.StatusNotFound {
		t.Errorf("the guest's page after the link expired: status %d, want 404", r.status)
	}

	if r := tyler.get(notes); r.status == http.StatusOK {
		t.Error("the guest downloaded an attachment after the link expired")
	}
}

func TestReplacingOrRevokingALinkLocksTheGuestOut(t *testing.T) {
	t.Parallel()

	for _, action := range []string{"replace", "revoke"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()

			_, alice, _ := shareSite(t)
			link := createShare(t, alice, "Tyler", "0")
			shareID := shareLinkPattern.FindStringSubmatch(`"` + link + `"`)[2]

			tyler := alice.site.browser()
			tyler.get(link)

			if r := tyler.get("/shared/" + shareID); r.status != http.StatusOK {
				t.Fatalf("the guest's page: status %d", r.status)
			}

			row := shareRowPattern.FindStringSubmatch(alice.get("/browse/OPS-1/shares").body)[1]
			alice.expectRedirect(alice.post("/browse/OPS-1/shares/"+row+"/"+action, nil), "/browse/OPS-1/shares")

			if r := tyler.get("/shared/" + shareID); r.status != http.StatusNotFound {
				t.Errorf("the guest's page after %s: status %d, want 404", action, r.status)
			}

			if r := tyler.get(link); r.status != http.StatusNotFound {
				t.Errorf("the old link after %s: status %d, want 404", action, r.status)
			}
		})
	}
}

func TestAShareCookieOnlyOpensItsOwnTask(t *testing.T) {
	t.Parallel()

	s, alice, _ := shareSite(t)
	link := createShare(t, alice, "Tyler", "30")
	shareID := shareLinkPattern.FindStringSubmatch(`"` + link + `"`)[2]

	createIssue(t, s, "Another task", "To Do", nil)
	alice.expectRedirect(alice.post("/browse/OPS-2/shares", url.Values{"name": {"Dana"}, "expires": {"30"}}), "/browse/OPS-2/shares#share-")
	otherID := shareLinkPattern.FindStringSubmatch(alice.get("/browse/OPS-2/shares").body)[2]

	tyler := s.browser()
	tyler.get(link)

	if r := tyler.get("/shared/" + otherID); r.status != http.StatusNotFound {
		t.Errorf("a cookie for share %s opened share %s: status %d", shareID, otherID, r.status)
	}

	// A token for one share doesn't open another.
	forged := strings.Replace(link, "/s/"+shareID+"/", "/s/"+otherID+"/", 1)
	if r := s.browser().get(forged); r.status != http.StatusNotFound {
		t.Errorf("another share's token: status %d, want 404", r.status)
	}
}

// lastUsed is when a share was last used, or nil.
func lastUsed(t *testing.T, s *site, shareID string) *time.Time {
	t.Helper()

	id, err := s.store.ShareIDByPublicID(testutil.Context(t), shareID)
	if err != nil {
		t.Fatal(err)
	}

	row, err := s.store.GetShare(testutil.Context(t), id)
	if err != nil {
		t.Fatal(err)
	}

	return row.Share.LastUsedAt
}

// A link names its share by a random ID, not the share's row ID, which
// counts every share the server made.
func TestShareLinksUseRandomIDs(t *testing.T) {
	t.Parallel()

	s, alice, _ := shareSite(t)
	link := createShare(t, alice, "Tyler", "30")
	publicID := shareLinkPattern.FindStringSubmatch(`"` + link + `"`)[2]
	row := shareRowPattern.FindStringSubmatch(alice.get("/browse/OPS-1/shares").body)[1]

	if strings.Contains(link, "/s/"+row+"/") {
		t.Errorf("the link names the share by its row ID: %s", link)
	}

	tyler := s.browser()
	if r := tyler.get(link); r.status != http.StatusOK || !strings.Contains(r.body, "url=/shared/"+publicID) {
		t.Errorf("the link: status %d: %.1500s", r.status, r.body)
	}

	if r := tyler.get("/shared/" + publicID); r.status != http.StatusOK {
		t.Errorf("the guest page by the random ID: status %d", r.status)
	}

	// The row ID doesn't name a share in a link.
	byRow := strings.Replace(link, "/s/"+publicID+"/", "/s/"+row+"/", 1)
	if r := s.browser().get(byRow); r.status != http.StatusNotFound {
		t.Errorf("a link with the row ID: status %d, want 404", r.status)
	}
}
