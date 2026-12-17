package federation

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"slices"
	"strconv"

	"github.com/leightweight/orca-tasks/internal/store"
	"github.com/leightweight/orca-tasks/internal/store/db"
)

// Federation sends a replica's changes to the project's home, which applies
// them and answers with the log entries the replica is missing, the change
// included. The replica applies those before the change returns, so the
// person who made it sees it straight away.
var _ store.Remote = (*Federation)(nil)

// send posts a change to a replica's home and applies its answer. A home that
// doesn't answer makes ErrHomeUnreachable; one that refuses the change makes
// a store error the caller can show.
func (f *Federation) send(ctx context.Context, project db.Project, actor int64, kind string, object any) (Answer, error) {
	principal, err := f.membershipPrincipal(ctx, actor)
	if err != nil {
		return Answer{}, err
	}

	return f.sendAs(ctx, project, f.UserActor(principal.Username), kind, object)
}

// sendAs is send for an actor URL, such as this server's own actor sending a
// guest's comment.
func (f *Federation) sendAs(ctx context.Context, project db.Project, actor, kind string, object any) (Answer, error) {
	if project.HomeUrl == nil || project.HomePeerID == nil {
		return Answer{}, store.ErrReplica
	}

	peer, err := f.Store.GetPeer(ctx, *project.HomePeerID)
	if err != nil {
		return Answer{}, err
	}

	if peer.RemovedAt != nil {
		return Answer{}, store.ErrHomeUnreachable
	}

	payload, err := json.Marshal(object)
	if err != nil {
		return Answer{}, err
	}

	activity := Activity{
		Context: activityStreams,
		ID:      f.newID(),
		Type:    kind,
		Actor:   actor,
		Target:  *project.HomeUrl,
		Since:   project.LogSeq,
		Object:  payload,
	}

	ctx, cancel := context.WithTimeout(ctx, replicaTimeout)
	defer cancel()

	var answer Answer

	err = f.Do(ctx, http.MethodPost, peer.BaseUrl+"/federation/inbox", activity, &answer)

	var remote *RemoteError

	var netErr net.Error

	switch {
	case errors.As(err, &netErr), errors.Is(err, context.DeadlineExceeded):
		return Answer{}, store.ErrHomeUnreachable
	case errors.As(err, &remote) && remote.Status >= 500:
		return Answer{}, store.ErrHomeUnreachable
	case errors.As(err, &remote):
		return Answer{}, &store.RejectedError{Reason: remote.Message}
	case err != nil:
		return Answer{}, err
	}

	return f.finish(ctx, project, answer)
}

// finish applies a home's answer to a change, and turns a rejection into the
// store error it stands for.
func (f *Federation) finish(ctx context.Context, project db.Project, answer Answer) (Answer, error) {
	if err := f.sync(context.WithoutCancel(ctx), project.ID, answer.Entries); err != nil {
		f.Log.Warn("applying the home's answer", "project", project.ID, "error", err)
	}

	if answer.Type == "Reject" {
		switch answer.Code {
		case codeStale:
			return answer, store.ErrStale
		case codeCycle:
			return answer, store.ErrParentCycle
		case codeReporter:
			return answer, store.ErrNotReporter
		case codeChildren:
			return answer, store.ErrHasChildren
		}

		return answer, &store.RejectedError{Reason: answer.Reason}
	}

	return answer, nil
}

// membershipPrincipal is the principal behind a membership.
func (f *Federation) membershipPrincipal(ctx context.Context, membership int64) (db.Principal, error) {
	rows, err := f.Store.MembershipPeople(ctx, []int64{membership})
	if err != nil {
		return db.Principal{}, err
	}

	if len(rows) == 0 || rows[0].Principal.PeerID != nil {
		return db.Principal{}, store.ErrReplica
	}

	return rows[0].Principal, nil
}

// personFor is how a membership's person travels, for an assignee.
func (f *Federation) personFor(ctx context.Context, membership int64) (*Person, error) {
	return f.people(f.Store.Queries).person(ctx, &membership)
}

