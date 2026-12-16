package federation

import (
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/leightweight/orca-tasks/internal/store/db"
)

// activityStreams is the JSON-LD context every document starts with.
var activityStreams = []string{"https://www.w3.org/ns/activitystreams", "https://w3id.org/security/v1"}

// Actor is an ActivityPub actor document: this server, a user, an agent, or a
// project.
type Actor struct {
	Context           any        `json:"@context,omitempty"`
	ID                string     `json:"id"`
	Type              string     `json:"type"`
	PreferredUsername string     `json:"preferredUsername"`
	Name              string     `json:"name,omitempty"`
	Inbox             string     `json:"inbox"`
	PublicKey         *PublicKey `json:"publicKey,omitempty"`

	// AttributedTo is an agent's owner.
	AttributedTo string `json:"attributedTo,omitempty"`
}

// PublicKey is the key a server signs requests with, in the form Mastodon and
// other ActivityPub servers publish theirs.
type PublicKey struct {
	ID           string `json:"id"`
	Owner        string `json:"owner"`
	PublicKeyPem string `json:"publicKeyPem"`
}

// serverActor is this server's own actor document.
func (f *Federation) serverActor() (Actor, error) {
	der, err := x509.MarshalPKIXPublicKey(f.PublicKey())
	if err != nil {
		return Actor{}, err
	}

	return Actor{
		Context:           activityStreams,
		ID:                f.ServerActor(),
		Type:              "Application",
		PreferredUsername: f.host,
		Inbox:             f.Inbox(),
		PublicKey: &PublicKey{
			ID:           f.ServerActor(),
			Owner:        f.ServerActor(),
			PublicKeyPem: string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})),
		},
	}, nil
}

// userActor is a local user's or agent's actor document.
func (f *Federation) userActor(ctx context.Context, p db.Principal) (Actor, error) {
	actor := Actor{
		Context:           activityStreams,
		ID:                f.UserActor(p.Username),
		Type:              "Person",
		PreferredUsername: p.Username,
		Name:              p.DisplayName,
		Inbox:             f.Inbox(),
	}

	if p.OwnerID != nil {
		owner, err := f.Store.GetPrincipal(ctx, *p.OwnerID)
		if err != nil {
			return Actor{}, err
		}

		actor.Type = "Service"
		actor.AttributedTo = f.UserActor(owner.Username)
	}

	return actor, nil
}

// ErrNotAServer is an address whose server doesn't answer as orca-tasks with
// federation turned on.
var ErrNotAServer = errors.New("that address doesn't answer as an orca-tasks server with federation turned on")

// NormalizeAddress turns what an administrator typed, such as
// tasks.example.org or https://tasks.example.org/, into a base URL. It
// assumes HTTPS when the address has no scheme.
func NormalizeAddress(address string) (string, error) {
	address = strings.TrimSpace(address)
	if !strings.Contains(address, "://") {
		address = "https://" + address
	}

	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.RawQuery != "" {
		return "", errors.New("enter a server's address, such as tasks.example.org")
	}

	return u.Scheme + "://" + strings.ToLower(u.Host) + strings.TrimRight(u.Path, "/"), nil
}

// AddPeer approves another server by its address. It fetches the server's
// actor to learn its key, so the server must be running with federation on.
func (f *Federation) AddPeer(ctx context.Context, address string) (db.Peer, error) {
	base, err := NormalizeAddress(address)
	if err != nil {
		return db.Peer{}, err
	}

	if base == f.BaseURL {
		return db.Peer{}, errors.New("that is this server's own address")
	}

	key, err := f.fetchServerKey(ctx, base)
	if err != nil {
		return db.Peer{}, err
	}

	u, _ := url.Parse(base)

	peer, err := f.Store.InsertPeer(ctx, db.InsertPeerParams{Kind: "server", Host: u.Host, BaseUrl: &base, PublicKey: key})
	if errors.Is(err, pgx.ErrNoRows) {
		return db.Peer{}, errors.New("that server is already approved")
	}

	return peer, err
}

// fetchServerKey reads a server's public key from its actor document. The
// request isn't signed, since the server doesn't know this one yet.
func (f *Federation) fetchServerKey(ctx context.Context, base string) (ed25519.PublicKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/federation/actor", nil)
	if err != nil {
		return nil, err
	}

	req.Header.Set("Accept", ContentType)

	res, err := f.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("couldn't reach that server: %w", err)
	}
	defer func() { _ = res.Body.Close() }()

	if res.StatusCode != http.StatusOK {
		return nil, ErrNotAServer
	}

	var actor Actor
	if err := json.NewDecoder(io.LimitReader(res.Body, maxBody)).Decode(&actor); err != nil {
		return nil, ErrNotAServer
	}

	if actor.ID != base+"/federation/actor" || actor.PublicKey == nil {
		return nil, ErrNotAServer
	}

	block, _ := pem.Decode([]byte(actor.PublicKey.PublicKeyPem))
	if block == nil {
		return nil, ErrNotAServer
	}

	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, ErrNotAServer
	}

	key, ok := parsed.(ed25519.PublicKey)
	if !ok {
		return nil, ErrNotAServer
	}

	return key, nil
}

