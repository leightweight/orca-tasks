package web

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/leightweight/orca-tasks/internal/text"

	"github.com/jackc/pgx/v5"

	"github.com/leightweight/orca-tasks/internal/federation"
	"github.com/leightweight/orca-tasks/internal/jira"
	"github.com/leightweight/orca-tasks/internal/store"
	"github.com/leightweight/orca-tasks/internal/store/db"
)

type projectsPage struct {
	Projects []db.ListMyProjectsRow

	// Invites are invitations to projects on other servers.
	Invites []db.FederationInvite
}

func (w *Web) projects(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	projects, err := w.Store.ListMyProjects(ctx, currentUser(ctx).ID)
	if err != nil {
		w.serverError(rw, r, err)
		return
	}

	page := projectsPage{Projects: projects}

	if w.Federation != nil {
		if page.Invites, err = w.Federation.ReceivedInvites(ctx, currentUser(ctx).ID); err != nil {
			w.serverError(rw, r, err)
			return
		}
	}

	w.render(rw, r, http.StatusOK, "projects", "Projects", page)
}

func (w *Web) createProject(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	user := currentUser(ctx)

	project, err := w.Store.CreateProject(ctx, user.ID, r.PostFormValue("key"), r.PostFormValue("name"))
	if errors.Is(err, store.ErrInvalidKey) {
		w.fail(rw, r, "project_new", "New project", text.Capitalize(err.Error())+".", formPage{Form: r.PostForm})
		return
	}

	if err != nil {
		w.serverError(rw, r, err)
		return
	}

	membership, err := w.Store.GetMembership(ctx, db.GetMembershipParams{ProjectID: project.ID, PrincipalID: user.ID})
	if err != nil {
		w.serverError(rw, r, err)
		return
	}

	note := ""
	if membership.Key != project.Key {
		note = " You already use " + project.Key + " for another project, so you see this one as " + membership.Key + "."
	}

	w.redirect(rw, r, "/projects/"+membership.Key+"/tasks", "Created "+project.Name+"."+note)
}

