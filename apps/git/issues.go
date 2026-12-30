package git

// issues.go is the ISSUE noun on the native git plane: repository-scoped issue
// tracking, state transitions (open/closed), labels, and discussion comments.
// Every op is org- and project-scoped identically to pulls.go.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/mint"
	"hanzo.ai/cloud/sdk/text"
	"zap-proto.io/zip"
)

const (
	maxIssueTitle    = 300
	maxIssueBody     = 64 << 10
	maxIssueLabels   = 20
	maxIssueLabelLen = 64
)

// ── wire shapes ──────────────────────────────────────────────────────────────

// openIssueReq creates one issue in a repository.
type openIssueReq struct {
	// Name is the repo the issue belongs to, from the :name path segment.
	Name string `json:"name"`
	// Title is the one-line summary of the issue. Required.
	Title string `json:"title" url:"-"`
	// Body is the longer description. Optional.
	Body string `json:"body" url:"-"`
	// Labels categorizes the issue with up to 20 short tags. Optional.
	Labels []string `json:"labels" url:"-"`
}

// issueFilter lists a repository's issues, optionally narrowed by state and label.
type issueFilter struct {
	// Name is the repo, from the :name path segment.
	Name string `json:"name"`
	// State narrows the list to "open", "closed", or "all". Omit it for every issue.
	State string `json:"state"`
	// Label narrows the list to issues carrying this exact label.
	Label string `json:"label"`
}

// issueRef addresses one issue of one repo.
type issueRef struct {
	// Name is the repo, from the :name path segment.
	Name string `json:"name"`
	// Number is the issue's per-repo number, from the :number path segment.
	Number int64 `json:"number"`
}

// updateIssueReq updates mutable fields of one issue.
type updateIssueReq struct {
	// Name is the repo, from the :name path segment.
	Name string `json:"name"`
	// Number is the issue's per-repo number, from the :number path segment.
	Number int64 `json:"number"`
	// Title replaces the one-line summary when provided.
	Title *string `json:"title,omitempty" url:"-"`
	// Body replaces the longer description when provided.
	Body *string `json:"body,omitempty" url:"-"`
	// State transitions the issue to "open" or "closed" when provided.
	State *string `json:"state,omitempty" url:"-"`
	// Labels replaces the issue's label set when provided.
	Labels *[]string `json:"labels,omitempty" url:"-"`
}

// issueView is one issue in a repository.
type issueView struct {
	// Number is the issue's per-repo handle, dense from 1.
	Number int64 `json:"number"`
	// Repo is the repository the issue belongs to.
	Repo string `json:"repo"`
	// Title is the one-line summary.
	Title string `json:"title"`
	// Body is the longer description; empty when none was given.
	Body string `json:"body,omitempty"`
	// State is "open" or "closed".
	State string `json:"state"`
	// Labels are the issue's tags.
	Labels []string `json:"labels"`
	// Author is the validated user who opened the issue; empty when absent.
	Author string `json:"author,omitempty"`
	// CreatedAt is RFC 3339 UTC.
	CreatedAt string `json:"createdAt"`
	// UpdatedAt is RFC 3339 UTC.
	UpdatedAt string `json:"updatedAt"`
}

// issueList is the collection envelope for a repo's issues.
type issueList struct {
	// Data holds the repository's issues, newest number first.
	Data []issueView `json:"data"`
}

// createIssueCommentReq posts one discussion comment on an issue.
type createIssueCommentReq struct {
	// Name is the repo, from the :name path segment.
	Name string `json:"name"`
	// Number is the issue number, from the :number path segment.
	Number int64 `json:"number"`
	// Body is the comment text. Required.
	Body string `json:"body" url:"-"`
}

// issueCommentRef addresses one comment on an issue.
type issueCommentRef struct {
	// Name is the repo, from the :name path segment.
	Name string `json:"name"`
	// Number is the issue number, from the :number path segment.
	Number int64 `json:"number"`
	// ID is the comment identifier, from the :id path segment.
	ID string `json:"id"`
}

// issueCommentView is one discussion comment on an issue.
type issueCommentView struct {
	// ID is the comment's stable identifier ("isc_…").
	ID string `json:"id"`
	// Repo is the repository name.
	Repo string `json:"repo"`
	// IssueNumber is the issue's per-repo number.
	IssueNumber int64 `json:"issueNumber"`
	// Author is the validated user who posted the comment.
	Author string `json:"author,omitempty"`
	// Body is the comment text.
	Body string `json:"body"`
	// CreatedAt is RFC 3339 UTC.
	CreatedAt string `json:"createdAt"`
	// UpdatedAt is RFC 3339 UTC.
	UpdatedAt string `json:"updatedAt"`
}

