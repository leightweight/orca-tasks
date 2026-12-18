package server_test

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/leightweight/orca-tasks/internal/federation"
	"github.com/leightweight/orca-tasks/internal/server"
	"github.com/leightweight/orca-tasks/internal/store/db"
	"github.com/leightweight/orca-tasks/internal/testutil"
)

// mainOf is a page's main content, or the whole page without one, for
// failure messages.
func mainOf(page string) string {
	if i := strings.Index(page, "<main"); i >= 0 {
		return page[i:]
	}

	return page
}

// host is a site's host, as other servers name it.
func (s *site) host() string { return strings.TrimPrefix(s.url, "http://") }

// federate connects each pair of sites: one's administrator makes a
// federation token, and the other's redeems it.
func federate(t *testing.T, admins map[*site]*browser) {
	t.Helper()

	sites := make([]*site, 0, len(admins))
	for s := range admins {
		sites = append(sites, s)
	}

	for i, s := range sites {
		for _, other := range sites[i+1:] {
			token := makeToken(t, admins[s], "")
			admins[other].expectRedirect(admins[other].post("/admin/federation/connect", url.Values{"token": {token}}), "/admin/federation")

			for _, pair := range [][2]*site{{s, other}, {other, s}} {
				if page := admins[pair[0]].get("/admin/federation").body; !strings.Contains(page, "<code>"+pair[1].host()+"</code>") {
					t.Fatalf("%s doesn't list %s: %.3000s", pair[0].host(), pair[1].host(), page)
				}
			}
		}
	}
}

// makeToken has a site administrator make a federation token, with a name
// for a local server if one is given, and reads it from the page it shows
// on, once.
func makeToken(t *testing.T, admin *browser, name string) string {
	t.Helper()

	admin.expectRedirect(admin.post("/admin/federation/tokens", url.Values{"name": {name}}), "/admin/federation")

	pattern := regexpFor(`<pre>(` + federation.Prefix + `[^<]+)</pre>`)
	token := find(t, pattern, admin.get("/admin/federation").body)

	if pattern.MatchString(admin.get("/admin/federation").body) {
		t.Error("the token shows again on reloading the page")
	}

	return token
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

	var remote *federation.RemoteError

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

	a, b, aliceA, aliceB, _ = sharedProjectWithSecret(t)

	return a, b, aliceA, aliceB
}