// membership finds the signed-in user's project by their key for it.
func (w *Web) membership(rw http.ResponseWriter, r *http.Request) (db.GetMembershipByKeyRow, bool) {
	row, err := w.Store.GetMembershipByKey(r.Context(), db.GetMembershipByKeyParams{
		PrincipalID: currentUser(r.Context()).ID,
		Key:         r.PathValue("key"),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		w.notFound(rw, r)
		return row, false
	}

	if err != nil {
		w.serverError(rw, r, err)
		return row, false
	}

	return row, true
}

// adminMembership is membership for actions only project administrators take.
func (w *Web) adminMembership(rw http.ResponseWriter, r *http.Request) (db.GetMembershipByKeyRow, bool) {
	row, ok := w.membership(rw, r)
	if ok && row.Membership.Role != store.RoleAdmin {
		w.notFound(rw, r)
		return row, false
	}

	if ok && store.IsReplica(row.Project) {
		w.redirectError(rw, r, "/projects/"+row.Membership.Key+"/members", "This project's home is "+homeHost(row.Project)+", so its administrators manage it there.")
		return row, false
	}

	return row, ok
}

// writeFailed reports a change that failed. A problem with a federated
// project, such as its home being unreachable, shows on the page the change
// came from; anything else is a server error.
func (w *Web) writeFailed(rw http.ResponseWriter, r *http.Request, back string, err error) {
	if errors.Is(err, store.ErrQueued) {
		page, _, _ := strings.Cut(back, "#")
		w.redirect(rw, r, page+"#waiting", text.Capitalize(err.Error())+".")

		return
	}

	if store.IsFederationError(err) {
		w.redirectError(rw, r, back, text.Capitalize(err.Error())+".")
		return
	}

	w.serverError(rw, r, err)
}

// homeHost is the host of a replica's home, or a local server's name, or
// empty for a project whose home is this server.
func homeHost(p db.Project) string {
	if p.HomeUrl == nil {
		return ""
	}

	return serverName(*p.HomeUrl)
}

// serverName is the server a project's URL is on: its host, or for a local
// server, whose URLs are under its public server's at
// /federation/local/{name}, its name.
func serverName(projectURL string) string {
	u, err := url.Parse(projectURL)
	if err != nil {
		return ""
	}

	if rest, ok := strings.CutPrefix(u.Path, "/federation/local/"); ok {
		name, _, _ := strings.Cut(rest, "/")
		return name
	}

	return u.Host
}

type projectPage struct {
	Membership db.Membership
	Project    db.Project
	Members    []db.ListMembersRow

	// Invites are the invitations to people on other servers nobody has
	// answered yet.
	Invites []db.SentInvitesRow

	// Admins counts the active administrators, so the page can keep the last
	// one from leaving or stepping down.
	Admins int

	// On a local server connected to a public one, the public server, its
	// host, and whether it keeps a mirror of the project.
	HostURL  string
	HostName string
	Hosted   bool

	// CanFork is whether this copy can become a project of this server's
	// own, because its home deleted it or is gone.
	CanFork bool

	// MoveTargets are the servers the project can move to.
	MoveTargets []db.Peer
}

// Admin reports whether the signed-in user administers the project. A
// replica's administrators manage it on its home.
func (p projectPage) Admin() bool {
	return p.Membership.Role == store.RoleAdmin && !store.IsReplica(p.Project) && p.Project.DetachedAt == nil
}

// Home is the host of a replica's home, or empty.
func (p projectPage) Home() string { return homeHost(p.Project) }

// SplitWith is the other server that acts as this project's home too, or
// empty.
func (p projectPage) SplitWith() string {
	if p.Project.SplitWith == nil {
		return ""
	}

	return serverName(*p.Project.SplitWith)
}

// Stepping is whether this server is the old home of a project with two
// homes, whose administrators settle it.
func (p projectPage) Stepping() bool {
	return p.Project.SplitWith != nil && p.Project.MovedFrom == nil
}

// project sends a project's address to its tasks.
func (w *Web) project(rw http.ResponseWriter, r *http.Request) {
	if row, ok := w.membership(rw, r); ok {
		http.Redirect(rw, r, "/projects/"+row.Membership.Key+"/tasks", http.StatusSeeOther)
	}
}

// taskList is a project's tasks with the filters that chose them.
type taskList struct {
	projectPage

	// Filters are the query's parameters, JQL the query they make, or the
	// one typed in the advanced box, and Problem why that query failed.
	Filters url.Values
	JQL     string
	Problem string

	// List is the tasks the query matched. Open, Done, and Total count the
	// project's tasks for the tabs.
	List  []issueRow
	Open  int
	Done  int
	Total int

	// The choices the filters offer.
	Catalog *store.Catalog
	Labels  []string

	// Columns are the tasks by status, for the board.
	Columns []boardColumn

	// Waiting are new tasks made here that wait for the project's home,
	// which couldn't be reached, and Home is that server.
	Waiting []waitingView
	Home    string
}

// boardColumn is a status and the listed tasks in it.
type boardColumn struct {
	Status db.Status
	Tasks  []issueRow
}

// JQLMode reports whether the page filters with a JQL query in place of the
// filter bar.
func (l taskList) JQLMode() bool { return l.Filters.Get("mode") == "jql" || l.Filters.Get("jql") != "" }

// Board reports whether the page shows the tasks as a board.
func (l taskList) Board() bool { return l.Filters.Get("view") == "board" }

// Show is which tasks the tabs select: open, done, or all. The board shows
// all of them unless asked otherwise, since its done columns are part of it.
func (l taskList) Show() string {
	switch show := l.Filters.Get("show"); show {
	case "open", "done", "all":
		return show
	default:
		if l.Board() {
			return "all"
		}

		return "open"
	}
}

// Link is the list's address with one filter changed, keeping the others.
func (l taskList) Link(key, value string) string {
	query := url.Values{}

	for k, v := range l.Filters {
		if k != "jql" && len(v) > 0 && v[0] != "" {
			query.Set(k, v[0])
		}
	}

	if value == "" {
		query.Del(key)
	} else {
		query.Set(key, value)
	}

	if len(query) == 0 {
		return "?"
	}

	return "?" + query.Encode()
}

// filterJQL turns the list's filters into a JQL query over a project's tasks.
func filterJQL(filters url.Values) string {
	var clauses []string

	switch (taskList{Filters: filters}).Show() {
	case "done":
		clauses = append(clauses, "statusCategory = Done")
	case "open":
		clauses = append(clauses, "statusCategory != Done")
	}

	switch assignee := filters.Get("assignee"); assignee {
	case "":
	case "me":
		clauses = append(clauses, "assignee = currentUser()")
	case "none":
		clauses = append(clauses, "assignee IS EMPTY")
	default:
		clauses = append(clauses, "assignee = "+jqlString(assignee))
	}

	for _, field := range []string{"type", "priority", "labels"} {
		if value := filters.Get(field); value != "" {
			clauses = append(clauses, field+" = "+jqlString(value))
		}
	}

	if search := strings.TrimSpace(filters.Get("q")); search != "" {
		clauses = append(clauses, "text ~ "+jqlString(search))
	}

	order := map[string]string{
		"created":  "created DESC",
		"priority": "priority DESC, updated DESC",
		"key":      "key ASC",
	}[filters.Get("sort")]
	if order == "" {
		order = "updated DESC"
	}

	return strings.TrimPrefix(strings.Join(clauses, " AND ")+" ORDER BY "+order, " ")
}

// jqlString quotes a value for JQL.
func jqlString(value string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(value) + `"`
}

func (w *Web) projectTasks(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	user := currentUser(ctx)

	row, ok := w.membership(rw, r)
	if !ok {
		return
	}

	page := taskList{
		Membership: row.Membership, Project: row.Project,
		Filters: r.URL.Query(),
		Catalog: w.Catalog,
	}

	waiting, err := w.Store.ProjectQueuedIssues(ctx, db.ProjectQueuedIssuesParams{ProjectID: row.Project.ID, PrincipalID: user.ID})
	if err != nil {
		w.serverError(rw, r, err)
		return
	}

	if len(waiting) > 0 {
		changes := make([]db.PendingChange, 0, len(waiting))
		authors := make(map[int64]string, len(waiting))

		for _, row := range waiting {
			changes = append(changes, row.PendingChange)
			authors[row.PendingChange.ID] = row.AuthorName
		}

		page.Home = homeHost(row.Project)
		page.Waiting = waitingViews(changes,
			func(c db.PendingChange) string { return authors[c.ID] },
			func(c db.PendingChange) bool { return c.PrincipalID != nil && *c.PrincipalID == user.ID })
	}

	issues, err := w.Store.VisibleIssues(ctx, db.VisibleIssuesParams{PrincipalID: user.ID, Key: &row.Membership.Key})
	if err != nil {
		w.serverError(rw, r, err)
		return
	}

	page.Total = len(issues)

	for _, i := range issues {
		if w.Catalog.StatusByID(i.Issue.StatusID).Category == store.CategoryDone {
			page.Done++
		} else {
			page.Open++
		}

		for _, label := range i.Issue.Labels {
			if !slices.Contains(page.Labels, label) {
				page.Labels = append(page.Labels, label)
			}
		}
	}

	slices.Sort(page.Labels)

	// The advanced box takes JQL as it is, and the filters stand in for it
	// otherwise, so the box shows the query the filters make.
	page.JQL = strings.TrimSpace(page.Filters.Get("jql"))
	if page.JQL == "" {
		page.JQL = filterJQL(page.Filters)
	}

	query, err := jira.ParseJQL(page.JQL)
	if err != nil {
		page.Problem = text.Capitalize(err.Error()) + "."
		w.render(rw, r, http.StatusOK, "project_tasks", "Tasks", page)

		return
	}

	for _, i := range jira.Filter(query, issues, w.Catalog, []string{user.Username}, w.Now()) {
		page.List = append(page.List, w.issueRow(i))
	}

	if page.Board() {
		for _, status := range w.Catalog.Statuses {
			column := boardColumn{Status: status}

			for _, item := range page.List {
				if item.Status == status.Name {
					column.Tasks = append(column.Tasks, item)
				}
			}

			page.Columns = append(page.Columns, column)
		}
	}

	w.render(rw, r, http.StatusOK, "project_tasks", "Tasks", page)
}

func (w *Web) projectMembers(rw http.ResponseWriter, r *http.Request) {
	row, ok := w.membership(rw, r)
	if !ok {
		return
	}

	members, err := w.Store.ListMembers(r.Context(), row.Project.ID)
	if err != nil {
		w.serverError(rw, r, err)
		return
	}

	page := projectPage{Membership: row.Membership, Project: row.Project, Members: members}

	if w.Federation != nil && page.Admin() {
		if page.Invites, err = w.Federation.SentInvites(r.Context(), row.Project.ID); err != nil {
			w.serverError(rw, r, err)
			return
		}
	}

	for _, m := range members {
		if m.Membership.Role == store.RoleAdmin && m.Principal.DisabledAt == nil {
			page.Admins++
		}
	}

	w.render(rw, r, http.StatusOK, "project_members", "Members", page)
}

func (w *Web) projectSettings(rw http.ResponseWriter, r *http.Request) {
	row, ok := w.membership(rw, r)
	if !ok {
		return
	}

	page := projectPage{Membership: row.Membership, Project: row.Project}

	if store.IsReplica(row.Project) {
		var err error
		if page.CanFork, err = w.Store.Forkable(r.Context(), row.Project); err != nil {
			w.serverError(rw, r, err)
			return
		}
	}

	if page.Admin() {
		var err error
		if page.MoveTargets, err = w.Federation.MoveTargets(r.Context(), row.Project); err != nil {
			w.serverError(rw, r, err)
			return
		}

		linked, err := w.Federation.HostLinked(r.Context())
		if err == nil && linked {
			page.HostURL = w.Federation.HostURL()
			page.HostName = strings.TrimPrefix(strings.TrimPrefix(page.HostURL, "https://"), "http://")
			page.Hosted, err = w.Federation.Hosted(r.Context(), row.Project)
		}

		if err != nil {
			w.serverError(rw, r, err)
			return
		}
	}

	w.render(rw, r, http.StatusOK, "project_settings", "Settings", page)
}

// dismissWaitingTask withdraws a new task that waits for the project's home,
// or clears one it never took. Only its author can.
func (w *Web) dismissWaitingTask(rw http.ResponseWriter, r *http.Request) {
	row, ok := w.membership(rw, r)
	if !ok {
		return
	}

	page := "/projects/" + row.Membership.Key + "/tasks"

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		w.notFound(rw, r)
		return
	}

	n, err := w.Store.DismissQueuedChange(r.Context(), db.DismissQueuedChangeParams{ID: id, PrincipalID: &currentUser(r.Context()).ID})
	if err != nil {
		w.serverError(rw, r, err)
		return
	}

	if n == 0 {
		w.redirectError(rw, r, page, "That task was already delivered or cleared.")
		return
	}

	w.redirect(rw, r, page, "Cleared the task. It won't reach the project's home.")
}

