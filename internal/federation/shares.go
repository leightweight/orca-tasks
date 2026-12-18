package federation

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/leightweight/orca-tasks/internal/store"
	"github.com/leightweight/orca-tasks/internal/store/db"
)

// A share belongs to the project, like a comment, so every copy has it. The
// home makes, replaces, and revokes shares and logs each change, and every
// server that guests can reach serves the share at a link of its own.

// ShareDoc is a share link. A replica asking the home to change one sends
// its ID with Replace or Revoke.
type ShareDoc struct {
	Type       string     `json:"type"`
	ID         string     `json:"id,omitempty"`
	Number     int32      `json:"number"`
	Creator    *Person    `json:"attributedTo,omitempty"`
	Name       string     `json:"name"`
	Generation int32      `json:"generation,omitempty"`
	Published  time.Time  `json:"published"`
	Expires    *time.Time `json:"endTime,omitempty"`
	Revoked    *time.Time `json:"deleted,omitempty"`
	Replace    bool       `json:"replace,omitempty"`
	Revoke     bool       `json:"revoke,omitempty"`
}

// shareURL is the object URL of a share, made here unless it is a copy of
// another server's.
func (f *Federation) shareURL(id int64, objectURL *string) string {
	if objectURL != nil {
		return *objectURL
	}

	return f.base() + "/federation/shares/" + strconv.FormatInt(id, 10)
}

// shareDoc turns a logged share into the document replicas receive.
func (f *Federation) shareDoc(ctx context.Context, p *people, number int32, s *store.ShareState, objectURL *string) (*ShareDoc, error) {
	creator, err := p.person(ctx, &s.Creator)
	if err != nil {
		return nil, err
	}

	return &ShareDoc{
		Type: "Share", ID: f.shareURL(s.ID, objectURL), Number: number, Creator: creator, Name: s.Name,
		Generation: s.Generation, Published: s.Created, Expires: s.Expires, Revoked: s.Revoked,
	}, nil
}

// objectType is the type of an activity's object, which decides what a
// Create or Update is about.
func objectType(a Activity) string {
	var o struct {
		Type string `json:"type"`
	}

	_ = json.Unmarshal(a.Object, &o)

	return o.Type
}

// createShare is a replica's member making a share. The answer's result is
// the share's URL.
func (f *Federation) createShare(ctx context.Context, project db.Project, membership db.Membership, a Activity) (string, error) {
	var d ShareDoc
	if err := json.Unmarshal(a.Object, &d); err != nil {
		return "", badRequest("a Create of a Share carries the share")
	}

	name := strings.Join(strings.Fields(d.Name), " ")
	if name == "" || len([]rune(name)) > store.MaxShareName {
		return "", refuse("a share needs a name of at most %d characters", store.MaxShareName)
	}

	issue, err := f.issueByNumber(ctx, project, d.Number)
	if err != nil {
		return "", err
	}

	share, err := f.Store.CreateShare(ctx, issue, db.InsertShareParams{
		ProjectID: project.ID, IssueID: issue.ID, CreatorID: membership.ID, Name: name, ExpiresAt: d.Expires, CreatedAt: f.Now(),
	})
	if err != nil {
		return "", err
	}

	return f.shareURL(share.ID, nil), nil
}

// changeShare is a replica's member replacing or revoking a share. Its
// creator and the project's administrators can.
func (f *Federation) changeShare(ctx context.Context, project db.Project, principal db.Principal, membership db.Membership, a Activity) error {
	var d ShareDoc
	if err := json.Unmarshal(a.Object, &d); err != nil || (!d.Replace && !d.Revoke) {
		return badRequest("an Update of a Share replaces or revokes it")
	}

	share, err := f.homeShare(ctx, project, d.ID)
	if err != nil {
		return err
	}

	allowed, err := f.mayManageShare(ctx, share, principal, membership)
	if err != nil {
		return err
	}

	if !allowed {
		return refuse("only the share's creator and the project's administrators can change it")
	}

	if share.RevokedAt != nil {
		return refuse("that share was revoked")
	}

	return f.Store.ChangeShare(ctx, membership.ID, share, store.ShareChange{Replace: d.Replace, Revoke: d.Revoke, At: f.Now()})
}

