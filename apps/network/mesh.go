package network

// mesh.go — HIP-1473 Universal Publish Policy, Mesh Node Pool, Health-Aware
// Placement, Automatic Failover Reconciliation, and Real Capacity Metering.
//
// Composes directly onto apps/network's /v1/network surface without introducing
// a separate orchestrator or duplicate subsystem. Node heartbeats accept the
// same metadata shape apps/node sessions report (displayName, platform, version)
// alongside failure domain, execution classes, storage, availability, and trust
// tier.
//
// Security (HIP-0527 §2):
//   - Every operation scopes strictly to principal.Acting(ctx) — never an org
//     from a request body or query parameter.
//   - Mutations require orgAdmin(ctx) (cloud.Who(ctx).OrgAdmin, which covers
//     organization owners/admins and audited /v1/iam/assume support sessions).
//   - Bare superAdmin(ctx) NEVER bypasses orgAdmin(ctx); an un-assumed
//     SuperAdmin targeting a customer organization is refused 403 on both reads
//     and writes.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"hanzo.ai/authz"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/ha/lease"
	"zap-proto.io/zip"
)

const (
	maxMeshNodeIDLen = 128
	maxMeshDomainLen = 128
	maxMeshNameLen   = 128
	maxMeshMetaLen   = 64
)

// MeshNodeRef addresses one registered mesh node by its path identifier.
type MeshNodeRef struct {
	// NodeID is the node's unique identifier within the caller's organization,
	// bound from the :nodeId path segment.
	NodeID string `json:"nodeId"`
}

// MeshNodeIn registers or heartbeats a node in the organization's mesh pool.
// The owning organization is always derived from the validated IAM principal
// and is never read from the request body.
type MeshNodeIn struct {
	// NodeID is the node's unique identifier within the organization, bound
	// from the :nodeId path segment.
	NodeID string `json:"nodeId"`
	// FailureDomain identifies the node's independent failure domain (zone,
	// host, ISP, or ASN, e.g. "us-west-1/asn-15169"). Required.
	FailureDomain string `json:"failureDomain"`
	// ExecutionClasses lists the runtime classes this node can host:
	// browser-wasm-webgpu, mobile, desktop, server, gpu, or trusted-enterprise.
	// At least one valid class is required.
	ExecutionClasses []string `json:"executionClasses"`
	// StorageGB is the available storage capacity contributed by the node, in
	// gigabytes (must be >= 0).
	StorageGB float64 `json:"storageGB"`
	// AvailableHoursPerDay is the node's expected daily uptime window in hours
	// (0 to 24).
	AvailableHoursPerDay float64 `json:"availableHoursPerDay"`
	// TrustTier classifies node ownership and isolation boundary: personal
	// (default for org admins), org, community (default and required for
	// non-admin hanzo org members), or cloud.
	TrustTier string `json:"trustTier,omitempty"`
	// WorkloadTier optionally classifies the node's workload eligibility tier:
	// oss-free, org, paid, or production. Non-admin hanzo org members are
	// restricted strictly to oss-free (default when omitted).
	WorkloadTier string `json:"workloadTier,omitempty"`
	// NodeRole optionally declares the node's operational role: compute, oss,
	// validator, or hanzod. Roles validator and hanzod are restricted strictly
	// to admin org owners.
	NodeRole string `json:"nodeRole,omitempty"`
	// Network optionally declares the target network: oss, mainnet, testnet, or
	// devnet (empty when unspecified). Production networks (mainnet, testnet,
	// devnet) are restricted strictly to admin org owners.
	Network string `json:"network,omitempty"`
	// Status is the node's reported health state: online (default), degraded,
	// or offline.
	Status string `json:"status,omitempty"`
	// DisplayName is an optional human-readable node name (composable with
	// apps/node sessions).
	DisplayName string `json:"displayName,omitempty"`
	// Platform is an optional OS/architecture identifier (e.g. "linux/amd64",
	// composable with apps/node sessions).
	Platform string `json:"platform,omitempty"`
	// Version is an optional node agent version string (composable with
	// apps/node sessions).
	Version string `json:"version,omitempty"`
	// FencingToken optionally presents the caller's monotonic fencing epoch;
	// when non-zero, any token below the node's high-water or eviction fence
	// is rejected fail-closed with 409 Conflict.
	FencingToken uint64 `json:"fencingToken,omitempty"`
}

// MeshNodeView is one node in the organization's mesh pool with both its
// reported state and live TTL-evaluated health.
type MeshNodeView struct {
	// NodeID is the node's unique identifier within the organization.
	NodeID string `json:"nodeId"`
	// Org is the validated organization owning this node registration.
	Org string `json:"org"`
	// OwnerSubject is the validated IAM subject that registered and owns this
	// node registration.
	OwnerSubject string `json:"ownerSubject,omitempty"`
	// FailureDomain is the node's failure domain (zone, host, ISP, or ASN).
	FailureDomain string `json:"failureDomain"`
	// ExecutionClasses lists the runtime classes this node serves.
	ExecutionClasses []string `json:"executionClasses"`
	// StorageGB is the node's reported available storage in gigabytes.
	StorageGB float64 `json:"storageGB"`
	// AvailableHoursPerDay is the node's reported daily availability in hours.
	AvailableHoursPerDay float64 `json:"availableHoursPerDay"`
	// TrustTier is the node's trust boundary: personal, org, community, or cloud.
	TrustTier string `json:"trustTier"`
	// WorkloadTier is the node's workload eligibility tier: oss-free, org, paid,
	// or production.
	WorkloadTier string `json:"workloadTier,omitempty"`
	// NodeRole is the node's operational role: compute, oss, validator, or hanzod.
	NodeRole string `json:"nodeRole,omitempty"`
	// Network is the node's target network: oss, mainnet, testnet, or devnet.
	Network string `json:"network,omitempty"`
	// Status is the node's live effective status after heartbeat TTL evaluation:
	// online, degraded, or offline.
	Status string `json:"status"`
	// ReportedStatus is the last status explicitly reported by the node.
	ReportedStatus string `json:"reportedStatus"`
	// Healthy is true when the node's live effective status is online.
	Healthy bool `json:"healthy"`
	// DisplayName is the optional human-readable node name.
	DisplayName string `json:"displayName,omitempty"`
	// Platform is the optional OS/architecture reported by the node.
	Platform string `json:"platform,omitempty"`
	// Version is the optional node agent version string.
	Version string `json:"version,omitempty"`
	// LastHeartbeatAt is the UTC RFC3339 timestamp of the most recent heartbeat.
	LastHeartbeatAt string `json:"lastHeartbeatAt"`
	// FencingToken is the highest monotonic fencing epoch observed for this node.
	FencingToken uint64 `json:"fencingToken,omitempty"`
}

