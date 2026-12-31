// k8s.go — the cluster-facing half of /v1/platform: tenant namespace bounds,
// storage claims, BuildKit jobs, and delegation to the ONE canonical /v1/cd
// release engine (cd_client.go).
//
// Every customer application deploys through /v1/cd (deploy_apps / deploy_releases)
// into the caller's OWN tenant namespace `tenant-<org>`, derived strictly from the
// IAM-validated org claim — never a request value. Legacy hanzo-operator App CR
// writes are retired.
//
// Builds (git-source apps) launch an in-cluster native hanzo-vm OCI build Job
// (`runner oci-push`) via client-go — no GitHub builders. When the cluster / CI
// prerequisites are absent the subsystem fails CLOSED with the real reason
// (never status-theater), matching the fleet board.

package platform

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/backoff"

	"hanzo.ai/cloud/client"
	providerpeer "hanzo.ai/cloud/client/provider"
	"hanzo.ai/cloud/factory"
	"hanzo.ai/cloud/internal/remote"
	"hanzo.ai/cloud/k8s"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/kube"
	"hanzo.ai/cloud/sdk/text"
	"hanzo.ai/namespace"
	luxlog "lux.network/log"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// Customer PaaS workloads deploy through the ONE canonical /v1/cd release engine
// (cd_client.go) into tenant-<org>. Legacy hanzo.ai/v1 App CR creation is retired.

// jobsGVR is the batch/v1 Job used to launch an in-cluster native OCI build.
var jobsGVR = schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}

// k8s.Namespaces lets the deploy path ensure the tenant namespace exists.

// resourceQuotasGVR / limitRangesGVR let ensureNamespace bound a tenant's total
// footprint (MED-3). Both are core/v1 namespaced objects.
var resourceQuotasGVR = schema.GroupVersionResource{Version: "v1", Resource: "resourcequotas"}
var limitRangesGVR = schema.GroupVersionResource{Version: "v1", Resource: "limitranges"}

// secretsGVR is the core/v1 Secret. cloud writes exactly ONE kind here: the
// per-tenant KMS-auth creds Secret (secrets.go applyTenantKMSAuthSecret) the
// KMSSecret CR's credentialsRef points at. The per-tenant ClusterRole grants only
// get/create/delete on core secrets (no patch/update) — projection is create-if-
// absent, and rotation deletes-then-recreates. cloud NEVER reads the app's own
// managed <app>-env Secret (that is the operator's, materialized from KMS).
var secretsGVR = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}

// selfSubjectAccessReviewsGVR is the authorization.k8s.io/v1 SelfSubjectAccessReview
// virtual resource. cloud-api POSTs one to ask the apiserver, as its OWN identity,
// "can I act in this namespace yet?" — the readiness probe that closes the
// first-deploy race with the operator's async per-tenant RoleBinding
// (waitForTenantRBAC). Creating a SSAR is granted to every authenticated identity by
// the built-in system:basic-user ClusterRole, so this probe succeeds even BEFORE the
// operator's RoleBinding lands: it is the one signal immune to the very window it
// detects.
var selfSubjectAccessReviewsGVR = schema.GroupVersionResource{Group: "authorization.k8s.io", Version: "v1", Resource: "selfsubjectaccessreviews"}

// tenantPullSecretName is the GHCR image-pull Secret every tenant namespace
// carries so the pod can pull the PRIVATE per-tenant build image
// (ghcr.io/hanzoai/tenant-<org>/*). serviceCR REFERENCES it by name only; the
// Secret itself is provisioned by the OPERATOR's tenant-RBAC controller (from a
// KMS-synced source), NEVER by cloud-api — cloud references it by name only and
// never provisions it. (cloud's ONLY Secrets API write is the per-tenant KMS-auth
// creds Secret in a TENANT namespace, via its per-tenant get/create/delete grant;
// see secretsGVR.) The ISOLATED build namespace (hanzo-build) is deliberately kept
// OFF the operator's tenant-RBAC selector (it must NOT carry hanzo.ai/managed-by=
// platform) so that secrets grant is NEVER projected there — a build ns needs only
// the cloud-build-launcher jobs/pods grant, no secrets (R6). Until the operator has
// projected a tenant pull secret the reference degrades to the namespace default
// rather than hard-failing the deploy.
const tenantPullSecretName = "ghcr-pull"

// memberLabel marks a build Job as a member's, so the line starts an admin's build of the
// same org before it (dispatch.go).
const memberLabel = "hanzo.ai/member"

// errTooManyRunners is admitRunner's refusal when no node and quota have room
// for a runner now (capacity.go), or Hanzo Factory holds its half. Unlike builds this
// is not per org: a runner's memory is its node's, so what it exhausts is the
// node and every tenant shares it. The job path maps it to HTTP 429, and the
// queue loop starts the job once room frees.
var errTooManyRunners = fmt.Errorf("platform: no room for another runner on this cluster: %w", cloud.ErrRunnerCapacity)

// errTenantProvisioning is returned by waitForTenantRBAC when the operator has not
// projected cloud-api's per-tenant RoleBinding (cloud-api-platform) into a
// freshly-created namespace within the bounded wait. It is a RETRYABLE condition
// (deployErrStatus → HTTP 503): the operator finishes onboarding a moment later, so
// the client's next deploy finds the RoleBinding present. It is an HONEST
// "provisioning, retry" — never a fabricated success.
var errTenantProvisioning = errors.New("platform: tenant RBAC still provisioning")

const (
	// tenantRBACReadyTimeout bounds how long a FIRST deploy into a brand-new tenant
	// waits for the operator's tenant-RBAC controller to grant cloud-api access in
	// the new namespace. The operator reconciles the RoleBinding within ~1-3s of the
	// namespace appearing; this ceiling is only the safety net for a slow reconcile,
	// never the common case. An already-onboarded tenant returns on the first probe
	// (no wait), so the auto-glue fast path is unchanged.
	tenantRBACReadyTimeout = 45 * time.Second
	// tenantRBACPollInitial / tenantRBACPollMax bound the exponential back-off
	// between readiness probes while RBAC is not yet ready.
	tenantRBACPollInitial = 250 * time.Millisecond
	tenantRBACPollMax     = 2 * time.Second
)

const platformUserAgent = "hanzo-cloud-platform"

// buildImagePrefix is the GHCR namespace tenant build images are pushed under.
// Each org's images live at ghcr.io/hanzoai/tenant-<org>/<app>:<tag>; the org
// and app are SEPARATE '/'-joined path components derived from the validated
// tenant, so the (org,app)→image mapping is injective and images never collide
// or leak across orgs. Overridable by the operator via CLOUD_PLATFORM_IMAGE_PREFIX.
const defaultBuildImagePrefix = "ghcr.io/hanzoai"

// defaultBuildNamespace is the ISOLATED namespace privileged-input build Jobs run
// in when CLOUD_PLATFORM_BUILD_NS is unset. It is deliberately NOT the platform
// namespace: builds mount a per-org push credential + the git-fetch token and run
// attacker-authored Dockerfiles, so they are quarantined away from cloud's own
// secret set (H2). The operator provisions this namespace + its scoped creds.
const defaultBuildNamespace = "hanzo-build"

// k8sClient wraps the dynamic client + the resolved build image prefix + the
// per-tenant resource policy. nil dyn ⇒ no cluster resolved; every cluster op
// fails closed with initErr.
type k8sClient struct {
	dyn dynamic.Interface
	// clientset streams raw pod logs and lists typed pods for capacity scans.
	// Custom resources stay on dyn.
	// nil when the cluster is unresolved (logs then fall back to the recorded
	// timeline, like every other cluster op here degrades).
	clientset   kubernetes.Interface
	initErr     string
	imagePrefix string
	apex        string         // the apps apex (sitesHost): its one-label hosts ride the wildcard certificate
	buildNS     string         // ISOLATED namespace CI Jobs run in (default defaultBuildNamespace, off the platform ns)
	limits      resourceLimits // per-tenant replica/quota/build bounds (MED-3)
	kmsSync     kmsSyncConfig  // KMSSecret CR operator config (secrets.go)
	// First-deploy tenant-RBAC readiness wait (waitForTenantRBAC). Zero ⇒ the
	// production constants (tenantRBACReadyTimeout / tenantRBACPollInitial); tests
	// shrink them for fast, deterministic coverage. Not env-configurable: these do
	// not vary between environments.
	rbacReadyTimeout time.Duration
	rbacPollInitial  time.Duration
	// Optional shorter deadline for checkout revocation. Zero uses checkoutLife.
	checkoutWait time.Duration
	// self is the pod this process runs as, whose image mints a build's token
	// (factory_identity.go ownImage).
	self self
	// sandbox dispatches customer builds (l == customer) to host hanzod
	// /v1/sandbox L1 KVM microVMs.
	sandbox *sandboxBuilder
	// cd delegates customer deploys, scaling, ingress updates, teardown, and
	// observation to the ONE canonical /v1/cd release engine (cd_client.go).
	cd cdReleaseClient
}

// newK8sClient builds the dynamic client from the in-cluster service account,
// falling back to KUBECONFIG for local/dev (shared with fleetState).
func newK8sClient(imagePrefix, buildNS string) *k8sClient {
	c := &k8sClient{imagePrefix: imagePrefix, buildNS: buildNS, limits: newResourceLimits(), kmsSync: newKMSSyncConfig(), self: selfPod(), sandbox: newSandboxBuilder(), cd: peerCDClient{}}
	cfg, err := rest.InClusterConfig()
	if err != nil {
		cc := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
			clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{})
		cfg, err = cc.ClientConfig()
		if err != nil {
			c.initErr = fmt.Sprintf("no in-cluster config and no kubeconfig: %v", err)
			return c
		}
	}
	cfg.UserAgent = platformUserAgent
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		c.initErr = fmt.Sprintf("dynamic client: %v", err)
		return c
	}
	c.dyn = dyn
	// Typed client for deployment logs and pod resource accounting. Best-effort:
	// a failure here leaves clientset nil so logs fall back to the recorded timeline,
	// but it never disables the CR control plane (which is all on dyn). From the SAME
	// rest.Config, so it authenticates as the same cloud-api service account.
	if cs, csErr := kubernetes.NewForConfig(cfg); csErr == nil {
		c.clientset = cs
	}
	return c
}

func (k *k8sClient) ready() error {
	if k == nil || k.dyn == nil {
		reason := "kubernetes client not configured"
		if k != nil && k.initErr != "" {
			reason = k.initErr
		}
		return fmt.Errorf("%s", reason)
	}
	return nil
}

