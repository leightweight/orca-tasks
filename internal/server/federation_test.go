package server_test

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/leightweight/orca-tasks/internal/federation"
	"github.com/leightweight/orca-tasks/internal/testutil"
)

// host is a site's host, as other servers name it.
func (s *site) host() string { return strings.TrimPrefix(s.url, "http://") }

// federate turns federation on for each site and has each approve the others.
func federate(t *testing.T, admins map[*site]*browser) {
	t.Helper()

	for _, b := range admins {
		b.expectRedirect(b.post("/admin/federation/enable", nil), "/admin/federation")
	}

	for s, b := range admins {
		for other := range admins {
			if other == s {
				continue
			}

			b.expectRedirect(b.post("/admin/federation/peers", url.Values{"address": {other.url}}), "/admin/federation")

			if page := b.get("/admin/federation").body; !strings.Contains(page, "<code>"+other.host()+"</code>") {
				t.Fatalf("%s doesn't list %s: %.500s", s.host(), other.host(), page)
			}
		}
	}
}

func TestServersFindEachOthersUsers(t *testing.T) {
	t.Parallel()

	a, b := newSite(t), newSite(t)
	aliceA, _ := signUp(t, a)
	aliceB, _ := signUp(t, b)

	federate(t, map[*site]*browser{a: aliceA, b: aliceB})

	remote, peer, err := a.app.Federation.FindRemoteUser(testutil.Context(t), "alice@"+b.host())
	if err != nil {
		t.Fatal(err)
	}

	if remote.Username != "alice@"+b.host() || remote.PasswordHash != nil || remote.PeerID == nil || *remote.PeerID != peer.ID {
		t.Errorf("the remote user is %+v", remote)
	}

	if _, _, err := a.app.Federation.FindRemoteUser(testutil.Context(t), "nobody@"+b.host()); !errors.Is(err, federation.ErrNoSuchUser) {
		t.Errorf("finding a user who doesn't exist: %v", err)
	}

	// A remote user isn't one of the server's own users.
	if page := aliceA.get("/admin/users").body; strings.Contains(page, "alice@") {
		t.Errorf("the users page lists a remote user: %.500s", page)
	}
}

func TestFederationNeedsSignedRequestsFromApprovedServers(t *testing.T) {
	t.Parallel()

	a, b, c := newSite(t), newSite(t), newSite(t)
	aliceA, _ := signUp(t, a)
	aliceB, _ := signUp(t, b)
	aliceC, _ := signUp(t, c)

	get := func(target string) int {
		t.Helper()

		req, err := http.NewRequestWithContext(testutil.Context(t), http.MethodGet, target, nil)
		if err != nil {
			t.Fatal(err)
		}

		res, err := testutil.Client.Do(req)
		if err != nil {
			t.Fatal(err)
		}

		_ = res.Body.Close()

		return res.StatusCode
	}

	// While federation is off, none of it answers.
	if status := get(a.url + "/federation/actor"); status != http.StatusNotFound {
		t.Errorf("the actor answered %d with federation off", status)
	}

	federate(t, map[*site]*browser{a: aliceA, b: aliceB})
	aliceC.expectRedirect(aliceC.post("/admin/federation/enable", nil), "/admin/federation")

	if status := get(a.url + "/federation/actor"); status != http.StatusOK {
		t.Errorf("the actor answered %d", status)
	}

	if status := get(a.url + "/federation/users/alice"); status != http.StatusUnauthorized {
		t.Errorf("an unsigned request for a user answered %d", status)
	}

	// c has federation on, but a never approved it.
	_, _, err := c.app.Federation.FindRemoteUser(testutil.Context(t), "alice@"+a.host())
	if err == nil {
		t.Fatal("a server nobody approved found a user")
	}

	aliceC.expectRedirect(aliceC.post("/admin/federation/peers", url.Values{"address": {a.url}}), "/admin/federation")

	var remote *federation.RemoteError
	if _, _, err := c.app.Federation.FindRemoteUser(testutil.Context(t), "alice@"+a.host()); !errors.As(err, &remote) || remote.Status != http.StatusUnauthorized {
		t.Errorf("a server approved only on one side found a user: %v", err)
	}

	// Removing a peer stops its requests.
	page := aliceB.get("/admin/federation").body
	removeLink := find(t, regexpFor(`href="(/admin/federation/peers/\d+/remove)"`), page)
	aliceB.expectRedirect(aliceB.post(removeLink, nil), "/admin/federation")

	if _, _, err := a.app.Federation.FindRemoteUser(testutil.Context(t), "alice@"+b.host()); !errors.As(err, &remote) || remote.Status != http.StatusUnauthorized {
		t.Errorf("a removed peer still answered: %v", err)
	}
}

