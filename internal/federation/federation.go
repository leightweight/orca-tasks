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
	BaseURL   string
	Log       *slog.Logger
	Now       func() time.Time

	// Client makes requests to other servers. Tests replace its transport.
	Client *http.Client

	host string
	key  ed25519.PrivateKey
}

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
		Store:   s,
		BaseURL: strings.TrimRight(baseURL, "/"),
		Log:     log,
		Now:     now,
		Client:  &http.Client{Timeout: RequestTimeout},
		host:    strings.ToLower(base.Host),
	}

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

	return f, nil
}

// Host is this server's host name, as other servers know it.
func (f *Federation) Host() string { return f.host }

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
func (f *Federation) ServerActor() string { return f.BaseURL + "/federation/actor" }

// Inbox is where other servers send activities.
func (f *Federation) Inbox() string { return f.BaseURL + "/federation/inbox" }

// UserActor is the URL of a local user's or agent's actor.
func (f *Federation) UserActor(username string) string {
	return f.BaseURL + "/federation/users/" + username
}

// ProjectActor is the URL of a project this server is the home of.
func (f *Federation) ProjectActor(projectID int64) string {
	return f.BaseURL + "/federation/projects/" + strconv.FormatInt(projectID, 10)
}

// ActorURL is the actor URL of any principal, local or remote.
func (f *Federation) ActorURL(p db.Principal) string {
	if p.ActorUrl != nil {
		return *p.ActorUrl
	}

	return f.UserActor(p.Username)
}

// IsLocal is whether an actor URL belongs to this server.
func (f *Federation) IsLocal(actor string) bool {
	return strings.HasPrefix(actor, f.BaseURL+"/")
}

// RemoteUsername is the username a remote principal gets: its own username
// and its server's host, as in dan@tasks.example.org or
// dan/claude@tasks.example.org.
func RemoteUsername(username, host string) string {
	return username + "@" + strings.ToLower(host)
}

// newToken is a random string for an object's URL.
func newToken() string { return rand.Text() }
