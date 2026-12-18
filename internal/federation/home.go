package federation

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/leightweight/orca-tasks/internal/store"
	"github.com/leightweight/orca-tasks/internal/store/db"
)

// maxEntries is the most log entries one answer or delivery carries. A
// replica further behind fetches the rest.
const maxEntries = 200

// newID makes an activity's ID, unique to this server.
func (f *Federation) newID() string {
	return f.base() + "/federation/activities/" + rand.Text()
}

// localProject is the ID of a project this server is the home of, from its
// actor URL.
func (f *Federation) localProject(ctx context.Context, actor string) (db.Project, error) {
	rest, ok := strings.CutPrefix(actor, f.base()+"/federation/projects/")
	if !ok {
		return db.Project{}, errNotFound
	}

	id, err := strconv.ParseInt(rest, 10, 64)
	if err != nil {
		return db.Project{}, errNotFound
	}

	project, err := f.Store.GetProject(ctx, id)
	if err != nil {
		return db.Project{}, err
	}

	if project.HomePeerID != nil {
		return db.Project{}, errNotFound
	}

	return project, nil
}

// Invite asks a user on another server to join a project. The membership
// starts when they accept.
func (f *Federation) Invite(ctx context.Context, project db.Project, inviter db.Principal, address, role string) (db.Principal, error) {
	if store.IsReplica(project) {
		return db.Principal{}, store.ErrReplica
	}

	if role != store.RoleMember && role != store.RoleAdmin {
		return db.Principal{}, fmt.Errorf("unknown role %q", role)
	}

	invitee, peer, err := f.FindRemoteUser(ctx, address)
	if err != nil {
		return db.Principal{}, err
	}

	if m, err := f.Store.GetMembership(ctx, db.GetMembershipParams{ProjectID: project.ID, PrincipalID: invitee.ID}); err == nil && m.RemovedAt == nil {
		return db.Principal{}, fmt.Errorf("%s is already a member", invitee.Username)
	}

	invite, err := f.Store.InsertInvite(ctx, db.InsertInviteParams{
		Direction:   "sent",
		ActivityID:  f.newID(),
		PeerID:      peer.ID,
		PrincipalID: invitee.ID,
		ProjectID:   &project.ID,
		ProjectUrl:  f.ProjectActor(project.ID),
		ProjectKey:  project.Key,
		ProjectName: project.Name,
		Inviter:     inviter.DisplayName,
		Role:        role,
	})
	if err != nil {
		return db.Principal{}, err
	}

	object, err := json.Marshal(f.ActorURL(invitee))
	if err != nil {
		return db.Principal{}, err
	}

	activity := Activity{
		Context: activityStreams,
		ID:      invite.ActivityID,
		Type:    "Invite",
		Actor:   f.UserActor(inviter.Username),
		Target:  invite.ProjectUrl,
		Object:  object,
		Project: &ProjectDoc{Type: "TicketTracker", ID: invite.ProjectUrl, Key: project.Key, Name: project.Name},
		Inviter: f.personOf(inviter),
		Role:    role,
	}

	if err := f.Do(ctx, http.MethodPost, peer.BaseUrl+"/federation/inbox", activity, nil); err != nil {
		return db.Principal{}, fmt.Errorf("sending the invitation to %s: %w", peer.Host, err)
	}

	return invitee, nil
}

// declineInvite is a remote user declining an invitation, which the project
// stops listing as waiting.
func (f *Federation) declineInvite(ctx context.Context, peer db.Peer, a Activity) (int, any, error) {
	var inviteID string
	if err := json.Unmarshal(a.Object, &inviteID); err != nil {
		return 0, nil, badRequest("a Reject names the invitation it declines")
	}

	invite, err := f.Store.GetInviteByActivity(ctx, inviteID)
	if errors.Is(err, pgx.ErrNoRows) {
		return http.StatusAccepted, nil, nil
	}

	if err != nil {
		return 0, nil, err
	}

	if invite.Direction != "sent" || invite.PeerID != peer.ID {
		return 0, nil, errNotFound
	}

	invitee, err := f.Store.GetPrincipal(ctx, invite.PrincipalID)
	if err != nil {
		return 0, nil, err
	}

	if invitee.ActorUrl == nil || *invitee.ActorUrl != a.Actor {
		return 0, nil, forbidden("only the invited user can decline an invitation")
	}

	if err := f.Store.DeclineSentInvite(ctx, invite.ID); err != nil {
		return 0, nil, err
	}

	return http.StatusAccepted, nil, nil
}

