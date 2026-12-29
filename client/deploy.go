package client

// DeployReleases reads deployment, sync, health, pinned/live image, and rollback
// target state from the deploy control plane over the ZAP peer plane.
const DeployReleases = "deploy_releases"

// DeployApply compiles one front-door workload (image, fn, compose, chart, or
// k8s manifests) into a canonical /v1/cd release inside the calling org's
// tenant namespace and wakes the CD leader.
const DeployApply = "deploy_apply"

// DeployScale updates the desired replica count of a tenant's /v1/cd
// application by queuing a new release.
const DeployScale = "deploy_scale"

// DeployDelete removes a tenant's /v1/cd application and tears down its owned
// Kubernetes workloads (leaving PersistentVolumeClaims intact).
const DeployDelete = "deploy_delete"

// DeployIngress updates the active ingress host set of a tenant's /v1/cd
// application by queuing a new release.
const DeployIngress = "deploy_ingress"

// DeployObserve reads the current release, sync, health, phase, and live
// endpoints of a tenant's /v1/cd application.
const DeployObserve = "deploy_observe"

// DeployEnvSpec is one container environment entry: either a plaintext Value or
// a reference to a KMS-synced Kubernetes Secret (SecretName + SecretKey).
type DeployEnvSpec struct {
	// Name is the environment variable name inside the container.
	Name string `json:"name"`
	// Value is the plaintext value when not backed by a KMS-synced Secret.
	Value string `json:"value,omitempty"`
	// SecretName is the name of the KMS-synced Kubernetes Secret in the app's namespace.
	SecretName string `json:"secretName,omitempty"`
	// SecretKey is the key within SecretName to project into Name.
	SecretKey string `json:"secretKey,omitempty"`
}

// DeployImageSpec declares a Docker/OCI container workload compiled into
// standard Kubernetes objects (Deployment + Service + optional Ingress + HPA).
type DeployImageSpec struct {
	// Image is the OCI container image reference (repository:tag or repository@sha256:...).
	Image string `json:"image"`
	// Port is the container HTTP port (defaults to 8080 when zero).
	Port int `json:"port,omitempty"`
	// Replicas is the desired replica count (defaults to 1 when zero and MaxScale == 0).
	Replicas int `json:"replicas,omitempty"`
	// MinScale is the HorizontalPodAutoscaler minimum replica floor when MaxScale > 0.
	MinScale int `json:"minScale,omitempty"`
	// MaxScale is the HorizontalPodAutoscaler maximum replica ceiling; >0 emits an HPA.
	MaxScale int `json:"maxScale,omitempty"`
	// Env are the container environment variables (plain or SecretKeyRef).
	Env []DeployEnvSpec `json:"env,omitempty"`
	// ImagePullSecrets are the Kubernetes Secret names used to pull private OCI images.
	ImagePullSecrets []string `json:"imagePullSecrets,omitempty"`
	// StoragePVC is an optional existing PersistentVolumeClaim name mounted at /data.
	StoragePVC string `json:"storagePVC,omitempty"`
	// Strategy is the Deployment rollout strategy (RollingUpdate or Recreate).
	Strategy string `json:"strategy,omitempty"`
	// Hosts are the active ingress hostnames routed to the workload's Service.
	Hosts []string `json:"hosts,omitempty"`
	// Apex is the platform apps apex; single-label hosts under it ride the wildcard cert.
	Apex string `json:"apex,omitempty"`
	// Command overrides the container entrypoint when non-empty.
	Command []string `json:"command,omitempty"`
	// Args overrides the container arguments when non-empty.
	Args []string `json:"args,omitempty"`
	// CPURequest is the optional CPU request quantity (e.g. "100m").
	CPURequest string `json:"cpuRequest,omitempty"`
	// CPULimit is the optional CPU limit quantity (e.g. "500m").
	CPULimit string `json:"cpuLimit,omitempty"`
	// MemoryRequest is the optional memory request quantity (e.g. "128Mi").
	MemoryRequest string `json:"memoryRequest,omitempty"`
	// MemoryLimit is the optional memory limit quantity (e.g. "512Mi").
	MemoryLimit string `json:"memoryLimit,omitempty"`
}