// MeshNodeList is the GET /v1/network/mesh/nodes response envelope.
type MeshNodeList struct {
	// Nodes holds all mesh nodes registered in the caller's organization,
	// ordered by nodeId. Never null.
	Nodes []MeshNodeView `json:"nodes"`
}

// MeshCapacityBucket summarizes real online node capacity along one dimension.
type MeshCapacityBucket struct {
	// Key is the dimension value (execution class, trust tier, or failure domain).
	Key string `json:"key"`
	// OnlineNodes is the number of currently online nodes in this bucket.
	OnlineNodes int `json:"onlineNodes"`
	// TotalStorageGB is the sum of storageGB across online nodes in this bucket.
	TotalStorageGB float64 `json:"totalStorageGB"`
	// TotalAvailableHoursPerDay is the sum of availableHoursPerDay across online
	// nodes in this bucket.
	TotalAvailableHoursPerDay float64 `json:"totalAvailableHoursPerDay"`
}

// MeshCapacityView is the real measured mesh capacity summary across the
// organization's registered nodes (zero fabricated numbers).
type MeshCapacityView struct {
	// MeasuredAt is the UTC RFC3339 timestamp when capacity was measured.
	MeasuredAt string `json:"measuredAt"`
	// TotalNodes is the total number of registered mesh nodes in the org.
	TotalNodes int `json:"totalNodes"`
	// OnlineNodes is the count of nodes currently online within heartbeat TTL.
	OnlineNodes int `json:"onlineNodes"`
	// DegradedNodes is the count of nodes reporting degraded status within TTL.
	DegradedNodes int `json:"degradedNodes"`
	// OfflineNodes is the count of offline or heartbeat-expired nodes.
	OfflineNodes int `json:"offlineNodes"`
	// IndependentFailureDomains is the number of distinct failure domains with
	// at least one currently online node.
	IndependentFailureDomains int `json:"independentFailureDomains"`
	// TotalStorageGB is the aggregate storageGB across currently online nodes.
	TotalStorageGB float64 `json:"totalStorageGB"`
	// TotalAvailableHoursPerDay is the aggregate daily availability hours across
	// currently online nodes.
	TotalAvailableHoursPerDay float64 `json:"totalAvailableHoursPerDay"`
	// ByExecutionClass breaks down online capacity per execution class.
	ByExecutionClass []MeshCapacityBucket `json:"byExecutionClass"`
	// ByTrustTier breaks down online capacity per trust tier.
	ByTrustTier []MeshCapacityBucket `json:"byTrustTier"`
	// ByFailureDomain breaks down online capacity per failure domain.
	ByFailureDomain []MeshCapacityBucket `json:"byFailureDomain"`
}

// MeshAppRef addresses one published mesh application by its path name.
type MeshAppRef struct {
	// App is the DNS-label application name bound from the :app path segment.
	App string `json:"app"`
}

// MeshPublishIn is the PUT /v1/network/publish/:app request payload.
type MeshPublishIn struct {
	// App is the DNS-label application name bound from the :app path segment.
	App string `json:"app"`
	// Version is an optional semantic version or release tag for this manifest.
	Version string `json:"version,omitempty"`
	// ArtifactDigest is an optional content-addressed artifact digest (e.g.
	// sha256:...) pinned by this publish revision.
	ArtifactDigest string `json:"artifactDigest,omitempty"`
	// StorageGB is the minimum storage per replica required on eligible nodes,
	// in gigabytes.
	StorageGB float64 `json:"storageGB,omitempty"`
	// Policy is the HIP-1473 publish policy governing mode, replication,
	// execution classes, orthogonal permissions, and fail-closed data safety.
	Policy MeshPublishPolicy `json:"policy"`
	// FencingToken optionally presents the caller's monotonic fencing epoch;
	// any stale token below the app's current high-water epoch fails closed (409).
	FencingToken uint64 `json:"fencingToken,omitempty"`
	// ExpectedFencingToken optionally enforces an exact CAS precondition on
	// the app's current fencing epoch so concurrent contenders fail closed (409).
	ExpectedFencingToken *uint64 `json:"expectedFencingToken,omitempty"`
}

// MeshPlacement describes one active or degraded replica assignment on a node.
type MeshPlacement struct {
	// NodeID is the mesh node hosting this replica.
	NodeID string `json:"nodeId"`
	// FailureDomain is the failure domain of the hosting node.
	FailureDomain string `json:"failureDomain"`
	// ExecutionClass is the runtime execution class matched on this node.
	ExecutionClass string `json:"executionClass"`
	// TrustTier is the trust tier of the hosting node.
	TrustTier string `json:"trustTier"`
	// Status is the live replica state: active, degraded, offline,
	// heartbeat_expired, or node_deleted.
	Status string `json:"status"`
	// PlacedAt is the UTC RFC3339 timestamp when this replica was placed.
	PlacedAt string `json:"placedAt"`
	// UpdatedAt is the UTC RFC3339 timestamp of the most recent update.
	UpdatedAt string `json:"updatedAt"`
	// FencingToken is the monotonic fencing epoch certifying this placement.
	FencingToken uint64 `json:"fencingToken,omitempty"`
}

// MeshFailoverReceipt is a durable record of one replica eviction and
// replacement decision executed during failover reconciliation.
type MeshFailoverReceipt struct {
	// ID is the unique receipt identifier.
	ID string `json:"id"`
	// App is the published application name reconciled.
	App string `json:"app"`
	// EvictedNode is the unhealthy or ineligible node evicted from placement.
	EvictedNode string `json:"evictedNode"`
	// EvictedDomain is the failure domain of the evicted node.
	EvictedDomain string `json:"evictedDomain,omitempty"`
	// ReplacementNode is the healthy node promoted into placement, or empty if
	// no eligible replacement node was available.
	ReplacementNode string `json:"replacementNode,omitempty"`
	// FailureDomain is the independent failure domain of the replacement node.
	FailureDomain string `json:"failureDomain,omitempty"`
	// Reason states why failover occurred (e.g. node_offline, heartbeat_expired,
	// node_deleted, node_degraded, policy_mismatch, capacity_restored).
	Reason string `json:"reason"`
	// ReconciledAt is the UTC RFC3339Nano timestamp of reconciliation.
	ReconciledAt string `json:"reconciledAt"`
	// Status is the reconciliation outcome: replaced, unreplaced, or placed.
	Status string `json:"status"`
	// FencingToken is the strictly monotonic fencing epoch assigned to this failover.
	FencingToken uint64 `json:"fencingToken,omitempty"`
	// ReceiptID is the deterministic content-addressed identifier of the signed
	// ML-DSA-65 hanzo.receipt/v1 envelope attesting to this failover.
	ReceiptID string `json:"receiptId,omitempty"`
}