// webFinger is a WebFinger answer: the actor for an acct: address.
type webFinger struct {
	Subject string          `json:"subject"`
	Links   []webFingerLink `json:"links"`
}

type webFingerLink struct {
	Rel  string `json:"rel"`
	Type string `json:"type"`
	Href string `json:"href"`
}

// ErrNoSuchUser is an address with no user behind it.
var ErrNoSuchUser = errors.New("there's no user with that address")

// FindRemoteUser looks up a user on an approved server by name@host, and
// records them as a remote principal.
func (f *Federation) FindRemoteUser(ctx context.Context, address string) (db.Principal, db.Peer, error) {
	name, host, ok := strings.Cut(strings.ToLower(strings.TrimSpace(strings.TrimPrefix(address, "@"))), "@")
	if !ok || name == "" || host == "" {
		return db.Principal{}, db.Peer{}, errors.New("enter a remote user as name@host, such as dan@tasks.example.org")
	}

	peer, err := f.Store.GetPeerByHost(ctx, host)
	if errors.Is(err, pgx.ErrNoRows) {
		return db.Principal{}, db.Peer{}, fmt.Errorf("%s isn't an approved server; a site administrator can approve it", host)
	}

	if err != nil {
		return db.Principal{}, db.Peer{}, err
	}

	if peer.BaseUrl == nil {
		return db.Principal{}, db.Peer{}, ErrNoSuchUser
	}

	var finger webFinger

	err = f.Do(ctx, http.MethodGet, *peer.BaseUrl+"/.well-known/webfinger?resource="+url.QueryEscape("acct:"+name+"@"+host), nil, &finger)

	var remote *RemoteError
	if errors.As(err, &remote) && remote.Status == http.StatusNotFound {
		return db.Principal{}, db.Peer{}, ErrNoSuchUser
	}

	if err != nil {
		return db.Principal{}, db.Peer{}, err
	}

	for _, link := range finger.Links {
		if link.Rel == "self" {
			p, err := f.recordRemoteActor(ctx, peer, link.Href)
			return p, peer, err
		}
	}

	return db.Principal{}, db.Peer{}, ErrNoSuchUser
}

// recordRemoteActor fetches a user's or agent's actor from its server and
// records it as a remote principal, or updates its display name.
func (f *Federation) recordRemoteActor(ctx context.Context, peer db.Peer, actorURL string) (db.Principal, error) {
	if peer.BaseUrl == nil || !strings.HasPrefix(actorURL, *peer.BaseUrl+"/federation/users/") {
		return db.Principal{}, fmt.Errorf("%s doesn't belong to %s", actorURL, peer.Host)
	}

	var actor Actor
	if err := f.Do(ctx, http.MethodGet, actorURL, nil, &actor); err != nil {
		return db.Principal{}, err
	}

	if actor.ID != actorURL {
		return db.Principal{}, fmt.Errorf("%s answered with another actor", actorURL)
	}

	if actor.AttributedTo == "" {
		return f.Store.UpsertRemoteUser(ctx, db.UpsertRemoteUserParams{
			Username:    RemoteUsername(actor.PreferredUsername, peer.Host),
			DisplayName: cmpOr(actor.Name, actor.PreferredUsername),
			PeerID:      &peer.ID,
			ActorUrl:    &actor.ID,
		})
	}

	owner, err := f.remotePrincipal(ctx, peer, actor.AttributedTo)
	if err != nil {
		return db.Principal{}, err
	}

	return f.Store.UpsertRemoteAgent(ctx, db.UpsertRemoteAgentParams{
		Username:    RemoteUsername(actor.PreferredUsername, peer.Host),
		DisplayName: cmpOr(actor.Name, actor.PreferredUsername),
		OwnerID:     &owner.ID,
		PeerID:      &peer.ID,
		ActorUrl:    &actor.ID,
	})
}

// remotePrincipal is the principal for an actor on a peer, fetching it the
// first time.
func (f *Federation) remotePrincipal(ctx context.Context, peer db.Peer, actorURL string) (db.Principal, error) {
	p, err := f.Store.GetPrincipalByActor(ctx, &actorURL)
	if err == nil {
		if p.PeerID == nil || *p.PeerID != peer.ID {
			return db.Principal{}, fmt.Errorf("%s doesn't belong to %s", actorURL, peer.Host)
		}

		return p, nil
	}

	if !errors.Is(err, pgx.ErrNoRows) {
		return db.Principal{}, err
	}

	return f.recordRemoteActor(ctx, peer, actorURL)
}

func cmpOr(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}

	return ""
}
