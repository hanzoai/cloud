package client

// DeployReleases reads deployment, sync, health, pinned/live image, and rollback
// target state from the deploy control plane over the ZAP peer plane.
const DeployReleases = "deploy_releases"

// DeployReleasesIn narrows a deploy_releases peer call.
type DeployReleasesIn struct {
	// Service filters to one CD Application name. Empty lists every visible service.
	Service string `json:"service,omitempty"`
	// Commit filters/checks whether listed services run an image built from this
	// source commit prefix (at least seven hex characters).
	Commit string `json:"commit,omitempty"`
}

// DeployImage is one image reference reported by the deploy plane.
type DeployImage struct {
	// Ref is the full image reference.
	Ref string `json:"ref"`
	// Repository is the image repository without tag or digest.
	Repository string `json:"repository"`
	// Tag is the release tag when present.
	Tag string `json:"tag,omitempty"`
	// Digest is the sha256 digest when pinned.
	Digest string `json:"digest,omitempty"`
	// Commit is the source commit revision label when known.
	Commit string `json:"commit,omitempty"`
	// Repo is the source repository label when known.
	Repo string `json:"repo,omitempty"`
}

// DeployRelease links a service's live deployment and rollback target to CI builds.
type DeployRelease struct {
	// Service is the CD Application name.
	Service string `json:"service"`
	// Namespace is the target Kubernetes namespace.
	Namespace string `json:"namespace"`
	// RepoURL is the GitOps declaration repository URL.
	RepoURL string `json:"repoURL,omitempty"`
	// Revision is the last applied GitOps revision.
	Revision string `json:"revision,omitempty"`
	// Sync is the GitOps sync verdict (Synced, OutOfSync, Unknown).
	Sync string `json:"sync"`
	// Health is the workload health verdict (Healthy, Progressing, Degraded, etc.).
	Health string `json:"health"`
	// SyncedAt is when the last sync completed, RFC 3339.
	SyncedAt string `json:"syncedAt,omitempty"`
	// Converged is true when Drift is empty.
	Converged bool `json:"converged"`
	// Drift lists what disagrees between declared and running state.
	Drift []string `json:"drift"`
	// Pinned is the declared image pinned in GitOps values.
	Pinned *DeployImage `json:"pinned,omitempty"`
	// Live is the primary running image observed on pods.
	Live *DeployImage `json:"live,omitempty"`
	// Previous is the prior deployed image that a rollback returns to.
	Previous *DeployImage `json:"previous,omitempty"`
	// Images lists all running pod images for this service.
	Images []DeployImage `json:"images"`
}

// DeployReleasesOut is the deploy plane's release linkage snapshot.
type DeployReleasesOut struct {
	// Installed reports whether the CD Application CRD is served in this cluster.
	Installed bool `json:"installed"`
	// Reason explains why the CD plane is unavailable when Installed is false.
	Reason string `json:"reason,omitempty"`
	// Live answers whether any returned service runs an image built from Commit.
	Live *bool `json:"live,omitempty"`
	// Releases lists visible services with their live, pinned, and rollback state.
	Releases []DeployRelease `json:"releases"`
}