// homeShare is a share of a project this server is the home of, by its URL,
// which is another server's for a share from before the project moved here.
func (f *Federation) homeShare(ctx context.Context, project db.Project, shareURL string) (db.Share, error) {
	share, err := f.localShare(ctx, shareURL)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && share.ProjectID != project.ID) {
		return db.Share{}, refuse("the project has no such share")
	}

	return share, err
}

// guestComment is a guest's comment on a replica, which the replica's
// server sends for them, since guests have no actor.
func (f *Federation) guestComment(ctx context.Context, peer db.Peer, project db.Project, a Activity) error {
	var n Note
	if err := json.Unmarshal(a.Object, &n); err != nil || n.ID == "" || n.Share == "" {
		return badRequest("a guest's Create carries a Note with an ID and its share")
	}

	if !under(n.ID, peer.BaseUrl) {
		return badRequest("a Note's ID must be on the server that sends it")
	}

	if strings.TrimSpace(n.Content) == "" {
		return badRequest("a comment needs a body")
	}

	// Only a server that keeps the project has its shares.
	following, err := f.Store.IsFollower(ctx, db.IsFollowerParams{ProjectID: project.ID, PeerID: peer.ID})
	if err != nil {
		return err
	}

	if !following {
		return forbidden("only a server that keeps the project can send its guests' comments")
	}

	if _, err := f.Store.GetCommentByObjectURL(ctx, &n.ID); err == nil {
		return nil
	}

	share, err := f.homeShare(ctx, project, n.Share)
	if err != nil {
		return err
	}

	if !store.ShareValid(share, f.Now()) {
		return refuse("that share link no longer works")
	}

	issue, err := f.Store.GetIssue(ctx, share.IssueID)
	if err != nil {
		return err
	}

	if issue.Number != n.Number {
		return refuse("that share is for another issue")
	}

	_, err = f.Store.AddRemoteGuestComment(ctx, share, issue, n.Content, n.ID)

	return err
}

// share applies a share the home sent.
func (a *applier) share(ctx context.Context, d *ShareDoc) error {
	// A share's URL only names it, and may be another server's from before
	// the project moved here. Saving it can't change another project's
	// share, since the upsert only updates one in this project.
	issue, err := a.issue(ctx, d.Number)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}

	if err != nil {
		return err
	}

	creator, err := a.membership(ctx, d.Creator)
	if err != nil {
		return err
	}

	if creator == nil {
		return errors.New("a share needs a creator")
	}

	return a.q.ReplicaUpsertShare(ctx, db.ReplicaUpsertShareParams{
		ProjectID: a.project.ID, IssueID: issue.ID, CreatorID: *creator, Name: d.Name, Generation: max(d.Generation, 1),
		CreatedAt: d.Published, ExpiresAt: d.Expires, RevokedAt: d.Revoked, ObjectUrl: &d.ID,
	})
}

// CreateShare asks the project's home to make a share.
func (f *Federation) CreateShare(ctx context.Context, project db.Project, issue db.Issue, p db.InsertShareParams) (db.Share, error) {
	doc := ShareDoc{Type: "Share", Number: issue.Number, Name: p.Name, Published: p.CreatedAt, Expires: p.ExpiresAt}

	answer, err := f.send(ctx, project, p.CreatorID, "Create", doc)
	if err != nil {
		return db.Share{}, err
	}

	return f.Store.GetShareByObjectURL(ctx, &answer.Result)
}