// RevokeInvite withdraws one of a project's invitations nobody has answered,
// and tells the invited server, so it stops offering it. If that server
// can't be reached, it learns when the invitation is accepted.
func (f *Federation) RevokeInvite(ctx context.Context, revoker db.Principal, projectID, inviteID int64) error {
	invite, err := f.Store.RevokeSentInvite(ctx, db.RevokeSentInviteParams{ID: inviteID, ProjectID: &projectID})
	if err != nil {
		return err
	}

	peer, err := f.Store.GetPeer(ctx, invite.PeerID)
	if err != nil || peer.RemovedAt != nil {
		return err
	}

	object, err := json.Marshal(invite.ActivityID)
	if err != nil {
		return err
	}

	undo := Activity{Context: activityStreams, ID: f.newID(), Type: "Undo", Actor: f.UserActor(revoker.Username), Target: invite.ProjectUrl, Object: object}

	if err := f.Do(ctx, http.MethodPost, peer.BaseUrl+"/federation/inbox", undo, nil); err != nil {
		f.Log.Warn("telling a server an invitation was withdrawn", "peer", peer.Host, "error", err)
	}

	return nil
}

// SentInvites lists a project's invitations nobody has answered.
func (f *Federation) SentInvites(ctx context.Context, projectID int64) ([]db.SentInvitesRow, error) {
	return f.Store.SentInvites(ctx, &projectID)
}

// acceptInvite is a remote user accepting an invitation: they become a
// member, and their server starts following the project.
func (f *Federation) acceptInvite(ctx context.Context, peer db.Peer, a Activity) (int, any, error) {
	var inviteID string
	if err := json.Unmarshal(a.Object, &inviteID); err != nil {
		return 0, nil, badRequest("an Accept names the activity it accepts")
	}

	invite, err := f.Store.GetInviteByActivity(ctx, inviteID)
	if errors.Is(err, pgx.ErrNoRows) && under(inviteID, f.base()) {
		return 0, nil, errWithdrawn
	}

	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (invite.Direction != "sent" || invite.PeerID != peer.ID)) {
		return 0, nil, errNotFound
	}

	if err != nil {
		return 0, nil, err
	}

	invitee, err := f.Store.GetPrincipal(ctx, invite.PrincipalID)
	if err != nil {
		return 0, nil, err
	}

	if invitee.ActorUrl == nil || *invitee.ActorUrl != a.Actor {
		return 0, nil, forbidden("only the invited user can accept an invitation")
	}

	if invite.AnsweredAt != nil {
		return http.StatusOK, Answer{Type: "Accept", Object: a.ID, Result: invite.ProjectUrl}, nil
	}

	// The member comes first, so a failure leaves nothing following the
	// project for them and the invitation unanswered, for the replica to send
	// again. The replica downloads the project afterwards, so its snapshot has
	// the new member.
	if _, err := f.Store.AddMember(ctx, *invite.ProjectID, invitee.ID, invite.Role); err != nil {
		return 0, nil, err
	}

	err = f.Store.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		if err := q.AddFollower(ctx, db.AddFollowerParams{ProjectID: *invite.ProjectID, PeerID: peer.ID}); err != nil {
			return err
		}

		_, err := q.AnswerInvite(ctx, invite.ID)

		return err
	})
	if err != nil {
		return 0, nil, err
	}

	return http.StatusOK, Answer{Type: "Accept", Object: a.ID, Result: invite.ProjectUrl}, nil
}

