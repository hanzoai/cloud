package git

// pulls.go is the PROPOSAL noun on the native git plane.
//
// A branch could already be pushed here and read here, and that was the whole
// loop: an agent finished a run, advanced refs/heads/agent/<run>, and the work
// sat at an address with nothing to say about it. There was no way to state what
// the branch was FOR, no way to list what was waiting, and no way to say yes —
// so "an agent opens a pull request per issue" had to be answered by mirroring
// the repository to GitHub and asking GitHub (propose.go). A repository that
// lives only here had no endpoint at all.
//
// A pull request is METADATA plus TWO BRANCH NAMES. It is deliberately not a
// snapshot: base and head are short names, and they keep moving while the
// proposal is open, so merging asks the question again against the refs as they
// are now rather than against the refs as they were when someone typed a title.
//
// Merging itself lives in merge.go, on the other side of the boundary the
// Repository model draws: this file states proposals in branch names and
// revisions and never touches a plumbing.Hash.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/mint"
	"hanzo.ai/cloud/sdk/text"
	"zap-proto.io/zip"
)

// What a proposal, comment, or review may carry. Neither is a place to park a
// payload, and the rows live in the org's store alongside repo metadata.
const (
	maxPullTitle   = 300
	maxPullBody    = 64 << 10
	maxCommentBody = 64 << 10
)

// The three review decisions a pull request review may record.
const (
	reviewApproved         = "approved"
	reviewChangesRequested = "changes_requested"
	reviewCommented        = "commented"
)

// ── wire shapes ──────────────────────────────────────────────────────────────

// openReq proposes head for merging into base.
type openReq struct {
	// Name is the repo the proposal belongs to, from the :name path segment.
	Name string `json:"name"`
	// Title is the one-line summary of what is being proposed. Required.
	Title string `json:"title"`
	// Body is the longer description. Optional.
	Body string `json:"body"`
	// Head is the branch holding the work, by short name (agent/fix-503).
	// Required, and must already exist.
	Head string `json:"head"`
	// Base is the branch the work is proposed INTO, by short name. Defaults to
	// the repo's default branch, which is where a proposal goes when nobody says
	// otherwise.
	Base string `json:"base"`
}

// pullRef addresses one proposal of one repo.
type pullRef struct {
	// Name is the repo, from the :name path segment.
	Name string `json:"name"`
	// Number is the proposal's per-repo number, from the :number path segment.
	Number int64 `json:"number"`
}

// pullFilter lists a repo's proposals, optionally narrowed to one state.
type pullFilter struct {
	// Name is the repo, from the :name path segment.
	Name string `json:"name"`
	// State narrows the list to "open", "closed", "merged", or "all". Omit it for every proposal.
	State string `json:"state"`
}

// updatePullReq updates mutable fields of one pull request.
type updatePullReq struct {
	// Name is the repo, from the :name path segment.
	Name string `json:"name"`
	// Number is the proposal's per-repo number, from the :number path segment.
	Number int64 `json:"number"`
	// Title replaces the one-line summary when provided.
	Title *string `json:"title,omitempty" url:"-"`
	// Body replaces the longer description when provided.
	Body *string `json:"body,omitempty" url:"-"`
	// Base retargets the destination branch when provided; must exist and differ from head.
	Base *string `json:"base,omitempty" url:"-"`
	// State transitions the proposal between "open" and "closed"; refused on merged pulls.
	State *string `json:"state,omitempty" url:"-"`
}

// diffFileView is one changed file in a pull request diff.
type diffFileView struct {
	// Path is the file's repo-relative path after the change (or before it for deletions).
	Path string `json:"path"`
	// OldPath is the previous path when Status is "renamed".
	OldPath string `json:"oldPath,omitempty"`
	// Status is "added", "modified", "deleted", or "renamed".
	Status string `json:"status"`
	// Additions is the number of lines added in this file.
	Additions int `json:"additions"`
	// Deletions is the number of lines removed in this file.
	Deletions int `json:"deletions"`
	// Binary marks a file whose content is binary rather than text.
	Binary bool `json:"binary,omitempty"`
}

