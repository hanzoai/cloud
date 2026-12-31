# Generated from typed ops. Do not edit.
# Every struct and method below is derived from one op's In and Out, and
# every offset from the layout the op-call plane encodes against.

package network

struct CommunityHeartbeatBatchIn {
    Heartbeats list<bytes> @0
}

struct CommunityHeartbeatOut {
    Recorded    i64         @0
    Evaluations list<bytes> @8
    Settlements list<bytes> @16
}

struct CommunityNodeRegisterIn {
    DeviceID                 text        @0
    OrgID                    text        @8
    OwnerSubject             text        @16
    ShareScope               text        @24
    PublicKey                text        @32
    Backend                  text        @40
    MemoryGB                 i64         @48
    OptedIn                  bool        @56
    ConsentSigned            bool        @57
    BaseComputeScore         f64         @64
    StakeAmount              f64         @72
    ChainID                  i64         @80
    Heartbeats               list<bytes> @88
    TeeTier                  text        @96
    AttestationReady         bool        @104
    CompositeAttestationRoot text        @112
    WorkloadClasses          list<text>  @120
    WorkloadTier             text        @128
    NodeRole                 text        @136
    Network                  text        @144
}

struct CommunityNodeView {
    DeviceID                 text       @0
    OrgID                    text       @8
    OwnerSubject             text       @16
    ShareScope               text       @24
    PublicKey                text       @32
    Backend                  text       @40
    MemoryGB                 i64        @48
    Tier                     text       @56
    ChainID                  i64        @64
    OptedIn                  bool       @72
    ConsentSigned            bool       @73
    BaseComputeScore         f64        @80
    StakeAmount              f64        @88
    Slashed                  bool       @96
    State                    text       @104
    Stage                    i64        @112
    Zen8BetaUnlocked         bool       @120
    TeeTier                  text       @128
    AttestationReady         bool       @136
    CompositeAttestationRoot text       @144
    WorkloadClasses          list<text> @152
    WorkloadTier             text       @160
    NodeRole                 text       @168
    Network                  text       @176
}

struct CommunityTaskEnqueueIn {
    TaskID                text       @0
    Kind                  text       @8
    ModelID               text       @16
    ModelParamsB          f64        @24
    RequiredMemoryGB      i64        @32
    MinTier               text       @40
    AllowedBackends       list<text> @48
    RequiresFullPrecision bool       @56
    ConsolidationShard    bool       @57
    OrthogonalComposition bool       @58
    BlindHoldout          bool       @59
    PayloadHash           text       @64
    MaxFrobeniusNorm      f64        @72
    MinCosineSimilarity   f64        @80
    MinVerifierPassRate   f64        @88
    Priority              i64        @96
}

struct CommunityTaskLeaseIn {
    DeviceID   text @0
    ShareScope text @8
    Backend    text @16
}

struct CommunityTaskLeaseView {
    LeaseID               text  @0
    TaskID                text  @8
    TaskKind              text  @16
    DeviceID              text  @24
    EpochDate             text  @32
    Tier                  text  @40
    Backend               text  @48
    ModelID               text  @56
    ModelParamsB          f64   @64
    PayloadHash           text  @72
    RequiresFullPrecision bool  @80
    ConsolidationShard    bool  @81
    OrthogonalComposition bool  @82
    Nonce                 text  @88
    IssuedAt              bytes @96
    ExpiresAt             bytes @104
}

struct CommunityTaskSubmitIn {
    ReceiptID             text      @0
    Payload               bytes     @8
    Signature             text      @16
    ObservedFrobeniusNorm list<f64> @24
    ChainID               i64       @32
}

struct CommunityTaskSubmitOut {
    Accepted         bool  @0
    Slashed          bool  @1
    ReceiptID        text  @8
    ReceiptSHA256    text  @16
    Evaluation       bytes @24
    Zen8BetaUnlocked bool  @32
    SIWeight         f64   @40
    CreditEarned     f64   @48
    StakeMultiplier  f64   @56
    SlashDecision    bytes @64
    Settlement       bytes @72
}

struct CommunityTaskView {
    TaskID           text @0
    Kind             text @8
    ModelID          text @16
    ModelParamsB     f64  @24
    RequiredMemoryGB i64  @32
    MinTier          text @40
    PayloadHash      text @48
    Priority         i64  @56
    Status           text @64
}