// MeshPublishSummary is one row in GET /v1/network/publish with live placement
// health computed against current node heartbeats.
type MeshPublishSummary struct {
	// App is the published application name.
	App string `json:"app"`
	// Revision is the monotonically increasing manifest revision number.
	Revision int64 `json:"revision"`
	// Version is the optional publisher-supplied version tag.
	Version string `json:"version,omitempty"`
	// ManifestDigest is the canonical SHA-256 digest of the stored manifest.
	ManifestDigest string `json:"manifestDigest"`
	// Mode is the HIP-1473 publish mode.
	Mode string `json:"mode"`
	// DesiredReplicas is the policy's replication.min target.
	DesiredReplicas int `json:"desiredReplicas"`
	// ActiveReplicas is the number of currently assigned replica placements.
	ActiveReplicas int `json:"activeReplicas"`
	// HealthyReplicas is the number of assigned replicas currently on online
	// eligible nodes within heartbeat TTL.
	HealthyReplicas int `json:"healthyReplicas"`
	// IndependentDomains is the count of distinct failure domains backed by
	// healthy replicas.
	IndependentDomains int `json:"independentDomains"`
	// Status is the live placement status: healthy, degraded, or
	// insufficient_capacity.
	Status string `json:"status"`
	// UpdatedAt is the UTC RFC3339 timestamp of the last manifest update.
	UpdatedAt string `json:"updatedAt"`
}

// MeshPublishList is the GET /v1/network/publish response envelope.
type MeshPublishList struct {
	// Applications lists the organization's published mesh applications ordered
	// by app name. Never null.
	Applications []MeshPublishSummary `json:"applications"`
}

// MeshPublishView is the full inspection view returned by PUT and GET
// /v1/network/publish/:app.
type MeshPublishView struct {
	// App is the published application name.
	App string `json:"app"`
	// Org is the validated organization owning this publication.
	Org string `json:"org"`
	// Revision is the monotonically increasing manifest revision number.
	Revision int64 `json:"revision"`
	// FencingToken is the app's current high-water monotonic fencing epoch.
	FencingToken uint64 `json:"fencingToken,omitempty"`
	// ManifestDigest is the canonical SHA-256 digest of the normalized manifest.
	ManifestDigest string `json:"manifestDigest"`
	// Manifest is the normalized, validated HIP-1473 application manifest.
	Manifest MeshApplicationManifest `json:"manifest"`
	// Status is the live placement status: healthy, degraded, or
	// insufficient_capacity.
	Status string `json:"status"`
	// DesiredReplicas is the policy's replication.min target.
	DesiredReplicas int `json:"desiredReplicas"`
	// ActiveReplicas is the number of currently assigned replica placements.
	ActiveReplicas int `json:"activeReplicas"`
	// HealthyReplicas is the number of assigned replicas currently healthy.
	HealthyReplicas int `json:"healthyReplicas"`
	// IndependentDomains is the count of distinct failure domains hosting
	// healthy replicas.
	IndependentDomains int `json:"independentDomains"`
	// Placements lists the application's replica placements with live health.
	Placements []MeshPlacement `json:"placements"`
	// FailoverHistory lists durable failover receipts for this app, newest first.
	FailoverHistory []MeshFailoverReceipt `json:"failoverHistory"`
	// CreatedAt is the UTC RFC3339 timestamp when the app was first published.
	CreatedAt string `json:"createdAt"`
	// UpdatedAt is the UTC RFC3339 timestamp of the latest manifest revision.
	UpdatedAt string `json:"updatedAt"`
}

// MeshReconcileIn triggers failover reconciliation for a published application.
type MeshReconcileIn struct {
	// App is the DNS-label application name bound from the :app path segment.
	App string `json:"app"`
	// HeartbeatTTLSeconds optionally overrides the heartbeat freshness TTL in
	// seconds for this reconciliation run (0 uses the default 90s; max 86400s).
	HeartbeatTTLSeconds int `json:"heartbeatTtlSeconds,omitempty"`
	// FencingToken optionally presents the caller's monotonic fencing epoch;
	// any stale token below the app's current high-water epoch fails closed (409).
	FencingToken uint64 `json:"fencingToken,omitempty"`
	// ExpectedFencingToken optionally enforces an exact CAS precondition on
	// the app's current fencing epoch so concurrent failover contenders fail closed (409).
	ExpectedFencingToken *uint64 `json:"expectedFencingToken,omitempty"`
}

// MeshReconcileView is the POST /v1/network/publish/:app/reconcile response.
type MeshReconcileView struct {
	// App is the reconciled application name.
	App string `json:"app"`
	// Revision is the manifest revision reconciled.
	Revision int64 `json:"revision"`
	// FencingToken is the post-reconciliation high-water monotonic fencing epoch.
	FencingToken uint64 `json:"fencingToken,omitempty"`
	// Status is the post-reconciliation placement status: healthy, degraded, or
	// insufficient_capacity.
	Status string `json:"status"`
	// DesiredReplicas is the policy's replication.min target.
	DesiredReplicas int `json:"desiredReplicas"`
	// ActiveReplicas is the post-reconciliation active replica count.
	ActiveReplicas int `json:"activeReplicas"`
	// IndependentDomains is the count of distinct failure domains hosting
	// active replicas after reconciliation.
	IndependentDomains int `json:"independentDomains"`
	// Placements lists the active replica placements after reconciliation.
	Placements []MeshPlacement `json:"placements"`
	// Receipts lists the durable FailoverReceipts recorded by this reconciliation
	// pass (empty when all existing replicas were already healthy).
	Receipts []MeshFailoverReceipt `json:"receipts"`
	// ReconciledAt is the UTC RFC3339 timestamp when reconciliation completed.
	ReconciledAt string `json:"reconciledAt"`
}

// ---- Authorization & Store Helpers (HIP-0527 §2) ----

// meshOrgAdmin reports whether the validated caller holds org-admin authority
// in the acting organization (owner/admin role or audited /v1/iam/assume
// session). Per HIP-0527 §2, bare SuperAdmin (who.Admin) NEVER bypasses this.
func meshOrgAdmin(ctx context.Context) bool {
	return cloud.Who(ctx).OrgAdmin
}

// meshReadAccess enforces validated tenant scoping and HIP-0527 §2: an
// un-assumed SuperAdmin targeting a customer organization is refused 403 until
// entering an audited /v1/iam/assume session (which mints OrgAdmin=true).
func meshReadAccess(ctx context.Context) (string, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return "", err
	}
	if who := cloud.Who(ctx); who.Admin && !who.OrgAdmin && org != authz.AdminOrg {
		return "", zip.ErrForbidden("HIP-0527 §2: un-assumed SuperAdmin must enter /v1/iam/assume before reading tenant mesh state")
	}
	return org, nil
}

