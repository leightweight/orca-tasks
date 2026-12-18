package federation

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/leightweight/orca-tasks/internal/store"
	"github.com/leightweight/orca-tasks/internal/store/db"
)

// receiveInvite records an invitation for one of this server's users, to
// answer on their Projects page.
func (f *Federation) receiveInvite(ctx context.Context, peer db.Peer, a Activity) (int, any, error) {
	var invitee string
	if err := json.Unmarshal(a.Object, &invitee); err != nil || a.Project == nil || a.Inviter == nil {
		return 0, nil, badRequest("an Invite names the invitee, the project, and the inviter")
	}

	if !strings.HasPrefix(a.Target, peer.BaseUrl+"/") || a.Project.ID != a.Target {
		return 0, nil, badRequest("an Invite's project must be on the inviting server")
	}

	username, ok := strings.CutPrefix(invitee, f.base()+"/federation/users/")
	if !ok {
		return 0, nil, errNotFound
	}

	user, err := f.Store.GetPrincipalByUsername(ctx, username)
	if err != nil || user.PeerID != nil || user.OwnerID != nil {
		return 0, nil, errNotFound
	}

	if _, err := f.Store.InsertInvite(ctx, db.InsertInviteParams{
		Direction:   "received",
		ActivityID:  a.ID,
		PeerID:      peer.ID,
		PrincipalID: user.ID,
		ProjectUrl:  a.Target,
		ProjectKey:  a.Project.Key,
		ProjectName: a.Project.Name,
		Inviter:     RemoteUsername(a.Inviter.Username, a.Inviter.Host),
		Role:        a.Role,
	}); err != nil {
		return 0, nil, err
	}

	return http.StatusAccepted, nil, nil
}

// receiveUndo is a home withdrawing an invitation it sent. One its invitee
// already answered stays.
func (f *Federation) receiveUndo(ctx context.Context, peer db.Peer, a Activity) (int, any, error) {
	var inviteID string
	if err := json.Unmarshal(a.Object, &inviteID); err != nil {
		return 0, nil, badRequest("an Undo names the invitation it withdraws")
	}

	if err := f.Store.DropReceivedInvite(ctx, db.DropReceivedInviteParams{ActivityID: inviteID, PeerID: peer.ID}); err != nil {
		return 0, nil, err
	}

	return http.StatusAccepted, nil, nil
}

// ErrInviteWithdrawn is accepting an invitation its home withdrew.
var ErrInviteWithdrawn = errors.New("the project's administrators withdrew the invitation")

// ReceivedInvites lists a user's unanswered invitations from other servers.
func (f *Federation) ReceivedInvites(ctx context.Context, userID int64) ([]db.FederationInvite, error) {
	return f.Store.ReceivedInvites(ctx, userID)
}

