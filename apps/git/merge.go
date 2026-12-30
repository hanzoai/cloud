package git

// merge.go is the one operation a pull request performs on the repository:
// advance base to head. It sits beside gitbackend.go, push.go and storage.go on
// the go-git side of the boundary the Repository model draws (repository.go), so
// the control plane above it — pulls.go — states proposals in branch names and
// revisions and never touches a plumbing.Hash.
//
// # Fast-forward only, and it says so
//
// A three-way merge needs a tree-level merge with conflict detection, which
// go-git v5 does not implement; writing one here would be writing a merge engine
// rather than a pull request. So base moves to head exactly when base is already
// an ancestor of head — head then contains every commit base had, so the move
// loses nothing and invents nothing — and every other case is REFUSED, naming
// the reason and the fix. The refusal is the honest half: the alternative is an
// op reporting a merge for a base whose commits are nowhere in the result.
//
// # A merge is a push, and is judged as one
//
// Advancing base is a ref write, and a ref write that skipped the ref policy
// would be a way around it — the hole push.go closed when the policy guarded
// only receive-pack. The move is therefore stated as the same refCommand the
// wire endpoint parses out of pkt-lines, judged by the same checkRefPolicy, and it
// fires the same reactions, because a branch that moved is a branch that moved
// whichever endpoint moved it.

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	gogitstorage "github.com/go-git/go-git/v5/storage"
	"github.com/go-git/go-git/v5/utils/merkletrie"
	"hanzo.ai/cloud/apps/git/objects"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// branchExists reports whether a branch is present in the repo — what "head must
// already exist" is checked with, so a proposal cannot name a branch nobody
// pushed.
func branchExists(ctx context.Context, o ops, t tenant, repo, branch string) bool {
	st, err := storerNamed(ctx, o.s, t.org, t.project, repo)
	if err != nil {
		return false
	}
	_, err = st.Reference(plumbing.NewBranchReferenceName(branch))
	return err == nil
}

// fastForward moves base to head when base is an ancestor of it, and returns
// what base points at afterwards. It is the ONLY thing a pull request writes.
//
// The returned errors are the op's: this is reached from exactly one caller, and
// keeping the refusal text beside the condition that produces it is what stops
// the two from drifting.
func fastForward(o ops, ctx context.Context, t tenant, repo string, p Pull) (string, error) {
	st, err := storerNamed(ctx, o.s, t.org, t.project, repo)
	if err != nil {
		return "", internalErr(err)
	}
	baseName := plumbing.NewBranchReferenceName(p.Base)
	base, err := st.Reference(baseName)
	if err != nil {
		return "", zip.ErrConflict("base branch no longer exists: " + p.Base)
	}
	head, err := st.Reference(plumbing.NewBranchReferenceName(p.Head))
	if err != nil {
		return "", zip.ErrConflict("head branch no longer exists: " + p.Head)
	}
	// Already the same commit: head's work IS what base points at, so there is
	// nothing to move. This is also how a merge that moved the ref and then
	// failed to settle its row converges on a retry.
	if base.Hash() == head.Hash() {
		return base.Hash().String(), nil
	}
	// git reads the commit-graph. Walking the commits here reads every one of
	// them and ignores that graph: 115ms for 4,000 commits against 32ms, and
	// the walk grows with the history while merge-base does not.
	//
	// A repository kept in the store has no commit-graph, and go-git walks it.
	bare := o.s.State.storage.absRepoPath(t.org, t.project, repo)
	rp, inStore := st.(*objects.Repo)
	var ff bool
	if inStore {
		ff, err = ancestorIn(rp, base.Hash(), head.Hash())
	} else {
		ff, err = ancestor(ctx, bare, base.Hash().String(), head.Hash().String())
	}
	if err != nil {
		return "", internalErr(fmt.Errorf("walk history: %w", err))
	}
	if !ff {
		return "", zip.ErrConflict(fmt.Sprintf(
			"%s has commits %s does not contain, so merging them needs a three-way merge; "+
				"Hanzo Factory fast-forwards only and nothing was written. Rebase %s onto %s and merge again.",
			p.Base, p.Head, p.Head, p.Base))
	}

	// THE REF POLICY, on the merge endpoint. Its refusal answers 400, which is what
	// pushFiles answers for the identical refusal (push.go maps errBadInput).
	// Two endpoints, one policy, one status.
	cmd := refCommand{Old: base.Hash().String(), New: head.Hash().String(), Ref: baseName.String()}
	defaultBranch := ""
	if inStore {
		defaultBranch = headBranch(rp)
	} else {
		defaultBranch = defaultBranchOf(ctx, bare)
	}
	if verr := checkRefPolicy([]refCommand{cmd}, defaultBranch, ""); verr != nil {
		return "", zip.ErrBadRequest(verr.Error())
	}

	// Compare-and-set, not set: base is read above and written here, and in
	// between it can move under a concurrent push. Handing go-git the value we
	// judged makes the write FAIL rather than silently discard that push.
	if err := st.CheckAndSetReference(plumbing.NewHashReference(baseName, head.Hash()), base); err != nil {
		if errors.Is(err, gogitstorage.ErrReferenceHasChanged) {
			return "", zip.ErrConflict("base branch moved while merging and nothing was written; read the pull request again and retry")
		}
		return "", internalErr(fmt.Errorf("advance %s: %w", p.Base, err))
	}

	// Same side effects as any other push that lands on this branch: meter the
	// storage and fire the reactions, so a merge deploys exactly as a push to
	// base does.
	bg := context.WithoutCancel(ctx)
	recordUsage(o.s, bg, t.org, t.project, repo)
	fireBranchBuild(o.s, bg, t.org, t.project, repo, p.Base, cmd.Old, cmd.New, t.user)
	return cmd.New, nil
}

