// Package federation lets orca-tasks servers share projects. Each project has
// one home, which orders its changes, and every other server with a member in
// it keeps a replica. Servers sign every request to each other, and only talk
// to peers a site administrator approved.
package federation

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/leightweight/orca-tasks/internal/attachments"
	"github.com/leightweight/orca-tasks/internal/auth"
	"github.com/leightweight/orca-tasks/internal/store"
	"github.com/leightweight/orca-tasks/internal/store/db"
)

// RequestTimeout is how long one request to another server may take.
const RequestTimeout = 10 * time.Second

// Federation is this server's side of federation.
type Federation struct {
	Store   *store.Store
	Catalog *store.Catalog

	// Files holds attachment contents, and MaxUpload is the largest file a
	// replica may upload.
	Files     *attachments.Dir
	MaxUpload int64
	Log       *slog.Logger
	Now       func() time.Time

	// BaseURL is the web interface's address, which links in issue text
	// point at. Other servers know this server by its identity instead,
	// which is the same address unless it is a local server that connected
	// to a public one.
	BaseURL string

	// Client makes requests to other servers. Tests replace its transport.
	Client *http.Client

	// Local is whether this server runs in local mode, where no other server
	// can reach it.
	Local bool

	// ShareLinks makes this server's share link tokens. Local mode has none,
	// since guests can't reach it.
	ShareLinks *auth.ShareLinks

	identity atomic.Pointer[identity]

	// own is this server's identity before it connects to a public server, and
	// again after it disconnects.
	own     *identity
	key     ed25519.PrivateKey
	tunnels tunnels
	hostUp  atomic.Bool

	// dropHost closes a local server's connection to its public server.
	dropMu   sync.Mutex
	dropHost context.CancelFunc

	// wake starts Run's next round of deliveries, and reconnect starts a
	// local server's next attempt to connect.
	wake      chan struct{}
	reconnect chan struct{}
}

// identity is how other servers know this one: the base URL its actors and
// objects live under, and the host in its users' name@host addresses.
type identity struct {
	base string
	host string

	// hostURL is, on a local server, the public server it connected to.
	hostURL string
}

// base is the URL other servers know this server by.
func (f *Federation) base() string { return f.identity.Load().base }

// hostURL is, on a local server, the public server it connected to.
func (f *Federation) hostURL() string { return f.identity.Load().hostURL }

// noRedirects keeps requests to other servers at the URL they were sent to.
// A server answers at its own address, so a redirect could only send this
// one somewhere it didn't mean to go.
func noRedirects(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// ErrDisabled is a federation request to a server whose site administrators
// haven't turned federation on.
var ErrDisabled = errors.New("federation is turned off on this server")

// New loads this server's signing key, making one the first time.
func New(ctx context.Context, s *store.Store, box *auth.SecretBox, baseURL string, log *slog.Logger, now func() time.Time) (*Federation, error) {
	base, err := url.Parse(baseURL)
	if err != nil {
		return nil, err
	}

	f := &Federation{
		Store:     s,
		BaseURL:   strings.TrimRight(baseURL, "/"),
		Log:       log,
		Now:       now,
		Client:    &http.Client{Timeout: RequestTimeout, CheckRedirect: noRedirects},
		wake:      make(chan struct{}, 1),
		reconnect: make(chan struct{}, 1),
	}

	f.own = &identity{base: f.BaseURL, host: strings.ToLower(base.Host)}
	f.identity.Store(f.own)

	row, err := s.GetFederation(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		public, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}

		if err := s.InsertFederation(ctx, db.InsertFederationParams{PublicKey: public, PrivateKey: box.Seal(private.Seed())}); err != nil {
			return nil, err
		}

		row, err = s.GetFederation(ctx)
		if err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}

	seed, err := box.Open(row.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("reading the federation key: %w", err)
	}

	f.key = ed25519.NewKeyFromSeed(seed)

	if row.LocalName != nil && row.HostUrl != nil {
		f.identity.Store(localIdentity(*row.HostUrl, *row.LocalName))
	}

	return f, nil
}

// Host is this server's host name, as other servers know it.
func (f *Federation) Host() string { return f.identity.Load().host }

// PublicKey is the key other servers check this server's signatures with.
func (f *Federation) PublicKey() ed25519.PublicKey {
	return f.key.Public().(ed25519.PublicKey)
}

// Enabled is whether a site administrator turned federation on.
func (f *Federation) Enabled(ctx context.Context) (bool, error) {
	row, err := f.Store.GetFederation(ctx)
	if err != nil {
		return false, err
	}

	return row.Enabled, nil
}

// ServerActor is the URL of this server's own actor, which holds its key.
func (f *Federation) ServerActor() string { return f.base() + "/federation/actor" }

// Inbox is where other servers send activities.
func (f *Federation) Inbox() string { return f.base() + "/federation/inbox" }

// UserActor is the URL of a local user's or agent's actor.
func (f *Federation) UserActor(username string) string {
	return f.base() + "/federation/users/" + username
}

// ProjectActor is the URL of a project this server is the home of.
func (f *Federation) ProjectActor(projectID int64) string {
	return f.base() + "/federation/projects/" + strconv.FormatInt(projectID, 10)
}

// ActorURL is the actor URL of any principal, local or remote.
func (f *Federation) ActorURL(p db.Principal) string {
	if p.ActorUrl != nil {
		return *p.ActorUrl
	}

	return f.UserActor(p.Username)
}

// IsLocal is whether an actor URL belongs to this server.
// The local servers connected to this one have URLs under it, but they
// aren't this server.
func (f *Federation) IsLocal(actor string) bool {
	return under(actor, f.base()) && !strings.HasPrefix(actor, f.base()+localPath)
}

// RemoteUsername is the username a remote principal gets: its own username
// and its server's host, as in dan@tasks.example.org or
// dan/claude@tasks.example.org.
func RemoteUsername(username, host string) string {
	return username + "@" + strings.ToLower(host)
}

// newToken is a random string for an object's URL.
func newToken() string { return rand.Text() }