// AnswerInvite accepts or declines an invitation a user received. Accepting
// tells the home, and starts a replica if this server doesn't have one yet.
// It returns the replica.
func (f *Federation) AnswerInvite(ctx context.Context, user db.Principal, inviteID int64, accept bool) (db.Project, error) {
	invite, err := f.Store.GetInvite(ctx, inviteID)
	if err != nil || invite.PrincipalID != user.ID || invite.Direction != "received" || invite.AnsweredAt != nil {
		return db.Project{}, pgx.ErrNoRows
	}

	peer, err := f.Store.GetPeer(ctx, invite.PeerID)
	if err != nil {
		return db.Project{}, err
	}

	if peer.RemovedAt != nil {
		return db.Project{}, fmt.Errorf("%s is no longer an approved server", peer.Host)
	}

	if n, err := f.Store.AnswerInvite(ctx, invite.ID); err != nil || n == 0 {
		return db.Project{}, cmpErr(err, pgx.ErrNoRows)
	}

	object, _ := json.Marshal(invite.ActivityID)

	// Declining tells the home, so it stops listing the invitation as
	// waiting. If the home can't be reached, the invitation stays declined
	// here, and its administrators can withdraw it.
	if !accept {
		reject := Activity{Context: activityStreams, ID: f.newID(), Type: "Reject", Actor: f.UserActor(user.Username), Target: invite.ProjectUrl, Object: object}
		if err := f.Do(ctx, http.MethodPost, peer.BaseUrl+"/federation/inbox", reject, nil); err != nil {
			f.Log.Warn("telling a server an invitation was declined", "peer", peer.Host, "error", err)
		}

		return db.Project{}, nil
	}

	activity := Activity{Context: activityStreams, ID: f.newID(), Type: "Accept", Actor: f.UserActor(user.Username), Target: invite.ProjectUrl, Object: object}

	if err := f.Do(ctx, http.MethodPost, peer.BaseUrl+"/federation/inbox", activity, nil); err != nil {
		if remote := (*RemoteError)(nil); errors.As(err, &remote) && remote.Status == http.StatusGone {
			_ = f.Store.DeleteInvite(ctx, invite.ID)
			return db.Project{}, ErrInviteWithdrawn
		}

		// The invitation can be answered again once the home is reachable.
		_ = f.Store.ReopenInvite(ctx, invite.ID)
		return db.Project{}, fmt.Errorf("telling %s: %w", peer.Host, err)
	}

	project, err := f.Store.GetProjectByHomeURL(ctx, &invite.ProjectUrl)

	// A copy that stopped following, because its member was removed, missed
	// what changed since, so a fresh one replaces it. The old one steps aside
	// until the new one has downloaded, and comes back if it can't.
	var stale *db.Project

	if err == nil && project.DetachedAt != nil {
		aside := invite.ProjectUrl + "#replaced-" + newToken()
		if err = f.Store.SetReplicaHomeURL(ctx, db.SetReplicaHomeURLParams{ID: project.ID, HomeUrl: &aside}); err == nil {
			old := project
			stale, err = &old, pgx.ErrNoRows
		}
	}

	if errors.Is(err, pgx.ErrNoRows) {
		project, err = f.startReplica(ctx, peer, invite.ProjectUrl)
	}

	if err == nil {
		err = f.catchUp(ctx, project.ID)
	}

	// The home has the membership already, and answers a second Accept the
	// same way, so joining again retries the download.
	if err != nil {
		if stale != nil {
			f.restoreCopy(ctx, *stale, project, invite.ProjectUrl)
		}

		_ = f.Store.ReopenInvite(ctx, invite.ID)

		return db.Project{}, err
	}

	// The fresh copy is in place, so it takes the old one's keys, and the
	// old one goes, with any a crash left set aside before.
	if stale != nil {
		if err := f.Store.SwapKeys(ctx, stale.ID, project.ID); err != nil {
			f.Log.Warn("keeping a project's keys for a fresh copy", "project", project.ID, "error", err)
		}
	}

	if err := f.Store.DeleteReplacedCopies(ctx, invite.ProjectUrl); err != nil {
		f.Log.Warn("deleting replaced copies of a project", "project", project.ID, "error", err)
	}

	return f.Store.GetProject(ctx, project.ID)
}

// restoreCopy puts a read-only copy back after a fresh one failed to
// download, deleting what the fresh one got. A copy that can't be put back
// stays set aside, and the next successful join deletes it.
func (f *Federation) restoreCopy(ctx context.Context, stale, fresh db.Project, projectURL string) {
	if fresh.ID != 0 && fresh.ID != stale.ID {
		if err := f.Store.DeleteProject(ctx, fresh.ID); err != nil {
			f.Log.Warn("deleting a copy that didn't finish downloading", "project", fresh.ID, "error", err)
			return
		}
	}

	if err := f.Store.SetReplicaHomeURL(ctx, db.SetReplicaHomeURLParams{ID: stale.ID, HomeUrl: &projectURL}); err != nil {
		f.Log.Warn("putting back a copy set aside for a fresh one", "project", stale.ID, "error", err)
	}
}

func cmpErr(err, otherwise error) error {
	if err != nil {
		return err
	}

	return otherwise
}

// startReplica downloads a project and stores it as a replica.
func (f *Federation) startReplica(ctx context.Context, peer db.Peer, projectURL string) (db.Project, error) {
	var snap Snapshot
	if err := f.Do(ctx, http.MethodGet, projectURL+"/snapshot", nil, &snap); err != nil {
		return db.Project{}, fmt.Errorf("downloading the project: %w", err)
	}

	if snap.Project.ID != projectURL {
		return db.Project{}, errors.New("the home answered with another project")
	}

	key, err := store.NormalizeKey(snap.Project.Key)
	if err != nil {
		return db.Project{}, err
	}

	var project db.Project

	err = f.Store.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		project, err = q.InsertReplica(ctx, db.InsertReplicaParams{
			Key: key, Name: snap.Project.Name, HomePeerID: &peer.ID, HomeUrl: &projectURL, LogSeq: snap.Project.Seq,
		})
		if err != nil {
			return err
		}

		a := &applier{f: f, q: q, peer: peer, project: project}

		return a.snapshot(ctx, snap)
	})

	return project, err
}