// snapshot answers a follower with the whole project.
func (f *Federation) snapshot(r *http.Request, peer db.Peer, _ []byte) (int, any, error) {
	ctx := r.Context()

	project, err := f.followedProject(ctx, peer, r.PathValue("id"))
	if err != nil {
		return 0, nil, err
	}

	// The other home of a split project downloading it is settling the
	// split in this server's favor.
	if project.SplitPeerID != nil && *project.SplitPeerID == peer.ID {
		if err := f.Store.ClearProjectSplit(ctx, project.ID); err != nil {
			return 0, nil, err
		}
	}

	var snap Snapshot

	// Repeatable read gives one consistent picture of the project at the
	// sequence number it reports.
	err = pgx.BeginTxFunc(ctx, f.Store.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		q := f.Store.WithTx(tx)

		current, err := q.GetProject(ctx, project.ID)
		if err != nil {
			return err
		}

		snap, err = f.buildSnapshot(ctx, q, current)

		return err
	})
	if err != nil {
		return 0, nil, err
	}

	return http.StatusOK, snap, nil
}

func (f *Federation) buildSnapshot(ctx context.Context, q *db.Queries, project db.Project) (Snapshot, error) {
	snap := Snapshot{
		Project:     ProjectDoc{Type: "TicketTracker", ID: f.ProjectActor(project.ID), Key: project.Key, Name: project.Name, Seq: project.LogSeq},
		Members:     []Member{},
		Issues:      []Ticket{},
		Comments:    []Note{},
		History:     []History{},
		Attachments: []Document{},
		Shares:      []ShareDoc{},
	}

	p := f.people(q)

	memberships, err := q.ProjectMemberships(ctx, project.ID)
	if err != nil {
		return snap, err
	}

	if err := p.load(ctx, memberships...); err != nil {
		return snap, err
	}

	for _, id := range memberships {
		person, err := p.person(ctx, &id)
		if err != nil || person == nil {
			return snap, err
		}

		row := p.cache[id]
		snap.Members = append(snap.Members, Member{Person: *person, Role: row.Role, Removed: row.Removed})
	}

	issues, err := q.SnapshotIssues(ctx, project.ID)
	if err != nil {
		return snap, err
	}

	for _, row := range issues {
		i := row.Issue

		t, err := f.ticket(ctx, p, &store.IssueState{
			Number: i.Number, Summary: i.Summary, Description: i.Description, StatusID: i.StatusID, TypeID: i.TypeID,
			PriorityID: i.PriorityID, Reporter: i.ReporterID, Assignee: i.AssigneeID, Parent: row.ParentNumber,
			Labels: i.Labels, Created: i.CreatedAt, Updated: i.UpdatedAt,
		})
		if err != nil {
			return snap, err
		}

		snap.Issues = append(snap.Issues, *t)
	}

	comments, err := q.SnapshotComments(ctx, project.ID)
	if err != nil {
		return snap, err
	}

	for _, row := range comments {
		c := row.Comment

		author, err := p.person(ctx, c.AuthorID)
		if err != nil {
			return snap, err
		}

		note := Note{
			Type: "Note", ID: f.commentURL(c.ID, c.ObjectUrl), Number: row.IssueNumber, Author: author,
			Guest: guestName(c.GuestName, row.ShareName), Content: c.Body, Published: c.CreatedAt,
		}

		if c.ShareID != nil {
			note.Share = f.shareURL(*c.ShareID, row.ShareObjectUrl)
		}

		snap.Comments = append(snap.Comments, note)
	}

	history, err := q.SnapshotHistory(ctx, project.ID)
	if err != nil {
		return snap, err
	}

	for _, row := range history {
		h := row.IssueHistory

		actor, err := p.person(ctx, h.ActorID)
		if err != nil {
			return snap, err
		}

		e := f.qualifyAssignee(store.HistoryEntry{Field: h.Field, Old: h.OldValue, New: h.NewValue})
		snap.History = append(snap.History, History{
			Number: row.IssueNumber, Actor: actor, Guest: guestName(h.GuestName, row.ShareName),
			Field: e.Field, Old: e.Old, New: e.New, Published: h.CreatedAt,
		})
	}

	attachments, err := q.SnapshotAttachments(ctx, project.ID)
	if err != nil {
		return snap, err
	}

	for _, row := range attachments {
		a := row.Attachment

		uploader, err := p.person(ctx, &a.UploaderID)
		if err != nil {
			return snap, err
		}

		snap.Attachments = append(snap.Attachments, Document{
			Type: "Document", ID: f.attachmentURL(a.ID, a.ObjectUrl), Number: row.IssueNumber, Uploader: uploader,
			Name: a.Filename, MediaType: a.MimeType, Size: a.Size, SHA256: a.Sha256, Published: a.CreatedAt,
		})
	}

	shares, err := q.SnapshotShares(ctx, project.ID)
	if err != nil {
		return snap, err
	}

	for _, row := range shares {
		sh := row.Share

		d, err := f.shareDoc(ctx, p, row.IssueNumber, &store.ShareState{
			ID: sh.ID, Creator: sh.CreatorID, Name: sh.Name, Generation: sh.Generation,
			Created: sh.CreatedAt, Expires: sh.ExpiresAt, Revoked: sh.RevokedAt,
		}, sh.ObjectUrl)
		if err != nil {
			return snap, err
		}

		snap.Shares = append(snap.Shares, *d)
	}
	return snap, nil
}