// meshWriteAccess enforces validated tenant scoping plus orgAdmin(ctx) per
// HIP-0527 §2: plain members and un-assumed SuperAdmins are refused 403.
func meshWriteAccess(ctx context.Context) (string, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return "", err
	}
	if !meshOrgAdmin(ctx) {
		return "", zip.ErrForbidden("organization admin authority (or audited /v1/iam/assume session) is required")
	}
	return org, nil
}

type meshForbiddenError struct {
	msg string
}

func (e meshForbiddenError) Error() string { return e.msg }

type meshNodeCaller struct {
	org           string
	subject       string
	adminOrgOwner bool // principal.SuperFrom(ctx) (owner == "admin") with valid tenant access
	orgAdmin      bool // cloud.Who(ctx).OrgAdmin
	hanzoMember   bool // validated non-admin member of the "hanzo" org
}

// meshNodeWriteAccess enforces production node & OSS/free-tier RBAC on
// PUT/DELETE /v1/network/mesh/nodes/:nodeId:
//   - Un-assumed SuperAdmins targeting a non-admin org are refused 403 (HIP-0527 §2).
//   - admin org owners (principal.SuperFrom acting in admin org or as orgAdmin)
//     have full authority including mainnet/testnet/devnet hanzod/validator nodes.
//   - Org admins may manage non-production-validator nodes in their own org.
//   - Validated non-admin members of the "hanzo" org may opt in and manage ONLY
//     their own OSS / free-tier community nodes (enforced downstream by subject
//     ownership and tier/role/network guards).
//   - Non-admin members of all other organizations are refused 403.
func meshNodeWriteAccess(ctx context.Context) (meshNodeCaller, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return meshNodeCaller{}, err
	}
	who := cloud.Who(ctx)
	isSuper := principal.SuperFrom(ctx)
	isOrgAdmin := meshOrgAdmin(ctx)
	if isSuper && !isOrgAdmin && org != authz.AdminOrg {
		return meshNodeCaller{}, zip.ErrForbidden("HIP-0527 §2: un-assumed SuperAdmin must enter /v1/iam/assume before managing tenant mesh nodes")
	}

	adminOrgOwner := isSuper && (isOrgAdmin || org == authz.AdminOrg)
	if !adminOrgOwner && !isOrgAdmin && org != HanzoOrg {
		return meshNodeCaller{}, zip.ErrForbidden("organization admin authority (or audited /v1/iam/assume session) is required")
	}

	sub, stable := principal.SubjectFrom(ctx)
	sub = strings.TrimSpace(sub)
	hanzoMember := !adminOrgOwner && !isOrgAdmin && org == HanzoOrg
	if hanzoMember {
		if !stable || sub == "" {
			return meshNodeCaller{}, zip.ErrForbidden("a validated IAM subject is required to manage an OSS community node")
		}
	} else if sub == "" {
		sub = strings.TrimSpace(who.User)
	}

	return meshNodeCaller{
		org:           org,
		subject:       sub,
		adminOrgOwner: adminOrgOwner,
		orgAdmin:      isOrgAdmin,
		hanzoMember:   hanzoMember,
	}, nil
}

func (o ops) meshNow() time.Time {
	if o.s.State.now != nil {
		return o.s.State.now().UTC()
	}
	return time.Now().UTC()
}

func (o ops) meshFencingAuth() *MeshFencingAuthority {
	if o.s.State.meshInitMu != nil {
		o.s.State.meshInitMu.Lock()
		defer o.s.State.meshInitMu.Unlock()
	}
	if o.s.State.meshFencing == nil {
		o.s.State.meshFencing = NewMeshFencingAuthority(nil, "network-mesh", o.meshNow)
	}
	return o.s.State.meshFencing
}

func (o ops) meshReceiptSigner() (*MeshReceiptSigner, error) {
	if o.s.State.meshInitMu != nil {
		o.s.State.meshInitMu.Lock()
		defer o.s.State.meshInitMu.Unlock()
	}
	if o.s.State.meshReceipts == nil {
		sg, err := NewMeshReceiptSignerFromEnv()
		if err != nil {
			return nil, err
		}
		o.s.State.meshReceipts = sg
	}
	return o.s.State.meshReceipts, nil
}

func meshErrToZip(err error, notFoundMsg, unavailableMsg string) error {
	var ferr meshForbiddenError
	if errors.As(err, &ferr) {
		return zip.ErrForbidden(ferr.msg)
	}
	switch {
	case errors.Is(err, errMeshNotFound):
		return zip.ErrNotFound(notFoundMsg)
	case errors.Is(err, ErrMeshOrgMismatch):
		return zip.ErrForbidden(err.Error())
	case errors.Is(err, ErrMeshStaleFencingToken), errors.Is(err, ErrMeshPlacementConflict):
		return zip.Errorf(http.StatusConflict, "%s", err.Error())
	case errors.Is(err, ErrMeshQuorumLost), errors.Is(err, lease.ErrQuorumLost),
		errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled),
		errors.Is(err, sql.ErrConnDone):
		return zip.Errorf(http.StatusServiceUnavailable, "mesh quorum or store unavailable")
	default:
		return zip.Errorf(http.StatusServiceUnavailable, "%s", unavailableMsg)
	}
}

func (o ops) openMesh(org string) (*meshStore, error) {
	if o.s.State.mesh == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "mesh store is not initialized")
	}
	ns, err := principal.OrgNamespace(org, "")
	if err != nil {
		return nil, zip.ErrBadRequest("invalid organization namespace")
	}
	st, err := o.s.State.mesh.For(ns)
	if err != nil {
		o.s.Log.Error("network: mesh store open failed", "org", org, "err", err)
		return nil, zip.Errorf(http.StatusServiceUnavailable, "mesh store unavailable")
	}
	sg, err := o.meshReceiptSigner()
	if err != nil {
		o.s.Log.Error("network: mesh receipt signer unavailable", "org", org, "err", err)
		return nil, zip.Errorf(http.StatusServiceUnavailable, "mesh receipt signer unavailable")
	}
	st.SetSigner(sg)
	return st, nil
}

func (o ops) shipMesh(org string) error {
	ns, err := principal.OrgNamespace(org, "")
	if err != nil {
		return zip.ErrBadRequest("invalid organization namespace")
	}
	acked, err := o.s.State.mesh.Sync(ns)
	if err != nil || !acked {
		if err != nil {
			o.s.Log.Warn("network: mesh store durable ship failed", "org", org, "err", err)
		}
		return zip.Errorf(http.StatusServiceUnavailable, "mesh store failover in progress; retry")
	}
	return nil
}