struct InviteCheckIn {
    Code text @0
}

struct InviteIssueIn {
    Count       i64  @0
    Note        text @8
    ExpiresDays i64  @16
}

struct InviteIssued {
    Invites list<bytes> @0
}

struct InviteList {
    Data list<bytes> @0
    Next text        @8
}

struct InviteQuery {
    Limit  i64  @0
    Cursor text @8
}

struct InviteRef {
    ID text @0
}

struct InviteVerdict {
    Valid bool @0
}

struct MeshAppRef {
    App text @0
}

struct MeshCapacityView {
    MeasuredAt                text        @0
    TotalNodes                i64         @8
    OnlineNodes               i64         @16
    DegradedNodes             i64         @24
    OfflineNodes              i64         @32
    IndependentFailureDomains i64         @40
    TotalStorageGB            f64         @48
    TotalAvailableHoursPerDay f64         @56
    ByExecutionClass          list<bytes> @64
    ByTrustTier               list<bytes> @72
    ByFailureDomain           list<bytes> @80
}

struct MeshNodeIn {
    NodeID               text       @0
    FailureDomain        text       @8
    ExecutionClasses     list<text> @16
    StorageGB            f64        @24
    AvailableHoursPerDay f64        @32
    TrustTier            text       @40
    WorkloadTier         text       @48
    NodeRole             text       @56
    Network              text       @64
    Status               text       @72
    DisplayName          text       @80
    Platform             text       @88
    Version              text       @96
    FencingToken         u64        @104
}

struct MeshNodeList {
    Nodes list<bytes> @0
}

struct MeshNodeRef {
    NodeID text @0
}

struct MeshNodeView {
    NodeID               text       @0
    Org                  text       @8
    OwnerSubject         text       @16
    FailureDomain        text       @24
    ExecutionClasses     list<text> @32
    StorageGB            f64        @40
    AvailableHoursPerDay f64        @48
    TrustTier            text       @56
    WorkloadTier         text       @64
    NodeRole             text       @72
    Network              text       @80
    Status               text       @88
    ReportedStatus       text       @96
    Healthy              bool       @104
    DisplayName          text       @112
    Platform             text       @120
    Version              text       @128
    LastHeartbeatAt      text       @136
    FencingToken         u64        @144
}

struct MeshPublishIn {
    App                  text      @0
    Version              text      @8
    ArtifactDigest       text      @16
    StorageGB            f64       @24
    Policy               bytes     @32
    FencingToken         u64       @40
    ExpectedFencingToken list<u64> @48
}

struct MeshPublishList {
    Applications list<bytes> @0
}

struct MeshPublishView {
    App                text        @0
    Org                text        @8
    Revision           i64         @16
    FencingToken       u64         @24
    ManifestDigest     text        @32
    Manifest           bytes       @40
    Status             text        @48
    DesiredReplicas    i64         @56
    ActiveReplicas     i64         @64
    HealthyReplicas    i64         @72
    IndependentDomains i64         @80
    Placements         list<bytes> @88
    FailoverHistory    list<bytes> @96
    CreatedAt          text        @104
    UpdatedAt          text        @112
}

struct MeshReconcileIn {
    App                  text      @0
    HeartbeatTTLSeconds  i64       @8
    FencingToken         u64       @16
    ExpectedFencingToken list<u64> @24
}

struct MeshReconcileView {
    App                text        @0
    Revision           i64         @8
    FencingToken       u64         @16
    Status             text        @24
    DesiredReplicas    i64         @32
    ActiveReplicas     i64         @40
    IndependentDomains i64         @48
    Placements         list<bytes> @56
    Receipts           list<bytes> @64
    ReconciledAt       text        @72
}

struct NetworkSettlementAckIn {
    SettlementID   text @0
    TxHash         text @8
    FinalizedBlock u64  @16
    FinalityProof  text @24
}

struct NetworkSettlementList {
    Settlements list<bytes> @0
}

struct NetworkSettlementQuery {
    OrgID  text @0
    Status text @8
    Kind   text @16
    Limit  i64  @24
}