// moveTarget is the server the path names, among those the project can move
// to, for its administrators.
func (w *Web) moveTarget(rw http.ResponseWriter, r *http.Request) (db.Project, db.Membership, db.Peer, bool) {
	row, ok := w.adminMembership(rw, r)
	if !ok {
		return db.Project{}, db.Membership{}, db.Peer{}, false
	}

	id, err := strconv.ParseInt(r.PathValue("peer"), 10, 64)
	if err != nil {
		w.notFound(rw, r)
		return db.Project{}, db.Membership{}, db.Peer{}, false
	}

	targets, err := w.Federation.MoveTargets(r.Context(), row.Project)
	if err != nil {
		w.serverError(rw, r, err)
		return db.Project{}, db.Membership{}, db.Peer{}, false
	}

	for _, p := range targets {
		if p.ID == id {
			return row.Project, row.Membership, p, true
		}
	}

	w.notFound(rw, r)

	return db.Project{}, db.Membership{}, db.Peer{}, false
}

func (w *Web) confirmMove(rw http.ResponseWriter, r *http.Request) {
	project, membership, peer, ok := w.moveTarget(rw, r)
	if !ok {
		return
	}

	w.confirm(rw, r, "Move "+project.Name+" to "+peer.Host+"?", confirmPage{
		Detail: peer.Host + " becomes the project's home: it numbers new tasks, and its administrators manage the project's members and settings. " +
			"This server keeps a copy that follows it, like any other server with members. " +
			"Every server with a copy must have every change first. Moving it back takes " + peer.Host + "'s administrators.",
		Button: "Move to " + peer.Host,
		Cancel: "/projects/" + membership.Key + "/settings",
	})
}