// tenantNamespace derives the physical namespace for an org. This is the
// cross-tenant isolation boundary: the org is the VALIDATED tenant (c.Org()),
// so the namespace is not attacker-controlled. The slug is produced by the ONE
// hardened, INJECTIVE org normalizer (namespace.Sanitize — identity on a
// clean DNS label, else fold + a SHA-256 suffix of the raw owner), so two
// distinct owners can NEVER collapse onto the same namespace (CRIT-2).
//
// ★ org MUST ALREADY BE THAT SLUG, and this only prepends the prefix.
//
// It used to sanitize again, and Sanitize is NOT idempotent — it is the identity
// only on a clean label, and re-folding its own <fold>-<hash> output appends a
// SECOND hash (looksSuffixed denies the fast path deliberately, so no name can
// squat on the rendered form of another). Every handler receives an
// already-sanitized slug from tenant(s, c), so for every org whose name is not
// already clean this wrote App CRs into tenant-<double> while apps/deploy
// (scope.go tenantNS) and apps/provisioning (dedicated.go) both scanned
// tenant-<single>. It fails closed — nothing crosses a tenant boundary — but the
// org's board is silently EMPTY and its CRs are orphaned in a namespace nothing
// lists. This was the outlier of three copies of one rule; the other two already
// took the slug, and provisioning's even documents why.
//
// Same class as the confinement asymmetry: Sanitize applied an unequal number of
// times on two sides of one comparison. TestTenantNamespaceIsDerivedExactlyOnce
// holds the three together.
//
// ⚠ MIGRATION: any dirty-org namespace created before this fix is already
// double-suffixed on the cluster and is NOT what this now derives. Those are
// orphans either way — nothing has ever read them — but they must be reaped
// deliberately, not left to look like a live tenant.
func tenantNamespace(org string) string {
	// FAIL CLOSED ON A CONTRACT VIOLATION. The input must already be a slug, and
	// "already sanitized" is NOT detectable by re-sanitizing — that is the very
	// non-idempotence this fix is about. What IS checkable is the property a
	// namespace must have anyway: a DNS-1123 label. Every namespace.Sanitize
	// output is one; a raw or hostile owner claim ("acme/../hanzo", "  spaced  ",
	// "org:with:colons") is not, and such a caller has skipped tenant(s, c).
	//
	// It resolves to the inert "unknown" rather than a malformed namespace, so a
	// missed sanitize can never render a path-bearing or space-bearing namespace
	// into a manifest — and, being inert, never lands in a real tenant's either.
	// TestSanitizeIsInjective holds this: the output is always a clean label.
	if org == "" || !appNameRE.MatchString(org) {
		org = "unknown"
	}
	// NAMING(gated): rename tenant-<org> → org-<org> requires migrating live
	// namespaces — and the coupled tenant-<org>/<app> registry image refs and the
	// tenant-quota / tenant-limits objects derived from this prefix. The literal
	// "tenant-" string is retained until that infrastructure migration ships; the
	// rest of cloud's identity vocabulary is org-native (see LLM.md doctrine).
	return kube.Tenant(org)
}

// buildImageRef is the deterministic per-tenant output image for a git build:
// <prefix>/tenant-<org>/<app>:<tag>. org and app live in SEPARATE path
// components, joined by '/', which neither an org slug (namespace.Sanitize
// output) nor an app slug (slugRE) can contain — so the (org,app) pair is
// UNIQUELY recoverable from the ref and the mapping is INJECTIVE (CRIT-2). The
// previous single-component "tenant-<org>-<app>" join was ambiguous: (org=a-b,
// app=c) and (org=a,app=b-c) both rendered "tenant-a-b-c", letting one tenant
// push to another's image. With an injective org slug AND a '/'-separated,
// slug-free boundary, distinct tenants always target distinct repositories.
func (k *k8sClient) buildImageRef(org, app, tag string) string {
	prefix := k.imagePrefix
	if prefix == "" {
		prefix = defaultBuildImagePrefix
	}
	if tag == "" {
		tag = "latest"
	}
	return fmt.Sprintf("%s/tenant-%s/%s:%s", strings.TrimRight(prefix, "/"), namespace.Sanitize(org), app, tag)
}

// ensureNamespaceExists creates tenant-<org> if it does not exist (idempotent).
// Creating the namespace is what TRIGGERS the operator's tenant-RBAC controller to
// project cloud-api's `cloud-api-platform` RoleBinding into it — so this is the ONE
// precondition for tenant RBAC ever becoming ready. Pure namespace mechanism: no
// RBAC wait, no quota. Both the synchronous image path (ensureNamespace, which then
// BLOCKS on the RoleBinding) and the async build reconciler (ensureTenantReady,
// which only PROBES) build on it, so there is exactly one namespace-create rule.
func (k *k8sClient) ensureNamespaceExists(ctx context.Context, ns, org string) error {
	_, err := k.dyn.Resource(k8s.Namespaces).Get(ctx, ns, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		obj := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Namespace",
			"metadata": map[string]any{
				"name": ns,
				"labels": map[string]any{
					"hanzo.ai/org":        org,
					"hanzo.ai/managed-by": "platform",
				},
			},
		}}
		if _, cErr := k.dyn.Resource(k8s.Namespaces).Create(ctx, obj, metav1.CreateOptions{}); cErr != nil && !apierrors.IsAlreadyExists(cErr) {
			return cErr
		}
		return nil
	}
	return err
}

// ensureNamespace is the SYNCHRONOUS (image-source) tenant preparation: create the
// namespace, BLOCK up to ~45s for the operator's async RoleBinding to land, then
// ensure the tenant's ResourceQuota + LimitRange (idempotent). Applying the bounds
// on every call — not only at first create — means older tenant namespaces are
// brought under quota too, and a deleted quota is re-created on the next deploy
// (MED-3). The caller is a single client deploy that must succeed without a manual
// retry, so the bounded wait is worth it here; the async build reconciler uses the
// NON-BLOCKING ensureTenantReady instead (its 10s tick is its retry loop, so it must
// never park mid-reconcile and head-of-line-block other orgs).
func (k *k8sClient) ensureNamespace(ctx context.Context, ns, org string) error {
	if err := k.ready(); err != nil {
		return err
	}
	if err := k.ensureNamespaceExists(ctx, ns, org); err != nil {
		return err
	}
	// A BRAND-NEW tenant namespace is created above, but the operator's tenant-RBAC
	// controller projects cloud-api's `cloud-api-platform` RoleBinding (the grant to
	// get/create resourcequotas/limitranges/services here) into it ASYNCHRONOUSLY, a
	// moment later. Wait for that grant to land before touching the quota objects, so
	// the first-ever deploy no longer races the RoleBinding and 403s. An already-
	// onboarded tenant is confirmed by a single fast probe (no sleep), so existing
	// deploys are not slowed.
	if err := k.waitForTenantRBAC(ctx, ns); err != nil {
		return err
	}
	// Bound the tenant's total footprint (idempotent create-or-update).
	if err := k.ensureBoundObject(ctx, resourceQuotasGVR, ns, tenantQuotaName, k.limits.resourceQuota(ns)); err != nil {
		return fmt.Errorf("ensure resourcequota: %w", err)
	}
	if err := k.ensureBoundObject(ctx, limitRangesGVR, ns, tenantLimitRangeName, k.limits.limitRange(ns)); err != nil {
		return fmt.Errorf("ensure limitrange: %w", err)
	}
	// The tenant's GHCR image-pull Secret (tenantPullSecretName) is provisioned by
	// the OPERATOR's tenant-RBAC controller — cloud-api touches NO K8s Secret and
	// holds no `secrets` grant. serviceCR references it by name only.
	return nil
}

// ensureTenantReady is the NON-BLOCKING readiness gate for the async build
// reconciler (reconcile.go). It creates the tenant namespace if absent (idempotent —
// the trigger for the operator's RoleBinding) and does exactly ONE readiness probe.
// It NEVER blocks on the operator's async RoleBinding the way the synchronous
// ensureNamespace does (bounded ~45s waitForTenantRBAC): the reconciler is itself a
// retry loop on a 10s tick, so parking in a per-deployment wait would head-of-line-
// block EVERY other org's go-live behind one slow tenant onboarding. Instead the
// reconciler probes once and, if not ready, leaves the deployment "building" and
// re-drives next tick.
//
//   - ready=true            → the RoleBinding has landed; the caller may applyService
//     now (its own waitForTenantRBAC resolves on the first probe, no sleep).
//   - ready=false, err=nil  → namespace exists but RBAC is still provisioning; retry
//     on a later tick (the namespace now exists, so the operator will project the
//     RoleBinding before then).
//   - err!=nil              → a real cluster error (namespace create / probe blip);
//     the reconciler retries it as transient too, failing only past the deadline.
func (k *k8sClient) ensureTenantReady(ctx context.Context, ns, org string) (bool, error) {
	if err := k.ready(); err != nil {
		return false, err
	}
	if err := k.ensureNamespaceExists(ctx, ns, org); err != nil {
		return false, err
	}
	return k.canCreateResourceQuotas(ctx, ns)
}

// ensureBoundObject create-or-updates one namespaced policy object (ResourceQuota
// / LimitRange) so the tenant's declared bounds always match the operator's
// current config: it Creates when absent and merge-patches .spec when present
// (an operator raising the limits takes effect on the next deploy). Any other
// get error propagates.
func (k *k8sClient) ensureBoundObject(ctx context.Context, gvr schema.GroupVersionResource, ns, name string, desired *unstructured.Unstructured) error {
	_, err := k.dyn.Resource(gvr).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, cErr := k.dyn.Resource(gvr).Namespace(ns).Create(ctx, desired, metav1.CreateOptions{})
		if cErr != nil && !apierrors.IsAlreadyExists(cErr) {
			return cErr
		}
		return nil
	}
	if err != nil {
		return err
	}
	patch, _ := json.Marshal(map[string]any{"spec": desired.Object["spec"]})
	_, err = k.dyn.Resource(gvr).Namespace(ns).Patch(ctx, name, k8stypes.MergePatchType, patch, metav1.PatchOptions{})
	return err
}

// waitForTenantRBAC blocks until cloud-api can act in ns, or the bounded window
// elapses. It closes the first-deploy cold-start race: a brand-new tenant's
// namespace is created by ensureNamespace, but the operator's tenant-RBAC
// controller projects cloud-api's `cloud-api-platform` RoleBinding (ClusterRole
// hanzo-cloud-platform-tenant: get/create/patch on resourcequotas + limitranges +
// services.hanzo.ai) into it ASYNCHRONOUSLY. Without this gate the first deploy ran
// ahead of the RoleBinding and failed with `resourcequotas ... is forbidden`,
// self-healing only on a manual retry.
//
// The gate is a SelfSubjectAccessReview poll — "can I create resourcequotas in ns?":
// probing "create" (rather than "get") is load-bearing because ClusterRole/cloud
// grants cluster-wide read-only get/list/watch on resourcequotas for capacity
// placement, so a "get" probe returns true before the operator's per-tenant
// write RoleBinding (hanzo-cloud-platform-tenant) has landed (hanzo-inc/cloud#1491).
//   - allowed  → the RoleBinding has landed; proceed. The already-onboarded tenant
//     returns on the FIRST probe with no sleep, so the auto-glue fast path is
//     unchanged (one lightweight, non-persisted apiserver call).
//   - denied   → poll again with bounded exponential back-off until allowed or the
//     window elapses.
//   - window elapsed → fail CLOSED with errTenantProvisioning (→ HTTP 503, honest
//     "provisioning, retry"); never a fabricated success.
//
// The probe's verb/resource/namespace mirror ensureNamespace's first privileged op
// (Get resourcequotas in ns) exactly, so "allowed" is a true precondition for the
// work that follows. A SSAR needs no tenant RBAC (system:basic-user), so the probe
// never itself hits the window it is closing. ctx cancellation (client disconnect /
// shutdown) aborts the wait promptly. Idempotent and restart-safe: it holds no
// state and re-derives readiness from the live cluster on every call.
func (k *k8sClient) waitForTenantRBAC(ctx context.Context, ns string) error {
	timeout := k.rbacReadyTimeout
	if timeout <= 0 {
		timeout = tenantRBACReadyTimeout
	}
	initDelay := k.rbacPollInitial
	if initDelay <= 0 {
		initDelay = tenantRBACPollInitial
	}
	step := backoff.NewStepper(backoff.Policy{
		Initial: initDelay,
		Max:     tenantRBACPollMax,
		Factor:  2,
	})
	deadline := time.Now().Add(timeout)
	for {
		allowed, probeErr := k.canCreateResourceQuotas(ctx, ns)
		if allowed {
			return nil
		}
		// A SSAR create error (rare apiserver blip) is treated as not-yet-ready and
		// retried within the window rather than failing the deploy on a flake; a
		// persistent error simply exhausts the window into an honest timeout below.
		remaining := time.Until(deadline)
		if remaining <= 0 {
			if probeErr != nil {
				return fmt.Errorf("%w: tenant %s not ready after %s (last probe error: %v)", errTenantProvisioning, ns, timeout, probeErr)
			}
			return fmt.Errorf("%w: tenant %s not ready after %s (retry deploy)", errTenantProvisioning, ns, timeout)
		}
		sleep := min(step.Next(), remaining)
		if err := (backoff.Policy{Initial: sleep, Max: sleep}).Sleep(ctx, 1); err != nil {
			return err
		}
	}
}