// ChangeShare asks the project's home to replace or revoke a share.
func (f *Federation) ChangeShare(ctx context.Context, project db.Project, actor int64, share db.Share, change store.ShareChange) error {
	if share.ObjectUrl == nil {
		return store.ErrReplica
	}

	_, err := f.send(ctx, project, actor, "Update", ShareDoc{Type: "Share", ID: *share.ObjectUrl, Replace: change.Replace, Revoke: change.Revoke})

	return err
}

// AddGuestComment sends a guest's comment to the project's home. The
// comment's URL is on this server, which the guest used.
func (f *Federation) AddGuestComment(ctx context.Context, project db.Project, share db.Share, issue db.Issue, body string) (db.Comment, error) {
	if share.ObjectUrl == nil {
		return db.Comment{}, store.ErrReplica
	}

	note := Note{
		Type: "Note", ID: f.base() + "/federation/notes/" + newToken(), Number: issue.Number, Guest: share.Name,
		Share: *share.ObjectUrl, Content: f.globalize(ctx, project, body),
	}

	a, err := f.newActivity(project, f.ServerActor(), "Create", note)
	if err != nil {
		return db.Comment{}, err
	}

	if err := f.postOrQueue(ctx, project, a, queued{kind: "comment", issueID: &issue.ID, share: &share.ID}); err != nil {
		return db.Comment{}, err
	}

	return f.Store.GetCommentByObjectURL(ctx, &note.ID)
}

// SendShare sends a project's changes to the servers that keep it now,
// briefly, so a share made or replaced on its home reaches them before the
// Share page asks them for their links.
func (f *Federation) SendShare(ctx context.Context, project db.Project) {
	if project.HomePeerID != nil {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, shareLinkTimeout)
	defer cancel()

	f.deliverProject(ctx, project.ID)
}

// shareLinkAnswer is a server's link for a share, and when a guest last
// opened it there.
type shareLinkAnswer struct {
	Link     string     `json:"link"`
	LastUsed *time.Time `json:"lastUsed,omitempty"`
}

// mayManageShare is whether a member can see a share's link, replace it, or
// revoke it: its creator and the project's administrators can. An agent
// counts as its owner.
func (f *Federation) mayManageShare(ctx context.Context, share db.Share, principal db.Principal, membership db.Membership) (bool, error) {
	if membership.Role == store.RoleAdmin {
		return true, nil
	}

	creator, err := f.Store.MembershipPeople(ctx, []int64{share.CreatorID})
	if err != nil || len(creator) != 1 {
		return false, err
	}

	account := func(p db.Principal) int64 {
		if p.OwnerID != nil {
			return *p.OwnerID
		}

		return p.ID
	}

	return account(creator[0].Principal) == account(principal), nil
}

// localShare is this server's copy of a share, by the share's URL on its
// home.
func (f *Federation) localShare(ctx context.Context, shareURL string) (db.Share, error) {
	if rest, ok := strings.CutPrefix(shareURL, f.base()+"/federation/shares/"); ok {
		id, err := strconv.ParseInt(rest, 10, 64)
		if err != nil {
			return db.Share{}, errNotFound
		}

		return f.Store.GetShareByID(ctx, id)
	}

	return f.Store.GetShareByObjectURL(ctx, &shareURL)
}

