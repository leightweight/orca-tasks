package federation

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/leightweight/orca-tasks/internal/store/db"
)

// Run wakes when a transaction logs a change or adds an attachment to fetch,
// through Postgres's NOTIFY, so it also hears changes another server process
// makes in the same database. It checks every fallbackInterval too, for
// deliveries that failed and notifications missed while reconnecting.
const (
	fallbackInterval = 30 * time.Second
	listenRetry      = 5 * time.Second
)

// Run sends each federated project's changes to the servers that follow it,
// and fetches replicas' attachment files, until the context ends.
func (f *Federation) Run(ctx context.Context) {
	go f.listen(ctx, f.wake)

	// A local server answers its public server's requests through the same
	// routes other servers call.
	routes := http.NewServeMux()
	f.Register(routes)

	if f.Local {
		go f.keepConnected(ctx, routes)
	}

	defer f.tunnels.closeAll()

	ticker := time.NewTicker(fallbackInterval)
	defer ticker.Stop()

	for {
		f.Deliver(ctx)
		f.SendQueued(ctx)
		f.FetchAttachments(ctx)

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-f.wake:
		}
	}
}

// listen holds a connection that listens for federation notifications and
// wakes Run for each, reconnecting until the context ends.
func (f *Federation) listen(ctx context.Context, wake chan<- struct{}) {
	for {
		err := f.listenOnce(ctx, wake)
		if ctx.Err() != nil {
			return
		}

		f.Log.Warn("listening for federation changes", "error", err)

		select {
		case <-ctx.Done():
			return
		case <-time.After(listenRetry):
		}
	}
}

func (f *Federation) listenOnce(ctx context.Context, wake chan<- struct{}) error {
	pooled, err := f.Store.Pool.Acquire(ctx)
	if err != nil {
		return err
	}

	// A connection that ran LISTEN shouldn't go back to the pool.
	conn := pooled.Hijack()
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()

	if err := db.New(conn).ListenFederation(ctx); err != nil {
		return err
	}

	// Changes made before LISTEN took effect would otherwise wait for the
	// fallback.
	select {
	case wake <- struct{}{}:
	default:
	}

	for {
		if _, err := conn.WaitForNotification(ctx); err != nil {
			return err
		}

		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

// Deliver sends every follower the changes it doesn't have. Run calls it
// whenever a change is logged, and tests call it directly.
func (f *Federation) Deliver(ctx context.Context) {
	enabled, err := f.Enabled(ctx)
	if err != nil || !enabled {
		return
	}

	behind, err := f.Store.FollowersBehind(ctx, nil)
	if err != nil {
		if ctx.Err() == nil {
			f.Log.Error("finding replicas to update", "error", err)
		}

		return
	}

	for _, follower := range behind {
		if err := f.deliver(ctx, follower); err != nil && ctx.Err() == nil {
			f.Log.Warn("sending changes to a replica", "peer", follower.Host, "project", follower.ProjectID, "error", err)
		}
	}
}

// deliverProject is Deliver for one project's followers. It stays quiet when
// its context ends, since a move gives it only so long.
func (f *Federation) deliverProject(ctx context.Context, projectID int64) {
	behind, err := f.Store.FollowersBehind(ctx, &projectID)
	if err != nil {
		if ctx.Err() == nil {
			f.Log.Warn("finding replicas to update", "project", projectID, "error", err)
		}

		return
	}

	for _, follower := range behind {
		if err := f.deliver(ctx, follower); err != nil && ctx.Err() == nil {
			f.Log.Warn("sending changes to a replica", "peer", follower.Host, "project", follower.ProjectID, "error", err)
		}
	}
}

// deliver sends one follower its missing changes, a batch at a time.
func (f *Federation) deliver(ctx context.Context, follower db.FollowersBehindRow) error {
	after := follower.DeliveredSeq

	for {
		entries, err := f.entries(ctx, f.Store.Queries, follower.ProjectID, after)
		if err != nil || len(entries) == 0 {
			return err
		}

		announce := Activity{
			Context: activityStreams,
			ID:      f.newID(),
			Type:    "Announce",
			Actor:   f.ProjectActor(follower.ProjectID),
			Target:  f.ProjectActor(follower.ProjectID),
			Entries: entries,
		}

		if follower.MovedFrom != nil {
			announce.MovedFrom = *follower.MovedFrom
		}

		err = f.Do(ctx, http.MethodPost, follower.BaseUrl+"/federation/inbox", announce, nil)

		// The follower acts as this project's home too. Its refusal records
		// the split, which stops the deliveries until it's settled.
		if f.noticeSplit(ctx, follower.ProjectID, db.Peer{ID: follower.PeerID, BaseUrl: follower.BaseUrl, Host: follower.Host}, err) {
			return nil
		}

		// A replica with no members left answers Gone, and stops following.
		var remote *RemoteError
		if errors.As(err, &remote) && remote.Status == http.StatusGone {
			err = nil
		}

		if err != nil {
			return err
		}

		after = entries[len(entries)-1].Seq

		if err := f.Store.SetDelivered(ctx, db.SetDeliveredParams{ProjectID: follower.ProjectID, PeerID: follower.PeerID, Seq: after}); err != nil {
			return err
		}

		if err := f.Store.UnfollowIfNoMembers(ctx, db.UnfollowIfNoMembersParams{ProjectID: follower.ProjectID, PeerID: follower.PeerID}); err != nil {
			return err
		}
	}
}
