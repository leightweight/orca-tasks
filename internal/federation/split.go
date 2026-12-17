package federation

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/leightweight/orca-tasks/internal/store/db"
)

// A move whose answer was lost leaves the new home with the project and the
// old home still acting as its home. If the old home takes changes before
// it asks again, both have changed the project since the move, and it has
// two homes. Each refuses the other's changes rather than answering that it
// has no such project, which would count them as delivered and lose them,
// and each records the split when it hears of it. The old home's
// administrators settle it by keeping the new home's version: the old
// home's own version becomes a separate project, and it follows the new
// home again, as do the servers that followed it.

// SplitSuffix marks the old home's version of a split project, which
// becomes a project of its own.
const SplitSuffix = " (this server's copy)"

// recordSplit notes that another server acts as a project's home too.
func (f *Federation) recordSplit(ctx context.Context, projectID int64, otherProject string, peerID int64) {
	err := f.Store.SetProjectSplit(ctx, db.SetProjectSplitParams{ID: projectID, SplitWith: &otherProject, SplitPeerID: &peerID})
	if err != nil {
		f.Log.Warn("recording a project with two homes", "project", projectID, "error", err)
		return
	}

	f.Log.Warn("a project has two homes", "project", projectID, "other", otherProject)
}

// refuseAsNewHome answers the old home of a project that moved here, which
// still acts as its home.
func (f *Federation) refuseAsNewHome(ctx context.Context, project db.Project, oldProject string, peer db.Peer) error {
	f.recordSplit(ctx, project.ID, oldProject, peer.ID)

	return &splitError{
		message: "this project moved to this server, and the old home has changed it since; " +
			"the old home's administrators can keep this server's version from the project's settings there, " +
			"which keeps the old home's changes as a separate project",
		project: f.ProjectActor(project.ID),
	}
}

// refuseAsOldHome answers the new home of a project that moved from here,
// which this server never heard about and still acts as the home of.
func (f *Federation) refuseAsOldHome(ctx context.Context, project db.Project, newProject string, peer db.Peer) error {
	f.recordSplit(ctx, project.ID, newProject, peer.ID)

	return &splitError{
		message: "this server still acts as this project's home, since it never heard the move finish; " +
			"its administrators can keep this server's version from the project's settings",
		project: f.ProjectActor(project.ID),
	}
}

// noticeSplit records a split another server reported in refusing a change,
// if it can be believed: the project moved from that server to this one, or
// this one tried to move it there, and the project it names is on that
// server. Anything else is ignored, so an approved server can't claim a
// project it has nothing to do with.
func (f *Federation) noticeSplit(ctx context.Context, projectID int64, peer db.Peer, err error) bool {
	var remote *RemoteError
	if !errors.As(err, &remote) || remote.SplitWith == "" {
		return false
	}

	project, perr := f.Store.GetProject(ctx, projectID)
	if perr != nil {
		return false
	}

	if !believeSplit(project, peer, remote.SplitWith) {
		f.Log.Warn("ignoring a claim that a project has two homes", "project", projectID, "peer", peer.Host)
		return false
	}

	f.recordSplit(ctx, projectID, remote.SplitWith, peer.ID)

	return true
}

// believeSplit is whether a server's claim to be a project's other home
// holds: this server tried to move the project there, or the project moved
// here from there, and the claimed project is on that server.
func believeSplit(project db.Project, peer db.Peer, otherProject string) bool {
	if !under(otherProject, peer.BaseUrl+"/federation/projects") {
		return false
	}

	movingThere := project.MovingTo != nil && *project.MovingTo == peer.ID
	movedFromThere := project.MovedFrom != nil && under(*project.MovedFrom, peer.BaseUrl)

	return movingThere || movedFromThere
}