func validMeshNodeID(raw string) (string, error) {
	id := strings.TrimSpace(raw)
	if id == "" || len(id) > maxMeshNodeIDLen {
		return "", fmt.Errorf("nodeId must be 1-%d characters", maxMeshNodeIDLen)
	}
	for i, r := range id {
		alnum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		extra := i > 0 && (r == '-' || r == '_' || r == '.' || r == ':')
		if !alnum && !extra {
			return "", fmt.Errorf("nodeId must start with an alphanumeric character and contain only letters, digits, '.', '-', '_', or ':'")
		}
	}
	return id, nil
}

func toMeshNodeView(r meshNodeRow, now time.Time, ttl time.Duration) MeshNodeView {
	eff, _ := effectiveNodeStatus(r, now, ttl)
	classes := r.ExecutionClasses
	if classes == nil {
		classes = []string{}
	}
	return MeshNodeView{
		NodeID:               r.NodeID,
		Org:                  r.Org,
		OwnerSubject:         r.OwnerSubject,
		FailureDomain:        r.FailureDomain,
		ExecutionClasses:     classes,
		StorageGB:            r.StorageGB,
		AvailableHoursPerDay: r.AvailableHoursPerDay,
		TrustTier:            r.TrustTier,
		WorkloadTier:         r.WorkloadTier,
		NodeRole:             r.NodeRole,
		Network:              r.Network,
		Status:               eff,
		ReportedStatus:       r.Status,
		Healthy:              eff == NodeStatusOnline,
		DisplayName:          r.DisplayName,
		Platform:             r.Platform,
		Version:              r.Version,
		LastHeartbeatAt:      r.LastHeartbeatAt.UTC().Format(time.RFC3339),
		FencingToken:         r.FencingToken,
	}
}

func livePlacementsAndHealth(m MeshApplicationManifest, stored []meshPlacementRow, nodes []meshNodeRow, now time.Time, ttl time.Duration) (views []MeshPlacement, healthyCount int, healthyDomains int, status string) {
	byID := make(map[string]meshNodeRow, len(nodes))
	for _, n := range nodes {
		byID[n.NodeID] = n
	}
	views = make([]MeshPlacement, 0, len(stored))
	domains := map[string]struct{}{}
	for _, p := range stored {
		n, exists := byID[p.NodeID]
		_, reason := nodeEligibility(m, n, exists, now, ttl)
		liveState := ReplicaStateActive
		if reason != "" {
			switch reason {
			case ReplicaStateNodeDeleted:
				liveState = ReplicaStateNodeDeleted
			case ReplicaStateHeartbeatExpired:
				liveState = ReplicaStateHeartbeatExpired
			case "node_degraded":
				liveState = ReplicaStateDegraded
			default:
				liveState = ReplicaStateOffline
			}
		} else {
			healthyCount++
			if p.FailureDomain != "" {
				domains[p.FailureDomain] = struct{}{}
			}
		}
		views = append(views, MeshPlacement{
			NodeID:         p.NodeID,
			FailureDomain:  p.FailureDomain,
			ExecutionClass: p.ExecutionClass,
			TrustTier:      p.TrustTier,
			Status:         liveState,
			PlacedAt:       p.PlacedAt.UTC().Format(time.RFC3339),
			UpdatedAt:      p.UpdatedAt.UTC().Format(time.RFC3339),
			FencingToken:   p.FencingToken,
		})
	}
	healthyDomains = len(domains)
	status = placementHealthStatus(healthyCount, m.Policy.Replication.Min)
	return views, healthyCount, healthyDomains, status
}

func buildPublishView(mRow meshManifestRow, stored []meshPlacementRow, nodes []meshNodeRow, receipts []MeshFailoverReceipt, now time.Time, ttl time.Duration) *MeshPublishView {
	views, healthyCount, healthyDomains, status := livePlacementsAndHealth(mRow.Manifest, stored, nodes, now, ttl)
	if receipts == nil {
		receipts = []MeshFailoverReceipt{}
	}
	return &MeshPublishView{
		App:                mRow.App,
		Org:                mRow.Org,
		Revision:           mRow.Revision,
		FencingToken:       mRow.FencingToken,
		ManifestDigest:     mRow.ManifestDigest,
		Manifest:           mRow.Manifest,
		Status:             status,
		DesiredReplicas:    mRow.Manifest.Policy.Replication.Min,
		ActiveReplicas:     len(views),
		HealthyReplicas:    healthyCount,
		IndependentDomains: healthyDomains,
		Placements:         views,
		FailoverHistory:    receipts,
		CreatedAt:          mRow.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt:          mRow.UpdatedAt.UTC().Format(time.RFC3339),
	}
}

// ---- Typed Operations ----