// pullDiffView is the unified diff and file summary for one pull request.
type pullDiffView struct {
	// Number is the pull request's per-repo number.
	Number int64 `json:"number"`
	// Base is the target branch name.
	Base string `json:"base"`
	// Head is the source branch name.
	Head string `json:"head"`
	// BaseRev is the commit hash currently at Base.
	BaseRev string `json:"baseRev"`
	// HeadRev is the commit hash currently at Head.
	HeadRev string `json:"headRev"`
	// Diff is the unified diff text, capped at 1 MiB.
	Diff string `json:"diff"`
	// Truncated is true when the diff exceeded the 1 MiB response cap.
	Truncated bool `json:"truncated"`
	// Files lists every changed file with its status and line counts.
	Files []diffFileView `json:"files"`
	// Additions is the total number of lines added across all text files.
	Additions int `json:"additions"`
	// Deletions is the total number of lines removed across all text files.
	Deletions int `json:"deletions"`
	// ChangedFiles is the count of files touched by the diff.
	ChangedFiles int `json:"changedFiles"`
}

// createPullCommentReq posts one comment on a pull request.
type createPullCommentReq struct {
	// Name is the repo, from the :name path segment.
	Name string `json:"name"`
	// Number is the pull request number, from the :number path segment.
	Number int64 `json:"number"`
	// Body is the comment text. Required.
	Body string `json:"body" url:"-"`
}

// pullCommentRef addresses one comment on a pull request.
type pullCommentRef struct {
	// Name is the repo, from the :name path segment.
	Name string `json:"name"`
	// Number is the pull request number, from the :number path segment.
	Number int64 `json:"number"`
	// ID is the comment identifier, from the :id path segment.
	ID string `json:"id"`
}

// pullCommentView is one discussion comment on a pull request.
type pullCommentView struct {
	// ID is the comment's stable identifier ("prc_…").
	ID string `json:"id"`
	// Repo is the repository name.
	Repo string `json:"repo"`
	// PullNumber is the pull request's per-repo number.
	PullNumber int64 `json:"pullNumber"`
	// Author is the validated user who posted the comment.
	Author string `json:"author,omitempty"`
	// Body is the comment text.
	Body string `json:"body"`
	// CreatedAt is RFC 3339 UTC.
	CreatedAt string `json:"createdAt"`
	// UpdatedAt is RFC 3339 UTC.
	UpdatedAt string `json:"updatedAt"`
}

// pullCommentList is the collection envelope for pull request comments.
type pullCommentList struct {
	// Data holds the pull request's comments, oldest first.
	Data []pullCommentView `json:"data"`
}

// createPullReviewReq submits a review decision on a pull request.
type createPullReviewReq struct {
	// Name is the repo, from the :name path segment.
	Name string `json:"name"`
	// Number is the pull request number, from the :number path segment.
	Number int64 `json:"number"`
	// State is the review decision: "approved", "changes_requested", or "commented". Required.
	State string `json:"state" url:"-"`
	// Body is an optional review note accompanying the decision.
	Body string `json:"body" url:"-"`
}

// pullReviewView is one submitted review on a pull request.
type pullReviewView struct {
	// ID is the review's stable identifier ("prv_…").
	ID string `json:"id"`
	// Repo is the repository name.
	Repo string `json:"repo"`
	// PullNumber is the pull request's per-repo number.
	PullNumber int64 `json:"pullNumber"`
	// Author is the validated user who submitted the review.
	Author string `json:"author,omitempty"`
	// State is "approved", "changes_requested", or "commented".
	State string `json:"state"`
	// Body is the review note; empty when omitted.
	Body string `json:"body,omitempty"`
	// CreatedAt is RFC 3339 UTC.
	CreatedAt string `json:"createdAt"`
}