// KeepOtherVersion settles a split on the old home: the other home's version
// is the project from now on, and this server's version, with its changes
// since the move, becomes a separate project here. This server downloads
// the other version, and the servers that followed this one follow that
// version too.
func (f *Federation) KeepOtherVersion(ctx context.Context, project db.Project) error {
	if project.HomePeerID != nil || project.SplitWith == nil || project.SplitPeerID == nil {
		return errors.New("this project doesn't have another home")
	}

	peer, err := f.Store.GetPeer(ctx, *project.SplitPeerID)
	if err != nil {
		return err
	}

	if peer.RemovedAt != nil {
		return fmt.Errorf("%s is no longer an approved server", peer.Host)
	}

	if !believeSplit(project, peer, *project.SplitWith) {
		return fmt.Errorf("%s's claim to be the project's home doesn't hold", peer.Host)
	}

	followers, err := f.Store.ProjectFollowers(ctx, project.ID)
	if err != nil {
		return err
	}

	// The other version downloads first, so a failure changes nothing.
	other, err := f.startReplica(ctx, peer, *project.SplitWith)
	if err != nil {
		return fmt.Errorf("downloading %s's version: %w", peer.Host, err)
	}

	if err := f.catchUp(ctx, other.ID); err != nil {
		_ = f.Store.DeleteProject(ctx, other.ID)
		return fmt.Errorf("downloading %s's version: %w", peer.Host, err)
	}

	err = f.Store.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		if err := q.RemoveRemoteMembers(ctx, project.ID); err != nil {
			return err
		}

		if err := q.DropProjectFollowing(ctx, project.ID); err != nil {
			return err
		}

		if err := q.DropProjectLog(ctx, project.ID); err != nil {
			return err
		}

		return q.StepDown(ctx, db.StepDownParams{ID: project.ID, Suffix: SplitSuffix})
	})
	if err != nil {
		return err
	}

	// The version that is the project now keeps the keys people know it by,
	// and this server's version takes the new ones.
	if err := f.Store.SwapKeys(ctx, project.ID, other.ID); err != nil {
		f.Log.Warn("keeping a project's keys for the version that's the project now", "project", other.ID, "error", err)
	}

	f.Log.Info("kept the other home's version of a split project", "project", project.Key, "home", peer.Host)

	others := make([]db.Peer, 0, len(followers))

	for _, p := range followers {
		if p.ID != peer.ID {
			others = append(others, p)
		}
	}

	go f.notifyMoved(context.WithoutCancel(ctx), project, others, moveDoc{To: peer.BaseUrl, Project: *project.SplitWith, Resync: true})

	return nil
}

// resync replaces a replica whose home stepped down from a split with a
// fresh copy of the version that is the project now, since the old copy has
// changes the new home's log doesn't.
func (f *Federation) resync(ctx context.Context, old db.Project, to db.Peer, projectURL string) (int, any, error) {
	fresh, err := f.startReplica(ctx, to, projectURL)
	if err == nil {
		err = f.catchUp(ctx, fresh.ID)
	}

	if err != nil {
		if fresh.ID != 0 {
			_ = f.Store.DeleteProject(ctx, fresh.ID)
		}

		return 0, nil, err
	}

	if err := f.Store.SwapKeys(ctx, old.ID, fresh.ID); err != nil {
		f.Log.Warn("keeping a project's keys for a fresh copy", "project", fresh.ID, "error", err)
	}

	// Changes that waited for the old home never reach it now, so they
	// move to the fresh copy as not delivered, where their authors see them.
	if err := f.Store.CarryQueuedChanges(ctx, db.CarryQueuedChangesParams{
		FromProject: old.ID, ToProject: fresh.ID,
		Reason: new("The project's home changed while this waited, so it was never delivered. Make it again if it's still needed."),
	}); err != nil {
		f.Log.Warn("keeping a replaced copy's waiting changes", "project", fresh.ID, "error", err)
	}

	if err := f.Store.DeleteProject(ctx, old.ID); err != nil {
		f.Log.Warn("deleting a replaced copy of a project", "project", old.ID, "error", err)
	}

	f.Log.Info("a split project settled", "project", fresh.Key, "home", to.Host)

	return http.StatusOK, nil, nil
}