// catchUp fetches and applies a replica's log until it has every change its
// home has.
func (f *Federation) catchUp(ctx context.Context, projectID int64) error {
	for {
		project, err := f.Store.GetProject(ctx, projectID)
		if err != nil {
			return err
		}

		if project.HomeUrl == nil || project.DetachedAt != nil {
			return nil
		}

		var page Activity
		if err := f.Do(ctx, http.MethodGet, *project.HomeUrl+"/log?after="+strconv.FormatInt(project.LogSeq, 10), nil, &page); err != nil {
			return err
		}

		if len(page.Entries) == 0 {
			return nil
		}

		if err := f.apply(ctx, projectID, page.Entries); err != nil {
			return err
		}
	}
}

// errGap is a batch of entries that starts after the replica's next one.
var errGap = errors.New("the replica is missing changes before these")

// sync applies entries, fetching any the replica missed first.
func (f *Federation) sync(ctx context.Context, projectID int64, entries []Entry) error {
	err := f.apply(ctx, projectID, entries)
	if !errors.Is(err, errGap) {
		return err
	}

	if err := f.catchUp(ctx, projectID); err != nil {
		return err
	}

	return f.apply(ctx, projectID, entries)
}

// apply applies log entries to a replica in one transaction, skipping the
// ones it already has. It stops with errGap at a missing entry.
func (f *Federation) apply(ctx context.Context, projectID int64, entries []Entry) error {
	return f.Store.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		project, err := q.LockReplica(ctx, projectID)
		if err != nil {
			return err
		}

		if project.HomePeerID == nil || project.DetachedAt != nil {
			return nil
		}

		peer, err := q.GetPeer(ctx, *project.HomePeerID)
		if err != nil {
			return err
		}

		a := &applier{f: f, q: q, peer: peer, project: project}
		seq := project.LogSeq

		for _, e := range entries {
			if e.Seq <= seq {
				continue
			}

			if e.Seq != seq+1 {
				break
			}

			if err := a.entry(ctx, e); err != nil {
				return fmt.Errorf("applying change %d: %w", e.Seq, err)
			}

			seq = e.Seq

			if a.detached {
				break
			}
		}

		if seq != project.LogSeq {
			if err := q.SetLogSeq(ctx, db.SetLogSeqParams{ID: project.ID, LogSeq: seq}); err != nil {
				return err
			}
		}

		if len(entries) > 0 && entries[len(entries)-1].Seq > seq && !a.detached {
			return errGap
		}

		return nil
	})
}

// receiveAnnounce is the home sending a replica changes.
func (f *Federation) receiveAnnounce(ctx context.Context, peer db.Peer, a Activity) (int, any, error) {
	project, err := f.Store.GetProjectByHomeURL(ctx, &a.Target)

	// The project moved here, but its old home never heard and still takes
	// changes, or it moved from here to the server sending these, and this
	// server never heard. Refusing them, rather than answering Gone, keeps
	// them undelivered instead of marked sent and lost.
	if errors.Is(err, pgx.ErrNoRows) {
		if refusal := f.splitRefusal(ctx, peer, a); refusal != nil {
			return 0, nil, refusal
		}
	}

	if errors.Is(err, pgx.ErrNoRows) {
		// Nobody here is a member anymore.
		return http.StatusGone, nil, nil
	}

	if err != nil {
		return 0, nil, err
	}

	if project.HomePeerID == nil || *project.HomePeerID != peer.ID {
		return 0, nil, forbidden("only a project's home sends its changes")
	}

	if project.DetachedAt != nil {
		return http.StatusGone, nil, nil
	}

	if err := f.sync(ctx, project.ID, a.Entries); err != nil {
		return 0, nil, err
	}

	f.homeBack(ctx, peer)

	return http.StatusOK, nil, nil
}