struct NetworkSettlementView {
    SettlementID     text  @0
    Kind             text  @8
    OrgID            text  @16
    OwnerSubject     text  @24
    DeviceID         text  @32
    TaskID           text  @40
    LeaseID          text  @48
    EpochDate        text  @56
    ChainID          i64   @64
    SICredit         f64   @72
    BaseCompute      f64   @80
    Availability     f64   @88
    StakeAmount      f64   @96
    StakeMultiplier  f64   @104
    SlashBPS         i64   @112
    SlashedAmount    f64   @120
    SlashReason      text  @128
    FaultProofSHA256 text  @136
    ReceiptID        text  @144
    ReceiptSHA256    text  @152
    Status           text  @160
    TxHash           text  @168
    FinalizedBlock   u64   @176
    FinalityProof    text  @184
    AckedBy          text  @192
    CreatedAt        bytes @200
    SettledAt        bytes @208
}

struct RegistryReconcileOut {
    ReconciledServices   i64         @0
    ReconciledIdentities i64         @8
    Results              list<bytes> @16
}

struct RegistrySpec {
    Services     list<bytes> @0
    Identities   list<bytes> @8
    RegistryYAML text        @16
}

struct WaitlistEntry {
    Status text @0
}

struct WaitlistIn {
    Email   text @0
    XHandle text @8
    Role    text @16
    Source  text @24
    Locale  text @32
}

struct enableResp {
    AccountToken text @0
    Controller   text @8
    Namespace    text @16
    URLTemplate  text @24
}

struct identityIn {
    Name  text       @0
    Roles list<text> @8
}

struct identityList {
    Identities list<bytes> @0
}

struct identityRef {
    ID text @0
}

struct identityView {
    ID         text       @0
    Name       text       @8
    ExternalID text       @16
    Roles      list<text> @24
}

struct meshServiceList {
    Services list<bytes> @0
}

struct networkList {
    Networks list<bytes> @0
}

struct networkRef {
    ID text @0
}

struct networkView {
    ID     text @0
    Name   text @8
    Status text @16
    Nodes  i64  @24
}

struct publishedView {
    ID   text @0
    Name text @8
    DNS  text @16
}

struct rotated {
    Ended   i64  @0
    Pending text @8
}

struct routerList {
    Routers list<bytes> @0
}

struct serviceIn {
    Name text @0
    Host text @8
    Port i64  @16
}

struct serviceRef {
    ID text @0
}

struct sharesOut {
    Shares list<bytes> @0
}