func (w *Web) moveProject(rw http.ResponseWriter, r *http.Request) {
	project, membership, peer, ok := w.moveTarget(rw, r)
	if !ok {
		return
	}

	back := "/projects/" + membership.Key + "/settings"

	if err := w.Federation.MoveProject(r.Context(), project, peer.ID); err != nil {
		w.redirectError(rw, r, back, text.Capitalize(err.Error())+".")
		return
	}

	w.redirect(rw, r, back, project.Name+" moved to "+peer.Host+", and this server keeps a copy.")
}

func (w *Web) confirmKeepOther(rw http.ResponseWriter, r *http.Request) {
	row, ok := w.adminMembership(rw, r)
	if !ok || row.Project.SplitWith == nil {
		w.notFound(rw, r)
		return
	}

	other := serverName(*row.Project.SplitWith)

	w.confirm(rw, r, "Keep "+other+"'s version of "+row.Project.Name+"?", confirmPage{
		Detail: other + " is the project's home from now on, and this server downloads its version and follows it, as do the servers that followed this one. " +
			"This server's version, with the changes made here since the move, stays as a separate project here, named " +
			row.Project.Name + federation.SplitSuffix + ".",
		Button: "Keep " + other + "'s version",
		Cancel: "/projects/" + row.Membership.Key + "/settings",
	})
}