// splitRefusal is the refusal for an announcement about a project with two
// homes, of which this server is one, or nil.
func (f *Federation) splitRefusal(ctx context.Context, peer db.Peer, a Activity) error {
	if under(a.Target, peer.BaseUrl) {
		if moved, err := f.Store.GetProjectMovedFrom(ctx, &a.Target); err == nil {
			return f.refuseAsNewHome(ctx, moved, a.Target, peer)
		}
	}

	// Only the server this one tried to move the project to can say it took
	// it, so another server can't claim a project it has nothing to do with.
	if a.MovedFrom != "" {
		own, err := f.localProject(ctx, a.MovedFrom)
		if err == nil && own.HomePeerID == nil && believeSplit(own, peer, a.Target) {
			return f.refuseAsOldHome(ctx, own, a.Target, peer)
		}
	}

	return nil
}

// receiveDelete is the home telling a replica it deleted the project. The
// replica keeps its copy read-only, and a mirror is deleted.
func (f *Federation) receiveDelete(ctx context.Context, peer db.Peer, a Activity) (int, any, error) {
	project, err := f.Store.GetProjectByHomeURL(ctx, &a.Target)
	if errors.Is(err, pgx.ErrNoRows) {
		return http.StatusOK, nil, nil
	}

	if err != nil {
		return 0, nil, err
	}

	if project.HomePeerID == nil || *project.HomePeerID != peer.ID {
		return 0, nil, forbidden("only a project's home deletes it")
	}

	// A mirror exists only for its home, so it goes with the project unless
	// someone here is a member.
	if project.Mirror {
		members, err := f.Store.HasLocalMembers(ctx, project.ID)
		if err != nil {
			return 0, nil, err
		}

		if !members {
			return http.StatusOK, nil, f.Store.DeleteProject(ctx, project.ID)
		}
	}

	if err := f.Store.DetachReplica(ctx, db.DetachReplicaParams{ID: project.ID, Reason: new("deleted")}); err != nil {
		return 0, nil, err
	}

	return http.StatusOK, nil, nil
}

// applier applies a home's changes to a replica inside one transaction.
type applier struct {
	f        *Federation
	q        *db.Queries
	peer     db.Peer
	project  db.Project
	detached bool
}

// principal is the principal for a person the home sent, recording them the
// first time. This server's own users are matched by their actor URL.
func (a *applier) principal(ctx context.Context, p *Person) (db.Principal, error) {
	if username, ok := strings.CutPrefix(p.ID, a.f.base()+"/federation/users/"); ok {
		return a.q.GetPrincipalByUsername(ctx, username)
	}

	if existing, err := a.q.GetPrincipalByActor(ctx, &p.ID); err == nil {
		return existing, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return db.Principal{}, err
	}

	peerID, err := a.personPeer(ctx, p)
	if err != nil {
		return db.Principal{}, err
	}

	username := RemoteUsername(p.Username, p.Host)
	name := remoteDisplayName(cmp.Or(p.Name, p.Username), p.Host)

	if p.Owner == nil {
		return a.q.UpsertRemoteUser(ctx, db.UpsertRemoteUserParams{Username: username, DisplayName: name, PeerID: &peerID, ActorUrl: &p.ID})
	}

	owner, err := a.principal(ctx, p.Owner)
	if err != nil {
		return db.Principal{}, err
	}

	return a.q.UpsertRemoteAgent(ctx, db.UpsertRemoteAgentParams{Username: username, DisplayName: name, OwnerID: &owner.ID, PeerID: &peerID, ActorUrl: &p.ID})
}

// personPeer checks that a person the home sent is on the server they name,
// and returns the peer to record them under. A person on an approved server
// has an actor under its base URL. A local server's actors live under its
// public server's URL, so a person on a server this one doesn't know is
// either at that host, or a local server's at /federation/local/{name}.
// Either way they are recorded under the home, which vouched for them.
func (a *applier) personPeer(ctx context.Context, p *Person) (int64, error) {
	bad := fmt.Errorf("%s isn't on %s", p.ID, p.Host)

	if p.Username == "" || p.Host == "" {
		return 0, bad
	}

	peer, err := a.q.GetPeerByHost(ctx, p.Host)
	if err == nil {
		if !under(p.ID, peer.BaseUrl) {
			return 0, bad
		}

		return peer.ID, nil
	}

	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}

	u, err := url.Parse(p.ID)
	if err != nil || (!strings.EqualFold(u.Host, p.Host) && !strings.HasPrefix(u.Path, localPath+strings.ToLower(p.Host)+"/")) {
		return 0, bad
	}

	return a.peer.ID, nil
}