// canCreateResourceQuotas asks the apiserver, as cloud-api's OWN identity,
// whether it may `create` resourcequotas in ns — verifying that the operator's
// per-tenant write RoleBinding (`hanzo-cloud-platform-tenant`) has landed rather
// than being fooled by cluster-wide read-only `get/list/watch` on resourcequotas.
// It POSTs a SelfSubjectAccessReview and reads .status.allowed. A create error
// (rare) is returned so the poller can retry-within-window rather than fail on a flake.
func (k *k8sClient) canCreateResourceQuotas(ctx context.Context, ns string) (bool, error) {
	ssar := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "authorization.k8s.io/v1",
		"kind":       "SelfSubjectAccessReview",
		"spec": map[string]any{
			"resourceAttributes": map[string]any{
				"namespace": ns,
				"verb":      "create",
				"group":     "", // core API group
				"resource":  "resourcequotas",
			},
		},
	}}
	out, err := k.dyn.Resource(selfSubjectAccessReviewsGVR).Create(ctx, ssar, metav1.CreateOptions{})
	if err != nil {
		return false, err
	}
	allowed, _, _ := unstructured.NestedBool(out.Object, "status", "allowed")
	return allowed, nil
}

// serviceCR renders the operator hanzo.ai/v1 Service CR for an application. The
// CR name is the app slug; it lives in tenant-<org>; labels stamp the org for
// defense-in-depth (the namespace is already the boundary). `image` is the
// resolved ref to run (the app's image for image-source, or the build output).
// volumeName is the claim an app's storage lives under, and volumeMount is where
// it appears in the container. Both are DERIVED, never configurable: one app, one
// volume, one path. A per-app mount path would be a second way to say the same
// thing and would let two deploys of the same app disagree about where its data is.
func volumeName(slug string) string { return slug + "-data" }

const volumeMount = "/data"

// ensureVolume creates the app's PersistentVolumeClaim if it is absent, and
// otherwise leaves it EXACTLY as it is.
//
// It never patches and never deletes. A claim is the only copy of the tenant's
// data, so the two edits that look reasonable here are the two that lose it: a
// shrink is rejected by the CSI driver and leaves the app wedged, and a delete on
// app-removal would destroy data on what a user experiences as "undeploy". Growing
// a volume is a separate, explicit operation for the same reason.
func (k *k8sClient) ensureVolume(ctx context.Context, ns, org string, a Application) error {
	name := volumeName(a.Slug)
	_, err := k.dyn.Resource(k8s.Volumes).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("get volume %s: %w", name, err)
	}
	claim := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "PersistentVolumeClaim",
		"metadata": map[string]any{
			"name":      name,
			"namespace": ns,
			"labels": map[string]any{
				"hanzo.ai/org":               org,
				"hanzo.ai/managed-by":        "platform",
				"app.kubernetes.io/instance": a.Slug,
			},
		},
		"spec": map[string]any{
			"accessModes": []any{"ReadWriteOnce"},
			"resources": map[string]any{
				"requests": map[string]any{"storage": fmt.Sprintf("%dGi", a.StorageGB)},
			},
		},
	}}
	_, err = k.dyn.Resource(k8s.Volumes).Namespace(ns).Create(ctx, claim, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create volume %s: %w", name, err)
	}
	return nil
}

// applyService deploys an application into its tenant-<org> namespace through
// the ONE canonical /v1/cd release engine (deploy_apps / deploy_releases).
// Ensures the tenant namespace, quota/limit bounds, and optional PVC first,
// then queues a compiled native-Kubernetes release in /v1/cd. Every call is
// scoped to `ns == tenant-<org>`.
func (k *k8sClient) applyService(ctx context.Context, org, project string, a Application, image string) error {
	if err := k.ready(); err != nil {
		return err
	}
	ns := tenantNamespace(org)
	if err := k.ensureNamespace(ctx, ns, org); err != nil {
		return fmt.Errorf("ensure namespace %s: %w", ns, err)
	}
	// Final replica & storage clamps at the write boundary (defense in depth).
	a.Replicas = k.limits.clampReplicas(a.Replicas)
	a.StorageGB = k.limits.clampStorage(a.StorageGB)
	// The claim must exist before the release that mounts it, or the first pod is
	// unschedulable until the next reconcile.
	if a.StorageGB > 0 {
		if err := k.ensureVolume(ctx, ns, org, a); err != nil {
			return err
		}
	}
	in := buildDeployApplyIn(project, a, image, k.apex)
	_, err := k.releaseEngine().Apply(ctx, org, in)
	return err
}

// scaleService queues a /v1/cd release updating replicas (stop == 0, start == declared).
func (k *k8sClient) scaleService(ctx context.Context, org, name string, replicas int) error {
	if err := k.ready(); err != nil {
		return err
	}
	if replicas > 0 {
		replicas = k.limits.clampReplicas(replicas)
	}
	return k.releaseEngine().Scale(ctx, org, &client.DeployScaleIn{App: name, Replicas: replicas})
}

// deleteService removes an app from /v1/cd and tears down its owned workloads
// (leaving PersistentVolumeClaims intact so no misclick destroys tenant data).
func (k *k8sClient) deleteService(ctx context.Context, org, name string) error {
	if err := k.ready(); err != nil {
		return err
	}
	return k.releaseEngine().Delete(ctx, org, &client.DeployDeleteIn{App: name})
}

// observeService reads the live /v1/cd release status for a tenant app.
// Best-effort: any error or absent app yields empty signals (honest unknown).
func (k *k8sClient) observeService(ctx context.Context, org, name string) (phase, health string) {
	if k.ready() != nil {
		return "", ""
	}
	obs, err := k.releaseEngine().Observe(ctx, org, &client.DeployObserveIn{App: name})
	if err != nil || obs == nil || !obs.Found {
		return "", ""
	}
	return obs.Phase, cdHealth(obs.Health)
}

// applyIngress updates an app's active ingress hosts through /v1/cd. If the app
// has not been deployed yet, it is a no-op until the next deploy.
func (k *k8sClient) applyIngress(ctx context.Context, org, name string, hosts []string) error {
	if err := k.ready(); err != nil {
		return err
	}
	return k.releaseEngine().Ingress(ctx, org, &client.DeployIngressIn{App: name, Hosts: hosts, Apex: k.apex})
}

// observeDomains reads active ingress endpoints and phase from /v1/cd for a tenant app.
func (k *k8sClient) observeDomains(ctx context.Context, org, name string) (endpoints []string, phase string) {
	if k.ready() != nil {
		return nil, ""
	}
	obs, err := k.releaseEngine().Observe(ctx, org, &client.DeployObserveIn{App: name})
	if err != nil || obs == nil || !obs.Found {
		return nil, ""
	}
	return obs.Endpoints, obs.Phase
}

// launchBuildJob creates an in-cluster native hanzo-vm OCI build Job (`runner oci-push`)
// that builds the app's git source and pushes the output image. Returns the Job name.
// Runs in the central build namespace on the KVM CI runner pool. If the cluster/CI
// prerequisites are absent the caller surfaces the error and the build lands FAILED —
// no fake success. l is whose build it is (laneOf), decided by the caller that
// authorized it.
func (k *k8sClient) launchBuildJob(ctx context.Context, l lane, org string, a Application, image, gitRef, buildID string) (string, error) {
	return k.launchBuildJobForTier(ctx, l, defaultTierForLane(l), org, a, image, gitRef, buildID)
}

func (k *k8sClient) launchBuildJobForTier(ctx context.Context, l lane, tier buildTier, org string, a Application, image, gitRef, buildID string) (string, error) {
	if err := k.ready(); err != nil {
		return "", err
	}

	// (CRIT-1) VALIDATE every attacker-controlled build input at the single choke
	// point that constructs the privileged Job. repo.url must be an https URL to
	// an allowlisted git host with no shell/flag metacharacters; a non-empty
	// dockerfile must be a safe relative path; a non-empty ref must be a safe
	// branch/tag/commit. This fails closed for a hostile persisted app row OR a
	// hostile deploy-body ref — the caller records the build FAILED and surfaces
	// the reason (never a fabricated success).
	ref := gitRef
	if strings.TrimSpace(ref) == "" {
		ref = cmp.Or(a.RepoBranch, "main")
	}
	cleanURL, cleanDockerfile, cleanRef, cleanImage, err := validateBuildInputs(a.RepoURL, a.Dockerfile, ref, image)
	if err != nil {
		return "", fmt.Errorf("invalid build input: %w", err)
	}
	l, cleanRef = ownLane(ctx, l, org, cleanURL, cleanRef)
	image = cleanImage
	dockerfile := cleanDockerfile
	if dockerfile == "" {
		dockerfile = "Dockerfile"
	}

	// (MED-3) An org's line is bounded, so a tenant cannot fill the apiserver with
	// Jobs in the shared build namespace; a build past its concurrency waits (dispatch.go).
	if err := k.admitBuildForTier(ctx, org, tier); err != nil {
		return "", err
	}

	// Deterministic Job name (arcd model): pf-build-<org>-<app>-<buildID[:12]>.
	// Because the build ID is unique per attempt, a retry of the SAME build
	// collides (409 AlreadyExists) rather than spawning a duplicate — the
	// idempotency key, no monotonic counter. The org slug is the INJECTIVE
	// normalizer so two orgs' identically-named apps never share a Job name.
	jobName := tenantBuildJobName(org, a.Slug, buildID)

	// Git build context: https://<repo>.git#<ref>.
	buildCtx := strings.TrimSuffix(cleanURL, ".git") + ".git#" + cleanRef

	// (CRIT-1) Emit runner oci-push as EXEC-FORM argv — NEVER a `sh -c` string. Each
	// validated value is a single argv element handed to execve, so no shell ever
	// parses it: a ';', '|', or '#' in an input can neither chain a command nor
	// smuggle a flag. The output image ref is FORCED server-side (the `image`
	// param, computed by buildImageRef from the validated tenant) and appears as
	// its own fixed argv element, so a client can never redirect the push to
	// another tenant's repo.
	command := buildFrontendCmdRev(l, buildCtx, dockerfile, image, image, cleanRef, nil)
	if l != estate && k.sandbox != nil {
		return k.sandbox.Launch(ctx, sandboxBuildRequest{
			BuildID: buildID,
			Org:     org,
			Tier:    tier,
			Image:   image,
			Argv:    anySliceToStrings(command),
		})
	}
	pushSecret, err := buildPushSecret(image)
	if err != nil {
		return "", err
	}
	secrets := solveSecrets(l, buildCtx, l == estate && githubRead(ctx, org, cleanURL, cleanRef))
	if err := k.bindIdentity(ctx, secrets, image); err != nil {
		return "", err
	}
	job := k.buildJobSpec(l, jobName, buildID, org, a.Slug, pushSecret, image, command, defaultArch, secrets)
	applyBuildTierBounds(job, tier)
	if _, err := k.createBuildJob(ctx, job); err != nil {
		return "", err
	}
	return jobName, nil
}

// packFrontendImage is hanzoai/pack — the canonical zero-config project packer
// that detects Go, Node, Python, Rust, or static projects when no Dockerfile is named.
const packFrontendImage = "ghcr.io/hanzoai/pack:latest"

// runnerBinPath is the canonical Unified Native Hanzo OS Runner binary inside oci.hanzo.ai/hanzoai/runner.
const runnerBinPath = "/usr/local/bin/runner"

// buildFrontendCmd constructs the canonical exec-form `runner oci-push` argv for a single-ref build.
// It declares no build secret: those are attached by buildJobSpec from solveSecrets.
func buildFrontendCmd(l lane, buildCtx, dockerfile, image string) []any {
	return buildFrontendCmdRev(l, buildCtx, dockerfile, image, image, "", nil)
}