func (w *Web) keepOther(rw http.ResponseWriter, r *http.Request) {
	row, ok := w.adminMembership(rw, r)
	if !ok {
		return
	}

	back := "/projects/" + row.Membership.Key + "/settings"

	if err := w.Federation.KeepOtherVersion(r.Context(), row.Project); err != nil {
		w.redirectError(rw, r, back, text.Capitalize(err.Error())+".")
		return
	}

	w.redirect(rw, r, "/projects", "This server follows the project's home again. Its own version is "+row.Project.Name+federation.SplitSuffix+".")
}

func (w *Web) confirmFork(rw http.ResponseWriter, r *http.Request) {
	row, ok := w.membership(rw, r)
	if !ok {
		return
	}

	w.confirm(rw, r, "Make "+row.Project.Name+" a project of this server?", confirmPage{
		Detail: "This copy becomes a project of its own here, with the same tasks, numbers, comments, and history, and you become its administrator. " +
			"People on other servers aren't members of it; add them again to share it. " +
			"It doesn't follow " + homeHost(row.Project) + " anymore, even if that server comes back.",
		Button: "Make it this server's",
		Cancel: "/projects/" + row.Membership.Key + "/settings",
	})
}

func (w *Web) forkProject(rw http.ResponseWriter, r *http.Request) {
	row, ok := w.membership(rw, r)
	if !ok {
		return
	}

	back := "/projects/" + row.Membership.Key + "/settings"

	err := w.Store.ForkProject(r.Context(), row.Project.ID, currentUser(r.Context()).ID)
	if errors.Is(err, store.ErrNotForkable) {
		w.redirectError(rw, r, back, text.Capitalize(err.Error())+".")
		return
	}

	if err != nil {
		w.serverError(rw, r, err)
		return
	}

	w.redirect(rw, r, back, row.Project.Name+" is a project of this server now, and you're its administrator.")
}

// setHosting starts or stops a mirror of a project on a local server's
// public server.
func (w *Web) setHosting(rw http.ResponseWriter, r *http.Request) {
	row, ok := w.adminMembership(rw, r)
	if !ok {
		return
	}

	back := "/projects/" + row.Membership.Key + "/settings"
	host := w.Federation.HostURL()

	var err error

	switch r.PathValue("action") {
	case "start":
		err = w.Federation.HostProject(r.Context(), row.Project)
	case "stop":
		err = w.Federation.UnhostProject(r.Context(), row.Project)
	default:
		w.notFound(rw, r)
		return
	}

	if err != nil {
		w.redirectError(rw, r, back, text.Capitalize(err.Error())+".")
		return
	}

	if r.PathValue("action") == "start" {
		w.redirect(rw, r, back, host+" keeps a copy of "+row.Project.Name+" now, and gets its changes while this server runs.")
		return
	}

	w.redirect(rw, r, back, host+" stopped keeping a copy of "+row.Project.Name+".")
}