func guestName(remote, share *string) string {
	if remote != nil {
		return *remote
	}

	if share != nil {
		return *share
	}

	return ""
}

// followedProject is a local project a peer follows, by ID.
func (f *Federation) followedProject(ctx context.Context, peer db.Peer, rawID string) (db.Project, error) {
	id, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil {
		return db.Project{}, errNotFound
	}

	project, err := f.localProject(ctx, f.ProjectActor(id))
	if err != nil {
		return db.Project{}, err
	}

	following, err := f.Store.IsFollower(ctx, db.IsFollowerParams{ProjectID: project.ID, PeerID: peer.ID})
	if err != nil {
		return db.Project{}, err
	}

	if !following {
		return db.Project{}, errNotFound
	}

	return project, nil
}

// log answers a follower with the log after a sequence number.
func (f *Federation) log(r *http.Request, peer db.Peer, _ []byte) (int, any, error) {
	ctx := r.Context()

	project, err := f.followedProject(ctx, peer, r.PathValue("id"))
	if err != nil {
		return 0, nil, err
	}

	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)

	entries, err := f.entries(ctx, f.Store.Queries, project.ID, after)
	if err != nil {
		return 0, nil, err
	}

	return http.StatusOK, Activity{Context: activityStreams, Type: "OrderedCollectionPage", Target: f.ProjectActor(project.ID), Entries: entries}, nil
}

// member is the membership a remote actor acts through in a project. An
// agent gets its owner's memberships the first time it acts.
func (f *Federation) member(ctx context.Context, peer db.Peer, project db.Project, actor string) (db.Principal, db.Membership, error) {
	p, err := f.remotePrincipal(ctx, peer, actor)
	if err != nil {
		return db.Principal{}, db.Membership{}, forbidden("unknown actor")
	}

	return f.activeMembership(ctx, project, p)
}

// knownMember is member for an actor this server already knows, without
// fetching anything from the actor's server.
func (f *Federation) knownMember(ctx context.Context, peer db.Peer, project db.Project, actor string) (db.Principal, db.Membership, error) {
	p, err := f.Store.GetPrincipalByActor(ctx, &actor)
	if err != nil || p.PeerID == nil || *p.PeerID != peer.ID {
		return db.Principal{}, db.Membership{}, forbidden("unknown actor")
	}

	return f.activeMembership(ctx, project, p)
}

// activeMembership is a principal's active membership in a project, making
// an agent's from its owner's the first time.
func (f *Federation) activeMembership(ctx context.Context, project db.Project, p db.Principal) (db.Principal, db.Membership, error) {
	if p.OwnerID != nil {
		if err := f.Store.SyncAgentMemberships(ctx, db.SyncAgentMembershipsParams{UserID: *p.OwnerID, ProjectID: &project.ID}); err != nil {
			return db.Principal{}, db.Membership{}, err
		}
	}

	m, err := f.Store.GetMembership(ctx, db.GetMembershipParams{ProjectID: project.ID, PrincipalID: p.ID})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && m.RemovedAt != nil) || p.DisabledAt != nil {
		return db.Principal{}, db.Membership{}, forbidden("that actor isn't a member of the project")
	}

	return p, m, err
}

