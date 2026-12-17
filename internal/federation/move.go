package federation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/leightweight/orca-tasks/internal/store/db"
)

// A project's administrator can move its home to a public server that keeps
// a replica for members there, such as a local server's project to its
// public server. The new home takes over the log where the old one stopped,
// so every replica must have every change first. The old home becomes a
// replica of the new one, and tells the other replicas where the project
// went. A comment, attachment, or share keeps the URL it had, which is its
// name on every server.

const (
	// moveTimeout bounds a move, which carries on after the request that
	// asked for it ends.
	moveTimeout = time.Minute

	// lockedDelivery bounds delivering while the project is locked.
	lockedDelivery = 5 * time.Second
)

// moveDoc is the object of a Move: the new home's base URL, the project's
// URL there for the replicas that switch to it, and the last change, which
// the new home must have.
type moveDoc struct {
	To      string `json:"to"`
	Project string `json:"project,omitempty"`
	Seq     int64  `json:"seq"`

	// Resync is a split settled in the new home's favor: the replica has
	// changes the new home doesn't, so it downloads the project again.
	Resync bool `json:"resync,omitempty"`
}

// MoveTargets are the servers a project can move to. A project with two
// homes moves nowhere until the split is settled, and one whose last move
// may have finished moves only to that server again, since only that
// server's claim to have taken it is believed.
func (f *Federation) MoveTargets(ctx context.Context, project db.Project) ([]db.Peer, error) {
	if project.HomePeerID != nil || project.DetachedAt != nil || project.SplitPeerID != nil {
		return nil, nil
	}

	targets, err := f.Store.MoveTargets(ctx, project.ID)
	if err != nil || project.MovingTo == nil {
		return targets, err
	}

	return slices.DeleteFunc(targets, func(p db.Peer) bool { return p.ID != *project.MovingTo }), nil
}

// moveBlocked explains why a project can't move to a server now, or is nil.
func (f *Federation) moveBlocked(ctx context.Context, project db.Project, to int64) error {
	switch {
	case project.SplitPeerID != nil:
		other, err := f.Store.GetPeer(ctx, *project.SplitPeerID)
		if err != nil {
			return err
		}

		return fmt.Errorf("the project has two homes, this server and %s, so it can't move until an administrator here keeps %s's version", other.Host, other.Host)
	case project.MovingTo != nil && *project.MovingTo != to:
		other, err := f.Store.GetPeer(ctx, *project.MovingTo)
		if err != nil {
			return err
		}

		return fmt.Errorf("a move to %s may have finished without this server hearing, so the project can only move to %s again", other.Host, other.Host)
	}

	return nil
}

// moveTarget is the project as it is now and the server it can move to, or
// why it can't move there.
func (f *Federation) moveTarget(ctx context.Context, projectID, peerID int64) (db.Project, *db.Peer, error) {
	project, err := f.Store.GetProject(ctx, projectID)
	if err != nil {
		return db.Project{}, nil, err
	}

	if err := f.moveBlocked(ctx, project, peerID); err != nil {
		return db.Project{}, nil, err
	}

	targets, err := f.MoveTargets(ctx, project)
	if err != nil {
		return db.Project{}, nil, err
	}

	for i := range targets {
		if targets[i].ID == peerID {
			return project, &targets[i], nil
		}
	}

	return db.Project{}, nil, errors.New("the project can only move to a public server that keeps a copy for its members there")
}