// storerNamed is the go-git storage of (org, project, name), by its row.
func storerNamed(ctx context.Context, s *cloud.Service[state], org, project, name string) (gogitstorage.Storer, error) {
	store, err := storeFor(s, org)
	if err != nil {
		return nil, err
	}
	r, err := store.Get(ctx, org, project, name)
	if err != nil {
		return nil, err
	}
	return storerFor(ctx, s, r)
}

// ancestorIn is ancestor for a repository kept in the store.
func ancestorIn(st gogitstorage.Storer, base, head plumbing.Hash) (bool, error) {
	b, err := object.GetCommit(st, base)
	if err != nil {
		return false, err
	}
	h, err := object.GetCommit(st, head)
	if err != nil {
		return false, err
	}
	return b.IsAncestor(h)
}

// ancestor reports whether base is an ancestor of head. Exit 0 is yes, exit 1
// is no, and any other exit is a failure to read the history.
func ancestor(ctx context.Context, bareDir, base, head string) (bool, error) {
	cmd, err := gitCmd(ctx, nil, "--git-dir="+bareDir, "merge-base", "--is-ancestor", base, head)
	if err != nil {
		return false, err
	}
	stderr := &cappedBuffer{cap: stderrCap}
	cmd.Stderr = stderr
	err = cmd.Run()
	if err == nil {
		return true, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("merge-base: %w: %s", err, strings.TrimSpace(stderr.String()))
}

// maxDiffBytes caps the unified diff text returned by pullDiff so huge commits
// or generated blobs never exhaust server memory.
const maxDiffBytes = 1 << 20 // 1 MiB

// diffPull computes the unified diff and changed-file summary for pull request p.
// Uses merge-base(base, head)..head when the branches share history (falling back
// to base..head for unrelated histories) and caps the unified diff at maxDiffBytes.
func diffPull(o ops, ctx context.Context, t tenant, repo string, p Pull) (*pullDiffView, error) {
	st, err := storerNamed(ctx, o.s, t.org, t.project, repo)
	if err != nil {
		return nil, internalErr(err)
	}
	baseRef, err := st.Reference(plumbing.NewBranchReferenceName(p.Base))
	if err != nil {
		return nil, zip.ErrConflict("base branch no longer exists: " + p.Base)
	}
	headRef, err := st.Reference(plumbing.NewBranchReferenceName(p.Head))
	if err != nil {
		return nil, zip.ErrConflict("head branch no longer exists: " + p.Head)
	}
	baseCommit, err := object.GetCommit(st, baseRef.Hash())
	if err != nil {
		return nil, internalErr(fmt.Errorf("read base commit: %w", err))
	}
	headCommit, err := object.GetCommit(st, headRef.Hash())
	if err != nil {
		return nil, internalErr(fmt.Errorf("read head commit: %w", err))
	}

	out := &pullDiffView{
		Number:  p.Number,
		Base:    p.Base,
		Head:    p.Head,
		BaseRev: baseCommit.Hash.String(),
		HeadRev: headCommit.Hash.String(),
		Files:   []diffFileView{},
	}
	if baseCommit.Hash == headCommit.Hash {
		return out, nil
	}

	fromCommit := baseCommit
	if mb, merr := baseCommit.MergeBase(headCommit); merr == nil && len(mb) > 0 {
		fromCommit = mb[0]
	}
	fromTree, err := fromCommit.Tree()
	if err != nil {
		return nil, internalErr(fmt.Errorf("read base tree: %w", err))
	}
	headTree, err := headCommit.Tree()
	if err != nil {
		return nil, internalErr(fmt.Errorf("read head tree: %w", err))
	}
	changes, err := fromTree.DiffContext(ctx, headTree)
	if err != nil {
		return nil, internalErr(fmt.Errorf("diff trees: %w", err))
	}
	sort.Slice(changes, func(i, j int) bool {
		return changeKey(changes[i]) < changeKey(changes[j])
	})

	var diffBuf bytes.Buffer
	var truncated bool
	for _, ch := range changes {
		act, err := ch.Action()
		if err != nil {
			return nil, internalErr(fmt.Errorf("diff action: %w", err))
		}
		var fv diffFileView
		switch act {
		case merkletrie.Insert:
			fv.Status, fv.Path = "added", ch.To.Name
		case merkletrie.Delete:
			fv.Status, fv.Path = "deleted", ch.From.Name
		case merkletrie.Modify:
			if ch.From.Name != ch.To.Name {
				fv.Status, fv.OldPath, fv.Path = "renamed", ch.From.Name, ch.To.Name
			} else {
				fv.Status, fv.Path = "modified", ch.To.Name
			}
		}

		fromFile, toFile, ferr := ch.Files()
		if ferr != nil {
			return nil, internalErr(fmt.Errorf("diff files: %w", ferr))
		}
		var totalSize int64
		if fromFile != nil {
			totalSize += fromFile.Size
			if bin, _ := fromFile.IsBinary(); bin {
				fv.Binary = true
			}
		}
		if toFile != nil {
			totalSize += toFile.Size
			if bin, _ := toFile.IsBinary(); bin {
				fv.Binary = true
			}
		}

		if fv.Binary {
			if !truncated {
				line := fmt.Sprintf("diff --git a/%s b/%s\nBinary files differ\n",
					cmp.Or(ch.From.Name, ch.To.Name), cmp.Or(ch.To.Name, ch.From.Name))
				truncated = appendCapped(&diffBuf, line, maxDiffBytes)
			}
			out.Files = append(out.Files, fv)
			continue
		}

		// Guard against huge blobs before running Myers diff in memory.
		if totalSize > 2*maxDiffBytes {
			truncated = true
			out.Files = append(out.Files, fv)
			continue
		}

		patch, perr := ch.PatchContext(ctx)
		if perr != nil {
			return nil, internalErr(fmt.Errorf("diff patch: %w", perr))
		}
		for _, st := range patch.Stats() {
			fv.Additions += st.Addition
			fv.Deletions += st.Deletion
		}
		out.Additions += fv.Additions
		out.Deletions += fv.Deletions
		if !truncated {
			var piece bytes.Buffer
			if eerr := patch.Encode(&piece); eerr != nil {
				return nil, internalErr(fmt.Errorf("encode patch: %w", eerr))
			}
			truncated = appendCapped(&diffBuf, piece.String(), maxDiffBytes)
		}
		out.Files = append(out.Files, fv)
	}

	out.Diff = diffBuf.String()
	out.Truncated = truncated
	out.ChangedFiles = len(out.Files)
	return out, nil
}

func changeKey(ch *object.Change) string {
	if ch.To.Name != "" {
		return ch.To.Name
	}
	return ch.From.Name
}

// appendCapped appends s to buf up to limit bytes on a valid UTF-8 boundary,
// reporting true when bytes were dropped.
func appendCapped(buf *bytes.Buffer, s string, limit int) bool {
	rem := limit - buf.Len()
	if rem <= 0 {
		return len(s) > 0
	}
	if len(s) <= rem {
		buf.WriteString(s)
		return false
	}
	cut := rem
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	buf.WriteString(s[:cut])
	return true
}

// removeRef deletes one branch or tag ref from a native repository after
// checking that the repository is not linked, the ref is not the default branch,
// and checkRefPolicy permits the deletion.
func removeRef(o ops, ctx context.Context, t tenant, r Repo, fullRef string) error {
	if k, ok := linkOf(r); ok {
		return zip.ErrConflict("this repository's history is on " + host(k.CloneURL) + ": delete the ref there")
	}
	st, err := storerFor(ctx, o.s, r)
	if err != nil {
		return internalErr(err)
	}
	rp, inStore := st.(*objects.Repo)
	var defaultBranch string
	if inStore {
		defaultBranch = headBranch(rp)
	} else {
		defaultBranch = defaultBranchOf(ctx, o.s.State.storage.absRepoPath(t.org, t.project, r.Name))
	}
	defaultBranch = cmp.Or(strings.TrimSpace(defaultBranch), strings.TrimSpace(r.DefaultBranch), defaultBranchName)
	if fullRef == "refs/heads/"+defaultBranch {
		return zip.ErrConflict(fullRef + " is the default branch and cannot be deleted")
	}

	refName := plumbing.ReferenceName(fullRef)
	cur, err := st.Reference(refName)
	if err != nil {
		return zip.ErrNotFound("ref not found")
	}

	cmd := refCommand{Old: cur.Hash().String(), New: zeroOID, Ref: fullRef}
	if verr := checkRefPolicy([]refCommand{cmd}, defaultBranch, ""); verr != nil {
		return zip.ErrBadRequest(verr.Error())
	}

	if inStore {
		if err := rp.DeleteReference(cur); err != nil {
			if errors.Is(err, gogitstorage.ErrReferenceHasChanged) {
				return zip.ErrConflict("ref moved while deleting and nothing was removed; retry")
			}
			return internalErr(fmt.Errorf("delete ref %s: %w", fullRef, err))
		}
	} else {
		if err := st.RemoveReference(refName); err != nil {
			return internalErr(fmt.Errorf("delete ref %s: %w", fullRef, err))
		}
	}

	recordUsage(o.s, context.WithoutCancel(ctx), t.org, t.project, r.Name)
	return nil
}