interface network {
    # Revokes one invite and answers 204: its code stops verifying at once.
    # Revoking one that is already revoked is the same 204, and an id that names no
    # invite is 404. It is a SuperAdmin's; another caller is refused 403, audited. Every
    # attempt is on the audit trail with its outcome, and the trail takes the intent before
    # an invite is changed and answers 503 with nothing changed when it cannot.
    delete_admin_network_invites_by_id(req: InviteRef)
    # Takes one of the org's fabric identities out of the org.
    # The identity's "org-<org>" role and every role scoped to the org are
    # removed and the rest is left alone, so an identity another org shares keeps
    # working there. The identity itself is deleted when no org role is left on
    # it, or when the caller IS its IAM subject — a person may always remove
    # themselves.
    # An id belonging to another org — or to nothing — is 404 before any write
    # reaches the controller: whether an identity exists is itself a cross-tenant
    # fact, and a delete may only ever act on what the caller could list, which for
    # a plain member is its own identity. A fabric administrator is the
    # controller's own and is refused.
    delete_network_identities_by_id(req: identityRef)
    # Removes a node from the caller organization's mesh pool and
    # answers 204. A node belonging to another organization or absent from this
    # organization returns 404. Only admin org owners may delete mainnet, testnet,
    # devnet, validator, or hanzod core nodes; validated non-admin hanzo org
    # members may delete only their own oss-free community nodes; non-hanzo orgs
    # require organization admin authority (HIP-0527 §2).
    delete_network_mesh_nodes_by_nodeid(req: MeshNodeRef)
    # Takes a name off the org's overlay: the two policies, the
    # service and its two configs that publishing made, in that order, and the
    # "<name>-host" role from each of the org's identities — that role exists
    # only for the bind policy to select, and a role naming no service is one
    # the identities endpoint refuses to write.
    # Only objects carrying this service's own names are deleted, so a policy
    # that selects the service by attribute is left alone. An id belonging to
    # another org — or to nothing — is 404 before any write, as for an identity.
    # Like publishing it is a steward's act, and a plain member is 403 before the
    # controller is read.
    delete_network_services_by_id(req: serviceRef)
    # Lists the invites, newest first: each one's id, status, note, issue
    # time, expiry and who issued it. It never returns a code, nor anything a code can
    # be got from. It is a SuperAdmin's; another caller is refused 403, audited. A
    # status is active, revoked, or expired for an active invite past its expiry.
    get_admin_network_invites(req: InviteQuery) returns (rep: InviteList)
    # Returns the caller's org overlay network on the Zero Trust fabric.
    # The org has at most ONE overlay, projected from the edge-routers tagged with its
    # "org-<org>" role attribute: nodes is the real router count and status is
    # "connected" once at least one router has dialed home, "provisioning" while none
    # has. An org with no routers gets an empty list, never a fabricated network.
    # The read degrades rather than erroring: a deployment with no ZT credential, and a
    # controller that cannot be reached, both answer 200 with an empty list so the
    # console's Networks page renders a clean empty state instead of an error.
    get_network() returns (rep: networkList)
    # Returns one overlay network by id, scoped to the caller's org.
    # The org has exactly one overlay network and its id is derived from the org, so
    # any other id — another tenant's, or one that does not exist — is 404 rather than
    # a peek across the tenant boundary. An org whose network exists but has no
    # edge-routers is 404 too, for the same reason the list is empty: there is no
    # overlay until something is on it.
    get_network_by_id(req: networkRef) returns (rep: networkView)
    # Returns the fabric identities the caller's org owns.
    # One row per identity tagged with the org's "org-<org>" role attribute, each
    # naming the IAM subject it logs in as. A steward sees every one; a plain member
    # sees only its own, since who else is on the org's network is not a member's
    # to read, and a plain member's API key, which holds no identity, is refused.
    # A tenancy read over the full inventory, so like the mesh list it does NOT
    # degrade: an unconfigured deployment answers 503.
    get_network_identities() returns (rep: identityList)
    # Returns the real measured capacity summary across the caller
    # organization's currently online mesh nodes, grouped by execution class, trust
    # tier, and failure domain. Never fabricates or hardcodes capacity values.
    get_network_mesh_capacity() returns (rep: MeshCapacityView)
    # Lists all mesh nodes registered in the caller's organization,
    # evaluating each node's live status against the heartbeat freshness TTL.
    get_network_mesh_nodes() returns (rep: MeshNodeList)
    # Lists the caller organization's published HIP-1473 mesh
    # applications alongside live placement status (healthy, degraded, or
    # insufficient_capacity) computed against current node heartbeats.
    get_network_publish() returns (rep: MeshPublishList)
    # Inspects one published HIP-1473 mesh application, returning its
    # normalized manifest, canonical SHA-256 digest, live replica placements, and
    # durable failover receipt history. Another organization's application returns
    # 404.
    get_network_publish_by_app(req: MeshAppRef) returns (rep: MeshPublishView)
    # Returns the Zero Trust routers the caller's org owns.
    # One row per real ZT edge-router tagged with the org's "org-<org>" role attribute,
    # carrying the controller's own health signal: "online" when connected, "disabled"
    # when administratively disabled, "offline" otherwise. region is filled only from a
    # "region-<slug>" role attribute and omitted when the router carries none, so the
    # column renders "—" rather than a guess.
    # The read degrades rather than erroring: a deployment with no ZT credential, and a
    # controller that cannot be reached, both answer 200 with an empty list.
    get_network_routers() returns (rep: routerList)
    # Returns the Zero Trust edge services the caller's org owns.
    # One row per real ZT edge service tagged with the org's "org-<org>" role
    # attribute: mtls is "required" when the service mandates end-to-end encryption and
    # "enabled" otherwise (the fabric always mutually authenticates every link), and
    # status is "active" because a listed service is a configured, dialable entry. A
    # service tagged for another org, or tagged for none, is invisible here.
    # Unlike the network and router reads this does NOT degrade: an unconfigured
    # deployment answers 503 and an unreachable controller surfaces the upstream's
    # status, so a mesh page never renders "no services" for a fabric it simply could
    # not read.
    get_network_services() returns (rep: meshServiceList)
    # Returns pending and settled Stake-for-SI epoch credit
    # and Byzantine slash records from the immutable settlement outbox.
    # Regular callers see only their own validated organization's records (naming
    # another org_id is refused 403). SuperAdmins see all organizations' records
    # and may optionally filter by org_id, status, or kind.
    get_network_settlements(req: NetworkSettlementQuery) returns (rep: NetworkSettlementList)
    # Returns the tunnel shares the caller's account currently has open —
    # their org's, or in a held org their own — across every environment it has
    # enabled. It is a READ and it degrades honestly: an
    # unconfigured deployment, an org that has not provisioned yet, and an unreachable
    # controller all answer an EMPTY list at 200 rather than an error, so the console
    # never error-toasts on load.
    get_network_share() returns (rep: sharesOut)
    # Issues invite codes and answers them in clear, once. It is a
    # SuperAdmin's, and no one else may call it: another caller is refused 403 and the
    # refusal is audited. Each code is HNZ- and ten characters of Crockford base32, shown
    # as HNZ-XXXXX-XXXXX, from crypto/rand and unique among the codes issued; only an HMAC
    # of it is stored, so a code
    # shown here and lost is revoked by id and issued again. The audit trail takes the
    # intent, with the count and the note and never a code, before anything is written,
    # and answers 503 with nothing written when it cannot.
    # A count is 1 to 100 and a life 1 to 365 days, and an absent one is one code for
    # 30 days; anything else is 400.
    post_admin_network_invites(req: InviteIssueIn) returns (rep: InviteIssued)
    # Idempotently reconciles declarative Zero Trust platform
    # services and identity dial roles against the ZT controller.
    # SuperAdmin only: enforced both by the /v1/admin/network route group and
    # inside the handler via principal.SuperFrom (fail-closed 403). Fail-closed 503
    # when the ZT controller client is unconfigured. Accepts inline services and
    # identities, inline registry_yaml, or an empty body {} to read ZT_REGISTRY_FILE.
    post_admin_network_registry_reconcile(req: RegistrySpec) returns (rep: RegistryReconcileOut)
    # Records an on-chain transaction hash and verified
    # finality proof for a pending settlement record.
    # SuperAdmin only: gated both by the /v1/admin/network route group and inside
    # the op via principal.SuperFrom. Fail-closed on empty or malformed tx_hash
    # (requires 0x + 64 hex chars). Transitioning to "settled" requires verified
    # finality (`finalized_block > 0` and valid 0x + 64 hex `finality_proof`); bare
    # unconfirmed tx hashes remain "pending". Idempotent on matching finality and
    # returns 409 Conflict if already acknowledged with conflicting tx/finality data.
    post_admin_network_settlements_ack(req: NetworkSettlementAckIn) returns (rep: NetworkSettlementView)
    # Puts the caller on the org's overlay as its own IAM subject.
    # The identity is the one whose externalId is the caller's `sub`, admitted by
    # the controller's "iam" auth policy: the caller logs in to the fabric with its
    # own IAM access token, and nothing is enrolled. It is named by the subject
    # unless a name is given, and carries the org's "org-<org>" role attribute plus
    # any supplied roles — each scoped to the org, and a "<service>-host" role
    # refused unless the org has published that service. Roles are a steward's to
    # take: a plain member joins with the org role alone, and asking for more is
    # 403 before the controller is written.
    # An API key is refused 403: the fabric admits an IAM access token, a person's
    # or an application's, and a key has none to log in with.
    # IDEMPOTENT: a caller who already has an identity gets the same one back, with
    # any of these roles it lacked added — which is how one person's identity comes
    # to serve every org they act in.
    # A write, so it does not degrade: an unconfigured deployment answers 503.
    post_network_identities(req: identityIn) returns (rep: identityView)
    # Says whether an invite code is live: {"valid": true} or {"valid":
    # false}, and nothing else. It never says why a code is not valid: a code that was
    # never issued, one that is not shaped like a code, one that was revoked and one that
    # has expired get the same status and the same body, and it says nothing of who issued
    # a code. Verifying does not consume the code and does not spend it, and it needs no
    # account. Nothing on the server enforces an invite until redemption exists; the
    # operations that will need one will answer with the problem type invite_required.
    # A deployment that cannot hold invites, or has issued none yet, answers 503; then a
    # caller past ten requests an hour is 429, a body over 4 KiB 413 and a missing code or a
    # body that is not JSON 400, in that order. A caller that has missed five times in an
    # hour is refused 429 until the window passes, whatever it asks, so the refusal says
    # nothing about whether a code would have been valid, and Retry-After says when to come
    # back. The limits are per network address (an IPv6 /64, with the /48 around it counted
    # at sixteen times as much): clients behind one address share them, and so do callers
    # whose address is unknown.
    post_network_invite_verify(req: InviteCheckIn) returns (rep: InviteVerdict)
    # Records signed device heartbeats and evaluates 48h
    # >99% availability qualification and UTC D+1 cohort lock status.
    # Requires a validated principal and enforces that the caller owns every
    # referenced node's organization (or holds SuperAdmin authority). When a node
    # completes a full 24h committed UTC epoch at >99% availability with verified
    # work receipts, any newly earned epoch_credit settlement record is durably
    # enqueued in the outbox.
    post_network_nodes_heartbeat(req: CommunityHeartbeatBatchIn) returns (rep: CommunityHeartbeatOut)
    # Registers or updates a contributor node on the Zen 8
    # Open Network pull-queue.
    # Requires a validated principal and binds Org to the caller's validated
    # organization (unless SuperAdmin). Enforces share_scope == "network", a valid
    # 32-byte unpadded base64url Ed25519 public key, and deterministic hardware tier
    # classification across supported backends (metal, cuda, rocm, wgpu, ios-metal,
    # cpu). Prevents cross-organization takeover of an already-registered device.
    post_network_nodes_register(req: CommunityNodeRegisterIn) returns (rep: CommunityNodeView)
    # Checks node online state and heartbeat freshness TTL for a
    # published application, evicts offline or unhealthy replicas, automatically
    # promotes replacement replicas on healthy eligible nodes in independent
    # failure domains, and persists durable FailoverReceipts.
    # Requires organization admin authority (including audited /v1/iam/assume
    # sessions per HIP-0527 §2).
    post_network_publish_by_app_reconcile(req: MeshReconcileIn) returns (rep: MeshReconcileView)
    # Puts a name on the org's overlay: a fabric service forwarding
    # to host:port on whichever of the org's devices carries the "<name>-host"
    # role, dialable at "<name>.<org>.zt" by any of the org's identities — and by
    # the cloud's own, which is what lets a BYO cluster's apiserver be attached to
    # the fleet with a ".zt" kubeconfig.
    # Answers 201 with the service and its DNS name. The objects behind it are
    # created in dependency order and unwound on failure, so a half-published
    # service never lingers on the fabric. Publishing is a steward's act — an
    # admin of the org or its own machine client — and a plain member is 403.
    # A write, so it does not degrade: an unconfigured deployment answers 503.
    post_network_services(req: serviceIn) returns (rep: publishedView)
    # Provisions the caller's tunnel account — their org's, or in a held org,
    # where every self-serve signup lands, their own — and returns the credential the
    # `hanzo share` CLI needs to run a tunnel. It is idempotent: the account is keyed
    # deterministically off the VALIDATED org and, in a held org, the caller's
    # attested subject, so a repeat call hands back the same account rather than
    # creating a second one, and a caller can only ever provision their OWN. 503 when
    # the deployment has no share controller configured; 503 when that controller is
    # unreachable.
    post_network_share_enable() returns (rep: enableResp)
    # Replaces the credential of a tunnel account and ends every
    # environment enabled with it, shares and all, so a credential handed out before
    # — to a member who has left, or to anyone who read it — opens nothing from now
    # on. The account is kept: enable hands its holder the new credential.
    # In a customer's org the account is the org's, which its members share, and an
    # admin of the org or a SuperAdmin rotates it. In a held org each person's
    # account is their own, and they rotate it — every account they hold, the one
    # an API key of theirs was handed before included, so none stays live. An admin
    # of the org or a SuperAdmin then rotates the org's own account, which no call
    # there hands out, whether or not they hold an account of their own; when that
    # one cannot be rotated, `pending` says so and their own are rotated still.
    # An account never provisioned has nothing to rotate and counts 0. 503 when the
    # deployment has no share controller configured; 503 when that controller is
    # unreachable, or holds the caller's account under a credential this deployment
    # does not derive — out of a rotation's reach, so it is refused rather than
    # reported done.
    post_network_share_rotate() returns (rep: rotated)
    # Adds a sandboxed typed compute task to the Zen 8 Open
    # Network pull-queue.
    # SuperAdmin only: non-SuperAdmin callers are refused 403. Fail-closed rejects
    # arbitrary shell/exec/command workloads and blind_holdout tasks, permitting
    # only the five typed workload classes (inference_shard, verifier_eval,
    # lora_step, data_synthesis, hmem_embed).
    post_network_tasks_enqueue(req: CommunityTaskEnqueueIn) returns (rep: CommunityTaskView)
    # Leases the highest-priority pending typed task matching
    # the contributor device's tier and backend.
    # Requires a validated principal owning the node's organization (or SuperAdmin).
    # Enforces share_scope == "network", Stage-1 24h >99% availability, strict UTC
    # D+1 cohort lock (no mid-epoch pop-on), and hardware tier/memory/model caps
    # (never assigning 35B tasks to Tier 0 Edge devices).
    post_network_tasks_lease(req: CommunityTaskLeaseIn) returns (rep: CommunityTaskLeaseView)
    # Verifies an Ed25519-signed hanzo-community-receipt/1 work
    # receipt against the active lease, anti-replay nonce, and norm/cosine bounds.
    # Requires a validated principal owning the node's organization (or SuperAdmin).
    # On a valid submission after 48h >99% availability, unlocks "zen8-beta" and
    # durably enqueues an immutable epoch_credit settlement record carrying the
    # Stake-for-SI credit and multiplier. On any Byzantine fault (forged signature,
    # replay fraud, norm/cosine outlier, norm spoofing, or low verifier pass rate),
    # marks the node slashed, revokes "zen8-beta", and durably enqueues a 10-25%
    # slash settlement record.
    post_network_tasks_submit(req: CommunityTaskSubmitIn) returns (rep: CommunityTaskSubmitOut)
    # Puts an address or an X handle on the Hanzo Network waitlist and answers
    # 202 pending. Nothing is mailed. It gives the same answer for an identifier that is
    # new and one asked for before, however often, and with the same headers, so it says
    # nothing about who is on the list; a repeat changes nothing, and the first entry
    # stands. An X handle is never looked up anywhere and no wallet address is taken. No
    # account is needed, and the entry keeps nothing about the caller. It also keeps
    # no email or handle: only a keyed HMAC digest of the identifier, under the one
    # invite secret with a domain of its own, is filed.
    # A deployment that cannot hold the waitlist, or has issued no invite yet, answers 503;
    # then a caller past ten requests an hour is 429 (with Retry-After), a body over 4 KiB
    # 413, and a body that is not JSON, one with neither or both of email and xHandle, an
    # invalid one or a role that is not miner, builder, researcher or staker 400, in that
    # order. The ten an hour are per network address: clients behind one address share them,
    # and so do callers whose address is unknown. Nothing here is gated by an invite yet; the operations that will be answer with
    # the problem type invite_required.
    post_network_waitlist(req: WaitlistIn) returns (rep: WaitlistEntry)
    # Registers or refreshes a node heartbeat in the organization's
    # HIP-1473 mesh pool.
    # Records the node's failure domain, supported execution classes, storage
    # capacity, daily availability hours, trust tier, workload tier, operational
    # role, target network, and health status, stamping the server's UTC heartbeat
    # time, owning organization, and validated IAM owner subject. Enforces fail-closed
    # RBAC: only admin org owners may register or update mainnet/testnet/devnet or
    # validator/hanzod core nodes; validated non-admin hanzo org members may opt in
    # and manage strictly their own community/oss-free nodes (excluding
    # trusted-enterprise); non-hanzo orgs require organization admin authority
    # (including audited /v1/iam/assume sessions per HIP-0527 §2).
    put_network_mesh_nodes_by_nodeid(req: MeshNodeIn) returns (rep: MeshNodeView)
    # Validates a HIP-1473 Universal Publish manifest (fail-closed
    # on credentials, private records, mobile-only continuous hosting, and invalid
    # modes), persists the versioned manifest with its canonical SHA-256 digest,
    # and executes deterministic failure-domain-independent replica placement
    # across eligible healthy nodes in the organization's mesh pool.
    # Requires organization admin authority (including audited /v1/iam/assume
    # sessions per HIP-0527 §2).
    put_network_publish_by_app(req: MeshPublishIn) returns (rep: MeshPublishView)
}