// issueCommentList is the collection envelope for issue comments.
type issueCommentList struct {
	// Data holds the issue's comments, oldest first.
	Data []issueCommentView `json:"data"`
}

func normalizeLabels(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return []string{}, nil
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, l := range raw {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		if len(l) > maxIssueLabelLen {
			return nil, zip.ErrBadRequest(fmt.Sprintf("label exceeds %d bytes", maxIssueLabelLen))
		}
		if _, dup := seen[l]; dup {
			continue
		}
		seen[l] = struct{}{}
		out = append(out, l)
		if len(out) > maxIssueLabels {
			return nil, zip.ErrBadRequest(fmt.Sprintf("at most %d labels allowed", maxIssueLabels))
		}
	}
	return out, nil
}

func encodeLabels(labels []string) string {
	if len(labels) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(labels)
	return string(b)
}

func decodeLabels(raw string) []string {
	var labels []string
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &labels)
	}
	if labels == nil {
		return []string{}
	}
	return labels
}

func issueToView(v Issue) issueView {
	return issueView{
		Number: v.Number, Repo: v.Repo, Title: v.Title, Body: v.Body,
		State: v.State, Labels: decodeLabels(v.Labels), Author: v.Author,
		CreatedAt: text.Unix(v.CreatedAt), UpdatedAt: text.Unix(v.UpdatedAt),
	}
}

func issueCommentToView(v IssueComment) issueCommentView {
	return issueCommentView{
		ID: v.ID, Repo: v.Repo, IssueNumber: v.IssueNumber, Author: v.Author,
		Body: v.Body, CreatedAt: text.Unix(v.CreatedAt), UpdatedAt: text.Unix(v.UpdatedAt),
	}
}

// ── ops ──────────────────────────────────────────────────────────────────────

