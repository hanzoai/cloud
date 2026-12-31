package git

// made.go — a repository in the org's own code workspace on Hanzo Factory.
//
// An org the estate's table does not name keeps its code on Hanzo Factory, in a
// namespace the platform made for it and recorded under the org (forge
// workspace.go). This app's store holds none of it, so the browse reads answer
// it from Hanzo Factory as the MACHINE — and only there: the namespace is the one
// the org's own record names, read for the caller's validated org, and nothing a
// request sends picks another. A repository this app holds answers first, at a
// ref it holds: the copy a project's visibility makes here for every project is
// empty (community.go), and the branch a run pushes goes to Hanzo Factory, so a held
// copy that cannot resolve the ref a read asks for yields to the workspace
// ([yields]).
//
// An estate org's repositories are rows here, linked to their history on GitHub
// (link.go) and read through the cache as GitHub lets the caller read them.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"hanzo.ai/cloud/client"
	projectpeer "hanzo.ai/cloud/client/project"
	providerpeer "hanzo.ai/cloud/client/provider"
	"hanzo.ai/cloud/factory"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/plane"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// madeCall bounds the read of the org's workspace record, and madeMake the
// making of one, which factory.Provision bounds at 90 seconds.
const (
	madeCall = 10 * time.Second
	madeMake = 100 * time.Second
)

// madeSource reads Hanzo Factory for this app; a test stands in for it.
var madeSource = func(ctx context.Context) (*factory.Client, error) { return factory.Dial(ctx, cloud.KMSPeer{}) }

// madeConnected reports whether org holds an active org-level GitHub App
// installation for account; a test stands in for it. Never admits estate
// namespaces or reserved brand aliases.
var madeConnected = func(ctx context.Context, org, account string) bool {
	if _, err := factory.Org(account); err == nil {
		return false
	}
	if factory.Reserved(account) {
		return false
	}
	callCtx, cancel := context.WithTimeout(plane.For(context.Background(), org), madeCall)
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	out, err := providerpeer.IntegrationsConnection(callCtx, &client.ConnectionIn{Provider: "github", Account: account})
	return err == nil && out != nil && out.Connected
}

// madeWorkspace answers the caller's org's made workspace, making it first when
// create is set and the org has none; a test stands in for it.
var madeWorkspace = func(org string, create bool) (factory.Workspace, error) {
	budget := madeCall
	if create {
		budget = madeMake
	}
	ctx, cancel := context.WithTimeout(plane.For(context.Background(), org), budget)
	defer cancel()
	out, err := projectpeer.ProjectsWorkspace(ctx, &client.WorkspaceIn{Make: create})
	if err != nil || out == nil {
		return factory.Workspace{}, err
	}
	return factory.Answered(out.Owner, out.Made)
}

// made is Hanzo Factory, the namespace and the repository a name not held here
// addresses, and the client to read it with; ok is false for every other caller
// and name.
//
// A name with an owner, hanzo-inc/cloud, is Hanzo Factory's repository at that
// coordinate, read as the caller in a namespace the caller's org owns
// ([factoryFor]). For a non-estate org whose connected GitHub account is owner,
// it resolves owner/repo directly on Hanzo Factory and falls back to the org's
// legacy flattened copy (<workspace>/<owner>_<repo>) when not yet migrated.
// A bare name is one in the workspace the platform made for an org the
// estate's table does not name, read as the machine.
func made(s *cloud.Service[state], ctx context.Context, t tenant, name string) (m *factory.Client, owner, repo string, ok bool, err error) {
	if owner, repo, at := place(name); at {
		if owns(t.org, owner) {
			m, err := factoryFor(ctx, t, owner)
			if err != nil {
				return nil, "", "", false, err
			}
			return m, owner, repo, true, nil
		}
		if madeConnected(ctx, t.org, owner) {
			return connectedRepo(ctx, t, owner, repo)
		}
		if principal.SuperFrom(ctx) {
			m, err := factoryFor(ctx, t, owner)
			if err != nil {
				return nil, "", "", false, err
			}
			return m, owner, repo, true, nil
		}
		return nil, "", "", false, zip.ErrForbidden(owner + " is not Hanzo Factory namespace of your org")
	}
	if _, found := findRepo(s, ctx, t.org, name); found {
		return nil, "", "", false, nil
	}
	return shelved(ctx, t, name)
}

// connectedRepo resolves a non-estate org's synced GitHub repository at its
// canonical 1:1 coordinate (owner/repo), falling back to the legacy flattened
// copy (<workspace>/<owner>_<repo>) in the org's made workspace when the 1:1
// repo does not yet exist on Hanzo Factory.
func connectedRepo(ctx context.Context, t tenant, owner, repo string) (m *factory.Client, forgeOwner, forgeRepo string, ok bool, err error) {
	c, err := madeSource(ctx)
	if err != nil {
		return nil, "", "", false, zip.Errorf(http.StatusBadGateway, "the code forge is unreachable: %v", err)
	}
	mc := c.Machine()
	if _, rerr := mc.Repo(ctx, owner, repo); rerr == nil {
		return mc, owner, repo, true, nil
	} else if !errors.Is(rerr, factory.ErrNotFound) {
		return nil, "", "", false, madeRefusal(rerr, "repo not found")
	}
	return shelved(ctx, t, factory.Imported(owner, repo))
}