func (w *Web) changeKey(rw http.ResponseWriter, r *http.Request) {
	row, ok := w.membership(rw, r)
	if !ok {
		return
	}

	back := "/projects/" + row.Membership.Key + "/settings"

	key, err := store.NormalizeKey(r.PostFormValue("key"))
	if err == nil {
		err = w.Store.SetMemberKey(r.Context(), row.Project.ID, currentUser(r.Context()).ID, key)
	}

	if errors.Is(err, store.ErrInvalidKey) || errors.Is(err, store.ErrKeyTaken) {
		w.redirectError(rw, r, back, text.Capitalize(err.Error())+".")
		return
	}

	if err != nil {
		w.serverError(rw, r, err)
		return
	}

	w.redirect(rw, r, "/projects/"+key+"/settings", "Changed your key to "+key+". Its issue keys changed with it, such as "+key+"-1.")
}

func (w *Web) renameProject(rw http.ResponseWriter, r *http.Request) {
	row, ok := w.adminMembership(rw, r)
	if !ok {
		return
	}

	name := strings.TrimSpace(r.PostFormValue("name"))
	if name == "" {
		w.redirectError(rw, r, "/projects/"+row.Membership.Key+"/settings", "A project needs a name.")
		return
	}

	if err := w.Store.SetProjectName(r.Context(), row.Membership.ID, row.Project.ID, name); err != nil {
		if store.IsFederationError(err) {
			w.redirectError(rw, r, "/projects/"+row.Membership.Key+"/settings", text.Capitalize(err.Error())+".")
			return
		}

		w.serverError(rw, r, err)
		return
	}

	w.redirect(rw, r, "/projects/"+row.Membership.Key+"/settings", "Renamed the project.")
}

func (w *Web) addMember(rw http.ResponseWriter, r *http.Request) {
	row, ok := w.adminMembership(rw, r)
	if !ok {
		return
	}

	back := "/projects/" + row.Membership.Key + "/members"
	w.addMemberTo(rw, r, formPage{Action: back, Cancel: back, Project: row.Project})
}

// addMemberTo adds a user by username, for project and site administrators.
// The page's form says where the form posted and where to return.
func (w *Web) addMemberTo(rw http.ResponseWriter, r *http.Request, page formPage) {
	ctx := r.Context()
	username := strings.TrimSpace(r.PostFormValue("username"))
	project := page.Project
	back := page.Cancel
	page.Form = r.PostForm

	role := store.RoleMember
	if r.PostFormValue("role") == store.RoleAdmin {
		role = store.RoleAdmin
	}

	if strings.Contains(username, "@") {
		w.inviteRemote(rw, r, page, username, role)
		return
	}

	user, err := w.Store.GetPrincipalByUsername(ctx, username)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (user.Kind != "user" || user.PeerID != nil)) {
		w.renderMemberForm(rw, r, "There's no user named "+username+". Agents join with their owner.", page)
		return
	}

	if err != nil {
		w.serverError(rw, r, err)
		return
	}

	key, err := w.Store.AddMember(ctx, project.ID, user.ID, role)
	if errors.Is(err, store.ErrLastAdmin) {
		w.renderMemberForm(rw, r, lastAdmin(user.Username, project.Name), page)
		return
	}

	if store.IsFederationError(err) {
		w.renderMemberForm(rw, r, text.Capitalize(err.Error())+".", page)
		return
	}

	if err != nil {
		w.serverError(rw, r, err)
		return
	}

	w.redirect(rw, r, back, "Added "+user.Username+" as "+role+". They see the project as "+key+".")
}