// openIssue creates a new issue in a repository and returns it with its per-repo
// number. Answers 201.
//
// Example: {"name": "widgets", "title": "cache misses on cold start", "labels": ["bug"]}
func (o ops) openIssue(ctx context.Context, in *openIssueReq) (*issueView, error) {
	t, name, herr := o.scoped(ctx, in.Name)
	if herr != nil {
		return nil, herr
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		return nil, zip.ErrBadRequest("title is required")
	}
	if len(title) > maxIssueTitle {
		return nil, zip.ErrBadRequest(fmt.Sprintf("title exceeds %d bytes", maxIssueTitle))
	}
	if len(in.Body) > maxIssueBody {
		return nil, zip.ErrBadRequest(fmt.Sprintf("body exceeds %d bytes", maxIssueBody))
	}
	labels, err := normalizeLabels(in.Labels)
	if err != nil {
		return nil, err
	}
	store, err := storeFor(o.s, t.org)
	if err != nil {
		return nil, internalErr(err)
	}
	now := time.Now().Unix()
	saved, err := store.CreateIssue(ctx, Issue{
		ID: mint.ID("iss"), Org: t.org, Project: t.project, Repo: name,
		Title: title, Body: in.Body, State: issueOpen, Labels: encodeLabels(labels),
		Author: t.user, CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		return nil, internalErr(err)
	}
	view := issueToView(saved)
	return &view, nil
}

// listIssues returns a repository's issues, newest number first. Narrow by
// ?state=open|closed|all and/or ?label=<tag>.
//
// Example: {"name": "widgets", "state": "open", "label": "bug"}
func (o ops) listIssues(ctx context.Context, in *issueFilter) (*issueList, error) {
	t, name, herr := o.scoped(ctx, in.Name)
	if herr != nil {
		return nil, herr
	}
	state := strings.TrimSpace(in.State)
	switch state {
	case "", "all":
		state = ""
	case issueOpen, issueClosed:
	default:
		return nil, zip.ErrBadRequest(`state must be "open", "closed", or "all"`)
	}
	label := strings.TrimSpace(in.Label)
	store, err := storeFor(o.s, t.org)
	if err != nil {
		return nil, internalErr(err)
	}
	rows, err := store.ListIssues(ctx, t.org, t.project, name, state)
	if err != nil {
		return nil, internalErr(err)
	}
	out := make([]issueView, 0, len(rows))
	for _, v := range rows {
		iv := issueToView(v)
		if label != "" && !slices.Contains(iv.Labels, label) {
			continue
		}
		out = append(out, iv)
	}
	return &issueList{Data: out}, nil
}

// getIssue returns one issue by its per-repo number.
//
// Example: {"name": "widgets", "number": 1}
func (o ops) getIssue(ctx context.Context, in *issueRef) (*issueView, error) {
	t, name, herr := o.scoped(ctx, in.Name)
	if herr != nil {
		return nil, herr
	}
	if in.Number <= 0 {
		return nil, zip.ErrBadRequest("number must be a positive integer")
	}
	store, err := storeFor(o.s, t.org)
	if err != nil {
		return nil, internalErr(err)
	}
	v, err := store.GetIssue(ctx, t.org, t.project, name, in.Number)
	if err != nil {
		return nil, zip.ErrNotFound("issue not found")
	}
	view := issueToView(v)
	return &view, nil
}

// updateIssue updates an issue's title, body, state ("open" or "closed"),
// and/or labels.
//
// Example: {"name": "widgets", "number": 1, "state": "closed", "labels": ["resolved"]}
func (o ops) updateIssue(ctx context.Context, in *updateIssueReq) (*issueView, error) {
	t, name, herr := o.scoped(ctx, in.Name)
	if herr != nil {
		return nil, herr
	}
	if in.Number <= 0 {
		return nil, zip.ErrBadRequest("number must be a positive integer")
	}
	if in.Title == nil && in.Body == nil && in.State == nil && in.Labels == nil {
		return nil, zip.ErrBadRequest("nothing to update (supported: title, body, state, labels)")
	}
	var patch IssuePatch
	if in.Title != nil {
		title := strings.TrimSpace(*in.Title)
		if title == "" {
			return nil, zip.ErrBadRequest("title is required")
		}
		if len(title) > maxIssueTitle {
			return nil, zip.ErrBadRequest(fmt.Sprintf("title exceeds %d bytes", maxIssueTitle))
		}
		patch.Title = &title
	}
	if in.Body != nil {
		if len(*in.Body) > maxIssueBody {
			return nil, zip.ErrBadRequest(fmt.Sprintf("body exceeds %d bytes", maxIssueBody))
		}
		b := *in.Body
		patch.Body = &b
	}
	if in.State != nil {
		st := strings.TrimSpace(*in.State)
		if st != issueOpen && st != issueClosed {
			return nil, zip.ErrBadRequest(`state must be "open" or "closed"`)
		}
		patch.State = &st
	}
	if in.Labels != nil {
		labels, err := normalizeLabels(*in.Labels)
		if err != nil {
			return nil, err
		}
		enc := encodeLabels(labels)
		patch.Labels = &enc
	}
	store, err := storeFor(o.s, t.org)
	if err != nil {
		return nil, internalErr(err)
	}
	updated, err := store.UpdateIssue(ctx, t.org, t.project, name, in.Number, patch, time.Now().Unix())
	if errors.Is(err, errNotFound) {
		return nil, zip.ErrNotFound("issue not found")
	}
	if err != nil {
		return nil, internalErr(err)
	}
	view := issueToView(updated)
	return &view, nil
}

// closeIssue transitions an open issue to closed. Closing an already-closed
// issue is refused with 409.
//
// Example: {"name": "widgets", "number": 1}
func (o ops) closeIssue(ctx context.Context, in *issueRef) (*issueView, error) {
	t, name, herr := o.scoped(ctx, in.Name)
	if herr != nil {
		return nil, herr
	}
	if in.Number <= 0 {
		return nil, zip.ErrBadRequest("number must be a positive integer")
	}
	store, err := storeFor(o.s, t.org)
	if err != nil {
		return nil, internalErr(err)
	}
	updated, err := store.SetIssueState(ctx, t.org, t.project, name, in.Number, issueOpen, issueClosed, time.Now().Unix())
	switch {
	case errors.Is(err, errNotFound):
		return nil, zip.ErrNotFound("issue not found")
	case errors.Is(err, errInvalidState):
		return nil, zip.ErrConflict("issue is already " + updated.State)
	case err != nil:
		return nil, internalErr(err)
	}
	view := issueToView(updated)
	return &view, nil
}

// reopenIssue transitions a closed issue back to open. Reopening an already-open
// issue is refused with 409.
//
// Example: {"name": "widgets", "number": 1}
func (o ops) reopenIssue(ctx context.Context, in *issueRef) (*issueView, error) {
	t, name, herr := o.scoped(ctx, in.Name)
	if herr != nil {
		return nil, herr
	}
	if in.Number <= 0 {
		return nil, zip.ErrBadRequest("number must be a positive integer")
	}
	store, err := storeFor(o.s, t.org)
	if err != nil {
		return nil, internalErr(err)
	}
	updated, err := store.SetIssueState(ctx, t.org, t.project, name, in.Number, issueClosed, issueOpen, time.Now().Unix())
	switch {
	case errors.Is(err, errNotFound):
		return nil, zip.ErrNotFound("issue not found")
	case errors.Is(err, errInvalidState):
		return nil, zip.ErrConflict("issue is already " + updated.State)
	case err != nil:
		return nil, internalErr(err)
	}
	view := issueToView(updated)
	return &view, nil
}

// listIssueComments returns every discussion comment on an issue, oldest first.
//
// Example: {"name": "widgets", "number": 1}
func (o ops) listIssueComments(ctx context.Context, in *issueRef) (*issueCommentList, error) {
	t, name, herr := o.scoped(ctx, in.Name)
	if herr != nil {
		return nil, herr
	}
	if in.Number <= 0 {
		return nil, zip.ErrBadRequest("number must be a positive integer")
	}
	store, err := storeFor(o.s, t.org)
	if err != nil {
		return nil, internalErr(err)
	}
	if _, err := store.GetIssue(ctx, t.org, t.project, name, in.Number); err != nil {
		return nil, zip.ErrNotFound("issue not found")
	}
	rows, err := store.ListIssueComments(ctx, t.org, t.project, name, in.Number)
	if err != nil {
		return nil, internalErr(err)
	}
	out := make([]issueCommentView, 0, len(rows))
	for _, v := range rows {
		out = append(out, issueCommentToView(v))
	}
	return &issueCommentList{Data: out}, nil
}

// createIssueComment posts a discussion comment on an issue and returns it.
// Answers 201.
//
// Example: {"name": "widgets", "number": 1, "body": "reproduced on main"}
func (o ops) createIssueComment(ctx context.Context, in *createIssueCommentReq) (*issueCommentView, error) {
	t, name, herr := o.scoped(ctx, in.Name)
	if herr != nil {
		return nil, herr
	}
	if in.Number <= 0 {
		return nil, zip.ErrBadRequest("number must be a positive integer")
	}
	body := strings.TrimSpace(in.Body)
	if body == "" {
		return nil, zip.ErrBadRequest("body is required")
	}
	if len(in.Body) > maxCommentBody {
		return nil, zip.ErrBadRequest(fmt.Sprintf("body exceeds %d bytes", maxCommentBody))
	}
	store, err := storeFor(o.s, t.org)
	if err != nil {
		return nil, internalErr(err)
	}
	if _, err := store.GetIssue(ctx, t.org, t.project, name, in.Number); err != nil {
		return nil, zip.ErrNotFound("issue not found")
	}
	now := time.Now().Unix()
	v := IssueComment{
		ID: mint.ID("isc"), Org: t.org, Project: t.project, Repo: name,
		IssueNumber: in.Number, Author: t.user, Body: in.Body,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := store.CreateIssueComment(ctx, v); err != nil {
		return nil, internalErr(err)
	}
	view := issueCommentToView(v)
	return &view, nil
}

// deleteIssueComment deletes one discussion comment on an issue. Answers 204
// with no body.
//
// Example: {"name": "widgets", "number": 1, "id": "isc_123"}
func (o ops) deleteIssueComment(ctx context.Context, in *issueCommentRef) (*cloud.Unit, error) {
	t, name, herr := o.scoped(ctx, in.Name)
	if herr != nil {
		return nil, herr
	}
	if in.Number <= 0 {
		return nil, zip.ErrBadRequest("number must be a positive integer")
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return nil, zip.ErrBadRequest("id is required")
	}
	store, err := storeFor(o.s, t.org)
	if err != nil {
		return nil, internalErr(err)
	}
	if _, err := store.GetIssue(ctx, t.org, t.project, name, in.Number); err != nil {
		return nil, zip.ErrNotFound("issue not found")
	}
	deleted, err := store.DeleteIssueComment(ctx, t.org, t.project, name, in.Number, id)
	if err != nil {
		return nil, internalErr(err)
	}
	if !deleted {
		return nil, zip.ErrNotFound("comment not found")
	}
	return nil, nil
}