// change applies a write from a replica's member: creating an issue,
// editing one, commenting, or deleting one.
func (f *Federation) change(ctx context.Context, peer db.Peer, a Activity) (int, any, error) {
	project, err := f.localProject(ctx, a.Target)
	if err != nil {
		return 0, nil, err
	}

	ctx = store.WithOrigin(ctx, a.ID)
	answer := Answer{Type: "Accept", Object: a.ID}

	// A replica sends a waiting change again if it never heard the answer,
	// and the home already has it.
	applied, err := f.Store.LoggedOrigin(ctx, db.LoggedOriginParams{ProjectID: project.ID, Origin: &a.ID})
	if err != nil {
		return 0, nil, err
	}

	switch {
	case applied:
		// The answer's entries include it.
	// A guest has no actor, so the server they used sends their comment.
	case a.Type == "Create" && a.Actor == peer.BaseUrl+"/federation/actor":
		err = f.guestComment(ctx, peer, project, a)
	default:
		var (
			principal  db.Principal
			membership db.Membership
		)

		principal, membership, err = f.member(ctx, peer, project, a.Actor)
		if err != nil {
			return 0, nil, err
		}

		switch {
		case a.Type == "Offer":
			answer.Result, err = f.offer(ctx, project, membership, a)
		case a.Type == "Create" && objectType(a) == "Share":
			answer.Result, err = f.createShare(ctx, project, membership, a)
		case a.Type == "Update" && objectType(a) == "Share":
			err = f.changeShare(ctx, project, principal, membership, a)
		case a.Type == "Update":
			err = f.update(ctx, peer, project, membership, a)
		case a.Type == "Create":
			err = f.comment(ctx, project, membership, a)
		case a.Type == "Delete":
			err = f.deleteIssue(ctx, project, principal, a)
		case a.Type == "Remove":
			err = f.removeAttachment(ctx, project, principal, membership, a)
		case a.Type == "Leave":
			err = f.Store.RemoveMember(ctx, project.ID, principal.ID)
		}
	}

	if err != nil {
		var ce *clientError
		if errors.As(err, &ce) || errors.Is(err, pgx.ErrNoRows) {
			return 0, nil, err
		}

		code, ok := rejection(err)
		if !ok {
			return 0, nil, err
		}

		answer = Answer{Type: "Reject", Object: a.ID, Reason: err.Error(), Code: code}
	}

	answer.Entries, err = f.entries(ctx, f.Store.Queries, project.ID, a.Since)
	if err != nil {
		return 0, nil, err
	}

	return http.StatusOK, answer, nil
}

// rejection is the code for an error the replica's member caused, which the
// home answers with a Reject rather than a failure.
func rejection(err error) (string, bool) {
	var unknown *store.UnknownError

	var refused *refusal

	switch {
	case errors.Is(err, store.ErrStale):
		return codeStale, true
	case errors.Is(err, store.ErrParentCycle):
		return codeCycle, true
	case errors.Is(err, store.ErrNotReporter):
		return codeReporter, true
	case errors.Is(err, store.ErrHasChildren):
		return codeChildren, true
	case errors.Is(err, store.ErrLastAdmin):
		return codeLastAdmin, true
	case errors.As(err, &unknown), errors.As(err, &refused):
		return "", true
	}

	return "", false
}

// issueByNumber is an issue in a project this server is the home of.
func (f *Federation) issueByNumber(ctx context.Context, project db.Project, number int32) (db.Issue, error) {
	issue, err := f.Store.GetIssueByNumber(ctx, db.GetIssueByNumberParams{ProjectID: project.ID, Number: number})
	if errors.Is(err, pgx.ErrNoRows) {
		return issue, refuse("the project has no issue %d", number)
	}

	return issue, err
}