// sharedProjectWithSecret is sharedProject, with the TOTP secret of alice
// on b, which making an API key asks for.
func sharedProjectWithSecret(t *testing.T) (a, b *site, aliceA, aliceB *browser, secretB string) {
	t.Helper()

	a, b = newSite(t), newSite(t)
	aliceA, _ = signUp(t, a)
	aliceB, secretB = signUp(t, b)

	federate(t, map[*site]*browser{a: aliceA, b: aliceB})

	aliceA.expectRedirect(aliceA.post("/projects", url.Values{"key": {"OPS"}, "name": {"Operations"}}), "/projects/OPS/tasks")
	createIssue(t, a, "Rotate the keys", "To Do", nil)

	remote := "alice@" + b.host()
	aliceA.expectRedirect(aliceA.post("/projects/OPS/members", url.Values{"username": {remote}}), "/projects/OPS/members")

	if page := aliceA.get("/projects/OPS/members").body; !strings.Contains(page, remote+` <span class="badge" data-variant="warning">invited</span>`) {
		t.Fatalf("the members page doesn't list the invitation: %.2000s", page)
	}

	projects := aliceB.get("/projects").body
	accept := find(t, regexpFor(`action="(/invitations/\d+/accept)"`), projects)
	aliceB.expectRedirect(aliceB.post(accept, nil), "/projects/OPS/tasks")

	return a, b, aliceA, aliceB, secretB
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

	// On the home, the comment's author is named with their server, since
	// both servers have an Alice.
	if page := aliceA.get("/browse/OPS-1").body; !strings.Contains(page, "<strong>alice ("+b.host()+")</strong>") {
		t.Errorf("the home doesn't name the remote author's server: %s", regexpFor(`(?s)id="comments".{0,800}`).FindString(page))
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

// editDescription changes OPS-1's description through its edit form,
// leaving the other fields as they are.
func editDescription(b *browser, description string) response {
	b.site.t.Helper()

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

func TestAStaleEditIsRejected(t *testing.T) {
	t.Parallel()

	_, _, aliceA, aliceB := sharedProject(t)

	edit := func(b *browser, description string) response {
		t.Helper()
		return editDescription(b, description)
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

func TestAnAgentsFirstChangeOnAReplicaCanBeAnUpload(t *testing.T) {
	t.Parallel()

	_, b, aliceA, aliceB, secret := sharedProjectWithSecret(t)

	aliceB.expectRedirect(aliceB.post("/account/agents", url.Values{"username": {"claude"}, "display_name": {"Claude"}}), "/account/agents")

	agentID := find(t, regexp.MustCompile(`<option value="(\d+)">alice/claude \(agent\)`), aliceB.get("/account/keys/new").body)
	aliceB.expectRedirect(aliceB.post("/account/keys", url.Values{
		"name": {"laptop"}, "principal": {agentID}, "access": {"write"}, "scope": {"all"}, "expires": {"0"}, "code": {aliceB.code(secret)},
	}), "/account/keys")

	key := find(t, keyPattern, aliceB.get("/account/keys").body)

	// The home hasn't heard of the agent before its upload.
	var form bytes.Buffer

	parts := multipart.NewWriter(&form)
	part, _ := parts.CreateFormFile("file", "notes.txt")
	_, _ = part.Write([]byte("contents of notes.txt"))
	_ = parts.Close()

	request, err := http.NewRequestWithContext(testutil.Context(t), http.MethodPost, b.url+"/rest/api/2/issue/OPS-1/attachments", &form)
	if err != nil {
		t.Fatal(err)
	}

	request.Header.Set("Authorization", "Bearer "+key)
	request.Header.Set("Content-Type", parts.FormDataContentType())
	request.Header.Set("X-Atlassian-Token", "no-check")

	if r := b.browser().do(request); r.status != http.StatusOK {
		t.Fatalf("the agent's upload on the replica: %d %s", r.status, r.body)
	}

	if page := aliceA.get("/browse/OPS-1").body; !strings.Contains(page, "notes.txt") {
		t.Errorf("the home doesn't have the agent's upload: %.3000s", mainOf(page))
	}

}

// connectLocal has a site administrator on host make a federation token
// named dans-laptop, and the local server's administrator use it. It starts the local
// server's federation loop, which opens the connection, and waits until the
// host sees it.
func connectLocal(t *testing.T, host, local *site, hostAdmin, localAdmin *browser) {
	t.Helper()

	token := makeToken(t, hostAdmin, "dans-laptop")

	localAdmin.expectRedirect(localAdmin.post("/admin/federation/connect", url.Values{"token": {token}}), "/admin/federation")

	if page := localAdmin.get("/admin/federation").body; !strings.Contains(page, "<code>"+host.url+"</code>") {
		t.Fatalf("the local server doesn't name its public server: %.3000s", page)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	go local.app.Federation.Run(ctx)

	eventually(t, "dans-laptop to connect", func() bool { return host.app.Federation.Connected("dans-laptop") })
}

// eventually waits for something another goroutine does, such as a server
// connecting, until the step's deadline.
func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()

	deadline := testutil.Context(t)

	for !done() {
		select {
		case <-deadline.Done():
			t.Fatalf("gave up waiting for %s", what)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestALocalServerJoinsAProjectThroughItsPublicServer(t *testing.T) {
	t.Parallel()

	a := newSite(t)
	laptop := newSiteWith(t, func(cfg *server.Config) { cfg.Socket = "/nonexistent/agent.sock" })
	aliceA, _ := signUp(t, a)
	alice, _ := signUp(t, laptop)

	aliceA.expectRedirect(aliceA.post("/admin/federation/enable", nil), "/admin/federation")

	// A local server can't make tokens, since no other server could reach it
	// to redeem one.
	if page := alice.get("/admin/federation").body; strings.Contains(page, `action="/admin/federation/tokens"`) {
		t.Errorf("a local server offers to make tokens: %.3000s", page)
	}

	connectLocal(t, a, laptop, aliceA, alice)

	if page := aliceA.get("/admin/federation").body; !strings.Contains(page, "connected") {
		t.Errorf("the public server doesn't show the local server as connected: %.3000s", page)
	}

	// The public server invites the laptop's user like anyone else's.
	aliceA.expectRedirect(aliceA.post("/projects", url.Values{"key": {"OPS"}, "name": {"Operations"}}), "/projects/OPS/tasks")
	createIssue(t, a, "Rotate the keys", "To Do", nil)
	aliceA.expectRedirect(aliceA.post("/projects/OPS/members", url.Values{"username": {"alice@dans-laptop"}}), "/projects/OPS/members")

	accept := find(t, regexpFor(`action="(/invitations/\d+/accept)"`), alice.get("/projects").body)
	alice.expectRedirect(alice.post(accept, nil), "/projects/OPS/tasks")

	if page := alice.get("/browse/OPS-1").body; !strings.Contains(page, "Rotate the keys") {
		t.Fatalf("the laptop doesn't have OPS-1: %.2000s", page)
	}

	// The laptop's comment goes to the public server, and the public server's
	// reaches the laptop over the connection.
	alice.expectRedirect(alice.post("/browse/OPS-1/comments", url.Values{"body": {"From the laptop."}}), "/browse/OPS-1#comment-")

	if page := aliceA.get("/browse/OPS-1").body; !strings.Contains(page, "From the laptop.") || !strings.Contains(page, "dans-laptop") {
		t.Errorf("the public server doesn't show the laptop's comment: %.3000s", page)
	}

	aliceA.expectRedirect(aliceA.post("/browse/OPS-1/comments", url.Values{"body": {"From the public server."}}), "/browse/OPS-1#comment-")
	a.app.Federation.Deliver(testutil.Context(t))

	if page := alice.get("/browse/OPS-1").body; !strings.Contains(page, "From the public server.") {
		t.Errorf("the laptop doesn't show the public server's comment: %.3000s", page)
	}
}

func TestATokenWorksOnce(t *testing.T) {
	t.Parallel()

	a := newSite(t)
	first := newSiteWith(t, func(cfg *server.Config) { cfg.Socket = "/nonexistent/agent.sock" })
	second := newSiteWith(t, func(cfg *server.Config) { cfg.Socket = "/nonexistent/agent.sock" })
	aliceA, _ := signUp(t, a)
	aliceFirst, _ := signUp(t, first)
	aliceSecond, _ := signUp(t, second)

	aliceA.expectRedirect(aliceA.post("/admin/federation/enable", nil), "/admin/federation")

	token := makeToken(t, aliceA, "dans-laptop")

	aliceFirst.expectRedirect(aliceFirst.post("/admin/federation/connect", url.Values{"token": {token}}), "/admin/federation")
	aliceSecond.expectRedirect(aliceSecond.post("/admin/federation/connect", url.Values{"token": {token}}), "/admin/federation")

	if page := aliceSecond.get("/admin/federation").body; !strings.Contains(page, "isn&#39;t valid") || strings.Contains(page, "<code>"+a.url+"</code>") {
		t.Errorf("a used token connected a second server: %.3000s", page)
	}

	// The name is taken now, so there's no new token for it.
	aliceA.expectRedirect(aliceA.post("/admin/federation/tokens", url.Values{"name": {"dans-laptop"}}), "/admin/federation")
}

func TestALocalServerCanDisconnectAndConnectAgain(t *testing.T) {
	t.Parallel()

	a := newSite(t)
	laptop := newSiteWith(t, func(cfg *server.Config) { cfg.Socket = "/nonexistent/agent.sock" })
	aliceA, _ := signUp(t, a)
	alice, _ := signUp(t, laptop)

	aliceA.expectRedirect(aliceA.post("/admin/federation/enable", nil), "/admin/federation")
	connectLocal(t, a, laptop, aliceA, alice)

	// Each side removes the other. On the public server, that closes the
	// laptop's connection, and on the laptop, it disconnects.
	removeLink := regexpFor(`href="(/admin/federation/peers/\d+/remove)"`)

	aliceA.expectRedirect(aliceA.post(find(t, removeLink, aliceA.get("/admin/federation").body), nil), "/admin/federation")

	eventually(t, "the laptop's connection to close", func() bool {
		return !a.app.Federation.Connected("dans-laptop") && !laptop.app.Federation.HostConnected()
	})

	alice.expectRedirect(alice.post(find(t, removeLink, alice.get("/admin/federation").body), nil), "/admin/federation")

	page := alice.get("/admin/federation").body
	if !strings.Contains(page, `action="/admin/federation/connect"`) || strings.Contains(page, "<code>dans-laptop</code>") {
		t.Fatalf("the laptop doesn't offer to connect again: %.3000s", page)
	}

	// A new token connects it again, under the same name.
	token := makeToken(t, aliceA, "dans-laptop")
	alice.expectRedirect(alice.post("/admin/federation/connect", url.Values{"token": {token}}), "/admin/federation")

	page = alice.get("/admin/federation").body
	if !strings.Contains(page, "<code>dans-laptop</code>") || !strings.Contains(page, "/admin/federation/disconnect") {
		t.Errorf("the laptop didn't connect again: %.3000s", page)
	}

	// The Disconnect button does the same as removing the public server.
	alice.expectRedirect(alice.post("/admin/federation/disconnect", nil), "/admin/federation")

	if page = alice.get("/admin/federation").body; !strings.Contains(page, `action="/admin/federation/connect"`) {
		t.Errorf("the laptop doesn't offer to connect after disconnecting: %.3000s", page)
	}
}

func TestAPublicServersUserJoinsALocalServersProject(t *testing.T) {
	t.Parallel()

	a := newSite(t)
	laptop := newSiteWith(t, func(cfg *server.Config) { cfg.Socket = "/nonexistent/agent.sock" })
	aliceA, _ := signUp(t, a)
	alice, _ := signUp(t, laptop)

	aliceA.expectRedirect(aliceA.post("/admin/federation/enable", nil), "/admin/federation")
	connectLocal(t, a, laptop, aliceA, alice)

	// The laptop is the home, and the public server's user joins through the
	// connection.
	alice.expectRedirect(alice.post("/projects", url.Values{"key": {"OPS"}, "name": {"Operations"}}), "/projects/OPS/tasks")
	createIssue(t, laptop, "Write the runbook", "To Do", nil)
	alice.expectRedirect(alice.post("/projects/OPS/members", url.Values{"username": {"alice@" + a.host()}}), "/projects/OPS/members")

	accept := find(t, regexpFor(`action="(/invitations/\d+/accept)"`), aliceA.get("/projects").body)
	aliceA.expectRedirect(aliceA.post(accept, nil), "/projects/OPS/tasks")

	if page := aliceA.get("/projects").body; !strings.Contains(page, ">dans-laptop</span>") {
		t.Errorf("the projects page doesn't name the laptop as the home: %.3000s", page)
	}

	page := aliceA.get("/browse/OPS-1").body
	if !strings.Contains(page, "Write the runbook") || !strings.Contains(page, "alice@dans-laptop") {
		t.Fatalf("the public server's copy doesn't have OPS-1 by the laptop's user: %.3000s", page)
	}

	// A comment on the public server's copy goes to the laptop.
	aliceA.expectRedirect(aliceA.post("/browse/OPS-1/comments", url.Values{"body": {"Reviewed it."}}), "/browse/OPS-1#comment-")

	if page := alice.get("/browse/OPS-1").body; !strings.Contains(page, "Reviewed it.") {
		t.Errorf("the laptop doesn't have the public server's comment: %.3000s", page)
	}
}

func TestALocalServerHostsAProjectOnItsPublicServer(t *testing.T) {
	t.Parallel()

	a := newSite(t)
	laptop := newSiteWith(t, func(cfg *server.Config) { cfg.Socket = "/nonexistent/agent.sock" })
	aliceA, _ := signUp(t, a)
	alice, _ := signUp(t, laptop)

	aliceA.expectRedirect(aliceA.post("/admin/federation/enable", nil), "/admin/federation")
	connectLocal(t, a, laptop, aliceA, alice)

	alice.expectRedirect(alice.post("/projects", url.Values{"key": {"OPS"}, "name": {"Operations"}}), "/projects/OPS/tasks")
	createIssue(t, laptop, "Write the runbook", "To Do", nil)

	if page := alice.get("/projects/OPS/settings").body; !strings.Contains(page, "/projects/OPS/hosting/start") {
		t.Fatalf("the settings page doesn't offer hosting: %.3000s", page)
	}

	alice.expectRedirect(alice.post("/projects/OPS/hosting/start", nil), "/projects/OPS/settings")

	ctx := testutil.Context(t)

	owner, err := laptop.store.GetPrincipalByUsername(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}

	home, err := laptop.store.GetMembershipByKey(ctx, db.GetMembershipByKeyParams{PrincipalID: owner.ID, Key: "OPS"})
	if err != nil {
		t.Fatal(err)
	}

	homeURL := laptop.app.Federation.ProjectActor(home.Project.ID)

	mirror, err := a.store.GetProjectByHomeURL(ctx, &homeURL)
	if err != nil || !mirror.Mirror {
		t.Fatalf("the public server has no mirror: %+v, %v", mirror, err)
	}

	// Nobody on the public server is a member, so nobody there sees it.
	if page := aliceA.get("/projects").body; strings.Contains(page, "Operations") {
		t.Errorf("the public server's user sees the mirror: %.3000s", page)
	}

	// Changes on the laptop reach the mirror.
	alice.expectRedirect(alice.post("/browse/OPS-1/comments", url.Values{"body": {"Drafted the outline."}}), "/browse/OPS-1#comment-")
	laptop.app.Federation.Deliver(testutil.Context(t))

	issue, err := a.store.GetIssueByNumber(testutil.Context(t), db.GetIssueByNumberParams{ProjectID: mirror.ID, Number: 1})
	if err != nil {
		t.Fatal(err)
	}

	if comments, err := a.store.ListComments(testutil.Context(t), issue.ID); err != nil || len(comments) != 1 {
		t.Errorf("the mirror has comments %+v, %v; want 1", comments, err)
	}

	// Stopping deletes the mirror, since nobody there is a member.
	alice.expectRedirect(alice.post("/projects/OPS/hosting/stop", nil), "/projects/OPS/settings")

	if _, err := a.store.GetProjectByHomeURL(testutil.Context(t), &homeURL); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("the mirror is still there after hosting stopped: %v", err)
	}

	// Deleting a hosted project deletes its mirror too.
	alice.expectRedirect(alice.post("/projects/OPS/hosting/start", nil), "/projects/OPS/settings")
	alice.expectRedirect(alice.post("/projects/OPS/delete", url.Values{"confirm": {"OPS"}}), "/projects")

	eventually(t, "the mirror to be deleted with its project", func() bool {
		_, err := a.store.GetProjectByHomeURL(testutil.Context(t), &homeURL)
		return errors.Is(err, pgx.ErrNoRows)
	})
}

func TestShareLinksWorkOnEveryCopy(t *testing.T) {
	t.Parallel()

	a, b, aliceA, aliceB := sharedProject(t)

	// A share made on the home reaches the replica.
	createShare(t, aliceA, "Priya", "30")
	a.app.Federation.Deliver(testutil.Context(t))

	if page := aliceB.get("/browse/OPS-1/shares").body; !strings.Contains(page, "Priya") {
		t.Errorf("the replica doesn't list the home's share: %.3000s", page)
	}

	// A share made on the replica goes to the home, and the replica serves
	// its own link for it.
	link := createShare(t, aliceB, "Tyler", "30")
	shareID := shareLinkPattern.FindStringSubmatch(`"` + link + `"`)[2]

	if page := aliceA.get("/browse/OPS-1/shares").body; !strings.Contains(page, "Tyler") {
		t.Errorf("the home doesn't have the replica's share: %.3000s", page)
	}

	// The replica's Share page has both servers' links, and the home's works
	// too.
	page := aliceB.get("/browse/OPS-1/shares").body

	links := regexpFor(`value="(https?://[^"]+/s/[0-9a-f]{16}/[A-Za-z0-9_-]{43})"`).FindAllStringSubmatch(page, -1)
	if len(links) != 2 || !strings.Contains(page, a.host()) || !strings.Contains(page, b.host()) {
		t.Fatalf("the replica's Share page doesn't list both servers' links: %.4000s", page)
	}

	for _, m := range links {
		if !strings.HasPrefix(m[1], a.url) {
			continue
		}

		guest := a.browser()
		if r := guest.get(strings.TrimPrefix(m[1], a.url)); r.status != http.StatusOK {
			t.Errorf("the home's link for the replica's share: status %d", r.status)
		}
	}

	// The guest comments on the replica, and the comment reaches the home.
	tyler := b.browser()
	tyler.get(link)
	tyler.expectRedirect(tyler.post("/shared/"+shareID+"/comments", url.Values{"body": {"Looks right to me."}}), "/shared/"+shareID+"#comment-")

	for name, page := range map[string]string{"home": aliceA.get("/browse/OPS-1").body, "replica": aliceB.get("/browse/OPS-1").body} {
		if !strings.Contains(page, "Looks right to me.") || !strings.Contains(page, "Tyler (Guest)") {
			t.Errorf("the %s doesn't show the guest's comment: %.3000s", name, page)
		}
	}

	// Revoking it on the home locks the guest out of the replica too.
	id, err := b.store.ShareIDByPublicID(testutil.Context(t), shareID)
	if err != nil {
		t.Fatal(err)
	}

	copied, err := b.store.GetShareByID(testutil.Context(t), id)
	if err != nil || copied.ObjectUrl == nil {
		t.Fatalf("the replica's share is %+v, %v", copied, err)
	}

	homeID := (*copied.ObjectUrl)[strings.LastIndex(*copied.ObjectUrl, "/")+1:]
	aliceA.expectRedirect(aliceA.post("/browse/OPS-1/shares/"+homeID+"/revoke", nil), "/browse/OPS-1/shares")
	a.app.Federation.Deliver(testutil.Context(t))

	if r := tyler.get("/shared/" + shareID); r.status != http.StatusNotFound {
		t.Errorf("the guest's page on the replica after revoking: status %d, want 404", r.status)
	}
}

func TestAHostedProjectsShareLinksAreOnThePublicServer(t *testing.T) {
	t.Parallel()

	a := newSite(t)
	laptop := newSiteWith(t, func(cfg *server.Config) { cfg.Socket = "/nonexistent/agent.sock" })
	aliceA, _ := signUp(t, a)
	alice, _ := signUp(t, laptop)

	aliceA.expectRedirect(aliceA.post("/admin/federation/enable", nil), "/admin/federation")
	connectLocal(t, a, laptop, aliceA, alice)

	alice.expectRedirect(alice.post("/projects", url.Values{"key": {"OPS"}, "name": {"Operations"}}), "/projects/OPS/tasks")
	createIssue(t, laptop, "Write the runbook", "To Do", nil)

	// A connected laptop offers sharing, but before hosting, nothing serves
	// its links.
	if page := alice.get("/browse/OPS-1").body; !strings.Contains(page, `href="/browse/OPS-1/shares"`) {
		t.Errorf("the laptop's task page has no Share button: %.3000s", page)
	}

	alice.expectRedirect(alice.post("/browse/OPS-1/shares", url.Values{"name": {"Tyler"}, "expires": {"30"}}), "/browse/OPS-1/shares#share-")

	if page := alice.get("/browse/OPS-1/shares").body; !strings.Contains(page, "No server serves links") {
		t.Errorf("the laptop's Share page doesn't say nothing serves its links: %.3000s", page)
	}

	alice.expectRedirect(alice.post("/projects/OPS/hosting/start", nil), "/projects/OPS/settings")

	page := alice.get("/browse/OPS-1/shares").body
	link := find(t, regexpFor(`value="(`+regexp.QuoteMeta(a.url)+`/s/[0-9a-f]{16}/[A-Za-z0-9_-]{43})"`), page)
	path := strings.TrimPrefix(link, a.url)
	shareID := shareLinkPattern.FindStringSubmatch(`"` + path + `"`)[2]

	// The guest opens the public server's link and comments, and the comment
	// reaches the laptop.
	tyler := a.browser()
	tyler.get(path)
	tyler.expectRedirect(tyler.post("/shared/"+shareID+"/comments", url.Values{"body": {"Step 3 is unclear."}}), "/shared/"+shareID+"#comment-")

	if page := alice.get("/browse/OPS-1").body; !strings.Contains(page, "Step 3 is unclear.") || !strings.Contains(page, "Tyler (Guest)") {
		t.Errorf("the laptop doesn't have the guest's comment: %.3000s", page)
	}
}

// downTransport fails every request, as though the other server were off.
type downTransport struct{}

func (downTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
}

// switchTransport fails every request while down is set, and can change
// while another goroutine, such as a local server's connection, uses it.
type switchTransport struct {
	down atomic.Bool
	next http.RoundTripper
}

func (s *switchTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if s.down.Load() {
		return downTransport{}.RoundTrip(r)
	}

	return s.next.RoundTrip(r)
}

func TestALocalServerSendsWaitingChangesWhenItReconnects(t *testing.T) {
	t.Parallel()

	a := newSite(t)
	laptop := newSiteWith(t, func(cfg *server.Config) { cfg.Socket = "/nonexistent/agent.sock" })
	aliceA, _ := signUp(t, a)
	alice, _ := signUp(t, laptop)

	next := laptop.app.Federation.Client.Transport
	if next == nil {
		next = http.DefaultTransport
	}

	transport := &switchTransport{next: next}
	laptop.app.Federation.Client.Transport = transport

	aliceA.expectRedirect(aliceA.post("/admin/federation/enable", nil), "/admin/federation")
	connectLocal(t, a, laptop, aliceA, alice)

	aliceA.expectRedirect(aliceA.post("/projects", url.Values{"key": {"OPS"}, "name": {"Operations"}}), "/projects/OPS/tasks")
	createIssue(t, a, "Rotate the keys", "To Do", nil)
	aliceA.expectRedirect(aliceA.post("/projects/OPS/members", url.Values{"username": {"alice@dans-laptop"}}), "/projects/OPS/members")

	accept := find(t, regexpFor(`action="(/invitations/\d+/accept)"`), alice.get("/projects").body)
	alice.expectRedirect(alice.post(accept, nil), "/projects/OPS/tasks")

	// The public server goes down, and the laptop's comment waits.
	transport.down.Store(true)
	alice.expectRedirect(alice.post("/browse/OPS-1/comments", url.Values{"body": {"Written on the train."}}), "/browse/OPS-1#waiting")

	// When the connection opens again, the comment goes without waiting for
	// its next try.
	transport.down.Store(false)
	laptop.app.Federation.Reconnect()

	eventually(t, "the waiting comment to reach the public server", func() bool {
		return strings.Contains(aliceA.get("/browse/OPS-1").body, "Written on the train.")
	})
}

func TestChangesWaitWhileTheHomeIsUnreachable(t *testing.T) {
	t.Parallel()

	_, b, aliceA, aliceB := sharedProject(t)

	// A guest of a share made on the replica comments while the home is down
	// too.
	link := createShare(t, aliceB, "Tyler", "30")
	shareID := shareLinkPattern.FindStringSubmatch(`"` + link + `"`)[2]
	tyler := b.browser()
	tyler.get(link)

	transport := b.app.Federation.Client.Transport
	b.app.Federation.Client.Transport = downTransport{}

	// A comment and an edit made on the replica wait for the home.
	aliceB.expectRedirect(aliceB.post("/browse/OPS-1/comments", url.Values{"body": {"Written on the train."}}), "/browse/OPS-1#waiting")

	if r := editDescription(aliceB, "Rotate only the staging keys."); r.status != http.StatusSeeOther || !strings.HasSuffix(r.location, "#waiting") {
		t.Fatalf("the waiting edit: status %d, location %q", r.status, r.location)
	}

	tyler.expectRedirect(tyler.post("/shared/"+shareID+"/comments", url.Values{"body": {"Sent from the airport."}}), "/shared/"+shareID+"#waiting")

	if page := tyler.get("/shared/" + shareID).body; !strings.Contains(page, "Sent from the airport.") || !strings.Contains(page, ">waiting</span>") {
		t.Errorf("the guest doesn't see their waiting comment: %.4000s", page)
	}

	page := aliceB.get("/browse/OPS-1").body
	waiting := strings.Count(page, ">waiting</span>")

	if !strings.Contains(page, "Written on the train.") || !strings.Contains(page, "Changes the description.") || waiting != 3 {
		t.Fatalf("the replica doesn't show the waiting changes: %.4000s", page)
	}

	// A new task waits too, without a key.
	form := aliceB.get("/projects/OPS/tasks/new").body
	status := find(t, regexpFor(`<option value="(\d+)"[^>]*>To Do<`), form)
	task := find(t, regexpFor(`<option value="(\d+)"[^>]*>Task<`), form)
	newTask := url.Values{"summary": {"Check the backups"}, "status": {status}, "type": {task}}
	aliceB.expectRedirect(aliceB.post("/projects/OPS/tasks", newTask), "/projects/OPS/tasks#waiting")

	if page := aliceB.get("/projects/OPS/tasks").body; !strings.Contains(page, "Check the backups") || !strings.Contains(page, "a new task, which gets its key") {
		t.Errorf("the task list doesn't show the waiting task: %.4000s", page)
	}

	// The home doesn't have them yet.
	if page := aliceA.get("/browse/OPS-1").body; strings.Contains(page, "Written on the train.") {
		t.Errorf("the home has the comment while it couldn't be reached: %.3000s", page)
	}

	// Meanwhile, the home's own edit changes the description first.
	if r := editDescription(aliceA, "Rotate every key in the vault."); r.status != http.StatusSeeOther {
		t.Fatalf("the home's edit: status %d", r.status)
	}

	b.app.Federation.Client.Transport = transport
	b.app.Federation.SendQueued(testutil.Context(t))

	// The waiting task got its number from the home.
	if page := aliceB.get("/browse/OPS-2").body; !strings.Contains(page, "Check the backups") {
		t.Errorf("the waiting task didn't become OPS-2: %.3000s", page)
	}

	if page := aliceB.get("/projects/OPS/tasks").body; strings.Contains(page, "a new task, which gets its key") {
		t.Errorf("the delivered task still shows as waiting: %.4000s", page)
	}

	// The comments reached the home, and the stale edit didn't.
	for name, page := range map[string]string{"home": aliceA.get("/browse/OPS-1").body, "replica": aliceB.get("/browse/OPS-1").body} {
		for _, want := range []string{"Written on the train.", "Sent from the airport.", "Rotate every key in the vault."} {
			if !strings.Contains(page, want) {
				t.Errorf("the %s doesn't have %q: %.4000s", name, want, page)
			}
		}
	}

	refused := "Someone changed this text on the project&#39;s home while this edit was waiting."

	page = aliceB.get("/browse/OPS-1").body
	if !strings.Contains(page, ">not delivered</span>") || !strings.Contains(page, refused) {
		t.Fatalf("the replica doesn't show the edit the home refused: %.4000s", page)
	}

	// Its author clears it.
	clear := find(t, regexpFor(`action="(/browse/OPS-1/waiting/\d+/dismiss)"`), page)
	aliceB.expectRedirect(aliceB.post(clear, nil), "/browse/OPS-1")

	if page := aliceB.get("/browse/OPS-1").body; strings.Contains(page, "Changes for") {
		t.Errorf("the cleared change still shows: %.4000s", page)
	}

}

func TestLeavingFromAReplica(t *testing.T) {
	t.Parallel()

	a, b, aliceA, aliceB := sharedProject(t)
	remote := "alice@" + b.host()

	page := aliceB.get("/projects/OPS/members").body
	if !strings.Contains(page, `href="/projects/OPS/members/alice/remove">Leave</a>`) {
		t.Fatalf("the replica's members page doesn't offer to leave: %.3000s", page)
	}

	if page := aliceB.get("/projects/OPS/members/alice/remove").body; !strings.Contains(page, "this server deletes its copy") {
		t.Errorf("the confirmation doesn't say the copy goes: %.3000s", page)
	}

	// A replica's member can't remove anyone but themselves.
	if r := aliceB.post("/projects/OPS/members/"+url.PathEscape("alice@"+a.host())+"/remove", nil); r.status != http.StatusNotFound {
		t.Errorf("removing someone else on a replica: status %d, want 404", r.status)
	}

	aliceB.expectRedirect(aliceB.post("/projects/OPS/members/alice/remove", nil), "/projects")

	if page := aliceA.get("/projects/OPS/members").body; strings.Contains(page, remote) {
		t.Errorf("the home still lists the member who left: %.3000s", page)
	}

	if page := aliceB.get("/projects").body; strings.Contains(page, `href="/projects/OPS/`) {
		t.Errorf("the replica still lists the project: %.3000s", page)
	}

	owner, err := a.store.GetPrincipalByUsername(testutil.Context(t), "alice")
	if err != nil {
		t.Fatal(err)
	}

	home, err := a.store.GetMembershipByKey(testutil.Context(t), db.GetMembershipByKeyParams{PrincipalID: owner.ID, Key: "OPS"})
	if err != nil {
		t.Fatal(err)
	}

	homeURL := a.app.Federation.ProjectActor(home.Project.ID)

	if _, err := b.store.GetProjectByHomeURL(testutil.Context(t), &homeURL); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("the replica kept a copy nobody here can see: %v", err)
	}
}

func TestForkingACopyWhoseHomeDeletedIt(t *testing.T) {
	t.Parallel()

	a, _, aliceA, aliceB := sharedProject(t)

	// A live copy can't be forked.
	if page := aliceB.get("/projects/OPS/settings").body; strings.Contains(page, "/projects/OPS/fork") {
		t.Errorf("a live copy offers to fork: %.3000s", page)
	}

	aliceB.expectRedirect(aliceB.post("/projects/OPS/fork", nil), "/projects/OPS/settings")

	if page := aliceB.get("/projects/OPS/settings").body; !strings.Contains(page, "can become a project of its own") {
		t.Errorf("forking a live copy didn't say why it can't: %.3000s", page)
	}

	aliceA.expectRedirect(aliceA.post("/projects/OPS/delete", url.Values{"confirm": {"OPS"}}), "/projects")

	eventually(t, "the replica to learn the project was deleted", func() bool {
		return strings.Contains(aliceB.get("/projects/OPS/settings").body, "/projects/OPS/fork")
	})

	// The read-only copy's pages say so, and offer no changes.
	changes := []string{`action="/browse/OPS-1/comments"`, `action="/browse/OPS-1/status"`, `action="/browse/OPS-1/attachments"`, `href="/browse/OPS-1/edit"`}

	page := aliceB.get("/browse/OPS-1").body
	if !strings.Contains(page, "This copy is read-only") || !strings.Contains(page, "Rotate the keys") {
		t.Errorf("the read-only copy's task doesn't say it's read-only: %.3000s", mainOf(page))
	}

	for _, change := range changes {
		if strings.Contains(page, change) {
			t.Errorf("the read-only copy's task offers %s", change)
		}
	}

	list := aliceB.get("/projects/OPS/tasks").body
	if !strings.Contains(list, "This copy is read-only") || strings.Contains(list, `href="/projects/OPS/tasks/new"`) {
		t.Errorf("the read-only copy's task list offers a new task: %.3000s", mainOf(list))
	}

	// A site administrator adding someone to it hears why they can't.
	admin := find(t, regexpFor(`href="(/admin/projects/\d+)">OPS<`), aliceB.get("/admin/projects").body)
	r := aliceB.post(admin+"/members", url.Values{"username": {"alice"}, "role": {"member"}})
	if r.status != http.StatusBadRequest || !strings.Contains(r.body, "read-only") {
		t.Errorf("adding a member to the read-only copy: status %d: %.2000s", r.status, mainOf(r.body))
	}

	aliceB.expectRedirect(aliceB.post("/projects/OPS/fork", nil), "/projects/OPS/settings")

	// The fork's pages offer changes again.
	page = aliceB.get("/browse/OPS-1").body
	for _, change := range changes {
		if !strings.Contains(page, change) {
			t.Errorf("the forked project's task doesn't offer %s", change)
		}
	}

	page = aliceB.get("/projects/OPS/settings").body
	if strings.Contains(page, "home is") || !strings.Contains(page, "Delete project") {
		t.Errorf("the forked project isn't this server's own: %.3000s", page)
	}

	if page := aliceB.get("/projects/OPS/members").body; strings.Contains(page, "@"+a.host()) {
		t.Errorf("the forked project still has the other server's people: %.3000s", page)
	}

	// New tasks number after the copy's.
	form := aliceB.get("/projects/OPS/tasks/new").body
	status := find(t, regexpFor(`<option value="(\d+)"[^>]*>To Do<`), form)
	task := find(t, regexpFor(`<option value="(\d+)"[^>]*>Task<`), form)
	aliceB.expectRedirect(aliceB.post("/projects/OPS/tasks", url.Values{"summary": {"Carry on"}, "status": {status}, "type": {task}}), "/browse/OPS-2")
}

func TestALocalServerNamesItselfWhenTheTokenDoesnt(t *testing.T) {
	t.Parallel()

	a := newSite(t)
	laptop := newSiteWith(t, func(cfg *server.Config) { cfg.Socket = "/nonexistent/agent.sock" })
	aliceA, _ := signUp(t, a)
	alice, _ := signUp(t, laptop)

	// A server can't use its own token.
	token := makeToken(t, aliceA, "")
	aliceA.expectRedirect(aliceA.post("/admin/federation/connect", url.Values{"token": {token}}), "/admin/federation")

	if page := aliceA.get("/admin/federation").body; !strings.Contains(page, "That token is this server&#39;s own") {
		t.Errorf("a server used its own token: %.3000s", page)
	}

	alice.expectRedirect(alice.post("/admin/federation/connect", url.Values{"token": {token}}), "/admin/federation")

	name := laptop.app.Federation.Host()
	if name == "" || strings.Contains(name, ":") {
		t.Fatalf("the laptop's name is %q", name)
	}

	if page := aliceA.get("/admin/federation").body; !strings.Contains(page, "<code>"+name+"</code>") || !strings.Contains(page, ">local</span>") {
		t.Errorf("the public server doesn't list the laptop by the name it chose: %.3000s", page)
	}
}

func TestReconnectingResumesSharedProjects(t *testing.T) {
	t.Parallel()

	a, _, aliceA, aliceB := sharedProject(t)
	removeLink := regexpFor(`href="(/admin/federation/peers/\d+/remove)"`)

	for _, br := range []*browser{aliceA, aliceB} {
		br.expectRedirect(br.post(find(t, removeLink, br.get("/admin/federation").body), nil), "/admin/federation")
	}

	// The home keeps working while they're apart.
	aliceA.expectRedirect(aliceA.post("/browse/OPS-1/comments", url.Values{"body": {"While we were apart."}}), "/browse/OPS-1#comment-")

	token := makeToken(t, aliceB, "")
	aliceA.expectRedirect(aliceA.post("/admin/federation/connect", url.Values{"token": {token}}), "/admin/federation")

	// The home follows the copy's project again and sends it what it missed.
	aliceA.expectRedirect(aliceA.post("/browse/OPS-1/comments", url.Values{"body": {"Back in touch."}}), "/browse/OPS-1#comment-")
	a.app.Federation.Deliver(testutil.Context(t))

	page := aliceB.get("/browse/OPS-1").body
	if !strings.Contains(page, "While we were apart.") || !strings.Contains(page, "Back in touch.") {
		t.Errorf("the copy didn't get the home's comments after reconnecting: %.3000s", mainOf(page))
	}
}

// redeemDirectly posts a redemption to a server's /federation/redeem, as a
// server that isn't playing by the rules might.
func redeemDirectly(t *testing.T, s *site, body map[string]any) int {
	t.Helper()

	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}

	req, err := http.NewRequestWithContext(testutil.Context(t), http.MethodPost, s.url+"/federation/redeem", bytes.NewReader(data))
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

func TestRedeemingABadCodeFetchesNothing(t *testing.T) {
	t.Parallel()

	a := newSite(t)
	aliceA, _ := signUp(t, a)
	makeToken(t, aliceA, "")

	var hits atomic.Int32

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(target.Close)

	status := redeemDirectly(t, a, map[string]any{"code": "not-a-code", "publicKey": make([]byte, 32), "baseUrl": target.URL})
	if status != http.StatusForbidden || hits.Load() != 0 {
		t.Errorf("a bad code: status %d, %d requests to the address it named; want 403 and none", status, hits.Load())
	}
}

func TestAnUnnamedTokenCantTakeOverARemovedLocalServer(t *testing.T) {
	t.Parallel()

	a := newSite(t)
	laptop := newSiteWith(t, func(cfg *server.Config) { cfg.Socket = "/nonexistent/agent.sock" })
	aliceA, _ := signUp(t, a)
	alice, _ := signUp(t, laptop)

	connectLocal(t, a, laptop, aliceA, alice)

	removeLink := find(t, regexpFor(`href="(/admin/federation/peers/\d+/remove)"`), aliceA.get("/admin/federation").body)
	aliceA.expectRedirect(aliceA.post(removeLink, nil), "/admin/federation")

	// Someone else redeems a token with no name, asking for the laptop's.
	token := strings.TrimPrefix(makeToken(t, aliceA, ""), federation.Prefix)

	data, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		t.Fatal(err)
	}

	var fields struct {
		Code string `json:"code"`
	}

	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}

	key := make([]byte, 32)
	key[0] = 1

	if status := redeemDirectly(t, a, map[string]any{"code": fields.Code, "publicKey": key, "name": "dans-laptop"}); status != http.StatusConflict {
		t.Errorf("taking over a removed local server's name: status %d, want 409", status)
	}
}

func TestAnotherServerReachesALocalServerThroughItsPublicServer(t *testing.T) {
	t.Parallel()

	a, b := newSite(t), newSite(t)
	laptop := newSiteWith(t, func(cfg *server.Config) { cfg.Socket = "/nonexistent/agent.sock" })
	aliceA, _ := signUp(t, a)
	aliceB, _ := signUp(t, b)
	alice, _ := signUp(t, laptop)

	connectLocal(t, a, laptop, aliceA, alice)

	// The connected laptop redeems b's token, and b reaches it through a.
	token := makeToken(t, aliceB, "")
	alice.expectRedirect(alice.post("/admin/federation/connect", url.Values{"token": {token}}), "/admin/federation")

	if page := aliceB.get("/admin/federation").body; !strings.Contains(page, "<code>dans-laptop</code>") {
		t.Fatalf("b doesn't list the laptop: %.3000s", page)
	}

	if page := alice.get("/admin/federation").body; !strings.Contains(page, "<code>"+b.host()+"</code>") {
		t.Fatalf("the laptop doesn't list b: %.3000s", page)
	}

	// b's project is shared with the laptop's user, through a.
	aliceB.expectRedirect(aliceB.post("/projects", url.Values{"key": {"OPS"}, "name": {"Operations"}}), "/projects/OPS/tasks")
	createIssue(t, b, "Rotate the keys", "To Do", nil)
	aliceB.expectRedirect(aliceB.post("/projects/OPS/members", url.Values{"username": {"alice@dans-laptop"}}), "/projects/OPS/members")

	accept := find(t, regexpFor(`action="(/invitations/\d+/accept)"`), alice.get("/projects").body)
	alice.expectRedirect(alice.post(accept, nil), "/projects/OPS/tasks")

	alice.expectRedirect(alice.post("/browse/OPS-1/comments", url.Values{"body": {"From the laptop."}}), "/browse/OPS-1#comment-")

	if page := aliceB.get("/browse/OPS-1").body; !strings.Contains(page, "From the laptop.") {
		t.Errorf("b doesn't have the laptop's comment: %.3000s", page)
	}

	aliceB.expectRedirect(aliceB.post("/browse/OPS-1/comments", url.Values{"body": {"From b."}}), "/browse/OPS-1#comment-")
	b.app.Federation.Deliver(testutil.Context(t))

	if page := alice.get("/browse/OPS-1").body; !strings.Contains(page, "From b.") {
		t.Errorf("the laptop doesn't have b's comment: %.3000s", page)
	}
}

func TestMovingAProjectToAnotherServer(t *testing.T) {
	t.Parallel()

	a, b, aliceA, aliceB := sharedProject(t)
	remote := url.PathEscape("alice@" + b.host())

	// b needs an administrator of the project among its people.
	if page := aliceA.get("/projects/OPS/settings").body; strings.Contains(page, "/projects/OPS/move/") {
		t.Errorf("the project can move to a server with no administrator of it: %.3000s", page)
	}

	aliceA.expectRedirect(aliceA.post("/projects/OPS/members/"+remote+"/role", url.Values{"role": {"admin"}}), "/projects/OPS/members")
	a.app.Federation.Deliver(testutil.Context(t))

	move := find(t, regexpFor(`href="(/projects/OPS/move/\d+)"`), aliceA.get("/projects/OPS/settings").body)
	aliceA.expectRedirect(aliceA.post(move, nil), "/projects/OPS/settings")

	// b is the home now: it numbers new tasks, and a follows it.
	if page := aliceB.get("/projects/OPS/settings").body; strings.Contains(page, "This project&#39;s home is") || !strings.Contains(page, "Delete project") {
		t.Errorf("b isn't the project's home: %.3000s", mainOf(page))
	}

	if page := aliceA.get("/projects").body; !strings.Contains(page, ">"+b.host()+"</span>") {
		t.Errorf("a doesn't name b as the home: %.3000s", page)
	}

	form := aliceB.get("/projects/OPS/tasks/new").body
	status := find(t, regexpFor(`<option value="(\d+)"[^>]*>To Do<`), form)
	task := find(t, regexpFor(`<option value="(\d+)"[^>]*>Task<`), form)
	aliceB.expectRedirect(aliceB.post("/projects/OPS/tasks", url.Values{"summary": {"After the move"}, "status": {status}, "type": {task}}), "/browse/OPS-2")
	b.app.Federation.Deliver(testutil.Context(t))

	if page := aliceA.get("/browse/OPS-2").body; !strings.Contains(page, "After the move") {
		t.Errorf("a doesn't have b's new task: %.3000s", page)
	}

	// A comment on a's copy goes to b.
	aliceA.expectRedirect(aliceA.post("/browse/OPS-1/comments", url.Values{"body": {"Following b now."}}), "/browse/OPS-1#comment-")

	if page := aliceB.get("/browse/OPS-1").body; !strings.Contains(page, "Following b now.") {
		t.Errorf("b doesn't have a's comment: %.3000s", page)
	}
}

func TestALocalServerMovesItsProjectToItsPublicServer(t *testing.T) {
	t.Parallel()

	a := newSite(t)
	laptop := newSiteWith(t, func(cfg *server.Config) { cfg.Socket = "/nonexistent/agent.sock" })
	aliceA, _ := signUp(t, a)
	alice, _ := signUp(t, laptop)

	connectLocal(t, a, laptop, aliceA, alice)

	alice.expectRedirect(alice.post("/projects", url.Values{"key": {"OPS"}, "name": {"Operations"}}), "/projects/OPS/tasks")
	createIssue(t, laptop, "Write the runbook", "To Do", nil)
	alice.expectRedirect(alice.post("/projects/OPS/members", url.Values{"username": {"alice@" + a.host()}, "role": {"admin"}}), "/projects/OPS/members")

	accept := find(t, regexpFor(`action="(/invitations/\d+/accept)"`), aliceA.get("/projects").body)
	aliceA.expectRedirect(aliceA.post(accept, nil), "/projects/OPS/tasks")

	move := find(t, regexpFor(`href="(/projects/OPS/move/\d+)"`), alice.get("/projects/OPS/settings").body)
	alice.expectRedirect(alice.post(move, nil), "/projects/OPS/settings")

	// The public server is the home now, and the laptop follows it.
	alice.expectRedirect(alice.post("/browse/OPS-1/comments", url.Values{"body": {"From the laptop, after the move."}}), "/browse/OPS-1#comment-")

	if page := aliceA.get("/browse/OPS-1").body; !strings.Contains(page, "From the laptop, after the move.") {
		t.Errorf("the public server doesn't have the laptop's comment: %.3000s", page)
	}

	aliceA.expectRedirect(aliceA.post("/browse/OPS-1/comments", url.Values{"body": {"From the new home."}}), "/browse/OPS-1#comment-")
	a.app.Federation.Deliver(testutil.Context(t))

	if page := alice.get("/browse/OPS-1").body; !strings.Contains(page, "From the new home.") {
		t.Errorf("the laptop doesn't have the new home's comment: %.3000s", page)
	}
}

func TestInvitingSomeoneAgainAfterRemovingThem(t *testing.T) {
	t.Parallel()

	a, b, aliceA, aliceB := sharedProject(t)
	remote := "alice@" + b.host()

	aliceA.expectRedirect(aliceA.post("/projects/OPS/members/"+url.PathEscape(remote)+"/remove", nil), "/projects/OPS/members")
	a.app.Federation.Deliver(testutil.Context(t))

	aliceA.expectRedirect(aliceA.post("/browse/OPS-1/comments", url.Values{"body": {"While you were out."}}), "/browse/OPS-1#comment-")
	aliceA.expectRedirect(aliceA.post("/projects/OPS/members", url.Values{"username": {remote}}), "/projects/OPS/members")

	accept := find(t, regexpFor(`action="(/invitations/\d+/accept)"`), aliceB.get("/projects").body)
	aliceB.expectRedirect(aliceB.post(accept, nil), "/projects/OPS/tasks")

	// The new copy has what changed while they were out, and follows again.
	if page := aliceB.get("/browse/OPS-1").body; !strings.Contains(page, "While you were out.") {
		t.Errorf("the copy after rejoining doesn't have the home's comment: %.3000s", page)
	}

	aliceB.expectRedirect(aliceB.post("/browse/OPS-1/comments", url.Values{"body": {"Back again."}}), "/browse/OPS-1#comment-")

	if page := aliceA.get("/browse/OPS-1").body; !strings.Contains(page, "Back again.") {
		t.Errorf("the home doesn't have the rejoined member's comment: %.3000s", page)
	}
}

func TestAFailedRedemptionLeavesFederationOff(t *testing.T) {
	t.Parallel()

	a, b, c := newSite(t), newSite(t), newSite(t)
	aliceA, _ := signUp(t, a)
	aliceB, _ := signUp(t, b)
	aliceC, _ := signUp(t, c)

	token := makeToken(t, aliceA, "")
	aliceB.expectRedirect(aliceB.post("/admin/federation/connect", url.Values{"token": {token}}), "/admin/federation")

	// The token is used up, so c's redemption fails.
	aliceC.expectRedirect(aliceC.post("/admin/federation/connect", url.Values{"token": {token}}), "/admin/federation")

	if enabled, err := c.app.Federation.Enabled(testutil.Context(t)); err != nil || enabled {
		t.Errorf("federation is on after a failed redemption: %v, %v", enabled, err)
	}
}

func TestRevokingAShareAfterAMoveReachesTheOldHome(t *testing.T) {
	t.Parallel()

	a, b, aliceA, aliceB := sharedProject(t)

	// The share is made on a, the home, and its guest uses a's link.
	link := createShare(t, aliceA, "Tyler", "30")
	shareID := shareLinkPattern.FindStringSubmatch(`"` + link + `"`)[2]
	tyler := a.browser()
	tyler.get(link)

	aliceA.expectRedirect(aliceA.post("/projects/OPS/members/"+url.PathEscape("alice@"+b.host())+"/role", url.Values{"role": {"admin"}}), "/projects/OPS/members")
	a.app.Federation.Deliver(testutil.Context(t))

	move := find(t, regexpFor(`href="(/projects/OPS/move/\d+)"`), aliceA.get("/projects/OPS/settings").body)
	aliceA.expectRedirect(aliceA.post(move, nil), "/projects/OPS/settings")

	// b, the new home, revokes it, and a's copy locks the guest out.
	revoke := find(t, regexpFor(`href="(/browse/OPS-1/shares/\d+/revoke)"`), aliceB.get("/browse/OPS-1/shares").body)
	aliceB.expectRedirect(aliceB.post(revoke, nil), "/browse/OPS-1/shares")
	b.app.Federation.Deliver(testutil.Context(t))

	if r := tyler.get("/shared/" + shareID); r.status != http.StatusNotFound {
		t.Errorf("the guest's page on the old home after revoking on the new one: status %d, want 404", r.status)
	}
}

func TestAFailedDownloadWaitsBeforeTheNextTry(t *testing.T) {
	t.Parallel()

	a, b, aliceA, _ := sharedProject(t)

	path := attach(t, a, aliceA, "OPS-1", "notes.txt")
	id, err := strconv.ParseInt(strings.Split(path, "/")[3], 10, 64)
	if err != nil {
		t.Fatal(err)
	}

	a.app.Federation.Deliver(testutil.Context(t))

	// The home lost the file, so the download fails.
	if err := a.app.Files.Remove(id); err != nil {
		t.Fatal(err)
	}

	b.app.Federation.FetchAttachments(testutil.Context(t))

	waiting := func() int {
		t.Helper()

		rows, err := b.store.UnfetchedAttachments(testutil.Context(t), db.UnfetchedAttachmentsParams{
			RetryBefore: b.clock.Now().Add(-10 * time.Minute), MaxAttachments: 20,
		})
		if err != nil {
			t.Fatal(err)
		}

		return len(rows)
	}

	if n := waiting(); n != 0 {
		t.Errorf("%d attachments to download right after one failed, want 0", n)
	}

	b.clock.mu.Lock()
	b.clock.now = b.clock.now.Add(11 * time.Minute)
	b.clock.mu.Unlock()

	if n := waiting(); n != 1 {
		t.Errorf("%d attachments to download ten minutes after one failed, want 1", n)
	}
}

// failingTransport fails the requests whose path contains match, as though
// that request couldn't reach the other server, and sends the rest.
type failingTransport struct {
	next  http.RoundTripper
	match string
}

func (tr failingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.Contains(req.URL.Path, tr.match) {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	}

	return cmp.Or[http.RoundTripper](tr.next, http.DefaultTransport).RoundTrip(req)
}

// lostAnswer sends a Move and then reports it failed, as though its answer
// never arrived.
type lostAnswer struct{ next http.RoundTripper }

func (tr lostAnswer) RoundTrip(req *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(req.Body)
	req.Body = io.NopCloser(bytes.NewReader(body))

	res, err := cmp.Or[http.RoundTripper](tr.next, http.DefaultTransport).RoundTrip(req)
	if err != nil || !bytes.Contains(body, []byte(`"type":"Move"`)) {
		return res, err
	}

	_ = res.Body.Close()

	return nil, &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset")}
}

func TestAnInvitationStaysOpenWhenAddingTheMemberFails(t *testing.T) {
	t.Parallel()

	a, b := newSite(t), newSite(t)
	aliceA, _ := signUp(t, a)
	aliceB, _ := signUp(t, b)

	federate(t, map[*site]*browser{a: aliceA, b: aliceB})

	aliceA.expectRedirect(aliceA.post("/projects", url.Values{"key": {"OPS"}, "name": {"Operations"}}), "/projects/OPS/tasks")
	aliceA.expectRedirect(aliceA.post("/projects/OPS/members", url.Values{"username": {"alice@" + b.host()}}), "/projects/OPS/members")

	ctx := testutil.Context(t)

	owner, err := a.store.GetPrincipalByUsername(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}

	home, err := a.store.GetMembershipByKey(ctx, db.GetMembershipByKeyParams{PrincipalID: owner.ID, Key: "OPS"})
	if err != nil {
		t.Fatal(err)
	}

	// The project stops taking members, so adding b's user fails.
	if err := a.store.DetachReplica(ctx, db.DetachReplicaParams{ID: home.Project.ID, Reason: new("removed")}); err != nil {
		t.Fatal(err)
	}

	accept := find(t, regexpFor(`action="(/invitations/\d+/accept)"`), aliceB.get("/projects").body)
	aliceB.expectRedirect(aliceB.post(accept, nil), "/projects")

	invites, err := a.store.SentInvites(testutil.Context(t), &home.Project.ID)
	if err != nil || len(invites) != 1 {
		t.Errorf("a's open invitations: %d, %v; want the one that failed", len(invites), err)
	}

	peer, err := a.store.GetPeerByHost(testutil.Context(t), b.host())
	if err != nil {
		t.Fatal(err)
	}

	if following, err := a.store.IsFollower(testutil.Context(t), db.IsFollowerParams{ProjectID: home.Project.ID, PeerID: peer.ID}); err != nil || following {
		t.Errorf("b follows the project with no member there: %v, %v", following, err)
	}
}

func TestAnEditsCommentMustBeOnTheSendingServer(t *testing.T) {
	t.Parallel()

	a, b, _, _ := sharedProject(t)
	ctx := testutil.Context(t)

	owner, err := b.store.GetPrincipalByUsername(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}

	replica, err := b.store.GetMembershipByKey(ctx, db.GetMembershipByKeyParams{PrincipalID: owner.ID, Key: "OPS"})
	if err != nil {
		t.Fatal(err)
	}

	edit, _ := json.Marshal(federation.Edit{Number: 1, Comment: "Claiming a's URL.", CommentID: a.url + "/federation/notes/taken"})
	activity := federation.Activity{
		ID: b.url + "/federation/activities/foreign-comment", Type: "Update", Actor: b.app.Federation.UserActor("alice"),
		Target: *replica.Project.HomeUrl, Object: edit,
	}

	var remote *federation.RemoteError

	err = b.app.Federation.Do(testutil.Context(t), http.MethodPost, a.url+"/federation/inbox", activity, nil)
	if !errors.As(err, &remote) || remote.Status != http.StatusBadRequest {
		t.Errorf("an edit whose comment is on another server: %v, want 400", err)
	}
}

func TestAFailedRejoinPutsTheOldCopyBack(t *testing.T) {
	t.Parallel()

	a, b, aliceA, aliceB := sharedProject(t)
	remote := "alice@" + b.host()
	ctx := testutil.Context(t)

	owner, err := b.store.GetPrincipalByUsername(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}

	replica, err := b.store.GetMembershipByKey(ctx, db.GetMembershipByKeyParams{PrincipalID: owner.ID, Key: "OPS"})
	if err != nil {
		t.Fatal(err)
	}

	homeURL := *replica.Project.HomeUrl

	aliceA.expectRedirect(aliceA.post("/projects/OPS/members/"+url.PathEscape(remote)+"/remove", nil), "/projects/OPS/members")
	a.app.Federation.Deliver(testutil.Context(t))
	aliceA.expectRedirect(aliceA.post("/projects/OPS/members", url.Values{"username": {remote}}), "/projects/OPS/members")

	// b accepts, but can't download the fresh copy.
	transport := b.app.Federation.Client.Transport
	b.app.Federation.Client.Transport = failingTransport{next: transport, match: "/snapshot"}

	accept := find(t, regexpFor(`action="(/invitations/\d+/accept)"`), aliceB.get("/projects").body)
	aliceB.expectRedirect(aliceB.post(accept, nil), "/projects")

	old, err := b.store.GetProjectByHomeURL(testutil.Context(t), &homeURL)
	if err != nil || old.ID != replica.Project.ID {
		t.Fatalf("the old copy isn't back after the failed download: %+v, %v", old, err)
	}

	// Joining again works, and the old copy goes.
	b.app.Federation.Client.Transport = transport
	accept = find(t, regexpFor(`action="(/invitations/\d+/accept)"`), aliceB.get("/projects").body)
	aliceB.expectRedirect(aliceB.post(accept, nil), "/projects/OPS/tasks")

	fresh, err := b.store.GetProjectByHomeURL(testutil.Context(t), &homeURL)
	if err != nil || fresh.ID == replica.Project.ID || fresh.DetachedAt != nil {
		t.Errorf("the copy after joining again: %+v, %v; want a fresh one", fresh, err)
	}

	if _, err := b.store.GetProject(testutil.Context(t), replica.Project.ID); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("the old copy is still there: %v", err)
	}
}

func TestRetryingAMoveWhoseAnswerWasLost(t *testing.T) {
	t.Parallel()

	a, b, aliceA, aliceB := sharedProject(t)

	aliceA.expectRedirect(aliceA.post("/projects/OPS/members/"+url.PathEscape("alice@"+b.host())+"/role", url.Values{"role": {"admin"}}), "/projects/OPS/members")
	a.app.Federation.Deliver(testutil.Context(t))

	move := find(t, regexpFor(`href="(/projects/OPS/move/\d+)"`), aliceA.get("/projects/OPS/settings").body)

	// b takes the project, but a never hears, so a is still the home too.
	transport := a.app.Federation.Client.Transport
	a.app.Federation.Client.Transport = lostAnswer{next: transport}
	aliceA.expectRedirect(aliceA.post(move, nil), "/projects/OPS/settings")

	if page := aliceA.get("/projects/OPS/settings").body; !strings.Contains(page, "Delete project") {
		t.Fatalf("a isn't the home after the lost answer: %.3000s", mainOf(page))
	}

	// Asking again gets b's answer, and finishes the move.
	a.app.Federation.Client.Transport = transport
	aliceA.expectRedirect(aliceA.post(move, nil), "/projects/OPS/settings")

	if page := aliceA.get("/projects").body; !strings.Contains(page, ">"+b.host()+"</span>") {
		t.Errorf("a doesn't follow b after retrying the move: %.3000s", mainOf(page))
	}

	aliceA.expectRedirect(aliceA.post("/browse/OPS-1/comments", url.Values{"body": {"After the retried move."}}), "/browse/OPS-1#comment-")

	if page := aliceB.get("/browse/OPS-1").body; !strings.Contains(page, "After the retried move.") {
		t.Errorf("b doesn't have a's comment after the retried move: %.3000s", mainOf(page))
	}
}

func TestAnOldHomesChangesAfterALostMoveAreRefusedNotLost(t *testing.T) {
	t.Parallel()

	a, b, aliceA, aliceB := sharedProject(t)

	aliceA.expectRedirect(aliceA.post("/projects/OPS/members/"+url.PathEscape("alice@"+b.host())+"/role", url.Values{"role": {"admin"}}), "/projects/OPS/members")
	a.app.Federation.Deliver(testutil.Context(t))

	move := find(t, regexpFor(`href="(/projects/OPS/move/\d+)"`), aliceA.get("/projects/OPS/settings").body)

	transport := a.app.Federation.Client.Transport
	a.app.Federation.Client.Transport = lostAnswer{next: transport}
	aliceA.expectRedirect(aliceA.post(move, nil), "/projects/OPS/settings")
	a.app.Federation.Client.Transport = transport

	// a still thinks it's the home and takes a change, which b refuses
	// rather than dropping, so it stays undelivered on a.
	aliceA.expectRedirect(aliceA.post("/browse/OPS-1/comments", url.Values{"body": {"Only on a."}}), "/browse/OPS-1#comment-")
	a.app.Federation.Deliver(testutil.Context(t))

	owner, err := a.store.GetPrincipalByUsername(testutil.Context(t), "alice")
	if err != nil {
		t.Fatal(err)
	}

	home, err := a.store.GetMembershipByKey(testutil.Context(t), db.GetMembershipByKeyParams{PrincipalID: owner.ID, Key: "OPS"})
	if err != nil {
		t.Fatal(err)
	}

	if lagging, err := a.store.LaggingFollowers(testutil.Context(t), home.Project.ID); err != nil || len(lagging) != 1 {
		t.Errorf("b's refusal counted as delivered: lagging %v, %v", lagging, err)
	}

	// Both servers know the project has two homes now, and a's
	// administrator settles it by keeping b's version.
	if page := aliceB.get("/projects/OPS/settings").body; !strings.Contains(page, "Two homes") || strings.Contains(page, "/projects/OPS/split") {
		t.Errorf("b doesn't note the split: %.3000s", mainOf(page))
	}

	if page := aliceA.get("/projects/OPS/tasks").body; !strings.Contains(page, "This project has two homes") {
		t.Errorf("a's task list doesn't tell members about the split: %.3000s", mainOf(page))
	}

	page := aliceA.get("/projects/OPS/settings").body
	if !strings.Contains(page, "Two homes") || !strings.Contains(page, `href="/projects/OPS/split"`) {
		t.Fatalf("a doesn't offer to settle the split: %.3000s", mainOf(page))
	}

	aliceA.expectRedirect(aliceA.post("/projects/OPS/split", nil), "/projects")

	// a follows b's version now, and keeps its own as a separate project.
	projects := aliceA.get("/projects").body
	if !strings.Contains(projects, "Operations (this server&#39;s copy)") || !strings.Contains(projects, ">"+b.host()+"</span>") {
		t.Fatalf("a's projects after settling: %.3000s", mainOf(projects))
	}

	// b's version keeps the key a's people knew the project by, and a's own
	// version takes a new one.
	if page := aliceA.get("/browse/OPS2-1").body; !strings.Contains(page, "Only on a.") {
		t.Errorf("a's own version lost its change: %.3000s", mainOf(page))
	}

	if page := aliceB.get("/projects/OPS/settings").body; strings.Contains(page, "Two homes") {
		t.Errorf("b still notes the split after a settled it: %.3000s", mainOf(page))
	}

	aliceB.expectRedirect(aliceB.post("/browse/OPS-1/comments", url.Values{"body": {"From b, after settling."}}), "/browse/OPS-1#comment-")
	b.app.Federation.Deliver(testutil.Context(t))

	if page := aliceA.get("/browse/OPS-1").body; !strings.Contains(page, "From b, after settling.") || strings.Contains(page, "Only on a.") {
		t.Errorf("a's copy of b's version: %.3000s", mainOf(page))
	}
}

func TestSettlingASplitResyncsTheOldHomesFollowers(t *testing.T) {
	t.Parallel()

	a, b, c := newSite(t), newSite(t), newSite(t)
	aliceA, _ := signUp(t, a)
	aliceB, _ := signUp(t, b)
	aliceC, _ := signUp(t, c)

	federate(t, map[*site]*browser{a: aliceA, b: aliceB, c: aliceC})

	aliceA.expectRedirect(aliceA.post("/projects", url.Values{"key": {"OPS"}, "name": {"Operations"}}), "/projects/OPS/tasks")
	createIssue(t, a, "Rotate the keys", "To Do", nil)

	for _, join := range []struct {
		site *site
		who  *browser
		role string
	}{{b, aliceB, "admin"}, {c, aliceC, "member"}} {
		invite := url.Values{"username": {"alice@" + join.site.host()}, "role": {join.role}}
		aliceA.expectRedirect(aliceA.post("/projects/OPS/members", invite), "/projects/OPS/members")
		accept := find(t, regexpFor(`action="(/invitations/\d+/accept)"`), join.who.get("/projects").body)
		join.who.expectRedirect(join.who.post(accept, nil), "/projects/OPS/tasks")
	}

	a.app.Federation.Deliver(testutil.Context(t))

	// The move to b loses its answer, and a takes a change that reaches c.
	move := find(t, regexpFor(`href="(/projects/OPS/move/\d+)"`), aliceA.get("/projects/OPS/settings").body)
	transport := a.app.Federation.Client.Transport
	a.app.Federation.Client.Transport = lostAnswer{next: transport}
	aliceA.expectRedirect(aliceA.post(move, nil), "/projects/OPS/settings")
	a.app.Federation.Client.Transport = transport

	aliceA.expectRedirect(aliceA.post("/browse/OPS-1/comments", url.Values{"body": {"Only on a."}}), "/browse/OPS-1#comment-")
	a.app.Federation.Deliver(testutil.Context(t))

	if page := aliceC.get("/browse/OPS-1").body; !strings.Contains(page, "Only on a.") {
		t.Fatalf("c didn't get a's change after the split: %.3000s", mainOf(page))
	}

	// c makes a change that waits, while a can't be reached.
	cTransport := c.app.Federation.Client.Transport
	c.app.Federation.Client.Transport = downTransport{}
	aliceC.expectRedirect(aliceC.post("/browse/OPS-1/comments", url.Values{"body": {"Waiting on c."}}), "/browse/OPS-1#waiting")
	c.app.Federation.Client.Transport = cTransport

	// Settling it in b's favor has c download b's version.
	aliceA.expectRedirect(aliceA.post("/projects/OPS/split", nil), "/projects")

	// c downloads b's version in the background, and it ends up under the
	// key c's people knew the project by, without a's change.
	eventually(t, "c to follow b's version under its old key", func() bool {
		projects := aliceC.get("/projects").body
		page := aliceC.get("/browse/OPS-1").body

		return strings.Contains(projects, ">"+b.host()+"</span>") && !strings.Contains(projects, ">"+a.host()+"</span>") &&
			strings.Contains(page, "Rotate the keys") && !strings.Contains(page, "Only on a.")
	})

	// c's waiting comment never reaches anyone, but its author still sees it.
	if page := aliceC.get("/browse/OPS-1").body; !strings.Contains(page, "Waiting on c.") || !strings.Contains(page, ">not delivered</span>") {
		t.Errorf("c's waiting comment after the resync: %.4000s", mainOf(page))
	}

	aliceC.expectRedirect(aliceC.post("/browse/OPS-1/comments", url.Values{"body": {"From c."}}), "/browse/OPS-1#comment-")

	if page := aliceB.get("/browse/OPS-1").body; !strings.Contains(page, "From c.") {
		t.Errorf("b doesn't have c's comment: %.3000s", mainOf(page))
	}
}

func TestAForgedSplitIsIgnored(t *testing.T) {
	t.Parallel()

	a, b, aliceA, _ := sharedProject(t)
	ctx := testutil.Context(t)

	owner, err := a.store.GetPrincipalByUsername(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}

	home, err := a.store.GetMembershipByKey(ctx, db.GetMembershipByKeyParams{PrincipalID: owner.ID, Key: "OPS"})
	if err != nil {
		t.Fatal(err)
	}

	// b, approved but never asked to take the project, claims it moved there.
	forged := b.url + "/federation/projects/999"
	announce := federation.Activity{
		ID: b.url + "/federation/activities/forged", Type: "Announce", Actor: forged, Target: forged,
		MovedFrom: a.app.Federation.ProjectActor(home.Project.ID),
	}

	_ = b.app.Federation.Do(testutil.Context(t), http.MethodPost, a.url+"/federation/inbox", announce, nil)

	project, err := a.store.GetProject(testutil.Context(t), home.Project.ID)
	if err != nil || project.SplitWith != nil {
		t.Errorf("a forged claim recorded a split: %v, %v", project.SplitWith, err)
	}

	if page := aliceA.get("/projects/OPS/settings").body; strings.Contains(page, "Two homes") {
		t.Errorf("a forged claim shows as two homes: %.3000s", mainOf(page))
	}
}

func TestALostMoveKeepsItsServerUntilSettled(t *testing.T) {
	t.Parallel()

	a, b, c := newSite(t), newSite(t), newSite(t)
	aliceA, _ := signUp(t, a)
	aliceB, _ := signUp(t, b)
	aliceC, _ := signUp(t, c)

	federate(t, map[*site]*browser{a: aliceA, b: aliceB, c: aliceC})

	aliceA.expectRedirect(aliceA.post("/projects", url.Values{"key": {"OPS"}, "name": {"Operations"}}), "/projects/OPS/tasks")
	createIssue(t, a, "Rotate the keys", "To Do", nil)

	for _, join := range []struct {
		site *site
		who  *browser
	}{{b, aliceB}, {c, aliceC}} {
		invite := url.Values{"username": {"alice@" + join.site.host()}, "role": {"admin"}}
		aliceA.expectRedirect(aliceA.post("/projects/OPS/members", invite), "/projects/OPS/members")
		accept := find(t, regexpFor(`action="(/invitations/\d+/accept)"`), join.who.get("/projects").body)
		join.who.expectRedirect(join.who.post(accept, nil), "/projects/OPS/tasks")
	}

	a.app.Federation.Deliver(testutil.Context(t))

	ctx := testutil.Context(t)

	owner, err := a.store.GetPrincipalByUsername(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}

	home, err := a.store.GetMembershipByKey(ctx, db.GetMembershipByKeyParams{PrincipalID: owner.ID, Key: "OPS"})
	if err != nil {
		t.Fatal(err)
	}

	peerB, err := a.store.GetPeerByHost(ctx, b.host())
	if err != nil {
		t.Fatal(err)
	}

	peerC, err := a.store.GetPeerByHost(ctx, c.host())
	if err != nil {
		t.Fatal(err)
	}

	movingTo := func() *int64 {
		t.Helper()

		project, err := a.store.GetProject(testutil.Context(t), home.Project.ID)
		if err != nil {
			t.Fatal(err)
		}

		return project.MovingTo
	}

	// The move to b loses its answer, so b may have the project.
	transport := a.app.Federation.Client.Transport
	a.app.Federation.Client.Transport = lostAnswer{next: transport}
	aliceA.expectRedirect(aliceA.post("/projects/OPS/move/"+strconv.FormatInt(peerB.ID, 10), nil), "/projects/OPS/settings")
	a.app.Federation.Client.Transport = transport

	// a offers only b, and refuses a move to c, which would forget b.
	page := aliceA.get("/projects/OPS/settings").body
	if !strings.Contains(page, "Move to "+b.host()) || strings.Contains(page, "Move to "+c.host()) || !strings.Contains(page, "may have finished") {
		t.Errorf("a's move targets after a lost move to b: %.3000s", mainOf(page))
	}

	err = a.app.Federation.MoveProject(testutil.Context(t), home.Project, peerC.ID)
	if err == nil || !strings.Contains(err.Error(), b.host()) {
		t.Errorf("moving to c after a lost move to b: %v, want a refusal naming b", err)
	}

	if got := movingTo(); got == nil || *got != peerB.ID {
		t.Fatalf("a's move to b after trying c: %v, want b", got)
	}

	// a takes a change, and the project has two homes. It can't move
	// anywhere until that's settled.
	aliceA.expectRedirect(aliceA.post("/browse/OPS-1/comments", url.Values{"body": {"Only on a."}}), "/browse/OPS-1#comment-")
	a.app.Federation.Deliver(testutil.Context(t))

	page = aliceA.get("/projects/OPS/settings").body
	if !strings.Contains(page, "Two homes") || strings.Contains(page, "Move to ") {
		t.Errorf("a's settings with two homes: %.3000s", mainOf(page))
	}

	err = a.app.Federation.MoveProject(testutil.Context(t), home.Project, peerC.ID)
	if err == nil || !strings.Contains(err.Error(), "two homes") {
		t.Errorf("moving to c with two homes: %v, want a refusal", err)
	}

	if got := movingTo(); got == nil || *got != peerB.ID {
		t.Fatalf("a's move to b after trying c with two homes: %v, want b", got)
	}

	// b's claim still counts, so a can settle it.
	aliceA.expectRedirect(aliceA.post("/projects/OPS/split", nil), "/projects")

	if page := aliceA.get("/projects").body; !strings.Contains(page, ">"+b.host()+"</span>") {
		t.Errorf("a doesn't follow b after settling: %.3000s", mainOf(page))
	}
}

func TestANewShareShowsEveryServersLinkStraightAway(t *testing.T) {
	t.Parallel()

	_, b, aliceA, _ := sharedProject(t)

	// Delivery doesn't run in tests, so b has the share only if making it
	// sent it before the Share page asked b for its link.
	aliceA.expectRedirect(aliceA.post("/browse/OPS-1/shares", url.Values{"name": {"Tyler"}, "expires": {"30"}}), "/browse/OPS-1/shares#share-")

	page := aliceA.get("/browse/OPS-1/shares").body
	if !regexpFor(`value="` + regexp.QuoteMeta(b.url) + `/s/[0-9a-f]{16}/[A-Za-z0-9_-]{43}"`).MatchString(page) {
		t.Errorf("the Share page doesn't have b's link right after making the share: %.4000s", mainOf(page))
	}
}

func TestTheAddMemberPageSuggestsPeopleOnConnectedServers(t *testing.T) {
	t.Parallel()

	a, b := newSite(t), newSite(t)
	aliceA, _ := signUp(t, a)
	aliceB, _ := signUp(t, b)

	aliceA.expectRedirect(aliceA.post("/projects", url.Values{"key": {"OPS"}, "name": {"Operations"}}), "/projects/OPS/tasks")

	if page := aliceA.get("/projects/OPS/members/new").body; strings.Contains(page, "alice@"+b.host()) {
		t.Errorf("a suggests b's people before the servers are connected: %.3000s", mainOf(page))
	}

	federate(t, map[*site]*browser{a: aliceA, b: aliceB})

	if page := aliceA.get("/projects/OPS/members/new").body; !strings.Contains(page, `<option value="alice@`+b.host()+`">alice (`+b.host()+`)</option>`) {
		t.Errorf("a doesn't suggest b's people: %.3000s", mainOf(page))
	}

	// Someone already in the project isn't suggested.
	aliceA.expectRedirect(aliceA.post("/projects/OPS/members", url.Values{"username": {"alice@" + b.host()}}), "/projects/OPS/members")
	accept := find(t, regexpFor(`action="(/invitations/\d+/accept)"`), aliceB.get("/projects").body)
	aliceB.expectRedirect(aliceB.post(accept, nil), "/projects/OPS/tasks")

	if page := aliceA.get("/projects/OPS/members/new").body; strings.Contains(page, `value="alice@`+b.host()+`"`) {
		t.Errorf("a suggests a member of the project: %.3000s", mainOf(page))
	}

	// In another project, a suggests the people it shares OPS with, and a
	// site administrator sees everyone, until a stops trusting b.
	aliceA.expectRedirect(aliceA.post("/projects", url.Values{"key": {"WEB"}, "name": {"Website"}}), "/projects/WEB/tasks")

	admin := find(t, regexpFor(`href="(/admin/projects/\d+)">WEB<`), aliceA.get("/admin/projects").body)
	pages := []string{"/projects/WEB/members/new", admin + "/members/new"}

	for _, path := range pages {
		if page := aliceA.get(path).body; !strings.Contains(page, `value="alice@`+b.host()+`"`) {
			t.Errorf("%s doesn't suggest someone a shares a project with: %.3000s", path, mainOf(page))
		}
	}

	removeLink := regexpFor(`href="(/admin/federation/peers/\d+/remove)"`)
	aliceA.expectRedirect(aliceA.post(find(t, removeLink, aliceA.get("/admin/federation").body), nil), "/admin/federation")

	for _, path := range pages {
		if page := aliceA.get(path).body; strings.Contains(page, `value="alice@`+b.host()+`"`) {
			t.Errorf("%s suggests someone on a server a no longer trusts: %.3000s", path, mainOf(page))
		}
	}
}

func TestWithdrawingAnInvitation(t *testing.T) {
	t.Parallel()

	a, b := newSite(t), newSite(t)
	aliceA, _ := signUp(t, a)
	aliceB, _ := signUp(t, b)

	federate(t, map[*site]*browser{a: aliceA, b: aliceB})
	aliceA.expectRedirect(aliceA.post("/projects", url.Values{"key": {"OPS"}, "name": {"Operations"}}), "/projects/OPS/tasks")

	remote := "alice@" + b.host()
	withdraw := regexpFor(`action="(/projects/OPS/invitations/\d+/revoke)"`)
	accept := regexpFor(`action="(/invitations/\d+/accept)"`)

	// The home tells the invited server, which stops offering it.
	aliceA.expectRedirect(aliceA.post("/projects/OPS/members", url.Values{"username": {remote}}), "/projects/OPS/members")

	if page := aliceB.get("/projects").body; !accept.MatchString(page) {
		t.Fatalf("b doesn't offer the invitation: %.3000s", mainOf(page))
	}

	aliceA.expectRedirect(aliceA.post(find(t, withdraw, aliceA.get("/projects/OPS/members").body), nil), "/projects/OPS/members")

	if page := aliceA.get("/projects/OPS/members").body; strings.Contains(page, remote) {
		t.Errorf("a still lists the withdrawn invitation: %.3000s", mainOf(page))
	}

	if page := aliceB.get("/projects").body; accept.MatchString(page) {
		t.Errorf("b still offers the withdrawn invitation: %.3000s", mainOf(page))
	}

	// When b doesn't hear, accepting tells it, and it drops the invitation.
	aliceA.expectRedirect(aliceA.post("/projects/OPS/members", url.Values{"username": {remote}}), "/projects/OPS/members")

	transport := a.app.Federation.Client.Transport
	a.app.Federation.Client.Transport = downTransport{}
	aliceA.expectRedirect(aliceA.post(find(t, withdraw, aliceA.get("/projects/OPS/members").body), nil), "/projects/OPS/members")
	a.app.Federation.Client.Transport = transport

	r := aliceB.post(find(t, accept, aliceB.get("/projects").body), nil)
	if r.status != http.StatusSeeOther || r.location != "/projects" {
		t.Fatalf("accepting a withdrawn invitation: status %d, location %q", r.status, r.location)
	}

	page := aliceB.get("/projects").body
	if !strings.Contains(page, "withdrew the invitation") || accept.MatchString(page) {
		t.Errorf("b doesn't say the invitation was withdrawn, or still offers it: %.3000s", mainOf(page))
	}

	if page := aliceA.get("/projects/OPS/members").body; strings.Contains(page, remote) {
		t.Errorf("accepting a withdrawn invitation made b's user a member: %.3000s", mainOf(page))
	}
}

func TestDecliningAnInvitationTellsTheHome(t *testing.T) {
	t.Parallel()

	a, b := newSite(t), newSite(t)
	aliceA, _ := signUp(t, a)
	aliceB, _ := signUp(t, b)

	federate(t, map[*site]*browser{a: aliceA, b: aliceB})
	aliceA.expectRedirect(aliceA.post("/projects", url.Values{"key": {"OPS"}, "name": {"Operations"}}), "/projects/OPS/tasks")

	remote := "alice@" + b.host()
	aliceA.expectRedirect(aliceA.post("/projects/OPS/members", url.Values{"username": {remote}}), "/projects/OPS/members")

	if page := aliceA.get("/projects/OPS/members").body; !strings.Contains(page, remote) {
		t.Fatalf("a doesn't list the invitation: %.3000s", mainOf(page))
	}

	decline := find(t, regexpFor(`action="(/invitations/\d+/decline)"`), aliceB.get("/projects").body)
	aliceB.expectRedirect(aliceB.post(decline, nil), "/projects")

	if page := aliceA.get("/projects/OPS/members").body; strings.Contains(page, remote) {
		t.Errorf("a still lists the declined invitation: %.3000s", mainOf(page))
	}
}
