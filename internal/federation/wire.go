package federation

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/leightweight/orca-tasks/internal/store"
	"github.com/leightweight/orca-tasks/internal/store/db"
)

// The documents servers exchange follow ActivityStreams where it has a type
// for the thing, such as Ticket for an issue or Note for a comment, and add
// the fields it doesn't have. v1 only talks to other orca-tasks servers, so
// nothing depends on another implementation reading them.

// Person is someone as they travel inside a document. A replica can learn
// about people on servers it never talked to, such as a third server's member
// commenting on the home, so the document carries what the replica records.
type Person struct {
	ID       string  `json:"id"`
	Username string  `json:"preferredUsername"`
	Host     string  `json:"host"`
	Name     string  `json:"name"`
	Owner    *Person `json:"attributedTo,omitempty"`
}

// Ticket is an issue.
type Ticket struct {
	Type        string    `json:"type"`
	Number      int32     `json:"number"`
	Summary     string    `json:"summary"`
	Content     string    `json:"content"`
	MediaType   string    `json:"mediaType"`
	StatusID    int32     `json:"status"`
	TypeID      int32     `json:"issueType"`
	PriorityID  *int32    `json:"priority,omitempty"`
	Reporter    *Person   `json:"attributedTo,omitempty"`
	Assignee    *Person   `json:"assignee,omitempty"`
	Parent      *int32    `json:"parent,omitempty"`
	Labels      []string  `json:"labels"`
	Published   time.Time `json:"published"`
	Updated     time.Time `json:"updated"`
	AssigneeSet bool      `json:"-"`
}

// Note is a comment.
type Note struct {
	Type      string    `json:"type"`
	ID        string    `json:"id"`
	Number    int32     `json:"number"`
	Author    *Person   `json:"attributedTo,omitempty"`
	Guest     string    `json:"guest,omitempty"`
	Share     string    `json:"share,omitempty"`
	Content   string    `json:"content"`
	Published time.Time `json:"published"`
}

// Document is an attachment's metadata.
type Document struct {
	Type      string    `json:"type"`
	ID        string    `json:"id"`
	Number    int32     `json:"number"`
	Uploader  *Person   `json:"attributedTo,omitempty"`
	Name      string    `json:"name"`
	MediaType string    `json:"mediaType"`
	Size      int64     `json:"size"`
	SHA256    []byte    `json:"sha256"`
	Published time.Time `json:"published"`
}

// Member is a person's membership in a project.
type Member struct {
	Person  Person `json:"person"`
	Role    string `json:"role"`
	Removed bool   `json:"removed,omitempty"`
}

// History is one history entry.
type History struct {
	Number    int32     `json:"number"`
	Actor     *Person   `json:"actor,omitempty"`
	Guest     string    `json:"guest,omitempty"`
	Field     string    `json:"field"`
	Old       *string   `json:"old,omitempty"`
	New       *string   `json:"new,omitempty"`
	Published time.Time `json:"published"`
}

// Entry is one change from a project's log, as the home sends it to replicas.
type Entry struct {
	Seq        int64     `json:"seq"`
	Origin     string    `json:"origin,omitempty"`
	Type       string    `json:"type"`
	Actor      *Person   `json:"actor,omitempty"`
	Guest      string    `json:"guest,omitempty"`
	Published  time.Time `json:"published"`
	Number     int32     `json:"number,omitempty"`
	Ticket     *Ticket   `json:"ticket,omitempty"`
	History    []History `json:"history,omitempty"`
	Note       *Note     `json:"note,omitempty"`
	Attachment *Document `json:"attachment,omitempty"`
	Member     *Member   `json:"member,omitempty"`
	Share      *ShareDoc `json:"share,omitempty"`
	Name       string    `json:"name,omitempty"`
}

// ProjectDoc names a project.
type ProjectDoc struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	Key  string `json:"key"`
	Name string `json:"name"`
	Seq  int64  `json:"seq"`
}

// Snapshot is a whole project, for a server that starts keeping a replica.
// Seq is the last change it includes; the replica fetches the log after it.
type Snapshot struct {
	Project     ProjectDoc `json:"project"`
	Members     []Member   `json:"members"`
	Issues      []Ticket   `json:"issues"`
	Comments    []Note     `json:"comments"`
	History     []History  `json:"history"`
	Attachments []Document `json:"attachments"`
	Shares      []ShareDoc `json:"shares"`
}

// Activity is a request one server sends another's inbox.
type Activity struct {
	Context any    `json:"@context,omitempty"`
	ID      string `json:"id"`
	Type    string `json:"type"`
	Actor   string `json:"actor"`

	// Target is the project the activity is about.
	Target string `json:"target,omitempty"`

	// Since is the last change the sending replica applied, so the home can
	// answer with the changes after it.
	Since int64 `json:"since,omitempty"`

	// Object is what the activity creates, changes, or answers.
	Object json.RawMessage `json:"object,omitempty"`

	// For an Invite.
	Project *ProjectDoc `json:"project,omitempty"`
	Inviter *Person     `json:"inviter,omitempty"`
	Role    string      `json:"role,omitempty"`

	// For an Announce. MovedFrom is the project's URL at its old home, if it
	// moved here, so an old home that never heard can tell.
	Entries   []Entry `json:"entries,omitempty"`
	MovedFrom string  `json:"movedFrom,omitempty"`
}

