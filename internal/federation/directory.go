package federation

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/leightweight/orca-tasks/internal/store/db"
)

// Approved servers share their user lists, so a project's administrator can
// find someone on another server without typing their address exactly. A
// server answers only the servers it approved, and lists its own people, not
// agents or disabled users.

// directoryTimeout is how long the Add a member page waits for another
// server's list.
const directoryTimeout = 2 * time.Second

// DirectoryEntry is someone on another server, as the Add a member page
// suggests them.
type DirectoryEntry struct {
	// Username is their address here, as in dan@tasks.example.org.
	Username string

	// Name is their display name with their server.
	Name string
}

// directoryPerson is someone in a server's list.
type directoryPerson struct {
	Username string `json:"username"`
	Name     string `json:"name"`
}

// directory answers an approved server with this server's people.
func (f *Federation) directory(r *http.Request, _ db.Peer, _ []byte) (int, any, error) {
	rows, err := f.Store.Directory(r.Context())
	if err != nil {
		return 0, nil, err
	}

	people := make([]directoryPerson, 0, len(rows))
	for _, row := range rows {
		people = append(people, directoryPerson{Username: row.Username, Name: row.DisplayName})
	}

	return http.StatusOK, people, nil
}

// Directory asks every approved server for its people, at once, and returns
// them as addresses here. A server that doesn't answer in time is left out.
func (f *Federation) Directory(ctx context.Context) []DirectoryEntry {
	if enabled, err := f.Enabled(ctx); err != nil || !enabled {
		return nil
	}

	peers, err := f.Store.ListPeers(ctx)
	if err != nil {
		f.Log.Warn("listing servers for their people", "error", err)
		return nil
	}

	var (
		mu      sync.Mutex
		wg      sync.WaitGroup
		entries []DirectoryEntry
	)

	for _, peer := range peers {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(ctx, directoryTimeout)
			defer cancel()

			var people []directoryPerson

			if err := f.Do(ctx, http.MethodGet, peer.BaseUrl+"/federation/directory", nil, &people); err != nil {
				f.Log.Warn("asking a server for its people", "peer", peer.Host, "error", err)
				return
			}

			mu.Lock()
			defer mu.Unlock()

			for _, p := range people {
				if p.Username == "" || strings.ContainsAny(p.Username, "@/") {
					continue
				}

				entries = append(entries, DirectoryEntry{
					Username: RemoteUsername(p.Username, peer.Host),
					Name:     remoteDisplayName(cmp.Or(p.Name, p.Username), peer.Host),
				})
			}
		})
	}

	wg.Wait()

	slices.SortFunc(entries, func(a, b DirectoryEntry) int { return strings.Compare(a.Username, b.Username) })

	return entries
}