// yields is the workspace's repository when the copy of a bare name held here
// cannot resolve the ref a read asked for (miss is that read's error, unmapped):
// the empty copy a project's visibility makes for every project (community.go),
// or one without the branch a run pushed to Hanzo Factory. ok is false for any other
// miss, and wherever [shelved] reads nothing.
func yields(ctx context.Context, t tenant, name string, miss error) (m *factory.Client, owner, repo string, ok bool, err error) {
	if !errors.Is(miss, ErrNoRevision) {
		return nil, "", "", false, nil
	}
	if _, _, at := place(name); at {
		return nil, "", "", false, nil
	}
	return shelved(ctx, t, name)
}

// shelved is a bare name in the workspace the platform made for the caller's
// org, and the machine to read it as; ok is false for an estate org, an org with
// no made workspace, and a deployment that keeps no record. Whether this app
// holds the name is its caller's to ask first ([made], [yields]).
func shelved(ctx context.Context, t tenant, name string) (m *factory.Client, owner, repo string, ok bool, err error) {
	if _, err := factory.Owner(t.org); err == nil {
		return nil, "", "", false, nil
	}
	ws, err := madeWorkspace(t.org, false)
	switch {
	case errors.Is(err, plane.ErrNoPeer):
		// A deployment that does not run the project app keeps no workspace record.
		return nil, "", "", false, nil
	case err != nil:
		return nil, "", "", false, zip.Errorf(http.StatusBadGateway, "this organization's code workspace could not be read: %v", err)
	}
	if !ws.Made {
		return nil, "", "", false, nil
	}
	c, err := madeSource(ctx)
	if err != nil {
		return nil, "", "", false, zip.Errorf(http.StatusBadGateway, "the code forge is unreachable: %v", err)
	}
	return c.Machine(), ws.Owner, name, true, nil
}

// madeRefs lists owner/name's branches, tags and default branch on Hanzo Factory, in
// the browse shape.
func madeRefs(ctx context.Context, m *factory.Client, owner, name, fallbackDefault string) (*refsJSON, error) {
	heads, err := m.Refs(ctx, owner, name, "heads")
	if err != nil {
		return nil, madeRefusal(err, "repo not found")
	}
	tags, err := m.Refs(ctx, owner, name, "tags")
	if err != nil {
		return nil, madeRefusal(err, "repo not found")
	}
	dflt := strings.TrimSpace(fallbackDefault)
	if dflt == "" {
		if r, rerr := m.Repo(ctx, owner, name); rerr == nil && strings.TrimSpace(r.Branch) != "" {
			dflt = strings.TrimSpace(r.Branch)
		}
	}
	out := &refsJSON{
		Branches: make([]refJSON, 0, len(heads)),
		Tags:     make([]refJSON, 0, len(tags)),
		Default:  cmp.Or(dflt, defaultBranchName),
	}
	for _, r := range heads {
		if short := strings.TrimPrefix(r.Name, "refs/heads/"); short != "" {
			out.Branches = append(out.Branches, refJSON{Name: short, SHA: r.SHA})
		}
	}
	for _, r := range tags {
		if short := strings.TrimPrefix(r.Name, "refs/tags/"); short != "" {
			out.Tags = append(out.Tags, refJSON{Name: short, SHA: r.SHA})
		}
	}
	return out, nil
}

// madeTree is one directory of owner/name on Hanzo Factory, in the browse shape.
func madeTree(ctx context.Context, m *factory.Client, owner, name, ref, dir string) (*treeJSON, error) {
	entries, err := m.List(ctx, owner, name, ref, dir)
	if err != nil {
		return nil, madeRefusal(err, "no such directory")
	}
	out := make([]treeEntryJSON, 0, len(entries))
	for _, e := range entries {
		kind, mode := "blob", "100644"
		if e.Dir {
			kind, mode = "tree", "040000"
		}
		out = append(out, treeEntryJSON{Name: e.Name, Path: e.Path, Type: kind, Size: e.Size, Mode: mode})
	}
	return &treeJSON{Entries: out}, nil
}

// madeBlob is one file of owner/name on Hanzo Factory, in the browse shape: text
// verbatim, anything else base64, past the view cap truncated with no content.
func madeBlob(ctx context.Context, m *factory.Client, owner, name, ref, file string) (*blobJSON, error) {
	f, err := m.Read(ctx, owner, name, ref, file)
	if err != nil {
		return nil, madeRefusal(err, "no such file")
	}
	out := blobJSON{Path: file, Size: f.Size, Encoding: "utf8", Truncated: f.Truncated}
	switch {
	case f.Truncated:
	case bytes.IndexByte(f.Data[:min(len(f.Data), 8000)], 0) >= 0 || !utf8.Valid(f.Data):
		out.Binary, out.Encoding, out.Content = true, "base64", base64.StdEncoding.EncodeToString(f.Data)
	default:
		out.Content = string(f.Data)
	}
	return &out, nil
}

// madeRefusal is a Factory read's failure as the status the browse surface
// answers: absent and not-a-directory are one 404 — and on a read made as the
// caller, so is a repository they may not see, which Hanzo Factory does not tell
// apart — Hanzo Factory's own refusal of the caller is 403, a name that is not a
// path is the caller's to fix, and anything else is Hanzo Factory failing.
func madeRefusal(err error, missing string) error {
	switch {
	case errors.Is(err, factory.ErrBadName):
		return zip.ErrBadRequest(strings.TrimPrefix(err.Error(), "factory: "))
	case errors.Is(err, factory.ErrNotFound), errors.Is(err, factory.ErrUnknownActor),
		errors.Is(err, factory.ErrNotDir), errors.Is(err, factory.ErrNotFile):
		return zip.ErrNotFound(missing)
	case errors.Is(err, factory.ErrRefused):
		return zip.ErrForbidden("Hanzo Factory refused this read for you")
	}
	return zip.Errorf(http.StatusBadGateway, "the code forge could not be read: %v", err)
}