// upsertMeshNode registers or refreshes a node heartbeat in the organization's
// HIP-1473 mesh pool.
//
// Records the node's failure domain, supported execution classes, storage
// capacity, daily availability hours, trust tier, workload tier, operational
// role, target network, and health status, stamping the server's UTC heartbeat
// time, owning organization, and validated IAM owner subject. Enforces fail-closed
// RBAC: only admin org owners may register or update mainnet/testnet/devnet or
// validator/hanzod core nodes; validated non-admin hanzo org members may opt in
// and manage strictly their own community/oss-free nodes (excluding
// trusted-enterprise); non-hanzo orgs require organization admin authority
// (including audited /v1/iam/assume sessions per HIP-0527 §2).
//
// Example: {"nodeId": "node-us-west-1", "failureDomain": "us-west-1/asn-15169", "executionClasses": ["server", "desktop"], "storageGB": 200, "availableHoursPerDay": 24, "trustTier": "community", "status": "online"}
func (o ops) upsertMeshNode(ctx context.Context, in *MeshNodeIn) (*MeshNodeView, error) {
	caller, err := meshNodeWriteAccess(ctx)
	if err != nil {
		return nil, err
	}
	org := caller.org
	nodeID, err := validMeshNodeID(in.NodeID)
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}
	domain := strings.TrimSpace(in.FailureDomain)
	if domain == "" || len(domain) > maxMeshDomainLen {
		return nil, zip.ErrBadRequest(fmt.Sprintf("failureDomain must be 1-%d characters", maxMeshDomainLen))
	}
	if len(in.ExecutionClasses) == 0 {
		return nil, zip.ErrBadRequest("executionClasses must include at least one valid execution class")
	}
	classes, err := normalizeExecutionClasses(in.ExecutionClasses)
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}
	if math.IsNaN(in.StorageGB) || math.IsInf(in.StorageGB, 0) || in.StorageGB < 0 {
		return nil, zip.ErrBadRequest("storageGB must be a non-negative finite number")
	}
	if math.IsNaN(in.AvailableHoursPerDay) || math.IsInf(in.AvailableHoursPerDay, 0) || in.AvailableHoursPerDay < 0 || in.AvailableHoursPerDay > 24 {
		return nil, zip.ErrBadRequest("availableHoursPerDay must be between 0 and 24")
	}

	tier := strings.ToLower(strings.TrimSpace(in.TrustTier))
	if tier != "" && !validTrustTier(tier) {
		return nil, zip.ErrBadRequest("trustTier must be one of personal, org, community, cloud")
	}
	workloadTier := strings.ToLower(strings.TrimSpace(in.WorkloadTier))
	if !validWorkloadTier(workloadTier) {
		return nil, zip.ErrBadRequest("workloadTier must be one of oss-free, org, paid, production")
	}
	nodeRole := strings.ToLower(strings.TrimSpace(in.NodeRole))
	if !validNodeRole(nodeRole) {
		return nil, zip.ErrBadRequest("nodeRole must be one of compute, oss, validator, hanzod")
	}
	netName := strings.ToLower(strings.TrimSpace(in.Network))
	if !validMeshNetwork(netName) {
		return nil, zip.ErrBadRequest("network must be one of oss, mainnet, testnet, devnet")
	}

	// Policy 1: Production admin org owners ONLY for mainnet/testnet/devnet
	// hanzod / validator core nodes.
	if isProductionCoreNode(nodeRole, netName) && !caller.adminOrgOwner {
		return nil, zip.ErrForbidden("only admin org owners may register or manage mainnet, testnet, devnet, validator, or hanzod core nodes")
	}

	// Policy 2: Validated non-admin hanzo org members are strictly scoped to
	// OSS / free-tier community nodes (no cloud/org/personal trust tier, no
	// paid/production/org workload tier, no trusted-enterprise execution class).
	if caller.hanzoMember {
		if tier == "" {
			tier = TrustTierCommunity
		} else if tier != TrustTierCommunity {
			return nil, zip.ErrForbidden("hanzo org members may only register community trust-tier OSS nodes")
		}
		if workloadTier == "" {
			workloadTier = WorkloadTierOSSFree
		} else if workloadTier != WorkloadTierOSSFree {
			return nil, zip.ErrForbidden("hanzo org members may only register oss-free workload-tier nodes")
		}
		if slices.Contains(classes, ExecClassTrustedEnterprise) {
			return nil, zip.ErrForbidden("hanzo org members cannot claim trusted-enterprise execution class")
		}
	} else if tier == "" {
		tier = TrustTierPersonal
	}

	status := strings.ToLower(strings.TrimSpace(in.Status))
	if status == "" {
		status = NodeStatusOnline
	}
	if !validNodeStatus(status) {
		return nil, zip.ErrBadRequest("status must be one of online, degraded, offline")
	}
	displayName := strings.TrimSpace(in.DisplayName)
	if len(displayName) > maxMeshNameLen {
		return nil, zip.ErrBadRequest(fmt.Sprintf("displayName must be at most %d characters", maxMeshNameLen))
	}
	platform := strings.TrimSpace(in.Platform)
	if len(platform) > maxMeshMetaLen {
		return nil, zip.ErrBadRequest(fmt.Sprintf("platform must be at most %d characters", maxMeshMetaLen))
	}
	version := strings.TrimSpace(in.Version)
	if len(version) > maxMeshMetaLen {
		return nil, zip.ErrBadRequest(fmt.Sprintf("version must be at most %d characters", maxMeshMetaLen))
	}

	st, err := o.openMesh(org)
	if err != nil {
		return nil, err
	}
	now := o.meshNow()
	saved, err := st.UpsertNodeGuarded(ctx, meshNodeRow{
		NodeID:               nodeID,
		Org:                  org,
		OwnerSubject:         caller.subject,
		FailureDomain:        domain,
		ExecutionClasses:     classes,
		StorageGB:            in.StorageGB,
		AvailableHoursPerDay: in.AvailableHoursPerDay,
		TrustTier:            tier,
		WorkloadTier:         workloadTier,
		NodeRole:             nodeRole,
		Network:              netName,
		Status:               status,
		DisplayName:          displayName,
		Platform:             platform,
		Version:              version,
		FencingToken:         in.FencingToken,
		LastHeartbeatAt:      now,
		CreatedAt:            now,
		UpdatedAt:            now,
	}, func(existing *meshNodeRow) error {
		if existing == nil {
			return nil
		}
		if isProductionCoreNode(existing.NodeRole, existing.Network) && !caller.adminOrgOwner {
			return meshForbiddenError{msg: "only admin org owners may update mainnet, testnet, devnet, validator, or hanzod core nodes"}
		}
		if caller.hanzoMember {
			if existing.OwnerSubject == "" || existing.OwnerSubject != caller.subject {
				return meshForbiddenError{msg: "hanzo org members may only update their own registered nodes"}
			}
			if existing.TrustTier != TrustTierCommunity || (existing.WorkloadTier != "" && existing.WorkloadTier != WorkloadTierOSSFree) {
				return meshForbiddenError{msg: "hanzo org members may only update oss-free community nodes"}
			}
		}
		return nil
	})
	if err != nil {
		o.s.Log.Error("network: upsert mesh node failed", "org", org, "nodeId", nodeID, "err", err)
		return nil, meshErrToZip(err, "mesh node not found", "failed to store mesh node")
	}
	if err := o.shipMesh(org); err != nil {
		return nil, err
	}
	view := toMeshNodeView(saved, now, defaultHeartbeatTTL)
	return &view, nil
}

// listMeshNodes lists all mesh nodes registered in the caller's organization,
// evaluating each node's live status against the heartbeat freshness TTL.
func (o ops) listMeshNodes(ctx context.Context, _ *noIn) (*MeshNodeList, error) {
	org, err := meshReadAccess(ctx)
	if err != nil {
		return nil, err
	}
	st, err := o.openMesh(org)
	if err != nil {
		return nil, err
	}
	rows, err := st.ListNodes(ctx)
	if err != nil {
		o.s.Log.Error("network: list mesh nodes failed", "org", org, "err", err)
		return nil, meshErrToZip(err, "mesh node not found", "failed to list mesh nodes")
	}
	now := o.meshNow()
	out := make([]MeshNodeView, 0, len(rows))
	for _, r := range rows {
		out = append(out, toMeshNodeView(r, now, defaultHeartbeatTTL))
	}
	return &MeshNodeList{Nodes: out}, nil
}