// buildFrontendCmdArgs extends buildFrontendCmdRev with target stage, context subdirectory,
// and sorted caller-declared build arguments (filtering out server-owned VERSION, GIT_VERSION,
// and REVISION provenance receipts so a repository cannot forge its tag or commit).
func buildFrontendCmdArgs(l lane, buildCtx, dockerfile, target, dir, image, push, revision string, args map[string]string, platforms []string, tags ...string) ([]any, error) {
	cmd := buildFrontendCmdRev(l, buildCtx, dockerfile, image, push, revision, platforms, tags...)
	if target != "" {
		cmd = append(cmd, "--target", target)
	}
	if dir != "" {
		cmd = append(cmd, "--context-dir", dir)
	}
	declared := make(map[string]string, len(args))
	for k, v := range args {
		switch k {
		case "VERSION", "GIT_VERSION", "REVISION":
			continue
		}
		declared[k] = v
	}
	extra, err := buildArgs(declared)
	if err != nil {
		return nil, err
	}
	return append(cmd, extra...), nil
}

// buildFrontendCmdRev constructs the canonical exec-form `runner oci-push` argv with
// server-derived VERSION, GIT_VERSION, REVISION receipts, optional cache references,
// and forced output `--image` / `--tag` arguments.
func buildFrontendCmdRev(l lane, buildCtx, dockerfile, image, push, revision string, platforms []string, tags ...string) []any {
	cmd := []any{runnerBinPath, "oci-push", "--context", buildCtx}
	if df := strings.TrimSpace(dockerfile); df != "" {
		cmd = append(cmd, "--dockerfile", df)
	}
	if len(platforms) > 0 {
		cmd = append(cmd, "--platform", strings.Join(platforms, ","))
	}
	if _, tag := splitImageRef(image); tag != "" && tag != "latest" && !strings.Contains(tag, ":") {
		cmd = append(cmd,
			"--build-arg", "VERSION="+tag,
			"--build-arg", "GIT_VERSION="+strings.TrimPrefix(tag, "v"),
			"--label", "org.opencontainers.image.version="+tag,
		)
	}
	if env.IsCommit(revision) {
		cmd = append(cmd,
			"--build-arg", "REVISION="+revision,
			"--label", "org.opencontainers.image.revision="+revision,
		)
	}
	if l != estate {
		return append(cmd, "--oci-layout", ociLayout)
	}
	if jobs := buildPluginJobs(); jobs != "" {
		cmd = append(cmd, "--build-arg", "PLUGIN_JOBS="+jobs)
	}
	if repo, tag := splitImageRef(image); tag != "" && !strings.Contains(tag, ":") {
		for _, a := range cacheArgs(repo, cacheArch(platforms)) {
			cmd = append(cmd, a)
		}
	}
	cmd = append(cmd, "--image", push)
	for _, t := range tags {
		cmd = append(cmd, "--tag", tagRef(push, t))
	}
	return cmd
}

// cacheArch names the architecture a cache belongs to, and nothing when the build
// did not say.
func cacheArch(platforms []string) string {
	if len(platforms) != 1 {
		return ""
	}
	return nativeArch[platforms[0]]
}

// cacheBucket is the object-store bucket the layer cache lives in.
const cacheBucket = "buildcache"

// cacheArgs selects the object-store cache when BUILD_CACHE_S3_ENDPOINT is configured,
// falling back to the repository's `:buildcache` tag in the OCI registry.
func cacheArgs(repo, arch string) []string {
	if ep := env.Or("BUILD_CACHE_S3_ENDPOINT", ""); ep != "" {
		common := "type=s3,bucket=" + env.Or("BUILD_CACHE_S3_BUCKET", cacheBucket) +
			",region=" + env.Or("S3_REGION", "us-east-1") +
			",endpoint_url=" + s3CacheEndpoint(ep) +
			",use_path_style=true,name=" + cacheKey(repo) + suffix(arch) +
			",mode=min"
		return []string{"--cache-ref", common}
	}
	ref := repo + ":buildcache" + suffix(arch)
	if env.Or("CLOUD_BUILD_REGISTRY_CACHE", "") == "1" {
		return []string{"--cache-ref", "type=registry,ref=" + ref + ",mode=max"}
	}
	return []string{"--cache-ref", "type=registry,ref=" + ref + ",mode=min"}
}

func buildPluginJobs() string {
	v := strings.TrimSpace(env.Or("CLOUD_BUILD_PLUGIN_JOBS", ""))
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return strconv.Itoa(n)
	}
	return ""
}

func buildResourceLimits() (cpuReq, memReq, cpuLim, memLim string) {
	cpuLim = strings.TrimSpace(env.Or("CLOUD_BUILD_CPU_LIMIT", "8"))
	if _, err := resource.ParseQuantity(cpuLim); err != nil || cpuLim == "" {
		cpuLim = "8"
	}
	memLim = strings.TrimSpace(env.Or("CLOUD_BUILD_MEM_LIMIT", "16Gi"))
	if _, err := resource.ParseQuantity(memLim); err != nil || memLim == "" {
		memLim = "16Gi"
	}
	cpuReq = clampQuantity("2", cpuLim)
	memReq = clampQuantity("4Gi", memLim)
	return cpuReq, memReq, cpuLim, memLim
}

func clampQuantity(req, lim string) string {
	rq, err1 := resource.ParseQuantity(req)
	lq, err2 := resource.ParseQuantity(lim)
	if err1 == nil && err2 == nil && rq.Cmp(lq) > 0 {
		return lim
	}
	return req
}

// cacheKey names one repository's cache inside the shared bucket, so a new repo
// needs no provisioning and two repos never read each other's layers.
func cacheKey(repo string) string {
	return strings.ReplaceAll(strings.TrimPrefix(repo, "ghcr.io/"), "/", "-")
}

// s3CacheEndpoint normalizes the configured address to a Pure-PQ HTTPS URL
// (permitting plaintext only for loopback test servers).
func s3CacheEndpoint(ep string) string {
	ep = strings.TrimSpace(ep)
	if strings.HasPrefix(ep, "https://") {
		return ep
	}
	if after, ok := strings.CutPrefix(ep, "http://"); ok {
		host, _, _ := strings.Cut(after, "/")
		if isLoopbackEndpointHost(host) {
			return ep
		}
		return "https://" + after
	}
	host, _, _ := strings.Cut(ep, "/")
	if isLoopbackEndpointHost(host) {
		return "http://" + ep
	}
	return "https://" + ep
}

// githubReadSecret is the Secret (same namespace as the build Jobs) whose
// `gh_token` key reads private GitHub repositories — the C++ and GPU sources
// under lux-cpp and lux-gpu that Hanzo Factory does not mirror and that a Lux or Zoo
// image compiles from source. The solve receives it as the GH_READ_TOKEN build
// secret, which a RUN step mounts (`--mount=type=secret,id=GH_READ_TOKEN`) and
// which never enters a layer, a build-arg or the image history.
const githubReadSecret = "gh-read"

// githubReadRepos names, per org, the EXACT GitHub repositories whose builds
// may be handed githubReadSecret. It is keyed on BOTH the org (the build's
// credential names it — runnerOrg or the plane's stated caller, never a request
// field) AND the repository being built, and it denies by default: a build gets
// the secret only when its org appears here and the repository it clones is in
// that org's list.
//
// Org alone is not enough. The secret reads Lux's private C++/GPU sources, so an
// org that may build ONE repo needing them must not thereby hand the token to
// every other repo it can build — a zoo admin building a repo of its own would
// otherwise walk off with a token for lux-cpp/*. So zoo gets zooai/node, which
// compiles lux-cpp/node, and nothing else; lux gets its own node and lux-cpp/node.
//
// Every entry is a repository ON github.com. githubReadRepo matches the host as
// well as the owner/name pair, so the same two segments on another host — a Factory
// mirror, another provider, a subgroup path ending in them — name a different
// repository and get nothing.
//
// FOLLOW-UP (not this change): mint a short-lived GitHub App installation token
// per build, scoped to exactly the repos that build reads, so the credential is
// per-build rather than a standing all-of-lux-private token. This allowlist and
// the trusted-ref rule (githubRead) are the containment until that exists.
var githubReadRepos = map[string][]string{
	"hanzo": {"hanzo-inc/engine", "hanzo-inc/kai", "hanzo-inc/zen", "hanzoai/git", "hanzoai/bot-hub", "hanzoai/console", "hanzo-apps/console", "hanzoai/playground", "hanzoai/studio-v1"},
	"lux":   {"luxdao/node", "luxfi/node", "lux-cpp/node"},
	"zoo":   {"zooai/node"},
}

// githubReadRepo is the owner/name a build for org clones when that repository is
// one githubReadRepos admits: https on github.com exactly, no credentials, port,
// query or fragment, a path of exactly owner/name (a trailing .git or slash
// allowed), and that pair — case-folded — in org's list. Anything else is "".
func githubReadRepo(org, repoURL string) (owner, name string, ok bool) {
	u, err := url.Parse(strings.TrimSpace(repoURL))
	if err != nil || u.Scheme != "https" || u.User != nil || u.Host != "github.com" ||
		u.RawQuery != "" || u.Fragment != "" {
		return "", "", false
	}
	parts := strings.Split(strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(u.Path, "/"), "/"), ".git"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	for _, allowed := range githubReadRepos[org] {
		if strings.EqualFold(allowed, parts[0]+"/"+parts[1]) {
			return parts[0], parts[1], true
		}
	}
	return "", "", false
}

// githubRead decides whether a build for org, cloning repoURL at ref, is handed
// githubReadSecret.
//
// The repository must be one githubReadRepo admits, AND the ref must be one that
// repository publishes from: its default branch, a protected branch, or a tag or
// a full commit one of those branches contains. The build runs the Dockerfile AT
// that ref with the secret mounted, so the ref decides whose code holds the
// credential — a pull request's ref, an unprotected branch or a commit only a fork
// holds is written by whoever opened it, not by the repository's maintainers.
// Its callers hold an estate build, whose ref ownLane has already bound to a
// commit.
//
// The ref is judged by GitHub, through the App's own installation on the
// repository (provider's integrations_github_ref), and every doubt withholds: an
// unreachable provider, a refusal and a timeout all mean no secret. A build that
// is not handed it still starts; its RUN steps find no secret mounted.
func githubRead(ctx context.Context, org, repoURL, ref string) bool {
	owner, name, ok := githubReadRepo(org, repoURL)
	if !ok || strings.TrimSpace(ref) == "" {
		return false
	}
	commit, _ := publishedCommit(ctx, org, owner, name, ref)
	return commit != ""
}

// publishedCommit asks GitHub, through the platform App's own installation on
// owner/name (provider's integrations_github_ref), whether ref is the default
// branch, a protected branch, or a tag or a full commit one of those contains,
// and answers the commit it names now. "" is no: GitHub's no with a nil error,
// and an unreachable provider, a refusal, a timeout or a trusted answer naming no
// commit with the error that says which.
func publishedCommit(ctx context.Context, org, owner, name, ref string) (string, error) {
	ctx, cancel := context.WithTimeout(cloud.For(ctx, org), grantBudget)
	defer cancel()
	out, err := providerpeer.IntegrationsGitHubRef(ctx, &client.GitHubRefIn{Owner: owner, Repo: name, Ref: ref})
	switch {
	case err != nil:
		return "", err
	case out == nil || !out.Trusted:
		return "", nil
	case !env.IsCommit(strings.ToLower(out.Commit)):
		return "", errors.New("github ref: a trusted ref named no commit")
	}
	return strings.ToLower(out.Commit), nil
}

