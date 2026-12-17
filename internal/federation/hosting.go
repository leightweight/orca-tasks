package federation

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/leightweight/orca-tasks/internal/store/db"
)

// A local server can ask its public server to keep a mirror of a project it
// is the home of. The mirror is a replica that exists for the home, not for a
// member, so it serves share links and keeps the project reachable while the
// local server is off. Nobody on the public server sees its contents unless
// they're a member, and its site administrators see counts, as for any
// project.

// ErrNotLinked is hosting asked of a server that isn't a local server
// connected to a public one.
var ErrNotLinked = errors.New("only a local server connected to a public server can host its projects there")

// hostPeer is a local server's public server, which mirrors its projects.
func (f *Federation) hostPeer(ctx context.Context) (db.Peer, error) {
	if !f.IsLocalServer() {
		return db.Peer{}, ErrNotLinked
	}

	peer, err := f.Store.GetPeerByBaseURL(ctx, f.hostURL())
	if errors.Is(err, pgx.ErrNoRows) {
		return db.Peer{}, ErrNotLinked
	}

	return peer, err
}

// Hosted is whether a project this server is the home of has a mirror.
func (f *Federation) Hosted(ctx context.Context, project db.Project) (bool, error) {
	return f.Store.IsMirrored(ctx, project.ID)
}

// HostProject asks the public server to keep a mirror of a project. The public
// server downloads it before answering, so the mirror exists when Host
// returns.
func (f *Federation) HostProject(ctx context.Context, project db.Project) error {
	return f.setHosted(ctx, project, true)
}

// UnhostProject asks the public server to stop keeping a mirror of a project. It
// deletes its copy, unless someone there is a member.
func (f *Federation) UnhostProject(ctx context.Context, project db.Project) error {
	return f.setHosted(ctx, project, false)
}

func (f *Federation) setHosted(ctx context.Context, project db.Project, hosted bool) error {
	if project.HomePeerID != nil {
		return errors.New("only a project's home can host it")
	}

	peer, err := f.hostPeer(ctx)
	if err != nil {
		return err
	}

	set := func(mirror bool) error {
		return f.Store.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
			if err := q.SetFollowerMirror(ctx, db.SetFollowerMirrorParams{ProjectID: project.ID, PeerID: peer.ID, Mirror: mirror}); err != nil {
				return err
			}

			if mirror {
				return nil
			}

			return q.UnfollowIfNoMembers(ctx, db.UnfollowIfNoMembersParams{ProjectID: project.ID, PeerID: peer.ID})
		})
	}

	// The public server downloads the project as a follower, so it follows
	// before it asks.
	if hosted {
		if err := set(true); err != nil {
			return err
		}
	}

	kind := "Host"
	if !hosted {
		kind = "Unhost"
	}

	activity := Activity{Context: activityStreams, ID: f.newID(), Type: kind, Actor: f.ServerActor(), Target: f.ProjectActor(project.ID)}

	err = f.Do(ctx, http.MethodPost, peer.BaseUrl+"/federation/inbox", activity, nil)
	if err != nil {
		if hosted {
			_ = set(false)
		}

		return fmt.Errorf("asking %s: %w", peer.Host, err)
	}

	if !hosted {
		return set(false)
	}

	return nil
}

// receiveHosting is a local server asking this server to start or stop
// keeping a mirror of one of its projects.
func (f *Federation) receiveHosting(ctx context.Context, peer db.Peer, a Activity) (int, any, error) {
	if peer.Kind != "local" || a.Actor != peer.BaseUrl+"/federation/actor" {
		return 0, nil, forbidden("only a local server's own server actor can ask to host its projects")
	}

	if !under(a.Target, peer.BaseUrl+"/federation/projects") {
		return 0, nil, badRequest("a local server can only host its own projects")
	}

	project, err := f.Store.GetProjectByHomeURL(ctx, &a.Target)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, nil, err
	}

	exists := err == nil

	if a.Type == "Unhost" {
		if !exists {
			return http.StatusOK, nil, nil
		}

		return http.StatusOK, nil, f.dropMirror(ctx, project)
	}

	if !exists {
		if project, err = f.startReplica(ctx, peer, a.Target); err != nil {
			return 0, nil, err
		}
	}

	if err := f.Store.SetProjectMirror(ctx, db.SetProjectMirrorParams{ID: project.ID, Mirror: true}); err != nil {
		return 0, nil, err
	}

	if err := f.catchUp(ctx, project.ID); err != nil {
		return 0, nil, err
	}

	f.Log.Info("hosting a local server's project", "server", peer.Host, "project", project.Key)

	return http.StatusOK, nil, nil
}

// dropMirror ends a mirror: the copy stays a replica if someone here is a
// member, and is deleted otherwise.
func (f *Federation) dropMirror(ctx context.Context, project db.Project) error {
	members, err := f.Store.HasLocalMembers(ctx, project.ID)
	if err != nil {
		return err
	}

	if members {
		return f.Store.SetProjectMirror(ctx, db.SetProjectMirrorParams{ID: project.ID, Mirror: false})
	}

	f.Log.Info("stopped hosting a local server's project", "project", project.Key)

	return f.Store.DeleteProject(ctx, project.ID)
}