// Edit is the object of an Update: the issue's number and the fields that
// changed. Old values let the home refuse an edit to text that changed since.
type Edit struct {
	Number int32 `json:"number"`

	Summary      *string  `json:"summary,omitempty"`
	OldSummary   *string  `json:"oldSummary,omitempty"`
	Content      *string  `json:"content,omitempty"`
	OldContent   *string  `json:"oldContent,omitempty"`
	StatusID     *int32   `json:"status,omitempty"`
	TypeID       *int32   `json:"issueType,omitempty"`
	SetPriority  bool     `json:"setPriority,omitempty"`
	PriorityID   *int32   `json:"priority,omitempty"`
	SetAssignee  bool     `json:"setAssignee,omitempty"`
	Assignee     string   `json:"assignee,omitempty"`
	SetParent    bool     `json:"setParent,omitempty"`
	Parent       *int32   `json:"parent,omitempty"`
	AddLabels    []string `json:"addLabels,omitempty"`
	RemoveLabels []string `json:"removeLabels,omitempty"`
	Comment      string   `json:"comment,omitempty"`
	CommentID    string   `json:"commentId,omitempty"`
}

// Answer is the home's reply to a change: Accept or Reject, with the log
// entries the replica hadn't applied, including the change itself.
type Answer struct {
	Type    string  `json:"type"`
	Object  string  `json:"object"`
	Result  string  `json:"result,omitempty"`
	Reason  string  `json:"reason,omitempty"`
	Code    string  `json:"code,omitempty"`
	Entries []Entry `json:"entries,omitempty"`
}

// Answer codes, for rejections the replica turns back into store errors.
const (
	codeStale     = "stale"
	codeCycle     = "cycle"
	codeReporter  = "reporter"
	codeChildren  = "children"
	codeLastAdmin = "lastAdmin"
)

// people turns memberships into the people behind them, looking each one up
// once.
type people struct {
	f     *Federation
	q     *db.Queries
	cache map[int64]db.MembershipPeopleRow
}

func (f *Federation) people(q *db.Queries) *people {
	return &people{f: f, q: q, cache: map[int64]db.MembershipPeopleRow{}}
}

// load looks up memberships the cache doesn't have yet, in one query.
func (p *people) load(ctx context.Context, ids ...int64) error {
	missing := make([]int64, 0, len(ids))

	for _, id := range ids {
		if _, ok := p.cache[id]; !ok {
			missing = append(missing, id)
		}
	}

	if len(missing) == 0 {
		return nil
	}

	rows, err := p.q.MembershipPeople(ctx, missing)
	if err != nil {
		return err
	}

	for _, row := range rows {
		p.cache[row.MembershipID] = row
	}

	return nil
}

func (p *people) person(ctx context.Context, membership *int64) (*Person, error) {
	if membership == nil {
		return nil, nil
	}

	if err := p.load(ctx, *membership); err != nil {
		return nil, err
	}

	row, ok := p.cache[*membership]
	if !ok {
		return nil, nil
	}

	person := p.f.personOf(row.Principal)

	if row.OwnerUsername != nil {
		owner := db.Principal{Username: *row.OwnerUsername, ActorUrl: row.OwnerActorUrl}
		if row.OwnerDisplayName != nil {
			owner.DisplayName = *row.OwnerDisplayName
		}

		person.Owner = p.f.personOf(owner)
	}

	return person, nil
}

// personOf is how a principal travels: its username on its own server, and
// that server's host.
func (f *Federation) personOf(p db.Principal) *Person {
	if p.ActorUrl == nil {
		return &Person{ID: f.UserActor(p.Username), Username: p.Username, Host: f.Host(), Name: p.DisplayName}
	}

	name, host := splitRemote(p.Username)

	return &Person{ID: *p.ActorUrl, Username: name, Host: host, Name: strings.TrimSuffix(p.DisplayName, " ("+host+")")}
}

// remoteDisplayName is how a person on another server shows here: their
// display name and their server, as in "Dan Smith (tasks.example.org)", so
// two people with one name on two servers can be told apart.
func remoteDisplayName(name, host string) string {
	suffix := " (" + host + ")"
	if strings.HasSuffix(name, suffix) {
		return name
	}

	return name + suffix
}

// splitRemote splits a remote username into the username on its server and
// the server's host.
func splitRemote(username string) (string, string) {
	before, after, ok := strings.CutLast(username, "@")
	if !ok {
		return username, ""
	}

	return before, after
}

// commentURL is the object URL of a comment, made here unless it has one from
// the server that made it.
func (f *Federation) commentURL(id int64, objectURL *string) string {
	if objectURL != nil {
		return *objectURL
	}

	return f.base() + "/federation/comments/" + strconv.FormatInt(id, 10)
}