// solveSecret is one fabric credential a build can be handed. id is the
// secret identifier (`--secret id=<id>`) and the env var it reads from;
// secret and key name the Secret that env var is sourced from. buildJobSpec
// renders the declaration and the env var from the one value.
//
// perBuild marks a credential minted for ONE build and held in a Secret that
// build's Job owns (checkoutSecret). It is the only kind a customer's solve is
// handed (buildJobSpec).
//
// identity marks the build's own IAM token instead of a Secret: minted in the
// Job by the factory-identity init container (factory_identity.go), bound to the
// forge, and declared to the solve from its tmpfs file. Only an estate solve is
// handed one.
type solveSecret struct {
	id, secret, key string
	optional        bool
	perBuild        bool
	identity        bool
}

// handSecret declares s to the solve (`--secret id=<id>,env=<env>`) and sources
// that env var from s's Secret in c, from the one value, and answers the argv.
// The value only ever arrives by secretKeyRef: never argv, never a build-arg.
func handSecret(c map[string]any, argv []any, s solveSecret) []any {
	ref := map[string]any{"name": s.secret, "key": s.key}
	if s.optional {
		ref["optional"] = true
	}
	c["env"] = append(c["env"].([]any), map[string]any{"name": s.env(), "valueFrom": map[string]any{"secretKeyRef": ref}})
	return append(argv, "--secret", "id="+s.id+",env="+s.env())
}

// env is the sanitized environment variable name for s: every character outside
// [A-Za-z0-9_] becomes '_'.
func (s solveSecret) env() string {
	return strings.Map(func(r rune) rune {
		if r == '_' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		return '_'
	}, s.id)
}

var (
	// forgeRead opens Hanzo Factory's repositories to the git context using GIT_AUTH_TOKEN.
	forgeRead = solveSecret{id: "GIT_AUTH_TOKEN", identity: true}

	// registryRead authenticates Hanzo Factory package and OCI registry operations with REGISTRY_TOKEN.
	registryRead = solveSecret{id: "REGISTRY_TOKEN", identity: true}

	// githubSource reads the private GitHub sources githubReadRepos names.
	githubSource = solveSecret{id: "GH_READ_TOKEN", secret: githubReadSecret, key: "gh_token", optional: true}

	// githubCheckout presents the same credential to github.com git contexts alone.
	githubCheckout = solveSecret{id: "GIT_AUTH_TOKEN.github.com", secret: githubReadSecret, key: "gh_token", optional: true}
)

// inEstate reports whether org is one Hanzo Factory's closed table names
// (factory.Owner): the estate's own orgs, whose builds are the fabric's and are
// handed its credentials. Every other org is a customer.
//
// The org goes through namespace.Sanitize first because factory.Owner folds case
// and this answer must not. IAM orgs are byte-exact, so `Hanzo` is a tenant of
// its own and not the estate; Sanitize is the identity on a clean slug and gives
// any other spelling a hashed suffix, so only the table's own spelling matches.
func inEstate(org string) bool {
	_, err := factory.Owner(namespace.Sanitize(org))
	return err == nil
}

// lane classifies whose build one build request is and determines which
// credentials the build Job may carry.
//
// The zero value is customer, so a build nobody decided for holds nothing.
type lane int

const (
	// customer is every build the estate's staff did not ask for. Customer builds
	// route to isolated hanzod /v1/sandbox L1 KVM microVMs and never receive
	// fabric secrets or static registry credentials.
	customer lane = iota
	// estate is a build of an estate org asked for by that org's staff.
	estate
)

// laneOf is the lane of a build charged to org, asked for by a caller that is,
// or is not, staff of it: a SuperAdmin or an admin of org (cloud.Admin, the
// platform's one rule), or org's own machine identity where the entry point
// admits one. Both halves are required. The org name alone is not enough: a
// member of an estate org acts as that org (an IAM invitation makes one) and is
// no more the estate's staff for it than a customer is.
func laneOf(org string, staff bool) lane {
	if staff && inEstate(org) {
		return estate
	}
	return customer
}

// factoryDial is the deployment's Factory client.
var factoryDial = func(ctx context.Context) (*factory.Client, error) { return factory.Dial(ctx, cloud.KMSPeer{}) }

// factoryCommit asks Hanzo Factory whether ref is one owner/name publishes from
// (factory.Client.Published) and answers the commit it names now. "" is no: the
// Factory's no with a nil error, and no client, a refusal and a timeout with the
// error that says which.
func factoryCommit(ctx context.Context, owner, name, ref string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, grantBudget)
	defer cancel()
	c, err := factoryDial(ctx)
	if err != nil {
		return "", err
	}
	commit, err := c.Published(ctx, owner, name, ref)
	if errors.Is(err, factory.ErrCredentialRejected) {
		factory.Invalidate()
	}
	if err != nil {
		return "", err
	}
	return commit, nil
}

// ownLane is l for a build of repoURL at ref charged to org, and the ref the
// build then runs. An estate build builds a repository org itself holds, on a
// host that carries the estate's repositories (estateSource) under a namespace
// org owns (repoOwnerInOrg), at a ref that repository publishes from
// (refPublished). Its Dockerfile is then written by those the org lets write it:
// a pull request's ref, an unprotected branch, or a commit only a fork holds, is
// written by whoever opened it.
// Any other build is a customer's, whoever asked: staff of org building someone
// else's Dockerfile hand it nothing of the estate's.
//
// An estate build runs the commit the ref named when it was judged, never the
// name: a branch pushed or a tag moved between this answer and the clone moves
// nothing the build runs, and the host that serves the repository serves that
// commit or fails the clone. Every estate build demoted to a customer's is logged
// with why, an unanswered judge above all: a demotion is a build that runs,
// uncredentialed, where its owner expected the estate's lane.
func ownLane(ctx context.Context, l lane, org, repoURL, ref string) (lane, string) {
	if l != estate {
		return l, ref
	}
	var why string
	switch {
	case !estateSource(repoURL):
		why = "the repository is not on a host that carries the estate's"
	case !repoOwnerInOrg(repoURL, org):
		why = "the repository is not under a namespace the org owns"
	default:
		commit, err := refPublished(ctx, org, repoURL, ref)
		if commit != "" {
			return estate, commit
		}
		why = "the ref is not one the repository publishes from"
		if err != nil {
			why = "the ref could not be judged: " + text.OneLine(err.Error())
		}
	}
	luxlog.Default().Warn("platform: an estate build runs as a customer's",
		"org", org, "repo", text.Cut(text.OneLine(remote.Clean(repoURL)), 200),
		"ref", text.Cut(text.OneLine(ref), 255), "why", why)
	return customer, ref
}

// repoKey normalizes a clone URL to lowercased host/path without scheme, trailing slash, or .git.
func repoKey(u string) string {
	u = strings.ToLower(strings.TrimSpace(u))
	u = strings.TrimPrefix(u, "https://")
	return strings.TrimSuffix(strings.TrimSuffix(u, "/"), ".git")
}

// refPublished resolves ref to a published commit SHA, as judged by the host the
// build clones from: Hanzo Factory for its own address, GitHub for github.com.
func refPublished(ctx context.Context, org, repoURL, ref string) (string, error) {
	owner, name, ok := strings.Cut(repoSlug("https://"+repoKey(repoURL)), "/")
	if !ok || strings.TrimSpace(ref) == "" {
		return "", nil
	}
	if gitHost(repoURL) == forgeHost {
		return factoryCommit(ctx, owner, name, ref)
	}
	return publishedCommit(ctx, org, owner, name, ref)
}

// estateContext reports whether a git context names a repository the
// estate holds (estateSource), its #ref[:dir] aside. A local context names none.
func estateContext(buildCtx string) bool {
	repo, _, _ := strings.Cut(buildCtx, "#")
	return estateSource(repo)
}

// solveSecrets is every fabric credential one build is handed, decided at the
// choke point that launches it (launchBuildJob, launchDirectBuild) from the
// build's lane, the git context it clones, and the caller's githubRead verdict.
func solveSecrets(l lane, buildCtx string, github bool) []solveSecret {
	if l != estate {
		return nil
	}
	var out []solveSecret
	if estateContext(buildCtx) {
		if gitHost(buildCtx) == forgeHost {
			out = append(out, forgeRead)
		}
		out = append(out, registryRead)
	}
	if github {
		out = append(out, githubSource, githubCheckout)
	}
	return out
}

const (
	// buildCacheLimit bounds the build workspace emptyDir and ephemeral-storage ceiling.
	buildCacheLimit = "80Gi"

	// artifactWorkspaceLimit bounds the artifact job's /w volume.
	artifactWorkspaceLimit = "50Gi"

	// exportLimit bounds a customer build's OCI layout export volume (/export).
	exportLimit = "20Gi"

	// exportMount is the volume mount shared between a customer solve initContainer
	// (writable) and its isolated push container (read-only).
	exportMount = "/export"

	// ociLayout is the OCI layout directory inside exportMount written by customer solve
	// and pushed by runner oci-push.
	ociLayout = exportMount + "/image"

	// pushUID/pushGID isolate the customer push and oci-push-identity containers from
	// the untrusted solve UID (runnerUID = 1000).
	pushUID int64 = 65532
	pushGID int64 = 65532
)

const buildPushSecretPrefix = "push-"

// buildPushSecret validates that image targets an owned registry namespace and
// returns the static push Secret name for legacy registries (such as ghcr.io).
// Images targeting Hanzo Factory OCI registry (oci.hanzo.ai) return ("", nil)
// because they authenticate with short-lived native Hanzo IAM tokens instead of
// static Secrets.
func buildPushSecret(image string) (string, error) {
	ns, ok := imageRegistryNamespace(image)
	if !ok || !ownedNamespaces[ns] {
		return "", fmt.Errorf("no owned registry namespace for image %q", image)
	}
	if ociPushHost(image) != "" {
		return "", nil
	}
	return buildPushSecretPrefix + ns, nil
}

