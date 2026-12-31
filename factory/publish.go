package factory

// publish.go answers whether a ref of a repository is one its maintainers
// publish from, and which commit it names.
//
// A build that is handed a credential runs the Dockerfile at the ref it was
// asked for, so the ref decides whose code holds the credential. The default
// branch and a protected branch are written by the repository's maintainers; a
// pull request's ref, an unprotected branch and a commit only a fork holds are
// written by whoever opened them. A tag is written by anyone who may push, so it
// is judged by the commit it names.
//
// A protected branch is one a rule names exactly, as [Client.Protected] reads it.
// A glob is not one: the `**` rule [Client.monotone] puts on a synced repository
// covers every branch and leaves each open to a push.

import (
	"context"
	"net/url"
	"slices"
	"strings"
)

// maxBranches bounds how many published branches a commit is looked for on.
const maxBranches = 10

// glob reports whether Hanzo Factory reads the rule name as a pattern.
func glob(name string) bool { return strings.ContainsAny(name, "*?[]{}") }

// Published is the commit ref names now when owner/repo publishes it: the
// default branch, a protected branch, or a tag or a full commit one of those
// contains. "" with a nil error is no. An error is Hanzo Factory not answering,
// which is never read as yes. It reads as the machine.
//
// A bare name is judged as a branch first and then as a tag, and a name under
// pull/, heads/, tags/ or remotes/ is refused, since a build would resolve it as
// refs/<name>.
func (c *Client) Published(ctx context.Context, owner, repo, ref string) (string, error) {
	if err := validRef(ref); err != nil {
		return "", err
	}
	c = c.Machine()
	r, err := c.Repo(ctx, owner, repo)
	if err != nil {
		return "", err
	}
	if sha := strings.ToLower(ref); hex(sha) {
		return c.contained(ctx, owner, repo, r.Branch, sha)
	}
	if name, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
		sha, _, err := c.head(ctx, owner, repo, r.Branch, name)
		return sha, err
	}
	if name, ok := strings.CutPrefix(ref, "refs/tags/"); ok {
		return c.tagged(ctx, owner, repo, r.Branch, name)
	}
	switch first, _, _ := strings.Cut(ref, "/"); first {
	case "refs", "pull", "heads", "tags", "remotes":
		return "", nil
	}
	sha, found, err := c.head(ctx, owner, repo, r.Branch, ref)
	if err != nil || found {
		return sha, err
	}
	return c.tagged(ctx, owner, repo, r.Branch, ref)
}

// head reads one branch: found is whether it exists, and sha is its head when it
// is the default branch def or a protected one, "" otherwise.
func (c *Client) head(ctx context.Context, owner, repo, def, name string) (sha string, found bool, err error) {
	if err := validRef(name); err != nil {
		return "", false, err
	}
	sha, err = c.branch(ctx, owner, repo, name)
	switch {
	case isMissing(err):
		return "", false, nil
	case err != nil:
		return "", false, err
	case !hex(sha):
		return "", true, nil
	case name == def:
		return sha, true, nil
	case glob(name):
		return "", true, nil
	}
	_, err = c.rule(ctx, owner, repo, name)
	switch {
	case isMissing(err):
		return "", true, nil
	case err != nil:
		return "", true, err
	}
	return sha, true, nil
}

// tagged is the commit the tag name carries when a published branch contains it.
func (c *Client) tagged(ctx context.Context, owner, repo, def, name string) (string, error) {
	refs, err := c.Refs(ctx, owner, repo, "tags/"+name)
	if err != nil {
		return "", err
	}
	i := slices.IndexFunc(refs, func(r Ref) bool { return r.Name == "refs/tags/"+name })
	if i < 0 {
		return "", nil
	}
	sha, err := c.Peel(ctx, owner, repo, refs[i])
	if err != nil {
		return "", err
	}
	return c.contained(ctx, owner, repo, def, sha)
}

// contained is sha when the default branch or a protected branch contains it.
//
// A commit that is a published head needs no comparison. Otherwise a branch
// contains sha when nothing is reachable from sha that is not reachable from the
// branch's head: the two-dot comparison counts exactly that, so a commit with no
// history in common with the branch counts all of its own. The three-dot one
// counts from the merge base and answers zero there. Both ends travel as
// <sha>^0, which Hanzo Factory reads as the object even where a branch or a tag
// is spelled the same.
func (c *Client) contained(ctx context.Context, owner, repo, def, sha string) (string, error) {
	rules, err := c.rules(ctx, owner, repo)
	if err != nil {
		return "", err
	}
	names := []string{def}
	for _, r := range rules {
		if n := r.pattern(); !glob(n) && !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	var heads []string
	for _, n := range names {
		if len(heads) == maxBranches {
			break
		}
		if validRef(n) != nil {
			continue
		}
		head, err := c.branch(ctx, owner, repo, n)
		switch {
		case isMissing(err):
			continue
		case err != nil:
			return "", err
		case head == sha:
			return sha, nil
		case hex(head):
			heads = append(heads, head)
		}
	}
	compare := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/compare/"
	for _, head := range heads {
		var out struct {
			Total *int `json:"total_commits"`
		}
		q := url.Values{"files": {"false"}, "verification": {"false"}}
		err := c.do(ctx, compare+head+"^0.."+sha+"^0", q, &out)
		switch {
		case isMissing(err):
			return "", nil // Hanzo Factory holds no such commit
		case err != nil:
			return "", err
		case out.Total != nil && *out.Total == 0:
			return sha, nil
		}
	}
	return "", nil
}