// MoveProject makes another server the project's home.
func (f *Federation) MoveProject(ctx context.Context, project db.Project, peerID int64) error {
	project, to, err := f.moveTarget(ctx, project.ID, peerID)
	if err != nil {
		return err
	}

	followers, err := f.Store.ProjectFollowers(ctx, project.ID)
	if err != nil {
		return err
	}

	var answer Answer

	var (
		seq     int64
		asked   bool
		refused bool
	)

	// The server this asks is the only one whose word that it took the
	// project counts, if the answer is lost and the project ends up with two
	// homes. This commits on its own, since the move's transaction holds the
	// project's row. It changes nothing if another move or a split got there
	// first.
	recorded, err := f.Store.SetMovingTo(ctx, db.SetMovingToParams{ID: project.ID, MovingTo: &to.ID})
	if err != nil {
		return err
	}

	if recorded == 0 {
		return errors.New("the project's home is changing in another way already; reload its settings to see how")
	}

	// Every replica needs every change, since the new home's log starts
	// after them. Most of the waiting happens here, before the project is
	// locked.
	f.deliverProject(ctx, project.ID)

	// Once the new home takes the project, the rest has to finish even if
	// the person who asked goes away, or two servers would each be its home.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), moveTimeout)
	defer cancel()

	// The project stays locked from the check that every replica is caught
	// up until it is a replica here, so no change logs in between. A change
	// that waits for the lock then finds the project moved and fails, and a
	// replica's goes to its queue.
	err = f.Store.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		current, err := q.LockHomeProject(ctx, project.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return errors.New("only a project's home can move it")
		}

		if err != nil {
			return err
		}

		seq = current.LogSeq

		lagging, err := q.LaggingFollowers(ctx, project.ID)
		if err != nil {
			return err
		}

		// Something changed since delivering, so deliver it, briefly, since
		// the project's writes wait meanwhile.
		if len(lagging) > 0 {
			deliverCtx, done := context.WithTimeout(ctx, lockedDelivery)
			f.deliverProject(deliverCtx, project.ID)
			done()

			if lagging, err = q.LaggingFollowers(ctx, project.ID); err != nil {
				return err
			}
		}

		// The new home checks for itself that it has every change, and says
		// why when it doesn't, so only the other replicas count here.
		lagging = slices.DeleteFunc(lagging, func(host string) bool { return host == to.Host })

		if len(lagging) > 0 {
			return fmt.Errorf("%s hasn't received every change yet, so the project can't move until it has; try again once it's reachable", strings.Join(lagging, ", "))
		}

		object, _ := json.Marshal(moveDoc{To: to.BaseUrl, Seq: seq})
		move := Activity{Context: activityStreams, ID: f.newID(), Type: "Move", Actor: f.ServerActor(), Target: f.ProjectActor(project.ID), Object: object}

		asked = true

		if err := f.Do(ctx, http.MethodPost, to.BaseUrl+"/federation/inbox", move, &answer); err != nil {
			// A refusal that isn't about two homes means it didn't take the
			// project. A lost answer may mean it did.
			var remote *RemoteError
			refused = errors.As(err, &remote) && remote.Status < 500 && remote.SplitWith == ""

			return fmt.Errorf("asking %s to take the project: %w", to.Host, err)
		}

		if !under(answer.Result, to.BaseUrl+"/federation/projects") {
			return fmt.Errorf("%s didn't say where the project is now", to.Host)
		}

		base := db.NameOwnCommentsParams{Base: f.base(), ProjectID: project.ID}

		if err := q.NameOwnComments(ctx, base); err != nil {
			return err
		}

		if err := q.NameOwnAttachments(ctx, db.NameOwnAttachmentsParams(base)); err != nil {
			return err
		}

		if err := q.NameOwnShares(ctx, db.NameOwnSharesParams(base)); err != nil {
			return err
		}

		if err := q.DropProjectFollowing(ctx, project.ID); err != nil {
			return err
		}

		if err := q.DropProjectLog(ctx, project.ID); err != nil {
			return err
		}

		return q.BecomeReplica(ctx, db.BecomeReplicaParams{ID: project.ID, HomePeerID: &to.ID, HomeUrl: &answer.Result})
	})
	if err != nil {
		// The new home took the project before and the two have split. The
		// project's row is unlocked now, so the split can be recorded.
		if !f.noticeSplit(ctx, project.ID, *to, err) && (!asked || refused) {
			_ = f.Store.ClearMovingTo(ctx, db.ClearMovingToParams{ID: project.ID, MovingTo: &to.ID})
		}

		return err
	}

	f.Log.Info("moved a project", "project", project.Key, "to", to.Host)

	others := make([]db.Peer, 0, len(followers))

	for _, p := range followers {
		if p.ID != to.ID {
			others = append(others, p)
		}
	}

	go f.notifyMoved(context.WithoutCancel(ctx), project, others, moveDoc{To: to.BaseUrl, Project: answer.Result, Seq: seq})

	return nil
}

// notifyMoved tells a moved project's other replicas where it went. It is
// best effort: a replica that misses it keeps sending to the old home, which
// now passes nothing on.
func (f *Federation) notifyMoved(ctx context.Context, project db.Project, peers []db.Peer, doc moveDoc) {
	object, _ := json.Marshal(doc)

	for _, peer := range peers {
		move := Activity{Context: activityStreams, ID: f.newID(), Type: "Move", Actor: f.ServerActor(), Target: f.ProjectActor(project.ID), Object: object}

		if err := f.Do(ctx, http.MethodPost, peer.BaseUrl+"/federation/inbox", move, nil); err != nil {
			f.Log.Warn("telling a replica its project moved", "peer", peer.Host, "project", project.ID, "error", err)
		}
	}
}