// membership is the membership a person acts through in the replica. Someone
// the replica only knows from their past work gets a removed membership.
func (a *applier) membership(ctx context.Context, p *Person) (*int64, error) {
	if p == nil {
		return nil, nil
	}

	principal, err := a.principal(ctx, p)
	if err != nil {
		return nil, err
	}

	if principal.OwnerID != nil {
		if err := a.q.SyncAgentMemberships(ctx, db.SyncAgentMembershipsParams{UserID: *principal.OwnerID, ProjectID: &a.project.ID}); err != nil {
			return nil, err
		}
	}

	m, err := a.q.EnsureMembership(ctx, db.EnsureMembershipParams{ProjectID: a.project.ID, PrincipalID: principal.ID, Key: a.project.Key})
	if err != nil {
		return nil, err
	}

	return &m.ID, nil
}

// join makes a person an active member with a role.
func (a *applier) join(ctx context.Context, p Person, role string) error {
	principal, err := a.principal(ctx, &p)
	if err != nil {
		return err
	}

	var key string

	existing, err := a.q.GetMembership(ctx, db.GetMembershipParams{ProjectID: a.project.ID, PrincipalID: principal.ID})
	if err == nil && existing.RemovedAt == nil {
		key = existing.Key
	} else if key, err = store.FreeKey(ctx, a.q, principal.ID, a.project.Key); err != nil {
		return err
	}

	if _, err := a.q.UpsertMembership(ctx, db.UpsertMembershipParams{ProjectID: a.project.ID, PrincipalID: principal.ID, Role: role, Key: key}); err != nil {
		return err
	}

	return a.q.SyncAgentMemberships(ctx, db.SyncAgentMembershipsParams{UserID: principal.ID, ProjectID: &a.project.ID})
}

// leave removes a person. When the last of this server's own members leaves,
// the replica stops following the project and keeps its copy read-only.
func (a *applier) leave(ctx context.Context, p Person) error {
	principal, err := a.principal(ctx, &p)
	if err != nil {
		return err
	}

	if _, err := a.q.RemoveMembership(ctx, db.RemoveMembershipParams{ProjectID: a.project.ID, UserID: principal.ID}); err != nil {
		return err
	}

	if err := a.q.SyncAgentMemberships(ctx, db.SyncAgentMembershipsParams{UserID: principal.ID, ProjectID: &a.project.ID}); err != nil {
		return err
	}

	// A mirror keeps following without members here.
	if principal.PeerID != nil || a.project.Mirror {
		return nil
	}

	remaining, err := a.q.HasLocalMembers(ctx, a.project.ID)
	if err != nil || remaining {
		return err
	}

	a.detached = true

	return a.q.DetachReplica(ctx, db.DetachReplicaParams{ID: a.project.ID, Reason: new("removed")})
}

func (a *applier) issue(ctx context.Context, number int32) (db.Issue, error) {
	return a.q.GetIssueByNumber(ctx, db.GetIssueByNumberParams{ProjectID: a.project.ID, Number: number})
}

func (a *applier) parentID(ctx context.Context, number *int32) (*int64, error) {
	if number == nil {
		return nil, nil
	}

	parent, err := a.issue(ctx, *number)
	if err != nil {
		return nil, err
	}

	return &parent.ID, nil
}

// createIssue adds an issue, without its parent, which may not exist yet in
// a snapshot.
func (a *applier) createIssue(ctx context.Context, t *Ticket) (db.Issue, error) {
	if existing, err := a.issue(ctx, t.Number); err == nil {
		return existing, nil
	}

	reporter, err := a.membership(ctx, t.Reporter)
	if err != nil {
		return db.Issue{}, err
	}

	if reporter == nil {
		return db.Issue{}, errors.New("an issue needs a reporter")
	}

	assignee, err := a.membership(ctx, t.Assignee)
	if err != nil {
		return db.Issue{}, err
	}

	issue, err := a.q.ReplicaInsertIssue(ctx, db.ReplicaInsertIssueParams{
		ProjectID: a.project.ID, Number: t.Number, Summary: t.Summary, Description: a.localize(ctx, t.Content), StatusID: t.StatusID,
		TypeID: t.TypeID, PriorityID: t.PriorityID, ReporterID: *reporter, AssigneeID: assignee,
		Labels: store.CleanLabels(t.Labels), CreatedAt: t.Published, UpdatedAt: t.Updated,
	})
	if err != nil {
		return db.Issue{}, err
	}

	return issue, a.q.BumpNextNumber(ctx, db.BumpNextNumberParams{ID: a.project.ID, NextNumber: t.Number + 1})
}