// assignee is the person to assign, from their actor URL.
func (f *Federation) assignee(ctx context.Context, project db.Project, actor string) (*store.Person, error) {
	p, err := f.principalForActor(ctx, actor)
	if err != nil {
		return nil, refuse("%s can't be assigned in this project", actor)
	}

	m, err := f.Store.GetMembership(ctx, db.GetMembershipParams{ProjectID: project.ID, PrincipalID: p.ID})
	if err != nil || m.RemovedAt != nil || p.Kind != "user" {
		return nil, refuse("%s can't be assigned in this project", p.Username)
	}

	return &store.Person{MembershipID: m.ID, Username: p.Username}, nil
}

// principalForActor is the principal for an actor URL this server already
// knows: one of its own users, or a remote one.
func (f *Federation) principalForActor(ctx context.Context, actor string) (db.Principal, error) {
	if username, ok := strings.CutPrefix(actor, f.base()+"/federation/users/"); ok {
		return f.Store.GetPrincipalByUsername(ctx, username)
	}

	return f.Store.GetPrincipalByActor(ctx, &actor)
}

// parent is the parent to set, from its number.
func (f *Federation) parent(ctx context.Context, project db.Project, number *int32) (*store.Parent, error) {
	if number == nil {
		return nil, nil
	}

	issue, err := f.issueByNumber(ctx, project, *number)
	if err != nil {
		return nil, err
	}

	return &store.Parent{ID: issue.ID, Number: issue.Number}, nil
}

func (f *Federation) offer(ctx context.Context, project db.Project, membership db.Membership, a Activity) (string, error) {
	var t Ticket
	if err := json.Unmarshal(a.Object, &t); err != nil {
		return "", badRequest("an Offer carries a Ticket")
	}

	n := store.NewIssue{
		ProjectID: project.ID, Summary: t.Summary, Description: t.Content, StatusID: t.StatusID, TypeID: t.TypeID,
		PriorityID: t.PriorityID, Reporter: membership.ID, Labels: t.Labels,
	}

	if strings.TrimSpace(n.Summary) == "" {
		return "", refuse("an issue needs a summary")
	}

	if err := f.validate(&t.StatusID, &t.TypeID, t.PriorityID); err != nil {
		return "", err
	}

	var err error

	if t.Assignee != nil {
		if n.Assignee, err = f.assignee(ctx, project, t.Assignee.ID); err != nil {
			return "", err
		}
	}

	if n.Parent, err = f.parent(ctx, project, t.Parent); err != nil {
		return "", err
	}

	issue, err := f.Store.CreateIssue(ctx, n)
	if err != nil {
		return "", err
	}

	return strconv.Itoa(int(issue.Number)), nil
}

func (f *Federation) update(ctx context.Context, peer db.Peer, project db.Project, membership db.Membership, a Activity) error {
	var e Edit
	if err := json.Unmarshal(a.Object, &e); err != nil {
		return badRequest("an Update carries an Edit")
	}

	issue, err := f.issueByNumber(ctx, project, e.Number)
	if err != nil {
		return err
	}

	change := store.IssueChange{
		Summary: e.Summary, ExpectSummary: e.OldSummary, Description: e.Content, ExpectDescription: e.OldContent,
		StatusID: e.StatusID, TypeID: e.TypeID, SetPriority: e.SetPriority, PriorityID: e.PriorityID,
		SetAssignee: e.SetAssignee, SetParent: e.SetParent, AddLabels: e.AddLabels, RemoveLabels: e.RemoveLabels,
	}

	if e.SetAssignee && e.Assignee != "" {
		if change.Assignee, err = f.assignee(ctx, project, e.Assignee); err != nil {
			return err
		}
	}

	if e.SetParent {
		if change.Parent, err = f.parent(ctx, project, e.Parent); err != nil {
			return err
		}
	}

	if err := f.validate(change.StatusID, change.TypeID, change.PriorityID); err != nil {
		return err
	}

	// The comment saves with the edit, under its URL on the replica, which
	// must be the replica's. One the home already has is a retry.
	if strings.TrimSpace(e.Comment) != "" {
		if !under(e.CommentID, peer.BaseUrl) {
			return badRequest("a comment's ID must be on the server that sends it")
		}

		if _, err := f.Store.GetCommentByObjectURL(ctx, &e.CommentID); errors.Is(err, pgx.ErrNoRows) {
			change.Comment, change.CommentObjectURL = e.Comment, &e.CommentID
		} else if err != nil {
			return err
		}
	}

	return f.Store.UpdateIssue(ctx, f.Catalog, membership.ID, issue.ID, change)
}