// pullReviewList is the collection envelope for pull request reviews.
type pullReviewList struct {
	// Data holds the pull request's reviews, oldest first.
	Data []pullReviewView `json:"data"`
}

// pullView is one proposal: what was asked, and what came of it.
type pullView struct {
	// Number is the proposal's per-repo handle, dense from 1.
	Number int64 `json:"number"`
	// Repo is the repository the proposal belongs to.
	Repo string `json:"repo"`
	// Title is the one-line summary.
	Title string `json:"title"`
	// Body is the longer description; empty when none was given.
	Body string `json:"body,omitempty"`
	// Head is the branch holding the work.
	Head string `json:"head"`
	// Base is the branch the work is proposed into.
	Base string `json:"base"`
	// State is "open", "closed", or "merged".
	State string `json:"state"`
	// Author is the user who opened it; empty for a caller with no user.
	Author string `json:"author,omitempty"`
	// MergedRev is what base points at now that the merge landed. Empty while
	// the proposal is open.
	MergedRev string `json:"mergedRev,omitempty"`
	// CreatedAt is RFC 3339 UTC.
	CreatedAt string `json:"createdAt"`
	// UpdatedAt is RFC 3339 UTC.
	UpdatedAt string `json:"updatedAt"`
}

// pullList is the collection envelope for a repo's proposals.
type pullList struct {
	// Data holds the repo's pull requests, newest number first.
	Data []pullView `json:"data"`
}

func pullToView(v Pull) pullView {
	return pullView{
		Number: v.Number, Repo: v.Repo, Title: v.Title, Body: v.Body,
		Head: v.Head, Base: v.Base, State: v.State, Author: v.Author,
		MergedRev: v.MergedRev,
		CreatedAt: text.Unix(v.CreatedAt), UpdatedAt: text.Unix(v.UpdatedAt),
	}
}

func pullCommentToView(v PullComment) pullCommentView {
	return pullCommentView{
		ID: v.ID, Repo: v.Repo, PullNumber: v.PullNumber, Author: v.Author,
		Body: v.Body, CreatedAt: text.Unix(v.CreatedAt), UpdatedAt: text.Unix(v.UpdatedAt),
	}
}

func pullReviewToView(v PullReview) pullReviewView {
	return pullReviewView{
		ID: v.ID, Repo: v.Repo, PullNumber: v.PullNumber, Author: v.Author,
		State: v.State, Body: v.Body, CreatedAt: text.Unix(v.CreatedAt),
	}
}

// ── ops ──────────────────────────────────────────────────────────────────────