// deleteMeshNode removes a node from the caller organization's mesh pool and
// answers 204. A node belonging to another organization or absent from this
// organization returns 404. Only admin org owners may delete mainnet, testnet,
// devnet, validator, or hanzod core nodes; validated non-admin hanzo org
// members may delete only their own oss-free community nodes; non-hanzo orgs
// require organization admin authority (HIP-0527 §2).
func (o ops) deleteMeshNode(ctx context.Context, in *MeshNodeRef) (*cloud.Unit, error) {
	caller, err := meshNodeWriteAccess(ctx)
	if err != nil {
		return nil, err
	}
	org := caller.org
	nodeID, err := validMeshNodeID(in.NodeID)
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}
	st, err := o.openMesh(org)
	if err != nil {
		return nil, err
	}
	if err := st.DeleteNodeGuarded(ctx, nodeID, func(existing meshNodeRow) error {
		if isProductionCoreNode(existing.NodeRole, existing.Network) && !caller.adminOrgOwner {
			return meshForbiddenError{msg: "only admin org owners may delete mainnet, testnet, devnet, validator, or hanzod core nodes"}
		}
		if caller.hanzoMember {
			if existing.OwnerSubject == "" || existing.OwnerSubject != caller.subject {
				return meshForbiddenError{msg: "hanzo org members may only delete their own registered nodes"}
			}
			if existing.TrustTier != TrustTierCommunity || (existing.WorkloadTier != "" && existing.WorkloadTier != WorkloadTierOSSFree) {
				return meshForbiddenError{msg: "hanzo org members may only delete oss-free community nodes"}
			}
		}
		return nil
	}); err != nil {
		o.s.Log.Error("network: delete mesh node failed", "org", org, "nodeId", nodeID, "err", err)
		return nil, meshErrToZip(err, "mesh node not found", "failed to delete mesh node")
	}
	if err := o.shipMesh(org); err != nil {
		return nil, err
	}
	return nil, nil
}

// getMeshCapacity returns the real measured capacity summary across the caller
// organization's currently online mesh nodes, grouped by execution class, trust
// tier, and failure domain. Never fabricates or hardcodes capacity values.
func (o ops) getMeshCapacity(ctx context.Context, _ *noIn) (*MeshCapacityView, error) {
	org, err := meshReadAccess(ctx)
	if err != nil {
		return nil, err
	}
	st, err := o.openMesh(org)
	if err != nil {
		return nil, err
	}
	rows, err := st.ListNodes(ctx)
	if err != nil {
		o.s.Log.Error("network: mesh capacity read failed", "org", org, "err", err)
		return nil, meshErrToZip(err, "mesh node not found", "failed to compute mesh capacity")
	}
	return computeCapacity(rows, o.meshNow(), defaultHeartbeatTTL), nil
}

// publishMeshApp validates a HIP-1473 Universal Publish manifest (fail-closed
// on credentials, private records, mobile-only continuous hosting, and invalid
// modes), persists the versioned manifest with its canonical SHA-256 digest,
// and executes deterministic failure-domain-independent replica placement
// across eligible healthy nodes in the organization's mesh pool.
//
// Requires organization admin authority (including audited /v1/iam/assume
// sessions per HIP-0527 §2).
//
// Example: {"app": "ledger-ui", "version": "1.0.0", "policy": {"mode": "public-decentralized", "replication": {"min": 3, "failureDomains": "independent"}, "execution": {"classes": ["server", "desktop"], "checkpointable": true, "migratable": true}, "permissions": {"publicAccessibility": true, "publicSource": false, "publicData": false, "publicExecution": true}, "data": {"publicArtifacts": "permitted", "privateRecords": "authorized-nodes-only", "credentials": "never-replicate"}}}
func (o ops) publishMeshApp(ctx context.Context, in *MeshPublishIn) (*MeshPublishView, error) {
	org, err := meshWriteAccess(ctx)
	if err != nil {
		return nil, err
	}
	manifest, digest, err := normalizeManifest(MeshApplicationManifest{
		App:            in.App,
		Version:        in.Version,
		ArtifactDigest: in.ArtifactDigest,
		StorageGB:      in.StorageGB,
		Policy:         in.Policy,
	})
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}

	st, err := o.openMesh(org)
	if err != nil {
		return nil, err
	}
	sqlFence, _, existingCount, _, err := st.AppFenceAndTarget(ctx, manifest.App, org)
	if err != nil {
		o.s.Log.Error("network: read app fence failed", "org", org, "app", manifest.App, "err", err)
		return nil, meshErrToZip(err, "published application not found", "mesh store unavailable")
	}
	stride := uint64(max(manifest.Policy.Replication.Min, 1) + existingCount)
	holder := strings.TrimSpace(cloud.Who(ctx).User)
	grant, err := o.meshFencingAuth().AcquirePlacementEpoch(
		ctx, org, manifest.App, holder, in.FencingToken, in.ExpectedFencingToken,
		sqlFence, stride, defaultHeartbeatTTL,
	)
	if err != nil {
		o.s.Log.Warn("network: publish mesh app fenced", "org", org, "app", manifest.App, "err", err)
		return nil, meshErrToZip(err, "published application not found", "mesh quorum unavailable")
	}

	now := o.meshNow()
	mRow, placements, receipts, err := st.PublishAndPlaceFenced(ctx, org, manifest, digest, now, defaultHeartbeatTTL, MeshPlaceOptions{
		PresentedFence: in.FencingToken,
		ExpectedFence:  in.ExpectedFencingToken,
		FenceBase:      grant.Base,
		FenceTop:       grant.Top,
	})
	if err != nil {
		o.s.Log.Error("network: publish mesh app failed", "org", org, "app", manifest.App, "err", err)
		return nil, meshErrToZip(err, "published application not found", "failed to publish mesh application")
	}
	if err := o.shipMesh(org); err != nil {
		return nil, err
	}
	nodes, err := st.ListNodes(ctx)
	if err != nil {
		o.s.Log.Error("network: list nodes after publish failed", "org", org, "app", manifest.App, "err", err)
		return nil, meshErrToZip(err, "published application not found", "failed to read mesh nodes")
	}
	o.s.Log.Info("network: mesh app published", "org", org, "app", manifest.App, "revision", mRow.Revision, "fencingToken", mRow.FencingToken, "mode", manifest.Policy.Mode, "replicas", len(placements))
	return buildPublishView(mRow, placements, nodes, receipts, now, defaultHeartbeatTTL), nil
}