# ---------------------------------------------------------------------
# 33 op(s) here. What follows is what this schema does not carry.
#
# dropped (4) — the value does not cross, and nothing fails:
#   CommunityTaskLeaseView.ExpiresAt  time.Time  (empty message)
#   CommunityTaskLeaseView.IssuedAt  time.Time  (empty message)
#   NetworkSettlementView.CreatedAt  time.Time  (empty message)
#   NetworkSettlementView.SettledAt  time.Time  (empty message)
#
# blocked (3) — the op is absent; the field has no wire form:
#   get_network_cohort  CommunityCohortView.ByBackend  map[string]network.CommunityCohortBucket  (map)
#   get_network_cohort  CommunityCohortView.ByTeeTier  map[string]network.CommunityCohortBucket  (map)
#   get_network_cohort  CommunityCohortView.ByTier  map[string]network.CommunityCohortBucket  (map)
#
# opaque (34) — crosses, arrives without its name:
#   CommunityHeartbeatBatchIn.Heartbeats  network.CommunityHeartbeatSample (list element)
#   CommunityHeartbeatOut.Evaluations  network.CommunityNodeEvaluation (list element)
#   CommunityHeartbeatOut.Settlements  network.NetworkSettlementView (list element)
#   CommunityNodeRegisterIn.Heartbeats  network.CommunityHeartbeatSample (list element)
#   CommunityTaskLeaseView.ExpiresAt  time.Time
#   CommunityTaskLeaseView.IssuedAt  time.Time
#   CommunityTaskSubmitIn.Payload  network.CommunityReceiptPayloadIn
#   CommunityTaskSubmitOut.Evaluation  network.CommunityNodeEvaluation
#   CommunityTaskSubmitOut.Settlement  network.NetworkSettlementView
#   CommunityTaskSubmitOut.SlashDecision  network.CommunitySlashDecisionView
#   InviteIssued.Invites  network.IssuedInvite (list element)
#   InviteList.Data  network.InviteView (list element)
#   MeshCapacityView.ByExecutionClass  network.MeshCapacityBucket (list element)
#   MeshCapacityView.ByFailureDomain  network.MeshCapacityBucket (list element)
#   MeshCapacityView.ByTrustTier  network.MeshCapacityBucket (list element)
#   MeshNodeList.Nodes  network.MeshNodeView (list element)
#   MeshPublishIn.Policy  network.MeshPublishPolicy
#   MeshPublishList.Applications  network.MeshPublishSummary (list element)
#   MeshPublishView.FailoverHistory  network.MeshFailoverReceipt (list element)
#   MeshPublishView.Manifest  network.MeshApplicationManifest
#   MeshPublishView.Placements  network.MeshPlacement (list element)
#   MeshReconcileView.Placements  network.MeshPlacement (list element)
#   MeshReconcileView.Receipts  network.MeshFailoverReceipt (list element)
#   NetworkSettlementList.Settlements  network.NetworkSettlementView (list element)
#   NetworkSettlementView.CreatedAt  time.Time
#   NetworkSettlementView.SettledAt  time.Time
#   RegistryReconcileOut.Results  network.RegistryReconcileResult (list element)
#   RegistrySpec.Identities  network.RegistryIdentitySpec (list element)
#   RegistrySpec.Services  network.RegistryServiceSpec (list element)
#   identityList.Identities  network.identityView (list element)
#   meshServiceList.Services  network.meshView (list element)
#   networkList.Networks  network.networkView (list element)
#   routerList.Routers  network.routerView (list element)
#   sharesOut.Shares  network.shareView (list element)