// openPull proposes a branch for merging and returns it with its number. Answers
// 201. Both branches must already exist — a proposal naming a branch nobody
// pushed is a typo, not a plan — and base defaults to the repo's default branch.
//
// Proposing the same head into the same base twice is a 409 while the first
// proposal is still open, so a retried agent run leaves ONE thing to review
// rather than a pile of identical ones. A repo outside the caller's scope is a
// 404, exactly as reading it is.
//
// Example: {"name": "widgets", "title": "cache the catalog read",
//
//	"head": "agent/cache-catalog", "base": "main"}
func (o ops) openPull(ctx context.Context, in *openReq) (*pullView, error) {
	t, name, herr := o.scoped(ctx, in.Name)
	if herr != nil {
		return nil, herr
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		return nil, zip.ErrBadRequest("title is required")
	}
	if len(title) > maxPullTitle {
		return nil, zip.ErrBadRequest(fmt.Sprintf("title exceeds %d bytes", maxPullTitle))
	}
	if len(in.Body) > maxPullBody {
		return nil, zip.ErrBadRequest(fmt.Sprintf("body exceeds %d bytes", maxPullBody))
	}
	store, err := storeFor(o.s, t.org)
	if err != nil {
		return nil, internalErr(err)
	}
	meta, err := store.Get(ctx, t.org, t.project, name)
	if err != nil {
		return nil, zip.ErrNotFound("repo not found")
	}

	head := strings.TrimSpace(in.Head)
	if !branchRE.MatchString(head) {
		return nil, zip.ErrBadRequest("head must be a branch name")
	}
	base := strings.TrimSpace(in.Base)
	if base == "" {
		base = cmp.Or(strings.TrimSpace(meta.DefaultBranch), defaultBranchName)
	}
	if !branchRE.MatchString(base) {
		return nil, zip.ErrBadRequest("base must be a branch name")
	}
	if head == base {
		return nil, zip.ErrBadRequest("head and base are the same branch")
	}
	if !branchExists(ctx, o, t, name, head) {
		return nil, zip.ErrBadRequest("head branch does not exist: " + head)
	}
	if !branchExists(ctx, o, t, name, base) {
		return nil, zip.ErrBadRequest("base branch does not exist: " + base)
	}

	now := time.Now().Unix()
	saved, err := store.CreatePull(ctx, Pull{
		ID: mint.ID("pr"), Org: t.org, Project: t.project, Repo: name,
		Title: title, Body: in.Body, Base: base, Head: head,
		State: pullOpen, Author: t.user, CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		if errors.Is(err, errConflict) {
			return nil, zip.ErrConflict("an open pull request already proposes " + head + " into " + base)
		}
		return nil, internalErr(err)
	}
	view := pullToView(saved)
	return &view, nil
}

// listPulls returns a repo's pull requests, newest number first — what is
// waiting to be reviewed, what was closed, and what has already landed. Narrow
// it with ?state=open, ?state=closed, ?state=merged, or ?state=all; omit state
// for every proposal.
//
// Example: {"name": "widgets", "state": "open"}
//
//	Response: {"data": [{"number": 4, "repo": "widgets",
//		"title": "cache the catalog read", "head": "agent/cache-catalog",
//		"base": "main", "state": "open", "createdAt": "2026-08-07T10:00:00Z",
//		"updatedAt": "2026-08-07T10:00:00Z"}]}
func (o ops) listPulls(ctx context.Context, in *pullFilter) (*pullList, error) {
	t, name, herr := o.scoped(ctx, in.Name)
	if herr != nil {
		return nil, herr
	}
	state := strings.TrimSpace(in.State)
	switch state {
	case "", "all":
		state = ""
	case pullOpen, pullClosed, pullMerged:
	default:
		return nil, zip.ErrBadRequest(`state must be "open", "closed", "merged", or "all"`)
	}
	store, err := storeFor(o.s, t.org)
	if err != nil {
		return nil, internalErr(err)
	}
	rows, err := store.ListPulls(ctx, t.org, t.project, name, state)
	if err != nil {
		return nil, internalErr(err)
	}
	out := make([]pullView, 0, len(rows))
	for _, v := range rows {
		out = append(out, pullToView(v))
	}
	return &pullList{Data: out}, nil
}

// getPull returns one pull request by its per-repo number. A number belonging to
// another tenant's repo is not found, exactly as the repo itself is not.
//
// Example: {"name": "widgets", "number": 4}
func (o ops) getPull(ctx context.Context, in *pullRef) (*pullView, error) {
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
	v, err := store.GetPull(ctx, t.org, t.project, name, in.Number)
	if err != nil {
		return nil, zip.ErrNotFound("pull request not found")
	}
	view := pullToView(v)
	return &view, nil
}

// mergePull merges an open pull request by FAST-FORWARDING base to head, and
// answers the proposal in its merged state with the revision base now points at.
//
// It merges only when base is already an ancestor of head — the case where head
// contains every commit base has, so moving the branch loses nothing and invents
// nothing. When base has moved on independently, this REFUSES with 409 and says
// so: a real three-way merge is not implemented here, and reporting one would
// claim a result these bytes do not produce. Rebase head onto base and merge
// again.
//
// The move is judged by the same ref policy a `git push` of it would face, and
// fires the same build and notify reactions, so merging is not a way around
// either. Merging an already-merged proposal is a 409.
//
// Example: {"name": "widgets", "number": 4}
func (o ops) mergePull(ctx context.Context, in *pullRef) (*pullView, error) {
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
	if r, err := store.Get(ctx, t.org, t.project, name); err == nil {
		if k, ok := linkOf(r); ok {
			// A merge is a ref write, and a linked repository's refs are its host's.
			return nil, zip.ErrConflict("this repository's history is on " + host(k.CloneURL) + ": merge there")
		}
	}
	p, err := store.GetPull(ctx, t.org, t.project, name, in.Number)
	if err != nil {
		return nil, zip.ErrNotFound("pull request not found")
	}
	if p.State != pullOpen {
		return nil, zip.ErrConflict("pull request is already " + p.State)
	}

	rev, err := fastForward(o, ctx, t, name, p)
	if err != nil {
		return nil, err
	}
	// The row is settled AFTER the ref moved. MarkMerged's own `state=open`
	// guard is what makes two concurrent merges resolve to one.
	merged, err := store.MarkMerged(ctx, t.org, t.project, name, p.Number, rev, time.Now().Unix())
	if err != nil {
		return nil, internalErr(err)
	}
	if !merged {
		return nil, zip.ErrConflict("pull request was merged concurrently")
	}
	p.State, p.MergedRev, p.UpdatedAt = pullMerged, rev, time.Now().Unix()
	view := pullToView(p)
	return &view, nil
}

// updatePull updates a pull request's title, body, base branch, and/or state
// ("open" or "closed"). Changing state or base on a merged pull request is
// refused with 409, and reopening or retargeting base checks that no other open
// pull request already proposes the same head into base.
//
// Example: {"name": "widgets", "number": 4, "title": "cache catalog reads"}
func (o ops) updatePull(ctx context.Context, in *updatePullReq) (*pullView, error) {
	t, name, herr := o.scoped(ctx, in.Name)
	if herr != nil {
		return nil, herr
	}
	if in.Number <= 0 {
		return nil, zip.ErrBadRequest("number must be a positive integer")
	}
	if in.Title == nil && in.Body == nil && in.Base == nil && in.State == nil {
		return nil, zip.ErrBadRequest("nothing to update (supported: title, body, base, state)")
	}

	var patch PullPatch
	if in.Title != nil {
		title := strings.TrimSpace(*in.Title)
		if title == "" {
			return nil, zip.ErrBadRequest("title is required")
		}
		if len(title) > maxPullTitle {
			return nil, zip.ErrBadRequest(fmt.Sprintf("title exceeds %d bytes", maxPullTitle))
		}
		patch.Title = &title
	}
	if in.Body != nil {
		if len(*in.Body) > maxPullBody {
			return nil, zip.ErrBadRequest(fmt.Sprintf("body exceeds %d bytes", maxPullBody))
		}
		b := *in.Body
		patch.Body = &b
	}
	if in.State != nil {
		st := strings.TrimSpace(*in.State)
		if st != pullOpen && st != pullClosed {
			return nil, zip.ErrBadRequest(`state must be "open" or "closed"`)
		}
		patch.State = &st
	}

	store, err := storeFor(o.s, t.org)
	if err != nil {
		return nil, internalErr(err)
	}
	cur, err := store.GetPull(ctx, t.org, t.project, name, in.Number)
	if err != nil {
		return nil, zip.ErrNotFound("pull request not found")
	}
	if in.Base != nil {
		if cur.State == pullMerged {
			return nil, zip.ErrConflict("cannot change base of a merged pull request")
		}
		base := strings.TrimSpace(*in.Base)
		if !branchRE.MatchString(base) {
			return nil, zip.ErrBadRequest("base must be a branch name")
		}
		if base == cur.Head {
			return nil, zip.ErrBadRequest("head and base are the same branch")
		}
		if !branchExists(ctx, o, t, name, base) {
			return nil, zip.ErrBadRequest("base branch does not exist: " + base)
		}
		patch.Base = &base
	}

	updated, err := store.UpdatePull(ctx, t.org, t.project, name, in.Number, patch, time.Now().Unix())
	switch {
	case errors.Is(err, errNotFound):
		return nil, zip.ErrNotFound("pull request not found")
	case errors.Is(err, errInvalidState):
		return nil, zip.ErrConflict("cannot modify state or base of a merged pull request")
	case errors.Is(err, errConflict):
		base := cur.Base
		if patch.Base != nil {
			base = *patch.Base
		}
		return nil, zip.ErrConflict("an open pull request already proposes " + cur.Head + " into " + base)
	case err != nil:
		return nil, internalErr(err)
	}
	view := pullToView(updated)
	return &view, nil
}

// closePull closes an open pull request without merging it. Closing a pull
// request that is already closed or merged is refused with 409.
//
// Example: {"name": "widgets", "number": 4}
func (o ops) closePull(ctx context.Context, in *pullRef) (*pullView, error) {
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
	updated, err := store.ClosePull(ctx, t.org, t.project, name, in.Number, time.Now().Unix())
	switch {
	case errors.Is(err, errNotFound):
		return nil, zip.ErrNotFound("pull request not found")
	case errors.Is(err, errInvalidState):
		return nil, zip.ErrConflict("pull request is already " + updated.State)
	case err != nil:
		return nil, internalErr(err)
	}
	view := pullToView(updated)
	return &view, nil
}

// reopenPull reopens a closed pull request. Reopening a merged or already-open
// pull request is refused with 409, as is reopening when another open pull
// request already proposes the same head into base.
//
// Example: {"name": "widgets", "number": 4}
func (o ops) reopenPull(ctx context.Context, in *pullRef) (*pullView, error) {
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
	updated, err := store.ReopenPull(ctx, t.org, t.project, name, in.Number, time.Now().Unix())
	switch {
	case errors.Is(err, errNotFound):
		return nil, zip.ErrNotFound("pull request not found")
	case errors.Is(err, errInvalidState):
		return nil, zip.ErrConflict("pull request is already " + updated.State)
	case errors.Is(err, errConflict):
		return nil, zip.ErrConflict("an open pull request already proposes " + updated.Head + " into " + updated.Base)
	case err != nil:
		return nil, internalErr(err)
	}
	view := pullToView(updated)
	return &view, nil
}

// pullDiff returns the unified diff and changed-file summary between the pull
// request's base and head branches. The unified diff text is capped at 1 MiB
// with truncated=true when larger.
//
// Example: {"name": "widgets", "number": 4}
func (o ops) pullDiff(ctx context.Context, in *pullRef) (*pullDiffView, error) {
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
	p, err := store.GetPull(ctx, t.org, t.project, name, in.Number)
	if err != nil {
		return nil, zip.ErrNotFound("pull request not found")
	}
	return diffPull(o, ctx, t, name, p)
}

// listPullComments returns every discussion comment on a pull request, oldest
// first.
//
// Example: {"name": "widgets", "number": 4}
func (o ops) listPullComments(ctx context.Context, in *pullRef) (*pullCommentList, error) {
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
	if _, err := store.GetPull(ctx, t.org, t.project, name, in.Number); err != nil {
		return nil, zip.ErrNotFound("pull request not found")
	}
	rows, err := store.ListPullComments(ctx, t.org, t.project, name, in.Number)
	if err != nil {
		return nil, internalErr(err)
	}
	out := make([]pullCommentView, 0, len(rows))
	for _, v := range rows {
		out = append(out, pullCommentToView(v))
	}
	return &pullCommentList{Data: out}, nil
}

// createPullComment posts a discussion comment on a pull request and returns it.
// Answers 201.
//
// Example: {"name": "widgets", "number": 4, "body": "looks clean"}
func (o ops) createPullComment(ctx context.Context, in *createPullCommentReq) (*pullCommentView, error) {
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
	if _, err := store.GetPull(ctx, t.org, t.project, name, in.Number); err != nil {
		return nil, zip.ErrNotFound("pull request not found")
	}
	now := time.Now().Unix()
	v := PullComment{
		ID: mint.ID("prc"), Org: t.org, Project: t.project, Repo: name,
		PullNumber: in.Number, Author: t.user, Body: in.Body,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := store.CreatePullComment(ctx, v); err != nil {
		return nil, internalErr(err)
	}
	view := pullCommentToView(v)
	return &view, nil
}

// deletePullComment deletes one discussion comment on a pull request. Answers
// 204 with no body.
//
// Example: {"name": "widgets", "number": 4, "id": "prc_123"}
func (o ops) deletePullComment(ctx context.Context, in *pullCommentRef) (*cloud.Unit, error) {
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
	if _, err := store.GetPull(ctx, t.org, t.project, name, in.Number); err != nil {
		return nil, zip.ErrNotFound("pull request not found")
	}
	deleted, err := store.DeletePullComment(ctx, t.org, t.project, name, in.Number, id)
	if err != nil {
		return nil, internalErr(err)
	}
	if !deleted {
		return nil, zip.ErrNotFound("comment not found")
	}
	return nil, nil
}

// listPullReviews returns every submitted review on a pull request, oldest
// first.
//
// Example: {"name": "widgets", "number": 4}
func (o ops) listPullReviews(ctx context.Context, in *pullRef) (*pullReviewList, error) {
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
	if _, err := store.GetPull(ctx, t.org, t.project, name, in.Number); err != nil {
		return nil, zip.ErrNotFound("pull request not found")
	}
	rows, err := store.ListPullReviews(ctx, t.org, t.project, name, in.Number)
	if err != nil {
		return nil, internalErr(err)
	}
	out := make([]pullReviewView, 0, len(rows))
	for _, v := range rows {
		out = append(out, pullReviewToView(v))
	}
	return &pullReviewList{Data: out}, nil
}

// createPullReview submits a review decision ("approved", "changes_requested",
// or "commented") with an optional body on a pull request. Answers 201.
//
// Example: {"name": "widgets", "number": 4, "state": "approved", "body": "lgtm"}
func (o ops) createPullReview(ctx context.Context, in *createPullReviewReq) (*pullReviewView, error) {
	t, name, herr := o.scoped(ctx, in.Name)
	if herr != nil {
		return nil, herr
	}
	if in.Number <= 0 {
		return nil, zip.ErrBadRequest("number must be a positive integer")
	}
	state := strings.TrimSpace(in.State)
	switch state {
	case reviewApproved, reviewChangesRequested, reviewCommented:
	default:
		return nil, zip.ErrBadRequest(`state must be "approved", "changes_requested", or "commented"`)
	}
	if len(in.Body) > maxCommentBody {
		return nil, zip.ErrBadRequest(fmt.Sprintf("body exceeds %d bytes", maxCommentBody))
	}
	store, err := storeFor(o.s, t.org)
	if err != nil {
		return nil, internalErr(err)
	}
	if _, err := store.GetPull(ctx, t.org, t.project, name, in.Number); err != nil {
		return nil, zip.ErrNotFound("pull request not found")
	}
	v := PullReview{
		ID: mint.ID("prv"), Org: t.org, Project: t.project, Repo: name,
		PullNumber: in.Number, Author: t.user, State: state, Body: in.Body,
		CreatedAt: time.Now().Unix(),
	}
	if err := store.CreatePullReview(ctx, v); err != nil {
		return nil, internalErr(err)
	}
	view := pullReviewToView(v)
	return &view, nil
}
