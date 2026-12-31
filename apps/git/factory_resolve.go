package git

import (
	"context"
	"net/http"
	"strings"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

type resolvedRepo struct {
	org     string
	project string
	repo    string
	row     Repo
}

// callerCanAccessOrg reports whether the validated Hanzo IAM principal on c is
// authorized for targetOrg (primary IAM org, any org in the IAM X-User-Orgs
// claim, or SuperAdmin). Zero hardcoded org mapping tables.
func callerCanAccessOrg(c *zip.Ctx, targetOrg string) bool {
	if c == nil || !principal.Validated(c) {
		return false
	}
	target := strings.ToLower(strings.TrimSpace(targetOrg))
	if target == "" {
		return false
	}
	if principal.Super(c) {
		return true
	}
	if primary, ok := principal.Org(c); ok && strings.EqualFold(primary, target) {
		return true
	}
	for _, o := range principal.Orgs(c) {
		if strings.EqualFold(o, target) {
			return true
		}
	}
	return false
}

// resolveRepoTarget resolves a repository target strictly against Hanzo IAM org
// membership (for both Smart-HTTP pack handlers and ssh-worker /v1/ssh/authorize).
func resolveRepoTarget(s *cloud.Service[state], c *zip.Ctx, ctx context.Context, authed bool, callerOrg, pathOrg, reqProject, name string) (resolvedRepo, error) {
	var orgID string
	target := strings.ToLower(strings.TrimSpace(pathOrg))
	if authed {
		if target == "" {
			orgID = callerOrg
		} else if callerCanAccessOrg(c, target) {
			orgID = target
		} else {
			return resolvedRepo{}, zip.ErrForbidden("org path does not match authenticated org")
		}
	} else {
		if target == "" || !stored(s, target) {
			return resolvedRepo{}, zip.ErrNotFound("repo not found")
		}
		orgID = target
	}

	store, serr := storeFor(s, orgID)
	if serr != nil {
		return resolvedRepo{}, zip.Errorf(http.StatusInternalServerError, "open store: %v", serr)
	}
	r, gerr := store.Get(ctx, orgID, reqProject, name)
	if gerr == nil {
		if !authed && !r.Public {
			return resolvedRepo{}, zip.ErrNotFound("repo not found")
		}
		return resolvedRepo{org: orgID, project: reqProject, repo: name, row: r}, nil
	}
	if authed && reqProject == "" {
		if objs, oerr := objectsFor(s, orgID); oerr == nil {
			storeID := orgID + "/" + name
			if has, herr := objs.Has(ctx, storeID); herr == nil && has {
				return resolvedRepo{
					org:     orgID,
					project: "",
					repo:    name,
					row: Repo{
						ID:            storeID,
						Org:           orgID,
						Project:       "",
						Name:          name,
						DefaultBranch: defaultBranchName,
					},
				}, nil
			}
		}
	}
	return resolvedRepo{}, zip.ErrNotFound("repo not found")
}