// sharedProject has alice on a administering OPS with one task, OPS-1, and
// alice on b as a member through a replica on b.
func sharedProject(t *testing.T) (a, b *site, aliceA, aliceB *browser) {
	t.Helper()

	a, b = newSite(t), newSite(t)
	aliceA, _ = signUp(t, a)
	aliceB, _ = signUp(t, b)

	federate(t, map[*site]*browser{a: aliceA, b: aliceB})

	aliceA.expectRedirect(aliceA.post("/projects", url.Values{"key": {"OPS"}, "name": {"Operations"}}), "/projects/OPS/tasks")
	createIssue(t, a, "Rotate the keys", "To Do", nil)

	remote := "alice@" + b.host()
	aliceA.expectRedirect(aliceA.post("/projects/OPS/members", url.Values{"username": {remote}}), "/projects/OPS/members")

	if page := aliceA.get("/projects/OPS/members").body; !strings.Contains(page, "<code>"+remote+"</code>") {
		t.Fatalf("the members page doesn't list the invitation: %.2000s", page)
	}

	projects := aliceB.get("/projects").body
	accept := find(t, regexpFor(`action="(/invitations/\d+/accept)"`), projects)
	aliceB.expectRedirect(aliceB.post(accept, nil), "/projects/OPS/tasks")

	return a, b, aliceA, aliceB
}

func TestARemoteMemberWorksOnAReplica(t *testing.T) {
	t.Parallel()

	a, b, aliceA, aliceB := sharedProject(t)
	ctx := testutil.Context(t)

	// The replica has the project's task, and names its home.
	if page := aliceB.get("/browse/OPS-1").body; !strings.Contains(page, "Rotate the keys") {
		t.Fatalf("the replica doesn't have OPS-1: %.2000s", page)
	}

	if page := aliceB.get("/projects").body; !strings.Contains(page, a.host()) {
		t.Errorf("the projects page doesn't name the replica's home: %.2000s", page)
	}

	// The home lists the remote member.
	if page := aliceA.get("/projects/OPS/members").body; !strings.Contains(page, "alice@"+b.host()) {
		t.Errorf("the home doesn't list the remote member: %.2000s", page)
	}

	// A comment on the replica goes to the home, and shows on both.
	aliceB.expectRedirect(aliceB.post("/browse/OPS-1/comments", url.Values{"body": {"Started on the staging keys."}}), "/browse/OPS-1#comment-")

	for name, page := range map[string]string{"home": aliceA.get("/browse/OPS-1").body, "replica": aliceB.get("/browse/OPS-1").body} {
		if !strings.Contains(page, "Started on the staging keys.") {
			t.Errorf("the %s doesn't show the replica's comment: %.2000s", name, page)
		}
	}

	// A task created on the replica gets its number from the home.
	form := aliceB.get("/projects/OPS/tasks/new").body
	status := find(t, regexpFor(`<option value="(\d+)">In Progress<`), form)
	bug := find(t, regexpFor(`<option value="(\d+)">Bug<`), form)
	aliceB.expectRedirect(aliceB.post("/projects/OPS/tasks", url.Values{
		"summary": {"Expire the old keys"}, "status": {status}, "type": {bug}, "labels": {"security"},
	}), "/browse/OPS-2")

	if page := aliceA.get("/browse/OPS-2").body; !strings.Contains(page, "Expire the old keys") {
		t.Errorf("the home doesn't have the replica's task: %.2000s", page)
	}

	// A change on the home reaches the replica once the home delivers it.
	aliceA.expectRedirect(aliceA.post("/browse/OPS-2/comments", url.Values{"body": {"Wait for the rotation first."}}), "/browse/OPS-2#comment-")
	a.app.Federation.Deliver(ctx)

	if page := aliceB.get("/browse/OPS-2").body; !strings.Contains(page, "Wait for the rotation first.") {
		t.Errorf("the replica doesn't have the home's comment: %.2000s", page)
	}

	// Administration happens on the home.
	if page := aliceB.get("/projects/OPS/members").body; strings.Contains(page, "Add member") || !strings.Contains(page, "<code>"+a.host()+"</code>") {
		t.Errorf("the replica's members page offers to add members or doesn't name the home: %.2000s", page)
	}
}