// attachmentURL is the object URL of an attachment.
func (f *Federation) attachmentURL(id int64, objectURL *string) string {
	if objectURL != nil {
		return *objectURL
	}

	return f.base() + "/federation/attachments/" + strconv.FormatInt(id, 10)
}

// ticket turns a logged issue state into a Ticket.
func (f *Federation) ticket(ctx context.Context, p *people, s *store.IssueState) (*Ticket, error) {
	if s == nil {
		return nil, nil
	}

	reporter, err := p.person(ctx, &s.Reporter)
	if err != nil {
		return nil, err
	}

	assignee, err := p.person(ctx, s.Assignee)
	if err != nil {
		return nil, err
	}

	return &Ticket{
		Type: "Ticket", Number: s.Number, Summary: s.Summary, Content: s.Description, MediaType: "text/markdown",
		StatusID: s.StatusID, TypeID: s.TypeID, PriorityID: s.PriorityID, Reporter: reporter, Assignee: assignee,
		Parent: s.Parent, Labels: s.Labels, Published: s.Created, Updated: s.Updated,
	}, nil
}

// qualifyAssignee rewrites the usernames an assignee history entry records,
// which are this server's, into the name@host form other servers use.
func (f *Federation) qualifyAssignee(h store.HistoryEntry) store.HistoryEntry {
	if h.Field != "assignee" {
		return h
	}

	qualify := func(v *string) *string {
		if v == nil || strings.Contains(*v, "@") {
			return v
		}

		return new(RemoteUsername(*v, f.Host()))
	}

	h.Old, h.New = qualify(h.Old), qualify(h.New)

	return h
}

// localizeAssignee is qualifyAssignee in reverse, on the receiving server:
// its own users lose the host.
func (f *Federation) localizeAssignee(field string, v *string) *string {
	if field != "assignee" || v == nil {
		return v
	}

	if name, host := splitRemote(*v); strings.EqualFold(host, f.Host()) {
		return &name
	}

	return v
}

// entry turns a logged event into the entry replicas receive.
func (f *Federation) entry(ctx context.Context, p *people, row db.ProjectLog) (Entry, error) {
	var e store.Event
	if err := json.Unmarshal(row.Event, &e); err != nil {
		return Entry{}, err
	}

	out := Entry{Seq: row.Seq, Type: e.Type, Guest: e.Guest, Published: e.At, Number: e.Number, Name: e.Name}
	if row.Origin != nil {
		out.Origin = *row.Origin
	}

	var err error

	if out.Actor, err = p.person(ctx, e.Actor); err != nil {
		return Entry{}, err
	}

	if out.Ticket, err = f.ticket(ctx, p, e.Issue); err != nil {
		return Entry{}, err
	}

	for _, h := range e.History {
		h = f.qualifyAssignee(h)
		out.History = append(out.History, History{Number: e.Number, Actor: out.Actor, Guest: e.Guest, Field: h.Field, Old: h.Old, New: h.New, Published: e.At})
	}

	if c := e.Comment; c != nil {
		author, err := p.person(ctx, c.Author)
		if err != nil {
			return Entry{}, err
		}

		out.Note = &Note{
			Type: "Note", ID: f.commentURL(c.ID, c.ObjectURL), Number: e.Number, Author: author, Guest: c.Guest,
			Content: c.Body, Published: c.Created,
		}

		if c.Share != nil {
			out.Note.Share = f.shareURL(*c.Share, c.ShareURL)
		}
	}

	if a := e.Attachment; a != nil {
		uploader, err := p.person(ctx, &a.Uploader)
		if err != nil {
			return Entry{}, err
		}

		out.Attachment = &Document{
			Type: "Document", ID: f.attachmentURL(a.ID, a.ObjectURL), Number: e.Number, Uploader: uploader,
			Name: a.Filename, MediaType: a.MimeType, Size: a.Size, SHA256: a.SHA256, Published: a.Created,
		}
	}

	if e.Share != nil {
		if out.Share, err = f.shareDoc(ctx, p, e.Number, e.Share, e.Share.ObjectURL); err != nil {
			return Entry{}, err
		}
	}

	if m := e.Member; m != nil {
		person, err := p.person(ctx, &m.Membership)
		if err != nil {
			return Entry{}, err
		}

		if person != nil {
			out.Member = &Member{Person: *person, Role: m.Role, Removed: e.Type == store.EventMemberLeft}
		}
	}

	return out, nil
}

// entries reads the log after a sequence number, for a replica.
func (f *Federation) entries(ctx context.Context, q *db.Queries, projectID, after int64) ([]Entry, error) {
	rows, err := q.ProjectLogAfter(ctx, db.ProjectLogAfterParams{ProjectID: projectID, After: after, MaxEntries: maxEntries})
	if err != nil {
		return nil, err
	}

	p := f.people(q)
	out := make([]Entry, 0, len(rows))

	for _, row := range rows {
		e, err := f.entry(ctx, p, row)
		if err != nil {
			return nil, err
		}

		out = append(out, e)
	}

	return out, nil
}