// buildJobSpec renders the single canonical native hanzo-vm build Job using
// resolveDefaultRunnerImage() (`oci.hanzo.ai/hanzoai/runner`), exec-form argv,
// hardened non-root uid/gid 1000 (`hardenedContainerSecurityContext`),
// `RuntimeClass: vm`, and a bounded `/workspace` emptyDir.
func (k *k8sClient) buildJobSpec(l lane, jobName, buildID, org, app, pushSecret, push string, command []any, arch string, secrets []solveSecret) *unstructured.Unstructured {
	cpuReq, memReq, cpuLim, memLim := buildResourceLimits()
	spec := map[string]any{
		"apiVersion": "batch/v1",
		"kind":       "Job",
		"metadata": map[string]any{
			"name":      jobName,
			"namespace": k.buildNS,
			"labels": map[string]any{
				"hanzo.ai/org":         org,
				"hanzo.ai/managed-by":  "platform",
				"hanzo.ai/application": app,
				"hanzo.ai/build":       "true",
				"hanzo.ai/build-id":    jobIDSuffix(buildID),
			},
		},
		"spec": map[string]any{
			"suspend":                 true,
			"backoffLimit":            int64(0),
			"activeDeadlineSeconds":   buildDeadlineForTier(defaultTierForLane(l)),
			"podFailurePolicy":        lostNodeRetries(),
			"ttlSecondsAfterFinished": int64(600),
			"template": map[string]any{
				"metadata": map[string]any{
					"labels": podLabels(l, org),
				},
				"spec": map[string]any{
					"restartPolicy":                "Never",
					"hostNetwork":                  false,
					"hostPID":                      false,
					"hostIPC":                      false,
					"priorityClassName":            "hanzo-ci",
					"automountServiceAccountToken": false,
					"enableServiceLinks":           false,
					"securityContext":              hardenedPodSecurityContext(runnerUID, runnerGID, true),
					"imagePullSecrets": []any{
						map[string]any{"name": ghcrPullSecret},
						map[string]any{"name": ociPullSecret},
					},
					"containers": []any{map[string]any{
						"name":                     "runner",
						"image":                    resolveDefaultRunnerImage(),
						"command":                  command,
						"terminationMessagePolicy": "FallbackToLogsOnError",
						"resources": map[string]any{
							"requests": map[string]any{"cpu": cpuReq, "memory": memReq, "ephemeral-storage": "12Gi"},
							"limits":   map[string]any{"cpu": cpuLim, "memory": memLim, "ephemeral-storage": buildCacheLimit},
						},
						"securityContext": hardenedContainerSecurityContext(runnerUID, runnerGID),
						"env": []any{
							map[string]any{"name": "GOFLAGS", "value": "-p=2"},
							map[string]any{"name": "CARGO_BUILD_JOBS", "value": "2"},
						},
						"volumeMounts": []any{
							map[string]any{"name": "workspace", "mountPath": "/workspace"},
						},
					}},
					"volumes": []any{
						map[string]any{"name": "workspace", "emptyDir": map[string]any{"sizeLimit": buildCacheLimit}},
					},
				},
			},
		},
	}
	placeBuild(podSpec(spec), arch)
	pod := podSpec(spec)
	c := pod["containers"].([]any)[0].(map[string]any)
	ociRegistry := ociPushHost(push)
	if l != estate {
		// Customer fallback spec separates untrusted solve from push: solve runs in
		// initContainers[0] with zero push credentials, zero AWS keys, and zero
		// fabric secrets, writing an OCI layout to /export; push runs in a separate
		// container as pushUID (65532) after solve exits.
		c["env"] = []any{
			map[string]any{"name": "GOFLAGS", "value": "-p=2"},
			map[string]any{"name": "CARGO_BUILD_JOBS", "value": "2"},
		}
		declared := slices.Clone(command)
		for _, s := range secrets {
			if s.perBuild {
				declared = handSecret(c, declared, s)
			}
		}
		c["command"] = declared
		return customerJob(spec, org, pushSecret, push, ociRegistry)
	}
	if carriesIdentity(secrets) {
		addFactoryIdentity(pod, org)
		c["volumeMounts"] = append(c["volumeMounts"].([]any), factoryIdentityMount(true))
	}
	c["env"] = append(c["env"].([]any), map[string]any{"name": "DOCKER_CONFIG", "value": registryConfig})
	c["volumeMounts"] = append([]any{registryMount()}, c["volumeMounts"].([]any)...)
	if ociRegistry != "" {
		addOCIPushIdentity(pod, cmp.Or(registryOwner(push), org), ociRegistry, runnerUID, runnerGID)
	} else {
		pod["volumes"] = append([]any{registryVolume(pushSecret)}, pod["volumes"].([]any)...)
	}
	declared := slices.Clone(command)
	for _, s := range secrets {
		if s.identity {
			declared = append(declared, "--secret", "id="+s.id+",src="+factoryTokenPath)
			continue
		}
		declared = handSecret(c, declared, s)
	}
	c["env"] = append(c["env"].([]any),
		map[string]any{"name": "AWS_ACCESS_KEY_ID", "valueFrom": map[string]any{
			"secretKeyRef": map[string]any{"name": artifactS3Secret, "key": "access-key", "optional": true},
		}},
		map[string]any{"name": "AWS_SECRET_ACCESS_KEY", "valueFrom": map[string]any{
			"secretKeyRef": map[string]any{"name": artifactS3Secret, "key": "secret-key", "optional": true},
		}},
	)
	c["command"] = declared
	return &unstructured.Unstructured{Object: spec}
}

// registryConfig is where a registry credential is mounted for DOCKER_CONFIG.
const registryConfig = "/ghcr"

// registryVolume mounts the static push credential as a docker config.json.
func registryVolume(pushSecret string) map[string]any {
	return map[string]any{
		"name":   "ghcr",
		"secret": map[string]any{"secretName": pushSecret, "items": []any{map[string]any{"key": ".dockerconfigjson", "path": "config.json"}}},
	}
}

func registryMount() map[string]any {
	return map[string]any{"name": "ghcr", "mountPath": registryConfig, "readOnly": true}
}

// podLabels are the build pod's own labels, which hanzo-build's Cilium policy
// and ValidatingAdmissionPolicy select on (buildJobSpec). Every build pod
// carries hanzo.ai/org so cluster admission enforces tenant isolation, while
// only an estate pod carries hanzo.ai/publish=artifact for object-store cache.
func podLabels(l lane, org string) map[string]any {
	labels := map[string]any{}
	if org != "" {
		labels["hanzo.ai/org"] = org
	}
	if l == estate {
		labels["hanzo.ai/publish"] = "artifact"
	}
	return labels
}

// customerJob separates untrusted customer solve from registry push:
//   - initContainers[0] ("runner") runs the untrusted solve as runnerUID (1000)
//     with zero push credentials, zero DOCKER_CONFIG, and zero fabric secrets,
//     writing the built OCI layout to /export/image.
//   - When pushing to oci.hanzo.ai, initContainers[1] ("oci-push-identity") runs
//     AFTER the solve exits, as pushUID (65532), minting a 0400 write:package IAM
//     Docker config.json onto tmpfs readable by pushUID alone.
//   - containers[0] ("push") runs `runner oci-push --from-layout /export/image --image <push>`
//     as pushUID (65532) with readOnlyRootFilesystem=true and read-only /ghcr + /export mounts.
func customerJob(spec map[string]any, org, pushSecret, push, ociRegistry string) *unstructured.Unstructured {
	pod := podSpec(spec)
	build := pod["containers"].([]any)[0].(map[string]any)
	build["volumeMounts"] = append(build["volumeMounts"].([]any),
		map[string]any{"name": "export", "mountPath": exportMount})
	pod["initContainers"] = []any{build}
	pushSC := hardenedContainerSecurityContext(pushUID, pushGID)
	pushSC["readOnlyRootFilesystem"] = true
	pod["containers"] = []any{map[string]any{
		"name":                     "push",
		"image":                    resolveDefaultRunnerImage(),
		"command":                  []any{runnerBinPath, "oci-push", "--from-layout", ociLayout, "--image", push},
		"terminationMessagePolicy": "FallbackToLogsOnError",
		"env":                      []any{map[string]any{"name": "DOCKER_CONFIG", "value": registryConfig}},
		"volumeMounts": []any{
			registryMount(),
			map[string]any{"name": "export", "mountPath": exportMount, "readOnly": true},
		},
		"resources": map[string]any{
			"requests": map[string]any{"cpu": "250m", "memory": "256Mi", "ephemeral-storage": "64Mi"},
			"limits":   map[string]any{"cpu": "2", "memory": "1Gi", "ephemeral-storage": "1Gi"},
		},
		"securityContext": pushSC,
	}}
	pod["volumes"] = append(pod["volumes"].([]any),
		map[string]any{"name": "export", "emptyDir": map[string]any{"sizeLimit": exportLimit}},
	)
	if ociRegistry != "" {
		addOCIPushIdentity(pod, cmp.Or(registryOwner(push), org), ociRegistry, pushUID, pushGID)
	} else {
		pod["volumes"] = append(pod["volumes"].([]any), registryVolume(pushSecret))
	}
	return &unstructured.Unstructured{Object: spec}
}

// lostNodeRetries is the pod failure policy every build Job carries: a pod that
// fails because its node went away is not counted as the build failing, so the Job
// controller starts it again on another node.
//
// The CI pools are mostly spot. When EC2 reclaims a node, the eviction and the
// garbage collection of its pods both mark the pod DisruptionTarget. With
// backoffLimit 0 and no policy, that one lost node failed the whole build, and
// the caller waited out its deadline for an image that was never coming. A build
// that fails on its own is still one attempt.
func lostNodeRetries() map[string]any {
	return map[string]any{"rules": []any{map[string]any{
		"action":          "Ignore",
		"onPodConditions": []any{map[string]any{"type": "DisruptionTarget", "status": "True"}},
	}}}
}