// serveShareLink answers another server with this server's link for a share,
// for a member who may see it. Only the project's home asks a replica, and
// only a follower asks the home, since those are the servers that have the
// share.
func (f *Federation) serveShareLink(r *http.Request, peer db.Peer, _ []byte) (int, any, error) {
	ctx := r.Context()

	if f.ShareLinks == nil {
		return 0, nil, errNotFound
	}

	// A share made a moment ago may not have reached this server yet, which
	// is a different answer from not serving links at all.
	share, err := f.localShare(ctx, r.URL.Query().Get("share"))
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil, &clientError{http.StatusConflict, "this server doesn't have that share yet"}
	}

	if err != nil {
		return 0, nil, err
	}

	project, err := f.Store.GetProject(ctx, share.ProjectID)
	if err != nil {
		return 0, nil, err
	}

	if project.HomePeerID != nil {
		if *project.HomePeerID != peer.ID {
			return 0, nil, errNotFound
		}
	} else {
		following, err := f.Store.IsFollower(ctx, db.IsFollowerParams{ProjectID: project.ID, PeerID: peer.ID})
		if err != nil || !following {
			return 0, nil, cmpErr(err, errNotFound)
		}
	}

	principal, membership, err := f.knownMember(ctx, peer, project, r.URL.Query().Get("actor"))
	if err != nil {
		return 0, nil, err
	}

	allowed, err := f.mayManageShare(ctx, share, principal, membership)
	if err != nil || !allowed {
		return 0, nil, cmpErr(err, forbidden("only the share's creator and the project's administrators see its link"))
	}

	if !store.ShareValid(share, f.Now()) {
		return 0, nil, errNotFound
	}

	return http.StatusOK, shareLinkAnswer{Link: f.ShareLink(share), LastUsed: share.LastUsedAt}, nil
}

// ShareLink is this server's link for a share. It names the share by its
// random public ID, and the token, made from the share's row ID, is what
// lets a guest in.
func (f *Federation) ShareLink(share db.Share) string {
	return f.BaseURL + "/s/" + share.PublicID + "/" + f.ShareLinks.Token(share.ID, share.Generation)
}

// RemoteLink is another server's link for a share, or why there isn't one.
type RemoteLink struct {
	Host     string
	Link     string
	LastUsed *time.Time
	Problem  string
}

// shareLinkTimeout is how long the Share page waits for another server's
// link.
const shareLinkTimeout = 3 * time.Second

// RemoteShareLinks asks the other servers that keep a project and serve
// share links for their links to a share, on behalf of a member who may see
// them. The home asks the servers that follow the project, and a replica asks
// the home. Local servers serve no links, so nobody asks them.
func (f *Federation) RemoteShareLinks(ctx context.Context, project db.Project, share db.Share, viewer db.Principal) ([]RemoteLink, error) {
	var peers []db.Peer

	if project.HomePeerID != nil {
		home, err := f.Store.GetPeer(ctx, *project.HomePeerID)
		if err != nil {
			return nil, err
		}

		if home.RemovedAt == nil {
			peers = append(peers, home)
		}
	} else {
		followers, err := f.Store.ProjectFollowers(ctx, project.ID)
		if err != nil {
			return nil, err
		}

		peers = followers
	}

	query := url.Values{"share": {f.shareURL(share.ID, share.ObjectUrl)}, "actor": {f.ActorURL(viewer)}}.Encode()

	links := make([]RemoteLink, 0, len(peers))

	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)

	for _, peer := range peers {
		if peer.Kind != "server" {
			continue
		}

		wg.Go(func() {
			ctx, cancel := context.WithTimeout(ctx, shareLinkTimeout)
			defer cancel()

			var answer shareLinkAnswer

			link := RemoteLink{Host: peer.Host}

			if err := f.Do(ctx, http.MethodGet, peer.BaseUrl+"/federation/shares/link?"+query, nil, &answer); err != nil {
				link.Problem = "couldn't get its link"

				if remote, ok := errors.AsType[*RemoteError](err); ok {
					switch remote.Status {
					case http.StatusNotFound:
						link.Problem = "doesn't serve share links"
					case http.StatusConflict:
						link.Problem = "doesn't have this share yet; open this page again in a moment"
					}
				}

				f.Log.Warn("asking for a share link", "peer", peer.Host, "error", err)
			} else {
				link.Link, link.LastUsed = answer.Link, answer.LastUsed
			}

			mu.Lock()
			links = append(links, link)
			mu.Unlock()
		})
	}

	wg.Wait()

	slices.SortFunc(links, func(a, b RemoteLink) int { return strings.Compare(a.Host, b.Host) })

	return links, nil
}