// setIssue makes an issue match the home's state.
func (a *applier) setIssue(ctx context.Context, issue db.Issue, t *Ticket) error {
	assignee, err := a.membership(ctx, t.Assignee)
	if err != nil {
		return err
	}

	parent, err := a.parentID(ctx, t.Parent)
	if err != nil {
		return err
	}

	return a.q.ReplicaUpdateIssue(ctx, db.ReplicaUpdateIssueParams{
		ID: issue.ID, Summary: t.Summary, Description: a.localize(ctx, t.Content), StatusID: t.StatusID, TypeID: t.TypeID,
		PriorityID: t.PriorityID, AssigneeID: assignee, ParentID: parent, Labels: store.CleanLabels(t.Labels), UpdatedAt: t.Updated,
	})
}

func (a *applier) history(ctx context.Context, issue db.Issue, h History) error {
	actor, err := a.membership(ctx, h.Actor)
	if err != nil {
		return err
	}

	var guest *string
	if actor == nil {
		guest = new(cmp.Or(h.Guest, "guest"))
	}

	text := func(v *string) *string {
		v = a.f.localizeAssignee(h.Field, v)
		if v != nil && (h.Field == "description" || h.Field == "comment") {
			v = new(a.localize(ctx, *v))
		}

		return v
	}

	return a.q.ReplicaInsertHistory(ctx, db.ReplicaInsertHistoryParams{
		ProjectID: a.project.ID, IssueID: issue.ID, ActorID: actor, GuestName: guest, Field: h.Field,
		OldValue: text(h.Old), NewValue: text(h.New), CreatedAt: h.Published,
	})
}