// podSpec reaches the pod template's spec inside a Job object.
func podSpec(job map[string]any) map[string]any {
	return job["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
}

// ciPool is the node label that defines the CI pool. Every build pod requires it
// with the value "true", so a build runs on KVM-qualified nodes only.
const ciPool = microVMNodeLabel

// placeBuild sets where a build pod may run, and is the only code that does:
// every Job the build door creates (buildJobSpec, artifactJobSpec) passes its pod
// spec through here.
//
// The node selector REQUIRES the KVM pool (hanzo.ai/kvm=true).
//
// arch adds kubernetes.io/arch, so the builder runs on a node of the architecture
// it builds for and its compiler is the machine's own.
//
// The toleration admits dedicated=ci-runner.
//
// And never on a node under disk pressure (k8s.AvoidPressure): a build writes its
// layers to the node's disk.
func placeBuild(pod map[string]any, arch string) {
	pod["runtimeClassName"] = microVMRuntime
	pod["enableServiceLinks"] = false
	pod["hostNetwork"] = false
	pod["hostPID"] = false
	pod["hostIPC"] = false
	selector := map[string]any{microVMNodeLabel: "true"}
	if arch != "" {
		selector["kubernetes.io/arch"] = arch
	}
	pod["nodeSelector"] = selector
	pod["tolerations"] = []any{
		map[string]any{"key": "dedicated", "operator": "Equal", "value": "ci-runner", "effect": "NoSchedule"},
	}
	k8s.AvoidPressure(pod)
}

// launchDirectBuild launches a privileged native OCI build Job (`runner oci-push`).
// It takes explicit (repo, ref, image, dockerfile) rather than a tenant Application,
// validates them at this single choke point (validateBuildInputs), and launches
// the build Job with the caller's forced output image. buildID is the idempotency
// key: a retry of the same build collides on the Job name (409) rather than
// spawning a duplicate.
//
// `org` is WHO THE BUILD IS CHARGED TO, and it is a parameter because the
// concurrency ceiling is per-org: the Job carries hanzo.ai/org=<org> and the line
// reads it, so one org's builds can only ever exhaust its own share. Every caller passes the org its credential names — /v1/build, the
// plane's PlatformBuild and a tenant deploy alike — because no build is org-less:
// a constant here puts every org's builds in one pool, and one org's release
// train then holds the ceiling against all the others.
//
// `tags` are more tags of image's repository (imageTags), validated here with the
// rest. A single-platform build writes them from its one Job; a fan-out writes
// them from the index Job, which the reconciler launches from the stored build.
//
// `l` is whose build it is (laneOf), decided by the caller that authorized it. A
// customer build is one platform at one ref, and asking for more is refused: its
// solve pushes nothing, so it has no export to write extra tags from, and a
// fan-out's index Job reads the halves through the dockerfile frontend with the
// push credential in its own container, where a customer image's ONBUILD
// triggers would run.
func (k *k8sClient) launchDirectBuild(ctx context.Context, l lane, org, member, repoURL, ref, image, dockerfile, target, dir, buildID string, args map[string]string, platforms []string, tags ...string) (string, error) {
	return k.launchCheckedBuild(ctx, l, org, member, repoURL, ref, image, dockerfile, target, dir, buildID, nil, args, platforms, tags...)
}

// launchCheckedBuild is launchDirectBuild handing the solve checkout, the one
// credential a customer's build of a private GitHub repository needs to clone
// it (checkout.go). nil is launchDirectBuild. It is refused on the estate lane,
// whose GitHub credential is the standing one githubRead admits, and for any
// context but the repository it was minted for.
func (k *k8sClient) launchCheckedBuild(ctx context.Context, l lane, org, member, repoURL, ref, image, dockerfile, target, dir, buildID string, checkout *gitCheckout, args map[string]string, platforms []string, tags ...string) (string, error) {
	return k.launchTieredBuild(ctx, l, defaultTierForLane(l), org, member, repoURL, ref, image, dockerfile, target, dir, buildID, checkout, args, platforms, tags...)
}

func defaultTierForLane(l lane) buildTier {
	if l == estate {
		return tierEstate
	}
	return tierPaid
}

func (k *k8sClient) launchTieredBuild(ctx context.Context, l lane, tier buildTier, org, member, repoURL, ref, image, dockerfile, target, dir, buildID string, checkout *gitCheckout, args map[string]string, platforms []string, tags ...string) (string, error) {
	if strings.TrimSpace(org) == "" {
		return "", fmt.Errorf("a build must be attributed to an org")
	}
	if err := k.ready(); err != nil {
		return "", err
	}
	if strings.TrimSpace(ref) == "" {
		ref = "main"
	}
	cleanURL, cleanDockerfile, cleanRef, cleanImage, err := validateBuildInputs(repoURL, dockerfile, ref, image)
	if err != nil {
		return "", fmt.Errorf("invalid build input: %w", err)
	}
	l, cleanRef = ownLane(ctx, l, org, cleanURL, cleanRef)
	if target, err = validateTarget(target); err != nil {
		return "", fmt.Errorf("invalid build input: %w", err)
	}
	if dir, err = validateContextDir(dir); err != nil {
		return "", fmt.Errorf("invalid build input: %w", err)
	}
	// Both are dockerfile frontend options. The pack frontend reads neither, so
	// naming either without a Dockerfile is refused instead of ignored.
	if cleanDockerfile == "" && (target != "" || dir != "") {
		return "", fmt.Errorf("invalid build input: dockerTarget and context select within a Dockerfile build; name the dockerfile")
	}
	image = cleanImage
	if tags, err = imageTags(image, tags); err != nil {
		return "", fmt.Errorf("invalid build input: %w", err)
	}
	if l != estate && (len(platforms) > 1 || len(tags) > 0) {
		return "", fmt.Errorf("invalid build input: a customer build publishes one platform at one tag")
	}
	if checkout != nil && !checkout.clones(cleanURL) {
		return "", fmt.Errorf("a checkout credential is only for the repository it was minted for")
	}
	ghStanding := l == estate && githubRead(ctx, org, cleanURL, cleanRef)
	if checkout != nil && l == estate && (ghStanding || !repoOwnerInOrg(cleanURL, org)) {
		return "", fmt.Errorf("a checkout credential on the estate lane is only for an org-owned repository without a standing credential")
	}
	if err := k.admitBuildForTier(ctx, org, tier); err != nil {
		return "", err
	}
	// The build's credentials are decided here, once, and passed down to every Job
	// the build launches: Hanzo Factory's by whose build it is and what it clones
	// (solveSecrets), the GitHub read credential by the org, the repo AND the ref
	// (githubRead). Deciding them once at the choke point keeps a fan-out's two
	// Jobs from disagreeing, and the index Job — which executes nothing — is
	// handed none of them.
	buildCtx := strings.TrimSuffix(cleanURL, ".git") + ".git#" + cleanRef
	secrets := solveSecrets(l, buildCtx, ghStanding)

	if l != estate && k.sandbox != nil {
		command, err := buildFrontendCmdArgs(l, buildCtx, cleanDockerfile, target, dir, image, image, cleanRef, args, platforms, tags...)
		if err != nil {
			return "", fmt.Errorf("invalid build input: %w", err)
		}
		return k.sandbox.Launch(ctx, sandboxBuildRequest{
			BuildID: buildID,
			Org:     org,
			Tier:    tier,
			Image:   image,
			Argv:    anySliceToStrings(command),
		})
	}

	// ONE PLATFORM, ONE JOB — the shape every build has had, now saying out loud
	// which architecture it is for.
	if len(platforms) < 2 {
		arch := defaultArch
		if len(platforms) == 1 {
			arch = nativeArch[platforms[0]]
		}
		return k.launchBuild(ctx, l, tier, org, member, buildID, "", image, image, buildCtx, cleanDockerfile, target, dir, cleanRef, args, platforms, arch, secrets, checkout, tags...)
	}

	for _, p := range platforms {
		arch := nativeArch[p]
		if _, err := k.launchBuild(ctx, l, tier, org, member, buildID, arch, image, archTag(image, arch), buildCtx, cleanDockerfile, target, dir, cleanRef, args, []string{p}, arch, secrets, checkout); err != nil {
			return "", err
		}
	}
	return buildJobName(buildID, indexJobSuffix), nil
}

// launchBuild creates one native hanzo-vm OCI build Job: the exec-form argv, the
// push credential its image implies, and a node of the architecture it targets.
func (k *k8sClient) launchBuild(ctx context.Context, l lane, tier buildTier, org, member, buildID, nameSuffix, image, push, buildCtx, dockerfile, target, dir, revision string, args map[string]string, platforms []string, arch string, secrets []solveSecret, checkout *gitCheckout, tags ...string) (string, error) {
	jobName := buildJobName(buildID, nameSuffix)
	if checkout != nil {
		secrets = append(slices.Clone(secrets), checkoutSecret(jobName))
	}
	command, err := buildFrontendCmdArgs(l, buildCtx, dockerfile, target, dir, image, push, revision, args, platforms, tags...)
	if err != nil {
		return "", fmt.Errorf("invalid build input: %w", err)
	}
	pushSecret, err := buildPushSecret(push)
	if err != nil {
		return "", err
	}
	if err := k.bindIdentity(ctx, secrets, push); err != nil {
		return "", err
	}
	job := k.buildJobSpec(l, jobName, buildID, org, "runner", pushSecret, push, command, arch, secrets)
	applyBuildTierBounds(job, tier)
	if nameSuffix != "" {
		_ = unstructured.SetNestedField(job.Object, int64(2*buildDeadline/time.Second), "spec", "ttlSecondsAfterFinished")
	}
	if member != "" {
		labels := job.GetLabels()
		labels[memberLabel] = "true"
		job.SetLabels(labels)
	}
	created, err := k.createBuildJob(ctx, job)
	if err != nil {
		return "", err
	}
	if checkout != nil {
		if err := k.writeCheckout(ctx, created, checkout); err != nil {
			policy := metav1.DeletePropagationBackground
			_ = k.dyn.Resource(jobsGVR).Namespace(k.buildNS).Delete(context.WithoutCancel(ctx), jobName,
				metav1.DeleteOptions{PropagationPolicy: &policy})
			return "", err
		}
	}
	return jobName, nil
}

// launchIndexBuild publishes `image` as a multi-arch OCI Image Index over the
// per-architecture manifests the fan-out pushed.
func (k *k8sClient) launchIndexBuild(ctx context.Context, org, image, buildID string, platforms []string, tags ...string) (string, error) {
	if err := k.ready(); err != nil {
		return "", err
	}
	image, err := validateImageRef(image)
	if err != nil {
		return "", fmt.Errorf("invalid build input: %w", err)
	}
	if tags, err = imageTags(image, tags); err != nil {
		return "", fmt.Errorf("invalid build input: %w", err)
	}
	pushSecret, err := buildPushSecret(image)
	if err != nil {
		return "", err
	}
	if err := k.bindIdentity(ctx, nil, image); err != nil {
		return "", err
	}
	jobName := buildJobName(buildID, indexJobSuffix)
	job := k.buildJobSpec(estate, jobName, buildID, org, "runner", pushSecret, image, indexCmd(image, platforms, tags...), "", nil)
	if _, err := k.createBuildJob(ctx, job); err != nil {
		return "", err
	}
	return jobName, nil
}

// indexJobSuffix names the Job that joins a fan-out.
const indexJobSuffix = "index"

// indexCmd constructs the pure exec-form `runner oci-push --index` argv (zero shell).
func indexCmd(image string, platforms []string, tags ...string) []any {
	cmd := []any{runnerBinPath, "oci-push", "--index", "--image", image}
	if len(platforms) > 0 {
		cmd = append(cmd, "--platform", strings.Join(platforms, ","))
	}
	for _, p := range platforms {
		if arch := nativeArch[p]; arch != "" {
			cmd = append(cmd, "--index-from", archTag(image, arch))
		}
	}
	for _, t := range tags {
		cmd = append(cmd, "--tag", tagRef(image, t))
	}
	return cmd
}

// buildJobName is the ONE name a build's Jobs are known by: derived from the build
// id, so a retry of one build collides rather than duplicating, and suffixed by
// what the Job is for when a build has more than one.
func buildJobName(buildID, suffix string) string {
	name := "pf-runner-" + jobIDSuffix(buildID)
	if suffix != "" {
		name += "-" + suffix
	}
	return truncate(name, 63)
}

// tenantBuildJobName is a tenant build's Job name: the org and the app, cut to leave room for
// the build's own id, which comes last because it is what makes the name unique. Cutting the
// whole name at 63 dropped the id from an org with a long name (every wallet org's is 49
// characters), so two apps whose slugs share a prefix, or two builds of one app, named the same
// Job and the second deploy failed with "already exists".
func tenantBuildJobName(org, slug, buildID string) string {
	id := jobIDSuffix(buildID)
	return truncate("pf-build-"+namespace.Sanitize(org)+"-"+slug, 63-1-len(id)) + "-" + id
}

// archTag is where one half of a fan-out publishes: the requested tag plus the
// architecture that built it. Each is a real image a caller can pull on its own,
// and the index is composed from them by name.
func archTag(image, arch string) string {
	repo, tag := splitImageRef(image)
	return repo + ":" + tag + "-" + arch
}

// suffix prefixes a non-empty discriminator with a dash, so an absent one leaves
// the name it qualifies exactly as it was.
func suffix(s string) string {
	if s == "" {
		return ""
	}
	return "-" + s
}

// defaultArch is where a build that names no platform runs — unchanged behaviour
// for every caller that does not use the field.
const defaultArch = "amd64"

// reclaimSpentRunner deletes the runner Job named for Hanzo Factory job when that Job
// has FINISHED, and answers whether it did.
//
// A runner is ephemeral and takes whatever task Hanzo Factory hands it, so the Job
// named for one Factory job routinely runs another repo's — and exits. Hanzo Factory
// then still holds the job queued while a finished Job sits under its name, and
// [launch] answers AlreadyExists for it. Read as "the job has its runner" that is
// a deadlock: nothing relaunches until the Job's TTL expires ten minutes later,
// and a release waits that long for no reason. Measured twice in one evening on
// hanzo-inc/cloud, both times on the gate of a release that was otherwise ready.
//
// It deletes only the Job it read DONE, by uid, so a runner that is genuinely
// working — that one, or one a launch made under the name since — is never taken
// out from under its task, and the next tick launches a fresh one. Its
// registration Secret goes with it (runnerSecret's owner reference).
func (k *k8sClient) reclaimSpentRunner(ctx context.Context, ns, name string) (bool, error) {
	if err := k.ready(); err != nil {
		return false, err
	}
	job, err := k.dyn.Resource(jobsGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return false, err
	}
	if !jobFinished(job) {
		return false, nil
	}
	if err := deleteJob(ctx, k, ns, name, job.GetUID()); err != nil {
		if apierrors.IsConflict(err) {
			return false, nil
		}
		return false, err
	}
	_ = cleanupRunnerSecret(ctx, k, ns, job)
	return true, nil
}

// jobOutcome classifies a fetched batch/v1 Job: done reports completion
// (succeeded OR failed); succeeded distinguishes which. It is the ONE place that
// reads Job terminal state, shared by jobFinished (the concurrent-build cap) and
// jobResult (the build reconciler) so both agree on when a build is over.
func jobOutcome(job *unstructured.Unstructured) (done, succeeded bool) {
	if n, ok := nestedInt(mustStatus(job), "succeeded"); ok && n > 0 {
		return true, true
	}
	if n, ok := nestedInt(mustStatus(job), "failed"); ok && n > 0 {
		return true, false
	}
	conds, _, _ := unstructured.NestedSlice(job.Object, "status", "conditions")
	for _, c := range conds {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		t, _ := cm["type"].(string)
		st, _ := cm["status"].(string)
		if st != "True" {
			continue
		}
		if t == "Complete" {
			return true, true
		}
		if t == "Failed" {
			return true, false
		}
	}
	return false, false
}

// jobFinished reports whether a batch/v1 Job has completed (succeeded or failed),
// so it no longer counts toward the per-org concurrent-build cap.
func jobFinished(job *unstructured.Unstructured) bool {
	done, _ := jobOutcome(job)
	return done
}

// releaseOverdue deletes each of b's unfinished Jobs that nothing else will end,
// and every pod labelled with one of b's Jobs that the Job does not control, and
// reports how many objects it deleted. The reconciler calls it once it has
// recorded the build failed, so a Job left behind holds its org's place and its
// share of the build quota for a build nobody is waiting on.
//
//   - A Job whose pod never reached a node never finishes. It did no work.
//   - A running Job with no activeDeadlineSeconds, or past it, ends only when its
//     work does, and a build blocked on a slow fetch never does.
//   - A pod its Job does not control (orphaned by a delete that did not cascade,
//     or given another owner) is ended by nothing: the Job's deadline and a
//     Background delete reach only the pods it controls.
//
// A running Job inside its own activeDeadlineSeconds is left alone: the Job
// controller ends it at that deadline, and slow is not stuck.
func (k *k8sClient) releaseOverdue(ctx context.Context, b Build) (int, error) {
	if err := k.ready(); err != nil {
		return 0, err
	}
	names := []string{b.JobName}
	if len(b.Platforms) > 1 {
		for _, p := range b.Platforms {
			names = append(names, buildJobName(b.ID, nativeArch[p]))
		}
	}
	jobs := k.dyn.Resource(jobsGVR).Namespace(k.buildNS)
	pods := k.dyn.Resource(k8s.Pods).Namespace(k.buildNS)
	policy := metav1.DeletePropagationBackground
	released := 0
	for _, name := range names {
		if name == "" {
			continue
		}
		job, err := jobs.Get(ctx, name, metav1.GetOptions{})
		gone := apierrors.IsNotFound(err)
		if err != nil && !gone {
			return released, err
		}
		list, err := pods.List(ctx, metav1.ListOptions{LabelSelector: jobNameLabel + "=" + name})
		if err != nil {
			return released, err
		}
		onNode := false
		for i := range list.Items {
			p := &list.Items[i]
			if !gone && controls(job.GetUID(), p) {
				node, _, _ := unstructured.NestedString(p.Object, "spec", "nodeName")
				onNode = onNode || node != ""
				continue
			}
			if err := pods.Delete(ctx, p.GetName(), metav1.DeleteOptions{PropagationPolicy: &policy}); err != nil && !apierrors.IsNotFound(err) {
				return released, err
			}
			released++
		}
		if gone || jobFinished(job) || (onNode && withinOwnDeadline(job, time.Now())) {
			continue
		}
		if err := jobs.Delete(ctx, name, metav1.DeleteOptions{PropagationPolicy: &policy}); err != nil && !apierrors.IsNotFound(err) {
			return released, err
		}
		released++
	}
	return released, nil
}

// jobNameLabel is the label the Job controller puts on every pod it makes, its
// Job's name (pkg/controller/job; batch.kubernetes.io/job-name from 1.27).
const jobNameLabel = "batch.kubernetes.io/job-name"

// controls reports whether the Job with uid is p's controller. A pod's Job is
// its controller reference, never its label: a label survives the Job.
func controls(uid k8stypes.UID, p *unstructured.Unstructured) bool {
	ref := metav1.GetControllerOfNoCopy(p)
	return uid != "" && ref != nil && ref.UID == uid
}

// releaseStrays deletes every pod in the build namespace labelled with a Job's
// name that the Job does not control, and reports how many it deleted. Such a
// pod outlived its Job (a delete that orphaned it), or its Job is another object
// of the same name, or it has another controller or none. Nothing else ends it:
// a Job's deadline, its TTL and a Background delete reach only the pods it
// controls, and releaseOverdue only the builds the reconciler gives up on. The
// reconciler runs this every tick, so a stray goes however its build ended,
// whether cloud saw it end or not.
//
// Pods are read before Jobs. A pod is made after its Job, so a build that starts
// between the two reads has its Job in the second, and its pod is never taken for
// a stray.
func (k *k8sClient) releaseStrays(ctx context.Context) (int, error) {
	if err := k.ready(); err != nil {
		return 0, err
	}
	pods := k.dyn.Resource(k8s.Pods).Namespace(k.buildNS)
	list, err := pods.List(ctx, metav1.ListOptions{LabelSelector: jobNameLabel})
	if err != nil || len(list.Items) == 0 {
		return 0, err
	}
	jobs, err := k.dyn.Resource(jobsGVR).Namespace(k.buildNS).List(ctx, metav1.ListOptions{})
	if err != nil {
		return 0, err
	}
	uid := make(map[string]k8stypes.UID, len(jobs.Items))
	for _, j := range jobs.Items {
		uid[j.GetName()] = j.GetUID()
	}
	policy := metav1.DeletePropagationBackground
	released := 0
	for i := range list.Items {
		p := &list.Items[i]
		if p.GetDeletionTimestamp() != nil || controls(uid[p.GetLabels()[jobNameLabel]], p) {
			continue
		}
		if err := pods.Delete(ctx, p.GetName(), metav1.DeleteOptions{PropagationPolicy: &policy}); err != nil && !apierrors.IsNotFound(err) {
			return released, err
		}
		released++
	}
	return released, nil
}

// withinOwnDeadline reports whether a Job carries activeDeadlineSeconds and has
// not yet run past it, counted from status.startTime as the Job controller counts.
func withinOwnDeadline(job *unstructured.Unstructured, now time.Time) bool {
	limit, ok, _ := unstructured.NestedInt64(job.Object, "spec", "activeDeadlineSeconds")
	if !ok || limit <= 0 {
		return false
	}
	raw, _, _ := unstructured.NestedString(job.Object, "status", "startTime")
	started, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return true // not started by the Job controller's clock yet
	}
	return now.Before(started.Add(time.Duration(limit) * time.Second))
}

