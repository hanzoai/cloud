package git

import (
	"context"
	"net/http"
	"strings"

	"hanzo.ai/cloud/factory"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

type resolvedRepo struct {
	org     string
	project string
	repo    string
	row     Repo
}

// resolveFactoryOrg resolves a Hanzo Factory namespace (for example "hanzo-inc",
// "hanzoai", or "zenlm") to the IAM org that owns it via the closed estate
// catalog, or a provisioned customer Factory workspace when authed.
func resolveFactoryOrg(callerOrg, pathOrg string, authed bool) (string, bool) {
	if mapped, err := factory.AccountOrg(pathOrg); err == nil {
		return mapped, true
	}
	if authed {
		if home, err := factoryHome(callerOrg); err == nil && strings.EqualFold(home, pathOrg) {
			return callerOrg, true
		}
	}
	return "", false
}

// resolveRepoTarget resolves a repository target across direct IAM org coordinates
// and Hanzo Factory namespaces owned by that IAM org (for both Smart-HTTP pack
// handlers and ssh-worker /v1/ssh/authorize).
func resolveRepoTarget(s *cloud.Service[state], ctx context.Context, authed bool, callerOrg, pathOrg, reqProject, name string) (resolvedRepo, error) {
	var orgID, factoryNS string
	if authed && (pathOrg == "" || strings.EqualFold(pathOrg, callerOrg)) {
		orgID = callerOrg
	} else if authed {
		mapped, ok := resolveFactoryOrg(callerOrg, pathOrg, true)
		if !ok || !strings.EqualFold(mapped, callerOrg) {
			return resolvedRepo{}, zip.ErrForbidden("org path does not match authenticated org")
		}
		orgID = callerOrg
		factoryNS = strings.ToLower(strings.TrimSpace(pathOrg))
	} else {
		if mapped, ok := resolveFactoryOrg("", pathOrg, false); ok && stored(s, mapped) {
			orgID = mapped
			factoryNS = strings.ToLower(strings.TrimSpace(pathOrg))
		} else if stored(s, pathOrg) {
			orgID = pathOrg
		} else {
			return resolvedRepo{}, zip.ErrNotFound("repo not found")
		}
	}

	effProject := reqProject
	if effProject == "" && factoryNS != "" {
		effProject = factoryNS
	}

	store, serr := storeFor(s, orgID)
	if serr != nil {
		return resolvedRepo{}, zip.Errorf(http.StatusInternalServerError, "open store: %v", serr)
	}
	r, gerr := store.Get(ctx, orgID, effProject, name)
	if gerr == nil {
		if !authed && !r.Public {
			return resolvedRepo{}, zip.ErrNotFound("repo not found")
		}
		return resolvedRepo{org: orgID, project: effProject, repo: name, row: r}, nil
	}
	if authed && factoryNS != "" && reqProject == "" {
		if objs, oerr := objectsFor(s, orgID); oerr == nil {
			storeID := factoryNS + "/" + name
			if has, herr := objs.Has(ctx, storeID); herr == nil && has {
				return resolvedRepo{
					org:     orgID,
					project: effProject,
					repo:    name,
					row: Repo{
						ID:            storeID,
						Org:           orgID,
						Project:       effProject,
						Name:          name,
						DefaultBranch: defaultBranchName,
					},
				}, nil
			}
		}
	}
	return resolvedRepo{}, zip.ErrNotFound("repo not found")
}
