package deploy

import (
	"context"
	"strings"

	"hanzo.ai/authz"
	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/namespace"
	"zap-proto.io/zip"
)

// exposePeer publishes deploy's read-only release linkage onto the in-fleet peer
// plane so apps/ci can serve /v1/ci/releases without importing apps/deploy.
func exposePeer(s *cloud.Service[state]) {
	o := ops{s: s}
	cloud.Plane().Post("/deploy/releases", o.planeReleases,
		zip.WithOperationID(client.DeployReleases),
		zip.WithSummary("List deployment, sync, health, and rollback release state for the calling scope"))
}

// planeReleases resolves tenant scope from the attested peer-plane caller and
// delegates to liveWithScope — one rule, one projection.
func (o ops) planeReleases(ctx context.Context, in *client.DeployReleasesIn) (*client.DeployReleasesOut, error) {
	org, ok := cloud.Tenant(ctx)
	if !ok {
		return nil, zip.ErrForbidden("deploy releases: no org on the call")
	}
	var sc scope
	if strings.EqualFold(org, authz.AdminOrg) {
		sc = scope{superAdmin: true}
	} else {
		slug := namespace.Sanitize(org)
		if slug == "" {
			return nil, zip.ErrForbidden("deploy releases: invalid org scope")
		}
		sc = scope{org: slug}
	}
	var q liveQuery
	if in != nil {
		q.Service = strings.TrimSpace(in.Service)
		q.Commit = strings.TrimSpace(in.Commit)
	}
	lv, err := o.liveWithScope(ctx, sc, &q)
	if err != nil {
		return nil, err
	}
	out := &client.DeployReleasesOut{
		Installed: lv.Installed,
		Reason:    lv.Reason,
		Live:      lv.Live,
		Releases:  make([]client.DeployRelease, 0, len(lv.Services)),
	}
	for _, row := range lv.Services {
		imgs := make([]client.DeployImage, 0, len(row.Images))
		for _, im := range row.Images {
			imgs = append(imgs, toDeployImage(im))
		}
		rel := client.DeployRelease{
			Service:   row.Name,
			Namespace: row.Namespace,
			RepoURL:   row.RepoURL,
			Revision:  row.Revision,
			Sync:      row.Sync,
			Health:    row.Health,
			SyncedAt:  row.SyncedAt,
			Converged: row.Converged,
			Drift:     append([]string{}, row.Drift...),
			Images:    imgs,
		}
		if rel.Drift == nil {
			rel.Drift = []string{}
		}
		if row.Declared != nil {
			d := toDeployImage(*row.Declared)
			rel.Pinned = &d
		}
		if len(imgs) > 0 {
			l := imgs[0]
			rel.Live = &l
		}
		if row.Previous != nil {
			p := toDeployImage(*row.Previous)
			rel.Previous = &p
		}
		out.Releases = append(out.Releases, rel)
	}
	return out, nil
}

func toDeployImage(im Image) client.DeployImage {
	return client.DeployImage{
		Ref:        im.Ref,
		Repository: im.Repository,
		Tag:        im.Tag,
		Digest:     im.Digest,
		Commit:     im.Commit,
		Repo:       im.Repo,
	}
}