// DeployFnSpec declares a HIP-0142 serverless function container compiled into
// the same Kubernetes Deployment + Service (+ optional HPA/Ingress) release primitive.
type DeployFnSpec struct {
	// Image is the built OCI image reference for the function.
	Image string `json:"image"`
	// Runtime is the optional language/runtime label (e.g. go, node, python, rust).
	Runtime string `json:"runtime,omitempty"`
	// Handler is the optional function entrypoint identifier.
	Handler string `json:"handler,omitempty"`
	// Route is the HTTP invocation path (defaults to /v1/functions/<app>/invoke).
	Route string `json:"route,omitempty"`
	// Port is the container HTTP port (defaults to 8080).
	Port int `json:"port,omitempty"`
	// MinScale is the minimum replica floor (defaults to 1).
	MinScale int `json:"minScale,omitempty"`
	// MaxScale is the autoscaling maximum replicas when >0.
	MaxScale int `json:"maxScale,omitempty"`
	// TimeoutSeconds is the per-invocation timeout annotation in seconds.
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`
	// Concurrency is the optional per-pod request concurrency target annotation.
	Concurrency int `json:"concurrency,omitempty"`
	// Env are the function environment variables (plain or SecretKeyRef).
	Env []DeployEnvSpec `json:"env,omitempty"`
	// ImagePullSecrets are the Kubernetes Secret names used to pull private OCI images.
	ImagePullSecrets []string `json:"imagePullSecrets,omitempty"`
	// Hosts are optional ingress hostnames routed to the function Service.
	Hosts []string `json:"hosts,omitempty"`
	// Apex is the platform apps apex for wildcard TLS detection.
	Apex string `json:"apex,omitempty"`
}

// DeployChartSpec declares a Helm v3 chart release: either values for the
// built-in charts/app schema or a customer Helm v3 chart (templates or .tgz archive).
type DeployChartSpec struct {
	// Chart is the chart name (defaults to "app" for the built-in charts/app renderer).
	Chart string `json:"chart,omitempty"`
	// Values is the YAML values document merged onto the chart defaults.
	Values string `json:"values,omitempty"`
	// Templates maps chart-relative template paths (e.g. templates/deployment.yaml,
	// Chart.yaml, values.yaml) to their UTF-8 contents for customer Helm v3 charts.
	Templates map[string]string `json:"templates,omitempty"`
	// Archive is an optional base64-encoded .tgz Helm v3 chart archive.
	Archive string `json:"archive,omitempty"`
	// ReleaseName overrides the Helm .Release.Name (defaults to the app name).
	ReleaseName string `json:"releaseName,omitempty"`
}

// DeployApplyIn is one front-door deploy request compiled into a /v1/cd release.
type DeployApplyIn struct {
	// App is the DNS-1123 application slug.
	App string `json:"app"`
	// Namespace is the target namespace (SuperAdmin only; tenants always target tenant-<org>).
	Namespace string `json:"namespace,omitempty"`
	// Project is the IAM project slug (defaults to "default").
	Project string `json:"project,omitempty"`
	// Kind selects the front-door adapter: image, fn, compose, chart, or k8s (defaults to image).
	Kind string `json:"kind,omitempty"`
	// Image is the Docker/OCI workload specification when Kind is image.
	Image *DeployImageSpec `json:"image,omitempty"`
	// Fn is the serverless function specification when Kind is fn.
	Fn *DeployFnSpec `json:"fn,omitempty"`
	// Compose is raw Docker Compose YAML when Kind is compose.
	Compose string `json:"compose,omitempty"`
	// Chart is the Helm v3 chart specification when Kind is chart.
	Chart *DeployChartSpec `json:"chart,omitempty"`
	// Manifests is raw multi-document Kubernetes YAML or JSON when Kind is k8s.
	Manifests string `json:"manifests,omitempty"`
	// Probe are optional HTTP/HTTPS readiness URLs watched during rollout.
	Probe []string `json:"probe,omitempty"`
	// Note records why this release was created.
	Note string `json:"note,omitempty"`
	// Commit records the source commit SHA this release was built from.
	Commit string `json:"commit,omitempty"`
}

// DeployApplyOut is the release queued in /v1/cd by a front-door deploy.
type DeployApplyOut struct {
	// App is the canonical CD app name in deploy_apps.
	App string `json:"app"`
	// Namespace is the Kubernetes namespace the release targets.
	Namespace string `json:"namespace"`
	// Kind is the front-door adapter that compiled the release.
	Kind string `json:"kind"`
	// Release is the monotonically increasing release number queued in deploy_releases.
	Release int64 `json:"release"`
	// State is the release state (pending when newly queued).
	State string `json:"state"`
	// Objects is the number of Kubernetes objects compiled into the release.
	Objects int `json:"objects"`
}

// DeployScaleIn changes the desired replica count of a tenant's /v1/cd app.
type DeployScaleIn struct {
	// App is the application slug.
	App string `json:"app"`
	// Replicas is the new desired replica count (0 stops the app).
	Replicas int `json:"replicas"`
}

// DeployScaleOut reports the queued scale release.
type DeployScaleOut struct {
	// App is the canonical CD app name.
	App string `json:"app"`
	// Namespace is the target namespace.
	Namespace string `json:"namespace"`
	// Release is the queued release number.
	Release int64 `json:"release"`
	// Replicas is the applied replica count.
	Replicas int `json:"replicas"`
}

// DeployDeleteIn removes a tenant's /v1/cd app and its owned workloads.
type DeployDeleteIn struct {
	// App is the application slug.
	App string `json:"app"`
}

// DeployDeleteOut reports whether the app was removed.
type DeployDeleteOut struct {
	// App is the canonical CD app name.
	App string `json:"app"`
	// Deleted is true when a matching app existed and was removed.
	Deleted bool `json:"deleted"`
}

// DeployIngressIn updates the active ingress hosts of a tenant's /v1/cd app.
type DeployIngressIn struct {
	// App is the application slug.
	App string `json:"app"`
	// Hosts are the active hostnames to route to the app (empty removes the Ingress).
	Hosts []string `json:"hosts"`
	// Apex is the platform apps apex for wildcard TLS detection.
	Apex string `json:"apex,omitempty"`
}

// DeployIngressOut reports the queued ingress release.
type DeployIngressOut struct {
	// App is the canonical CD app name.
	App string `json:"app"`
	// Namespace is the target namespace.
	Namespace string `json:"namespace"`
	// Release is the queued release number (0 when the app is not yet deployed).
	Release int64 `json:"release"`
	// Hosts are the active hosts recorded on the release.
	Hosts []string `json:"hosts"`
}

// DeployObserveIn asks for the live CD state of one tenant app.
type DeployObserveIn struct {
	// App is the application slug.
	App string `json:"app"`
}

// DeployObserveOut is the live release, health, phase, and endpoints of one CD app.
type DeployObserveOut struct {
	// Found is true when the app exists in /v1/cd for the calling tenant.
	Found bool `json:"found"`
	// App is the canonical CD app name.
	App string `json:"app,omitempty"`
	// Namespace is the target namespace.
	Namespace string `json:"namespace,omitempty"`
	// Release is the currently live release number.
	Release int64 `json:"release,omitempty"`
	// Sync is CD's sync verdict (Synced, OutOfSync, Unknown).
	Sync string `json:"sync,omitempty"`
	// Health is CD's health verdict (Healthy, Progressing, Degraded, Suspended, Missing, Unknown).
	Health string `json:"health,omitempty"`
	// Phase is the PaaS-compatible lifecycle phase derived from Health/Sync (Running, Progressing, Failed, Stopped).
	Phase string `json:"phase,omitempty"`
	// Endpoints are the active HTTPS URLs declared by the app's Ingress objects.
	Endpoints []string `json:"endpoints,omitempty"`
	// Reason explains why the app is not Synced and Healthy, if applicable.
	Reason string `json:"reason,omitempty"`
}

// DeployReleasesIn narrows a deploy_releases peer call.
type DeployReleasesIn struct {
	// Service filters to one CD app by name. Empty lists every visible service.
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
	// Service is the CD app's name.
	Service string `json:"service"`
	// Namespace is the target Kubernetes namespace.
	Namespace string `json:"namespace"`
	// Revision is the number of the CD release the service is held at.
	Revision string `json:"revision,omitempty"`
	// Sync is CD's sync verdict (Synced, OutOfSync, Unknown).
	Sync string `json:"sync"`
	// Health is the workload health verdict (Healthy, Progressing, Degraded, etc.).
	Health string `json:"health"`
	// SyncedAt is when the last sync completed, RFC 3339.
	SyncedAt string `json:"syncedAt,omitempty"`
	// Converged is true when Drift is empty.
	Converged bool `json:"converged"`
	// Drift lists what disagrees between declared and running state.
	Drift []string `json:"drift"`
	// Pinned is the image that release declares.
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
	// Live answers whether any returned service runs an image built from Commit.
	Live *bool `json:"live,omitempty"`
	// Releases lists visible services with their live, pinned, and rollback state.
	Releases []DeployRelease `json:"releases"`
}