// releasePods deletes the pods of the named build Jobs and leaves the Jobs: a
// finished pod holds its workspace volume on its node's disk until it is deleted,
// and the Job keeps the result the reconciler reads.
func (k *k8sClient) releasePods(ctx context.Context, jobs ...string) error {
	if len(jobs) == 0 {
		return nil
	}
	if err := k.ready(); err != nil {
		return err
	}
	pods := k.dyn.Resource(k8s.Pods).Namespace(k.buildNS)
	policy := metav1.DeletePropagationBackground
	for _, name := range jobs {
		list, err := pods.List(ctx, metav1.ListOptions{LabelSelector: jobNameLabel + "=" + name})
		if err != nil {
			return err
		}
		for _, p := range list.Items {
			if err := pods.Delete(ctx, p.GetName(), metav1.DeleteOptions{PropagationPolicy: &policy}); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
	}
	return nil
}

// jobResult fetches a build Job and classifies it for the reconciler. A NotFound
// (e.g. the Job's TTL elapsed) propagates as an error so the caller can decide
// whether the deployment is merely old or truly orphaned.
func (k *k8sClient) jobResult(ctx context.Context, jobName string) (done, succeeded bool, err error) {
	if k != nil && k.sandbox != nil && isSandboxBuild(jobName) {
		return k.sandbox.Result(ctx, jobName)
	}
	if rErr := k.ready(); rErr != nil {
		return false, false, rErr
	}
	obj, gErr := k.dyn.Resource(jobsGVR).Namespace(k.buildNS).Get(ctx, jobName, metav1.GetOptions{})
	if gErr != nil {
		return false, false, gErr
	}
	done, succeeded = jobOutcome(obj)
	return done, succeeded, nil
}

// mustStatus returns the Job's status map (or nil), a small helper for jobFinished.
func mustStatus(job *unstructured.Unstructured) map[string]any {
	s, _, _ := unstructured.NestedMap(job.Object, "status")
	return s
}

// ── pure helpers ─────────────────────────────────────────────────────────────
//
// The org→slug normalizer is NOT here: cloud has exactly ONE, the injective
// namespace.Sanitize (see tenantNamespace / buildImageRef). A second,
// lossy copy previously lived here and was the CRIT-2 collision — deleted.

func splitImageRef(ref string) (repo, tag string) {
	if at := strings.LastIndex(ref, "@"); at >= 0 {
		return ref[:at], ref[at+1:]
	}
	slash := strings.LastIndex(ref, "/")
	colon := strings.LastIndex(ref, ":")
	if colon > slash {
		return ref[:colon], ref[colon+1:]
	}
	return ref, "latest"
}

func healthFromStatus(status map[string]any) string {
	if status == nil {
		return ""
	}
	desired, hasDesired := nestedInt(status, "replicas")
	ready, _ := nestedInt(status, "readyReplicas")
	if !hasDesired {
		if avail, ok := nestedInt(status, "availableReplicas"); ok {
			if avail > 0 {
				return "green"
			}
			return "red"
		}
		return ""
	}
	if desired == 0 {
		return "yellow"
	}
	if ready >= desired {
		return "green"
	}
	if ready > 0 {
		return "yellow"
	}
	return "red"
}

func nestedInt(m map[string]any, key string) (int, bool) {
	if m == nil {
		return 0, false
	}
	switch v := m[key].(type) {
	case int64:
		return int(v), true
	case int:
		return v, true
	case float64:
		return int(v), true
	default:
		return 0, false
	}
}

// renderEnv builds the operator Service CR `spec.env` for an app. A plain env var
// renders as `{name, value}`; a secret:true var renders as a Kubernetes
// `valueFrom.secretKeyRef` → the operator-materialized Secret `secretName`, key =
// the env key (secrets.go). The secret's PLAINTEXT is NEVER rendered here — the
// value lived only in KMS and reaches the pod via the k8s Secret. `optional:true`
// so the pod boots even before the KMSSecret sync lands (the env var is simply
// absent until the operator materializes the Secret) — honest degradation, never a
// crash-loop. A secret var must carry ONLY valueFrom (never a `value`), which the
// hanzo operator asserts before rendering the container env.
func renderEnv(secretName, envJSON string) []any {
	kvs := parseEnv(envJSON)
	out := make([]any, 0, len(kvs))
	for _, kv := range kvs {
		if kv.Secret {
			out = append(out, map[string]any{
				"name": kv.Key,
				"valueFrom": map[string]any{
					"secretKeyRef": map[string]any{
						"name":     secretName,
						"key":      kv.Key,
						"optional": true,
					},
				},
			})
			continue
		}
		out = append(out, map[string]any{"name": kv.Key, "value": kv.Value})
	}
	return out
}

// activeHosts is the app's ACTIVE ingress host set, decoded from the record. It
// is named for what it returns rather than for the column it reads, so the type
// that answers the domains route can be called domainList without the two
// colliding.
func activeHosts(domainsJSON string) []string {
	var hosts []string
	if domainsJSON == "" {
		return nil
	}
	_ = json.Unmarshal([]byte(domainsJSON), &hosts)
	return hosts
}

func toAnySlice(in []string) []any {
	out := make([]any, len(in))
	for i, s := range in {
		out[i] = s
	}
	return out
}

func max1(n int) int {
	if n < 1 {
		return 1
	}
	return n
}

func portOr(p int) int {
	if p <= 0 || p > 65535 {
		return 8080
	}
	return p
}

// jobIDSuffix derives a DNS-1123-safe, ≤12-char suffix from a build ID for a
// deterministic Job name. Strips the "bld_" prefix and any non-label chars.
func jobIDSuffix(buildID string) string {
	s := strings.ToLower(strings.TrimPrefix(buildID, "bld_"))
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if out == "" {
		out = "build"
	}
	if len(out) > 12 {
		out = out[:12]
	}
	return out
}

// truncate caps a DNS-1123 name at n chars, trimming a trailing '-'.
func truncate(s string, n int) string {
	return strings.TrimRight(text.Cut(s, n), "-")
}