// receiveMove is a project's home moving it: here, or to another server
// this replica then follows instead.
func (f *Federation) receiveMove(ctx context.Context, peer db.Peer, a Activity) (int, any, error) {
	if a.Actor != peer.BaseUrl+"/federation/actor" {
		return 0, nil, forbidden("only a project's home server moves it")
	}

	var doc moveDoc
	if err := json.Unmarshal(a.Object, &doc); err != nil || doc.To == "" {
		return 0, nil, badRequest("a Move names the new home")
	}

	project, err := f.Store.GetProjectByHomeURL(ctx, &a.Target)
	if errors.Is(err, pgx.ErrNoRows) && doc.To == f.base() && under(a.Target, peer.BaseUrl) {
		return f.repeatedMove(ctx, peer, a.Target, doc)
	}

	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil, errNotFound
	}

	if err != nil {
		return 0, nil, err
	}

	if project.HomePeerID == nil || *project.HomePeerID != peer.ID {
		return 0, nil, forbidden("only a project's home moves it")
	}

	if doc.To == f.base() {
		return f.becomeHome(ctx, project, doc)
	}

	if !under(doc.Project, doc.To+"/federation/projects") {
		return 0, nil, badRequest("a Move names the project at its new home")
	}

	// Following the new home takes trusting it.
	to, err := f.Store.GetPeerByBaseURL(ctx, doc.To)
	if errors.Is(err, pgx.ErrNoRows) {
		f.Log.Warn("a project moved to a server this one doesn't trust", "project", project.Key, "to", doc.To)
		return http.StatusOK, nil, f.Store.DetachReplica(ctx, db.DetachReplicaParams{ID: project.ID, Reason: new("moved")})
	}

	if err != nil {
		return 0, nil, err
	}

	if doc.Resync {
		return f.resync(ctx, project, to, doc.Project)
	}

	if err := f.Store.BecomeReplica(ctx, db.BecomeReplicaParams{ID: project.ID, HomePeerID: &to.ID, HomeUrl: &doc.Project}); err != nil {
		return 0, nil, err
	}

	f.Log.Info("a project moved", "project", project.Key, "to", to.Host)

	return http.StatusOK, nil, nil
}

// becomeHome takes over a project from its old home, which has sent this
// server every change.
func (f *Federation) becomeHome(ctx context.Context, project db.Project, doc moveDoc) (int, any, error) {
	if project.DetachedAt != nil || project.LogSeq != doc.Seq {
		return 0, nil, &clientError{http.StatusConflict, "this server doesn't have every change yet"}
	}

	err := f.Store.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		if err := q.BecomeHome(ctx, db.BecomeHomeParams{ID: project.ID, Seq: &doc.Seq}); err != nil {
			return err
		}

		if err := q.FollowProjectMembers(ctx, db.FollowProjectMembersParams{ProjectID: project.ID, Seq: doc.Seq}); err != nil {
			return err
		}

		return q.RejectProjectQueue(ctx, db.RejectProjectQueueParams{
			ProjectID: project.ID, Reason: new("The project moved to this server while this change waited, so it wasn't sent. Make it again."),
		})
	})
	if err != nil {
		return 0, nil, err
	}

	f.Log.Info("became a project's home", "project", project.Key)

	return http.StatusOK, Answer{Type: "Accept", Object: doc.To, Result: f.ProjectActor(project.ID)}, nil
}

// repeatedMove answers an old home that asks again to move a project here,
// because it never heard the answer and still thinks it is the home. It gets
// the same answer, so it finishes the move, unless it took changes since,
// which this server doesn't have.
func (f *Federation) repeatedMove(ctx context.Context, peer db.Peer, from string, doc moveDoc) (int, any, error) {
	project, err := f.Store.GetProjectMovedFrom(ctx, &from)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil, errNotFound
	}

	if err != nil {
		return 0, nil, err
	}

	if project.MovedAtSeq == nil || *project.MovedAtSeq != doc.Seq {
		return 0, nil, f.refuseAsNewHome(ctx, project, from, peer)
	}

	return http.StatusOK, Answer{Type: "Accept", Object: doc.To, Result: f.ProjectActor(project.ID)}, nil
}