func (w *Web) changeMember(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	me := currentUser(ctx)

	row, ok := w.membership(rw, r)
	if !ok {
		return
	}

	// Agents follow their owner's membership, so they aren't changed here.
	user, err := w.Store.GetPrincipalByUsername(ctx, r.PathValue("username"))
	if err != nil || user.Kind != "user" {
		w.notFound(rw, r)
		return
	}

	self := user.ID == me.ID
	back := "/projects/" + row.Membership.Key + "/members"

	// Anyone can leave; only administrators change other people.
	leaving := self && r.PathValue("action") == "remove"
	if row.Membership.Role != store.RoleAdmin && !leaving {
		w.notFound(rw, r)
		return
	}

	// A replica's members are managed on its home, except for leaving.
	if store.IsReplica(row.Project) && !leaving {
		w.notFound(rw, r)
		return
	}

	switch r.PathValue("action") {
	case "remove":
		if self {
			err = w.Store.LeaveProject(ctx, row.Project.ID, user.ID)
			back = "/projects"
		} else {
			err = w.Store.RemoveMember(ctx, row.Project.ID, user.ID)
		}
	case "role":
		role := store.RoleMember
		if r.PostFormValue("role") == store.RoleAdmin {
			role = store.RoleAdmin
		}

		err = w.Store.SetMemberRole(ctx, row.Project.ID, user.ID, role)
	default:
		w.notFound(rw, r)
		return
	}

	if errors.Is(err, store.ErrLastAdmin) {
		w.redirectError(rw, r, "/projects/"+row.Membership.Key+"/members", lastAdmin(user.Username, row.Project.Name))
		return
	}

	if err != nil {
		w.writeFailed(rw, r, "/projects/"+row.Membership.Key+"/members", err)
		return
	}

	if leaving {
		w.redirect(rw, r, back, "Left "+row.Project.Name+".")
		return
	}

	w.redirect(rw, r, back, "Saved the change to "+user.Username+".")
}

func (w *Web) deleteProject(rw http.ResponseWriter, r *http.Request) {
	row, ok := w.adminMembership(rw, r)
	if !ok {
		return
	}

	if !strings.EqualFold(strings.TrimSpace(r.PostFormValue("confirm")), row.Membership.Key) {
		w.redirectError(rw, r, "/projects/"+row.Membership.Key+"/settings", "Type the project's key to delete it.")
		return
	}

	if err := w.removeProject(r, row.Project); err != nil {
		w.serverError(rw, r, err)
		return
	}

	w.redirect(rw, r, "/projects", "Deleted "+row.Project.Name+".")
}

// removeProject deletes a project, telling the servers with a replica of it.
func (w *Web) removeProject(r *http.Request, project db.Project) error {
	if w.Federation != nil {
		return w.Federation.DeleteProject(r.Context(), project)
	}

	return w.Store.DeleteProject(r.Context(), project.ID)
}

// lastAdmin says why a project's last administrator can't leave or step down.
func lastAdmin(username, project string) string {
	return username + " is the only administrator of " + project +
		". Make someone else an administrator first, so the project isn't left with nobody to manage it."
}

// issueRow is an issue as a list shows it.
type issueRow struct {
	issueLink

	Type     string
	Priority string
	Assignee string
	Parent   string
	Labels   []string
	Updated  time.Time
}

func (w *Web) issueRow(i db.VisibleIssuesRow) issueRow {
	status := w.Catalog.StatusByID(i.Issue.StatusID)

	item := issueRow{
		Key:      fmt.Sprintf("%s-%d", i.ProjectKey, i.Issue.Number),
		Summary:  i.Issue.Summary,
		Status:   status.Name,
		Category: status.Category,
		Type:     w.Catalog.IssueTypeByID(i.Issue.TypeID).Name,
		Labels:   i.Issue.Labels,
		Updated:  i.Issue.UpdatedAt,
	}

	if p := w.Catalog.PriorityByID(i.Issue.PriorityID); p != nil {
		item.Priority = p.Name
	}

	if i.AssigneeName != nil {
		item.Assignee = *i.AssigneeName
	}

	if i.ParentNumber != nil {
		item.Parent = fmt.Sprintf("%s-%d", i.ProjectKey, *i.ParentNumber)
	}

	return item
}

// revokeInvite withdraws an invitation to someone on another server that
// they haven't answered.
func (w *Web) revokeInvite(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	row, ok := w.membership(rw, r)
	if !ok {
		return
	}

	page := projectPage{Membership: row.Membership, Project: row.Project}

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || w.Federation == nil || !page.Admin() {
		w.notFound(rw, r)
		return
	}

	err = w.Federation.RevokeInvite(ctx, *currentUser(ctx), row.Project.ID, id)
	if errors.Is(err, pgx.ErrNoRows) {
		w.notFound(rw, r)
		return
	}

	if err != nil {
		w.serverError(rw, r, err)
		return
	}

	w.redirect(rw, r, "/projects/"+row.Membership.Key+"/members", "Withdrew the invitation.")
}