// listMeshApps lists the caller organization's published HIP-1473 mesh
// applications alongside live placement status (healthy, degraded, or
// insufficient_capacity) computed against current node heartbeats.
func (o ops) listMeshApps(ctx context.Context, _ *noIn) (*MeshPublishList, error) {
	org, err := meshReadAccess(ctx)
	if err != nil {
		return nil, err
	}
	st, err := o.openMesh(org)
	if err != nil {
		return nil, err
	}
	manifests, placementsByApp, nodes, err := st.ListApps(ctx)
	if err != nil {
		o.s.Log.Error("network: list mesh apps failed", "org", org, "err", err)
		return nil, meshErrToZip(err, "published application not found", "failed to list published mesh applications")
	}
	now := o.meshNow()
	out := make([]MeshPublishSummary, 0, len(manifests))
	for _, mRow := range manifests {
		stored := placementsByApp[mRow.App]
		views, healthyCount, healthyDomains, status := livePlacementsAndHealth(mRow.Manifest, stored, nodes, now, defaultHeartbeatTTL)
		out = append(out, MeshPublishSummary{
			App:                mRow.App,
			Revision:           mRow.Revision,
			Version:            mRow.Version,
			ManifestDigest:     mRow.ManifestDigest,
			Mode:               mRow.Manifest.Policy.Mode,
			DesiredReplicas:    mRow.Manifest.Policy.Replication.Min,
			ActiveReplicas:     len(views),
			HealthyReplicas:    healthyCount,
			IndependentDomains: healthyDomains,
			Status:             status,
			UpdatedAt:          mRow.UpdatedAt.UTC().Format(time.RFC3339),
		})
	}
	return &MeshPublishList{Applications: out}, nil
}

// getMeshApp inspects one published HIP-1473 mesh application, returning its
// normalized manifest, canonical SHA-256 digest, live replica placements, and
// durable failover receipt history. Another organization's application returns
// 404.
func (o ops) getMeshApp(ctx context.Context, in *MeshAppRef) (*MeshPublishView, error) {
	org, err := meshReadAccess(ctx)
	if err != nil {
		return nil, err
	}
	appName, err := label(in.App)
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}
	st, err := o.openMesh(org)
	if err != nil {
		return nil, err
	}
	mRow, placements, nodes, receipts, err := st.GetApp(ctx, appName)
	if err != nil {
		o.s.Log.Error("network: get mesh app failed", "org", org, "app", appName, "err", err)
		return nil, meshErrToZip(err, "published application not found", "failed to read published mesh application")
	}
	return buildPublishView(mRow, placements, nodes, receipts, o.meshNow(), defaultHeartbeatTTL), nil
}

// reconcileMeshApp checks node online state and heartbeat freshness TTL for a
// published application, evicts offline or unhealthy replicas, automatically
// promotes replacement replicas on healthy eligible nodes in independent
// failure domains, and persists durable FailoverReceipts.
//
// Requires organization admin authority (including audited /v1/iam/assume
// sessions per HIP-0527 §2).
//
// Example: {"app": "ledger-ui"}
func (o ops) reconcileMeshApp(ctx context.Context, in *MeshReconcileIn) (*MeshReconcileView, error) {
	org, err := meshWriteAccess(ctx)
	if err != nil {
		return nil, err
	}
	appName, err := label(in.App)
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}
	ttl := defaultHeartbeatTTL
	if in.HeartbeatTTLSeconds < 0 {
		return nil, zip.ErrBadRequest("heartbeatTtlSeconds must be >= 0")
	}
	if in.HeartbeatTTLSeconds > 0 {
		ttl = time.Duration(in.HeartbeatTTLSeconds) * time.Second
		if ttl > maxHeartbeatTTL {
			return nil, zip.ErrBadRequest("heartbeatTtlSeconds must be at most 86400")
		}
	}

	st, err := o.openMesh(org)
	if err != nil {
		return nil, err
	}
	sqlFence, desiredReplicas, existingCount, exists, err := st.AppFenceAndTarget(ctx, appName, org)
	if err != nil {
		o.s.Log.Error("network: read app fence for reconcile failed", "org", org, "app", appName, "err", err)
		return nil, meshErrToZip(err, "published application not found", "mesh store unavailable")
	}
	if !exists {
		return nil, zip.ErrNotFound("published application not found")
	}
	stride := uint64(max(desiredReplicas, existingCount, 1))
	holder := strings.TrimSpace(cloud.Who(ctx).User)
	grant, err := o.meshFencingAuth().AcquirePlacementEpoch(
		ctx, org, appName, holder, in.FencingToken, in.ExpectedFencingToken,
		sqlFence, stride, ttl,
	)
	if err != nil {
		o.s.Log.Warn("network: reconcile mesh app fenced", "org", org, "app", appName, "err", err)
		return nil, meshErrToZip(err, "published application not found", "mesh quorum unavailable")
	}

	now := o.meshNow()
	mRow, plan, receipts, err := st.ReconcileFenced(ctx, org, appName, now, ttl, MeshReconcileOptions{
		PresentedFence: in.FencingToken,
		ExpectedFence:  in.ExpectedFencingToken,
		FenceBase:      grant.Base,
		FenceTop:       grant.Top,
	})
	if err != nil {
		o.s.Log.Error("network: reconcile mesh app failed", "org", org, "app", appName, "err", err)
		return nil, meshErrToZip(err, "published application not found", "failed to reconcile mesh application")
	}
	if err := o.shipMesh(org); err != nil {
		return nil, err
	}

	placements := make([]MeshPlacement, 0, len(plan.active))
	for _, p := range plan.active {
		placements = append(placements, MeshPlacement{
			NodeID:         p.NodeID,
			FailureDomain:  p.FailureDomain,
			ExecutionClass: p.ExecutionClass,
			TrustTier:      p.TrustTier,
			Status:         p.Status,
			PlacedAt:       p.PlacedAt.UTC().Format(time.RFC3339),
			UpdatedAt:      p.UpdatedAt.UTC().Format(time.RFC3339),
			FencingToken:   p.FencingToken,
		})
	}
	if receipts == nil {
		receipts = []MeshFailoverReceipt{}
	}
	o.s.Log.Info("network: mesh app reconciled", "org", org, "app", appName, "fencingToken", mRow.FencingToken, "status", plan.status, "receipts", len(receipts))
	return &MeshReconcileView{
		App:                mRow.App,
		Revision:           mRow.Revision,
		FencingToken:       mRow.FencingToken,
		Status:             plan.status,
		DesiredReplicas:    mRow.Manifest.Policy.Replication.Min,
		ActiveReplicas:     len(placements),
		IndependentDomains: plan.independentDomains,
		Placements:         placements,
		Receipts:           receipts,
		ReconciledAt:       now.UTC().Format(time.RFC3339),
	}, nil
}