// comment adds a comment, and reports whether it was new.
func (a *applier) comment(ctx context.Context, n *Note) (bool, error) {
	issue, err := a.issue(ctx, n.Number)
	if err != nil {
		return false, err
	}

	author, err := a.membership(ctx, n.Author)
	if err != nil {
		return false, err
	}

	// A guest's comment belongs to this server's copy of their share, if it
	// has one, and otherwise carries the guest's name.
	var (
		share *int64
		guest *string
	)

	if author == nil && n.Share != "" {
		if s, err := a.q.GetShareByObjectURL(ctx, &n.Share); err == nil && s.ProjectID == a.project.ID {
			share = &s.ID
		}
	}

	if author == nil && share == nil {
		guest = new(cmp.Or(n.Guest, "guest"))
	}

	_, err = a.q.ReplicaInsertComment(ctx, db.ReplicaInsertCommentParams{
		ProjectID: a.project.ID, IssueID: issue.ID, AuthorID: author, ShareID: share, GuestName: guest, Body: a.localize(ctx, n.Content),
		ObjectUrl: &n.ID, CreatedAt: n.Published,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}

	return err == nil, err
}

func (a *applier) attachment(ctx context.Context, d *Document) error {
	issue, err := a.issue(ctx, d.Number)
	if err != nil {
		return err
	}

	uploader, err := a.membership(ctx, d.Uploader)
	if err != nil {
		return err
	}

	if uploader == nil {
		return errors.New("an attachment needs an uploader")
	}

	local, err := a.q.ReplicaInsertAttachment(ctx, db.ReplicaInsertAttachmentParams{
		ProjectID: a.project.ID, IssueID: issue.ID, UploaderID: *uploader, Filename: d.Name, MimeType: d.MediaType,
		Size: d.Size, Sha256: d.SHA256, ObjectUrl: &d.ID, CreatedAt: d.Published,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}

	if err != nil {
		return err
	}

	if err := a.q.NotifyFederation(ctx); err != nil {
		return err
	}

	return a.relinkAttachment(ctx, d.ID, local)
}

// snapshot fills a new replica.
func (a *applier) snapshot(ctx context.Context, snap Snapshot) error {
	for _, m := range snap.Members {
		if m.Removed {
			if _, err := a.membership(ctx, &m.Person); err != nil {
				return err
			}

			continue
		}

		if err := a.join(ctx, m.Person, m.Role); err != nil {
			return err
		}
	}

	issues := map[int32]db.Issue{}

	for i := range snap.Issues {
		issue, err := a.createIssue(ctx, &snap.Issues[i])
		if err != nil {
			return err
		}

		issues[issue.Number] = issue
	}

	for _, t := range snap.Issues {
		if t.Parent == nil {
			continue
		}

		parent, ok := issues[*t.Parent]
		if !ok {
			continue
		}

		if err := a.q.SetIssueParent(ctx, db.SetIssueParentParams{ID: issues[t.Number].ID, ParentID: &parent.ID}); err != nil {
			return err
		}
	}

	// Shares come before comments, so a guest's comment finds its share.
	for i := range snap.Shares {
		if err := a.share(ctx, &snap.Shares[i]); err != nil {
			return err
		}
	}

	for i := range snap.Comments {
		if _, err := a.comment(ctx, &snap.Comments[i]); err != nil {
			return err
		}
	}

	for _, h := range snap.History {
		issue, ok := issues[h.Number]
		if !ok {
			continue
		}

		if err := a.history(ctx, issue, h); err != nil {
			return err
		}
	}

	for i := range snap.Attachments {
		if err := a.attachment(ctx, &snap.Attachments[i]); err != nil {
			return err
		}
	}

	return nil
}

// entry applies one change from the log.
func (a *applier) entry(ctx context.Context, e Entry) error {
	switch e.Type {
	case store.EventIssueCreated:
		if e.Ticket == nil {
			return errors.New("a created issue has no ticket")
		}

		issue, err := a.createIssue(ctx, e.Ticket)
		if err != nil {
			return err
		}

		if err := a.setIssue(ctx, issue, e.Ticket); err != nil {
			return err
		}

		return a.history(ctx, issue, History{Actor: e.Actor, Guest: e.Guest, Field: "created", Published: e.Published})

	case store.EventIssueUpdated:
		return a.updatedIssue(ctx, e)

	case store.EventIssueDeleted:
		issue, err := a.issue(ctx, e.Number)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}

		if err != nil {
			return err
		}

		return a.q.DeleteIssue(ctx, issue.ID)

	case store.EventCommentAdded:
		return a.addedComment(ctx, e)

	case store.EventAttachmentAdded:
		if e.Attachment == nil {
			return errors.New("an added attachment has no document")
		}

		return a.attachment(ctx, e.Attachment)

	case store.EventAttachmentRemoved:
		if e.Attachment == nil {
			return errors.New("a removed attachment has no document")
		}

		return a.q.DeleteAttachmentByObjectURL(ctx, db.DeleteAttachmentByObjectURLParams{ObjectUrl: &e.Attachment.ID, ProjectID: a.project.ID})

	case store.EventMemberJoined:
		if e.Member == nil {
			return errors.New("a member change has no member")
		}

		return a.join(ctx, e.Member.Person, e.Member.Role)

	case store.EventMemberLeft:
		if e.Member == nil {
			return errors.New("a member change has no member")
		}

		return a.leave(ctx, e.Member.Person)

	case store.EventProjectRenamed:
		return a.q.RenameProject(ctx, db.RenameProjectParams{ID: a.project.ID, Name: e.Name})

	case store.EventShareSaved:
		if e.Share == nil {
			return errors.New("a saved share has no share")
		}

		return a.share(ctx, e.Share)
	}

	return nil
}

// updatedIssue applies an edit to an issue and its history entries.
func (a *applier) updatedIssue(ctx context.Context, e Entry) error {
	if e.Ticket == nil {
		return errors.New("an updated issue has no ticket")
	}

	issue, err := a.issue(ctx, e.Number)
	if err != nil {
		return err
	}

	if err := a.setIssue(ctx, issue, e.Ticket); err != nil {
		return err
	}

	for _, h := range e.History {
		if err := a.history(ctx, issue, h); err != nil {
			return err
		}
	}

	return nil
}

// addedComment applies a new comment, once.
func (a *applier) addedComment(ctx context.Context, e Entry) error {
	if e.Note == nil {
		return errors.New("an added comment has no note")
	}

	added, err := a.comment(ctx, e.Note)
	if err != nil || !added {
		return err
	}

	issue, err := a.issue(ctx, e.Note.Number)
	if err != nil {
		return err
	}

	if err := a.q.TouchIssue(ctx, issue.ID); err != nil {
		return err
	}

	return a.history(ctx, issue, History{Actor: e.Actor, Guest: e.Guest, Field: "comment", New: &e.Note.Content, Published: e.Published})
}

// replicaTimeout is how long a replica waits for its home to answer a change.
const replicaTimeout = 5 * time.Second