func TestAStaleEditIsRejected(t *testing.T) {
	t.Parallel()

	_, _, aliceA, aliceB := sharedProject(t)

	edit := func(b *browser, description string) response {
		t.Helper()

		form := b.get("/browse/OPS-1/edit").body
		values := url.Values{}

		for _, m := range regexpFor(`<input[^>]*name="(was_[a-z]+|summary|labels)"[^>]*value="([^"]*)"`).FindAllStringSubmatch(form, -1) {
			values.Set(m[1], m[2])
		}

		for _, field := range []string{"status", "type", "priority", "assignee", "parent"} {
			if m := regexpFor(`name="was_` + field + `" value="([^"]*)"`).FindStringSubmatch(form); m != nil {
				values.Set(field, m[1])
			}
		}

		values.Set("description", description)

		return b.post("/browse/OPS-1/edit", values)
	}

	// Both start from the same description, and the home's edit lands first.
	if r := edit(aliceA, "Rotate every key in the vault."); r.status != http.StatusSeeOther {
		t.Fatalf("the home's edit: status %d: %s", r.status, regexpFor(`role="alert"[^<]*<[^<]*`).FindString(r.body))
	}

	r := edit(aliceB, "Rotate only the staging keys.")
	if r.status != http.StatusBadRequest || !strings.Contains(r.body, "Someone changed this text since you started editing it.") {
		t.Fatalf("the replica's stale edit: status %d: %s", r.status, regexpFor(`(?s)role="alert".{0,300}`).FindString(r.body))
	}

	// The rejection brought the replica up to date.
	if page := aliceB.get("/browse/OPS-1").body; !strings.Contains(page, "Rotate every key in the vault.") {
		t.Errorf("the replica doesn't have the home's edit: %.2000s", page)
	}

}

func TestAttachmentsTravelBetweenServers(t *testing.T) {
	t.Parallel()

	a, b, aliceA, aliceB := sharedProject(t)
	ctx := testutil.Context(t)

	// An attachment on the home, embedded in a comment, reaches the replica
	// with the link pointing at the replica's own copy.
	homePath := attach(t, a, aliceA, "OPS-1", "diagram.png")
	aliceA.expectRedirect(aliceA.post("/browse/OPS-1/comments", url.Values{"body": {"See ![diagram](" + a.url + homePath + ")"}}), "/browse/OPS-1#comment-")
	a.app.Federation.Deliver(ctx)
	b.app.Federation.FetchAttachments(ctx)

	page := aliceB.get("/browse/OPS-1").body
	replicaPath := find(t, regexpFor(`href="(/secure/attachment/\d+/diagram.png)"`), page)

	if !strings.Contains(page, `src="`+b.url+replicaPath+`"`) {
		t.Errorf("the replica's comment doesn't link to its own copy %s: %.3000s", replicaPath, page)
	}

	if r := aliceB.get(replicaPath); r.status != http.StatusOK || r.body != "contents of diagram.png" {
		t.Errorf("the replica's copy: status %d, body %q", r.status, r.body)
	}

	// An attachment on the replica goes to the home, and the replica keeps
	// its file without downloading it back.
	attach(t, b, aliceB, "OPS-1", "notes.txt")

	homeNotes := find(t, regexpFor(`href="(/secure/attachment/\d+/notes.txt)"`), aliceA.get("/browse/OPS-1").body)
	if r := aliceA.get(homeNotes); r.status != http.StatusOK || !strings.Contains(r.body, "contents of notes.txt") {
		t.Errorf("the home's copy of the replica's upload: status %d, body %q", r.status, r.body)
	}

	replicaNotes := find(t, regexpFor(`href="(/secure/attachment/\d+/notes.txt)"`), aliceB.get("/browse/OPS-1").body)
	if r := aliceB.get(replicaNotes); r.status != http.StatusOK || !strings.Contains(r.body, "contents of notes.txt") {
		t.Errorf("the replica's copy of its upload: status %d, body %q", r.status, r.body)
	}

	// A comment from the replica that embeds its copy reaches the home with
	// the home's link.
	aliceB.expectRedirect(aliceB.post("/browse/OPS-1/comments", url.Values{"body": {"Also [notes](" + b.url + replicaNotes + ")"}}), "/browse/OPS-1#comment-")

	if page := aliceA.get("/browse/OPS-1").body; !strings.Contains(page, `href="`+a.url+homeNotes+`"`) {
		t.Errorf("the home's comment doesn't link to the home's copy %s: %.3000s", homeNotes, page)
	}
}