// CreateIssue offers a new issue to the project's home.
func (f *Federation) CreateIssue(ctx context.Context, project db.Project, n store.NewIssue) (db.Issue, error) {
	t := Ticket{
		Type: "Ticket", Summary: n.Summary, Content: f.globalize(ctx, project, n.Description), MediaType: "text/markdown",
		StatusID: n.StatusID, TypeID: n.TypeID, PriorityID: n.PriorityID, Labels: store.CleanLabels(n.Labels),
	}

	if n.Assignee != nil {
		assignee, err := f.personFor(ctx, n.Assignee.MembershipID)
		if err != nil {
			return db.Issue{}, err
		}

		t.Assignee = assignee
	}

	if n.Parent != nil {
		t.Parent = &n.Parent.Number
	}

	answer, err := f.send(ctx, project, n.Reporter, "Offer", t)
	if err != nil {
		return db.Issue{}, err
	}

	number, err := strconv.ParseInt(answer.Result, 10, 32)
	if err != nil {
		return db.Issue{}, errors.New("the home didn't say which number it gave the issue")
	}

	return f.Store.GetIssueByNumber(ctx, db.GetIssueByNumberParams{ProjectID: project.ID, Number: int32(number)})
}

// UpdateIssue sends an edit to the project's home. A text edit carries the
// text it replaces, so the home refuses it if someone changed that text first.
func (f *Federation) UpdateIssue(ctx context.Context, project db.Project, actor int64, issue db.Issue, change store.IssueChange) error {
	e := Edit{
		Number: issue.Number, Summary: change.Summary, StatusID: change.StatusID,
		TypeID: change.TypeID, SetPriority: change.SetPriority, PriorityID: change.PriorityID,
		SetAssignee: change.SetAssignee, SetParent: change.SetParent, RemoveLabels: change.RemoveLabels,
	}

	if change.Summary != nil {
		e.OldSummary = cmpPtr(change.ExpectSummary, &issue.Summary)
	}

	if change.Description != nil {
		e.Content = new(f.globalize(ctx, project, *change.Description))
		e.OldContent = new(f.globalize(ctx, project, *cmpPtr(change.ExpectDescription, &issue.Description)))
	}

	if change.SetAssignee && change.Assignee != nil {
		assignee, err := f.personFor(ctx, change.Assignee.MembershipID)
		if err != nil {
			return err
		}

		if assignee != nil {
			e.Assignee = assignee.ID
		}
	}

	if change.SetParent && change.Parent != nil {
		e.Parent = &change.Parent.Number
	}

	// Labels travel as what was added and removed, so two people's label
	// changes both land.
	e.AddLabels = change.AddLabels

	if change.Labels != nil {
		wanted := store.CleanLabels(*change.Labels)

		for _, label := range wanted {
			if !slices.Contains(issue.Labels, label) {
				e.AddLabels = append(e.AddLabels, label)
			}
		}

		for _, label := range issue.Labels {
			if !slices.Contains(wanted, label) {
				e.RemoveLabels = append(e.RemoveLabels, label)
			}
		}
	}

	if change.Comment != "" {
		e.Comment = f.globalize(ctx, project, change.Comment)
		e.CommentID = f.base() + "/federation/notes/" + newToken()
	}

	_, err := f.send(ctx, project, actor, "Update", e)

	return err
}

// AddComment sends a comment to the project's home. The comment's URL is on
// this server, which made it.
func (f *Federation) AddComment(ctx context.Context, project db.Project, actor int64, issue db.Issue, body string) (db.Comment, error) {
	note := Note{Type: "Note", ID: f.base() + "/federation/notes/" + newToken(), Number: issue.Number, Content: f.globalize(ctx, project, body)}

	if _, err := f.send(ctx, project, actor, "Create", note); err != nil {
		return db.Comment{}, err
	}

	return f.Store.GetCommentByObjectURL(ctx, &note.ID)
}

// DeleteIssue asks the project's home to delete an issue.
func (f *Federation) DeleteIssue(ctx context.Context, project db.Project, principalID int64, issue db.Issue) error {
	m, err := f.Store.GetMembership(ctx, db.GetMembershipParams{ProjectID: project.ID, PrincipalID: principalID})
	if err != nil {
		return err
	}

	_, err = f.send(ctx, project, m.ID, "Delete", issue.Number)

	return err
}

func cmpPtr[T any](values ...*T) *T {
	for _, v := range values {
		if v != nil {
			return v
		}
	}

	return nil
}