// validate checks the catalog IDs a change sets, since another server sent
// them.
func (f *Federation) validate(status, issueType, priority *int32) error {
	if status != nil {
		if _, err := f.Catalog.Status(strconv.Itoa(int(*status))); err != nil {
			return err
		}
	}

	if issueType != nil {
		if _, err := f.Catalog.IssueType(strconv.Itoa(int(*issueType))); err != nil {
			return err
		}
	}

	if priority != nil {
		if _, err := f.Catalog.Priority(strconv.Itoa(int(*priority))); err != nil {
			return err
		}
	}

	return nil
}

func (f *Federation) comment(ctx context.Context, project db.Project, membership db.Membership, a Activity) error {
	var n Note
	if err := json.Unmarshal(a.Object, &n); err != nil || n.ID == "" {
		return badRequest("a Create carries a Note with an ID")
	}

	if strings.TrimSpace(n.Content) == "" {
		return badRequest("a comment needs a body")
	}

	// The Note is the replica's, so its URL must be on the replica's server.
	if base, _, ok := strings.Cut(a.Actor, "/federation/users/"); !ok || !under(n.ID, base) {
		return badRequest("a Note's ID must be on its author's server")
	}

	if _, err := f.Store.GetCommentByObjectURL(ctx, &n.ID); err == nil {
		return nil
	}

	issue, err := f.issueByNumber(ctx, project, n.Number)
	if err != nil {
		return err
	}

	_, err = f.Store.AddRemoteComment(ctx, membership.ID, issue, n.Content, &n.ID)

	return err
}

func (f *Federation) deleteIssue(ctx context.Context, project db.Project, principal db.Principal, a Activity) error {
	var number int32
	if err := json.Unmarshal(a.Object, &number); err != nil {
		return badRequest("a Delete names the issue's number")
	}

	issue, err := f.issueByNumber(ctx, project, number)
	if err != nil {
		return err
	}

	return f.Store.DeleteIssue(ctx, principal.ID, issue.ID)
}

// under is whether a URL belongs to the server whose base URL is base. A
// local server's base URL is under its public server's, so the public
// server can speak for the local servers connected to it, and a local server
// can't speak for the public server.
func under(target, base string) bool {
	return strings.HasPrefix(target, base+"/")
}

// notifyDeleted tells a deleted project's replicas, which keep their copies
// read-only. It is best effort: a replica that misses it keeps following a
// project that no longer answers.
func (f *Federation) notifyDeleted(ctx context.Context, project db.Project, followers []db.Peer) {
	for _, peer := range followers {
		object, _ := json.Marshal(f.ProjectActor(project.ID))
		activity := Activity{Context: activityStreams, ID: f.newID(), Type: "Delete", Actor: f.ServerActor(), Target: f.ProjectActor(project.ID), Object: object}

		if err := f.Do(ctx, http.MethodPost, peer.BaseUrl+"/federation/inbox", activity, nil); err != nil {
			f.Log.Warn("telling a replica its project was deleted", "peer", peer.Host, "project", project.ID, "error", err)
		}
	}
}

// DeleteProject deletes a project and tells its replicas. On a replica it
// deletes the local copy only.
func (f *Federation) DeleteProject(ctx context.Context, project db.Project) error {
	followers, err := f.Store.ProjectFollowers(ctx, project.ID)
	if err != nil {
		return err
	}

	if err := f.Store.DeleteProject(ctx, project.ID); err != nil {
		return err
	}

	if !store.IsReplica(project) && len(followers) > 0 {
		go f.notifyDeleted(context.WithoutCancel(ctx), project, followers)
	}

	return nil
}

// refusal is a change the home turns down because of what it asks for, such
// as an issue that doesn't exist.
type refusal struct{ message string }

func (r *refusal) Error() string { return r.message }

func refuse(format string, args ...any) error {
	return &refusal{fmt.Sprintf(format, args...)}
}
