# Generated from typed ops. Do not edit.
# Every struct and method below is derived from one op's In and Out, and
# every offset from the layout the op-call plane encodes against.

package compute

struct Account {
    ID          text       @0
    Provider    text       @8
    Kind        text       @16
    Label       text       @24
    Fingerprint text       @32
    Created     text       @40
    Classes     list<text> @48
    SourceID    text       @56
    Instance    text       @64
    State       text       @72
    Plan        text       @80
    Shared      list<bool> @88
    Models      list<text> @96
    ShareScope  text       @104
    Owned       bool       @112
    OwnerLabel  text       @120
}

struct AccountDeleted {
    ID      text @0
    Deleted bool @8
}

struct AccountList {
    Accounts list<bytes> @0
}

struct AccountNew {
    Provider   text @0
    Kind       text @8
    Label      text @16
    Value      text @24
    ShareScope text @32
}

struct AccountQuery {
    Scope text @0
}

struct AccountRef {
    ID text @0
}

struct AccountShare {
    ID         text @0
    ShareScope text @8
}

struct AccountsUsage {
    Scope    text        @0
    Source   text        @8
    Total    bytes       @16
    Accounts list<bytes> @24
}

struct Device {
    ID                       text        @0
    Kind                     text        @8
    Name                     text        @16
    OS                       text        @24
    Arch                     text        @32
    Version                  text        @40
    State                    text        @48
    Routable                 bool        @56
    LastSeen                 text        @64
    LinkedAt                 text        @72
    Zap                      text        @80
    ShareScope               text        @88
    RunJobs                  bool        @96
    Owned                    bool        @97
    OwnerLabel               text        @104
    Fleet                    bool        @112
    ExecutionClasses         list<text>  @120
    Accelerator              text        @128
    MemoryGB                 i64         @136
    GPUs                     list<bytes> @144
    TeeTier                  text        @152
    AttestationReady         bool        @160
    CompositeAttestationRoot text        @168
    WorkloadClasses          list<text>  @176
    Providers                list<bytes> @184
}

struct DeviceJobs {
    ID      text @0
    RunJobs bool @8
}

struct DeviceLink {
    Kind                     text        @0
    Name                     text        @8
    OS                       text        @16
    Arch                     text        @24
    Version                  text        @32
    Key                      text        @40
    Zap                      text        @48
    ExecutionClasses         list<text>  @56
    Accelerator              text        @64
    MemoryGB                 i64         @72
    GPUs                     list<bytes> @80
    TeeTier                  text        @88
    AttestationReady         bool        @96
    CompositeAttestationRoot text        @104
    WorkloadClasses          list<text>  @112
    ShareScope               text        @120
}

struct DeviceLinked {
    ID       text @0
    Interval i64  @8
    Level    text @16
}

struct DeviceList {
    Devices list<bytes> @0
    Online  i64         @8
    Total   i64         @16
}

struct DeviceQuery {
    Kind           text @0
    State          text @8
    Scope          text @16
    ExecutionClass text @24
}

struct DeviceRef {
    ID text @0
}

struct DeviceRevoked {
    ID      text @0
    Revoked bool @8
}

struct DeviceShare {
    ID         text @0
    ShareScope text @8
}

struct FleetReservation {
    ID           text       @0
    Org          text       @8
    Holder       text       @16
    Targets      list<text> @24
    Exclusive    bool       @32
    Reason       text       @40
    CreatedAt    text       @48
    ExpiresAt    text       @56
    ReleasedAt   text       @64
    Status       text       @72
    FencingToken u64        @80
    LeaseKey     text       @88
}

struct FleetRevoke {
    IDs list<text> @0
}

struct FleetRevoked {
    Revoked list<text> @0
    Missing list<text> @8
}

struct RoutePlan {
    Candidates  list<bytes> @0
    Primary     bytes       @8
    GeneratedAt text        @16
}

struct SourceBeat {
    ID   text @0
    Beat text @8
    Sig  text @16
}

struct SourceBeatReply {
    Interval i64  @0
    Level    text @8
    Revoked  bool @16
}

struct SourceDispatch {
    ID       text @0
    Provider text @8
    Instance text @16
}

struct SourceLease {
    ID    text @0
    Lease text @8
}

struct SourceReleased {
    Lease    text @0
    Released bool @8
}

struct SourceRoute {
    Zap      text @0
    Provider text @8
    Instance text @16
    Lease    text @24
    Expires  text @32
}

struct UsageQuery {
    By   text @0
    From text @8
    To   text @16
}

struct UsageView {
    Rows      list<bytes> @0
    Snapshots list<bytes> @8
}

struct activityBatch {
    LinkID  text        @0
    Consent bool        @8
    Events  list<bytes> @16
}

struct activityConsent {
    Consented     bool @0
    GrantedMs     i64  @8
    RetentionDays i64  @16
}

struct activityErasure {
    Events  i64 @0
    Devices i64 @8
}

struct activityQuery {
    Start     i64  @0
    End       i64  @8
    Watermark text @16
}

struct activityReceipt {
    Inserted  i64 @0
    Duplicate i64 @8
    Watermark i64 @16
}

struct activitySummary {
    HasCoverage bool @0
    Start       i64  @8
    End         i64  @16
    Watermark   i64  @24
    Events      i64  @32
    Sessions    i64  @40
    Devices     i64  @48
}

struct agentBinding {
    Owner       text @0
    Name        text @8
    MachineId   text @16
    Org         text @24
    AgentName   text @32
    Provider    text @40
    PublicIp    text @48
    BotVersion  text @56
    Status      text @64
    Message     text @72
    CreatedTime text @80
    UpdatedTime text @88
}

struct bindAgentReq {
    ID         text @0
    AgentName  text @8
    BotVersion text @16
}

struct bindingList {
    AgentBindings list<bytes> @0
}

struct boardResp {
    Provider  text        @0
    Account   text        @8
    Range     text        @16
    From      text        @24
    To        text        @32
    Source    text        @40
    Scope     text        @48
    Available bool        @56
    Current   list<bytes> @64
    Windows   list<bytes> @72
}

struct callNodeIn {
    ID             text  @0
    Command        text  @8
    Params         bytes @16
    TimeoutMs      i64   @24
    IdempotencyKey text  @32
}

struct clusterAttach {
    Name       text @0
    Kubeconfig text @8
    Provider   text @16
    Default    bool @24
}

struct clusterDetached {
    Detached text @0
}

struct clusterDetailView {
    Nodes list<bytes> @0
}

struct clusterList {
    Clusters list<bytes> @0
    Degraded list<bytes> @8
}

struct clusterRef {
    ID text @0
}

struct clusterView {
    DoksClusterID text        @0
    DoClusterID   text        @8
    Name          text        @16
    Region        text        @24
    Status        text        @32
    NodePools     list<bytes> @40
    NodeSize      text        @48
    NodeCount     i64         @56
    CreatedAt     text        @64
    Kind          text        @72
    NvidiaGPU     i64         @80
    AmdGPU        i64         @88
}

struct createClusterReq {
    Name     text  @0
    Region   text  @8
    Version  text  @16
    NodePool bytes @24
}

struct createReservationIn {
    Targets         list<text> @0
    DurationSeconds i64        @8
    Exclusive       list<bool> @16
    Reason          text       @24
    IdempotencyKey  text       @32
}

struct dashIn {
    Provider text @0
    Account  text @8
    Window   text @16
    Range    text @24
}

struct deviceView {
    Machine        text        @0
    Host           text        @8
    OS             text        @16
    LastSeen       text        @24
    Accounts       list<bytes> @32
    ActiveSessions i64         @40
}

struct enrollReq {
    Machine    text  @0
    Host       text  @8
    OS         text  @16
    Provider   text  @24
    Account    text  @32
    Plan       text  @40
    Kind       text  @48
    Usage      bytes @56
    ShareScope text  @64
}

struct fleetBoard {
    Units    list<bytes> @0
    Degraded list<bytes> @8
}

struct gpuList {
    GPUs list<bytes> @0
}

struct gpuQuery {
    DeviceID       text @0
    Backend        text @8
    Idle           bool @16
    MinMemoryGB    i64  @24
    IncludeOffline bool @32
    All            bool @33
}

struct gpuQueueFilter {
    GPU          text @0
    DeviceID     text @8
    Status       text @16
    ZooFamily    text @24
    StudyID      text @32
    ExperimentID text @40
    LineageID    text @48
}

struct gpuRef {
    ID text @0
}

struct gpuRunByIDReq {
    ID             text      @0
    JobID          text      @8
    Type           text      @16
    Input          bytes     @24
    Command        bytes     @32
    Backend        text      @40
    MemoryGB       list<f64> @48
    TimeoutSeconds i64       @56
    Attempts       i64       @64
    ReservationID  text      @72
    FencingToken   u64       @80
    WhenIdleOnly   bool      @88
    WhenIdle       bool      @89
    ZooFamily      text      @96
    Species        text      @104
    StudyID        text      @112
    ExperimentID   text      @120
    HypothesisID   text      @128
    LineageID      text      @136
    ScienceRunID   text      @144
}

struct gpuRunReq {
    ID             text      @0
    Type           text      @8
    GPU            text      @16
    DeviceID       text      @24
    Input          bytes     @32
    Command        bytes     @40
    Backend        text      @48
    MemoryGB       list<f64> @56
    TimeoutSeconds i64       @64
    Attempts       i64       @72
    ReservationID  text      @80
    FencingToken   u64       @88
    WhenIdleOnly   bool      @96
    WhenIdle       bool      @97
    ZooFamily      text      @104
    Species        text      @112
    StudyID        text      @120
    ExperimentID   text      @128
    HypothesisID   text      @136
    LineageID      text      @144
    ScienceRunID   text      @152
}

struct ingestReq {
    Samples list<bytes> @0
}

struct ingestResp {
    Accepted i64         @0
    Stored   bool        @8
    Links    list<bytes> @16
}

struct invokeView {
    OK      bool  @0
    Payload bytes @8
    Code    text  @16
    Message text  @24
}

struct jobCancel {
    ID     text @0
    Run    text @8
    Reason text @16
}

struct jobCanceled {
    Canceled text @0
    Run      text @8
}

struct jobFilter {
    GPU    text @0
    Status text @8
}

struct jobRef {
    ID text @0
}

struct jobSubmit {
    ID             text      @0
    Type           text      @8
    GPU            text      @16
    Input          bytes     @24
    Command        bytes     @32
    Backend        text      @40
    MemoryGB       list<f64> @48
    TimeoutSeconds i64       @56
    Attempts       i64       @64
    ReservationID  text      @72
    FencingToken   u64       @80
    WhenIdleOnly   bool      @88
    WhenIdle       bool      @89
    ZooFamily      text      @96
    Species        text      @104
    StudyID        text      @112
    ExperimentID   text      @120
    HypothesisID   text      @128
    LineageID      text      @136
    ScienceRunID   text      @144
}

struct jobSubmitted {
    ID           text @0
    RunID        text @8
    Type         text @16
    Status       text @24
    GPU          text @32
    FencingToken u64  @40
}

struct k8sClusterRef {
    ID text @0
}

struct linkList {
    Devices list<bytes> @0
    Links   list<bytes> @8
}

struct linkListQuery {
    Scope text @0
}

struct linkRef {
    ID text @0
}

struct linkView {
    ID         text  @0
    User       text  @8
    Machine    text  @16
    Host       text  @24
    OS         text  @32
    Provider   text  @40
    Account    text  @48
    Plan       text  @56
    Kind       text  @64
    Billing    text  @72
    Status     text  @80
    ShareScope text  @88
    Owned      bool  @96
    LastSeen   text  @104
    Usage      bytes @112
    CreatedAt  text  @120
    UpdatedAt  text  @128
}

struct link_machineRef {
    Machine text @0
}

struct listReservationsIn {
    IncludeExpired bool @0
    Target         text @8
}

struct machineList {
    Machines list<bytes> @0
}

struct machineQuery {
    Kind text @0
}

struct machineRef {
    ID text @0
}

struct machineView {
    Agent       text      @0
    Binding     bytes     @8
    ID          text      @16
    Name        text      @24
    Region      text      @32
    Type        text      @40
    Status      text      @48
    Provider    text      @56
    PublicIp    text      @64
    PrivateIp   text      @72
    CreatedTime text      @80
    Vcpu        list<i64> @88
    Mem         text      @96
    GPU         text      @104
    Image       text      @112
    Os          text      @120
}

struct nodeList {
    Nodes list<bytes> @0
}

struct nodePoolView {
    PoolID    text @0
    Name      text @8
    Size      text @16
    Count     i64  @24
    MinNodes  i64  @32
    MaxNodes  i64  @40
    AutoScale bool @48
}

struct nodesView {
    Nodes list<bytes> @0
}

struct orgGPUList {
    GPUs     list<bytes> @0
    Degraded list<bytes> @8
}

struct poolCreate {
    ClusterID text @0
    Provider  text @8
    Name      text @16
    Size      text @24
    Count     i64  @32
    MinNodes  i64  @40
    MaxNodes  i64  @48
    AutoScale bool @56
}

struct poolRef {
    ClusterID text @0
    PoolID    text @8
    Provider  text @16
}

struct poolScale {
    ClusterID text @0
    PoolID    text @8
    Provider  text @16
    Count     i64  @24
}

struct providerList {
    Providers list<bytes> @0
}

struct providerRef {
    Name text @0
}

struct providerUpsertReq {
    Name           text @0
    DisplayName    text @8
    Category       text @16
    Type           text @24
    Region         text @32
    State          text @40
    ClusterID      text @48
    CostReadScope  text @56
    CredentialsRef text @64
}

struct providerView {
    Name           text @0
    DisplayName    text @8
    Category       text @16
    Type           text @24
    Region         text @32
    State          text @40
    ClusterID      text @48
    CostReadScope  text @56
    CredentialsRef text @64
    CreatedTime    text @72
}

struct reservationList {
    Reservations list<bytes> @0
    Availability list<bytes> @8
    Total        i64         @16
}

struct reservationRef {
    ID text @0
}

struct revokeResp {
    Revoked         i64         @0
    SessionsStopped i64         @8
    Links           list<bytes> @16
}

struct sampleAccepted {
    Recorded bool @0
}

struct sampleIngest {
    Unit     text @0
    Host     text @8
    GPUUtil  f64  @16
    GPUs     i64  @24
    GPUModel text @32
    MemUsed  i64  @40
    MemFree  i64  @48
}

struct sampleList {
    Samples list<bytes> @0
}

struct sampleQuery {
    Unit   text @0
    Source text @8
    Range  text @16
}

struct shareLinkReq {
    ID         text @0
    ShareScope text @8
}

struct siAtHomeBindIn {
    NodeID        text @0
    WalletAddress text @8
}

struct siAtHomeBindOut {
    NodeID             text @0
    WalletAddress      text @8
    PairingURI         text @16
    SettlementContract text @24
    ChainID            u64  @32
    BoundAt            text @40
}

struct siAtHomeEvoCommitIn {
    NodeID              text @0
    Recipient           text @8
    ParentEpochID       u64  @16
    BaseBackboneSHA256  text @24
    ParentDeltaSHA256   text @32
    DeltaSHA256         text @40
    ExpertDiffCount     u32  @48
    L2NormMicro         u32  @52
    CosineTrustBPS      i16  @56
    OrthoLeakPPM        u32  @60
    VerifierReceiptHash text @64
    PQAttestationHash   text @72
    ExpectedDigest      text @80
}

struct siAtHomeEvoCommitOut {
    ContributionDigest text @0
    RegistryContract   text @8
    ParentEpochID      u64  @16
    Accepted           bool @24
}

struct siAtHomeMarketRatesOut {
    Schema                        text @0
    Protocol                      text @8
    ChainID                       u64  @16
    GPUUSDPerVRAMGBHr             f64  @24
    CPUUSDPerCoreHr               f64  @32
    NPUUSDPerDeviceHr             f64  @40
    RAMUSDPerGBHr                 f64  @48
    StorageUSDPerGBDay            f64  @56
    DiskIOUSDPerTB                f64  @64
    BandwidthUSDPerGB             f64  @72
    FalsificationToDiscoveryRatio f64  @80
}

struct siAtHomeReceiptIn {
    NodeID                 text @0
    Recipient              text @8
    WalletAddress          text @16
    WorkClass              i64  @24
    ModelSHA256            text @32
    InputDigest            text @40
    OutputDigest           text @48
    VerifiedTokens         u64  @56
    VerifiedRolloutsPassed u32  @64
    SpotCheckSeed          text @72
    SpotCheckPassed        bool @80
    PQAttestationHash      text @88
    ExpectedDigest         text @96
}

struct siAtHomeReceiptOut {
    ReceiptDigest      text @0
    RewardMicroUnits   u64  @8
    WorkClass          i64  @16
    WorkClassTag       text @24
    SettlementContract text @32
    Accepted           bool @40
}

struct siAtHomeStatusOut {
    Protocol              text  @0
    ChainID               u64   @8
    Contracts             bytes @16
    Subspace              bytes @24
    BoundNodes            u64   @32
    SettledReceipts       u64   @40
    EvoContributions      u64   @48
    TotalRewardMicroUnits u64   @56
}

struct summaryIn {
    Range text @0
}

struct summaryResp {
    Range   text        @0
    From    text        @8
    To      text        @16
    Rows    list<bytes> @24
    Account bytes       @32
    Hanzo   bytes       @40
}

struct workerList {
    Workers list<bytes> @0
}

interface compute {
    # Attaches a BYO cluster to the caller's org — the kubeconfig is
    # validated, KMS-sealed and added to the fleet — and answers 201 with the cluster
    # as it now appears on GET /v1/compute/clusters. Billed the nominal management fee: the
    # customer brings the compute, Hanzo meters the management plane.
    attachCluster(req: clusterAttach) returns (rep: clusterView)
    # Binds a cloud Agent to one of the caller org's machines: the
    # machine is recorded as running that Agent's @hanzo/bot runtime. The owning org is
    # the validated tenant, never a client field.
    bindMachineAgent(req: bindAgentReq) returns (rep: agentBinding)
    # Cancels a queued or running job in the caller's org, through the
    # workflow app, which lets a caller cancel what they sent, what is on a machine they
    # own, and, for an org admin, anything on the org's queues. A job that is another
    # person's is 404, exactly like one in another tenant's shard or one that never
    # existed. An already-finished job is 409.
    cancelFleetJob(req: jobCancel) returns (rep: jobCanceled)
    # Cancels a queued or running job on the caller org's GPU queue,
    # checking canonical "gpu" first and falling back to legacy "gpu-jobs" on 404.
    cancelGpuQueueJob(req: jobCancel) returns (rep: jobCanceled)
    # Atomically acquires a timeboxed reservation across 1 to 16
    # fleet machines in the caller's org, each named by its device id. The caller must own
    # each machine, or be an admin of the org for a machine of the org's fleet; a machine
    # of another person is refused 403 and an id the org does not hold 400.
    # Targets are sorted canonically before lock acquisition inside a
    # single serialized transaction, so contending multi-node requests (the same ids in
    # either order) never deadlock: one receives 201 Created and the other receives
    # 409 Conflict carrying blocking_reservation_ids, conflicting_targets,
    # earliest_available_at, and retry_after_seconds. Expired leases auto-evict on access.
    createComputeReservation(req: createReservationIn) returns (rep: FleetReservation)
    # Atomically acquires a timeboxed reservation across 1 to 16
    # fleet machines in the caller's org, each named by its device id. The caller must own
    # each machine, or be an admin of the org for a machine of the org's fleet; a machine
    # of another person is refused 403 and an id the org does not hold 400.
    # Targets are sorted canonically before lock acquisition inside a
    # single serialized transaction, so contending multi-node requests (the same ids in
    # either order) never deadlock: one receives 201 Created and the other receives
    # 409 Conflict carrying blocking_reservation_ids, conflicting_targets,
    # earliest_available_at, and retry_after_seconds. Expired leases auto-evict on access.
    createFleetReservation(req: createReservationIn) returns (rep: FleetReservation)
    # Provisions a DOKS cluster for the caller's org and answers 201.
    # ADMIN-GATED — a SuperAdmin, or an OrgAdmin of the caller's own org — because
    # provisioning spends real infrastructure on the house account. The request is
    # validated at this boundary, then Visor owns provisioning and the hanzo-org
    # ownership tag.
    createKubernetesCluster(req: createClusterReq) returns (rep: clusterView)
    # Adds a node pool to one of the caller org's clusters and answers 201
    # with the created pool. Only the CreateNodePoolSpec fields are forwarded;
    # owner/provider/clusterId ride in the query exactly as Visor expects them.
    createNodePool(req: poolCreate) returns (rep: nodePoolView)
    # Removes a BYOC cloud provider from the caller's org in Cloud's
    # native Postgres compute store. Admin-gated. Answers 204.
    deleteComputeProvider(req: providerRef)
    # Immediately releases an active fleet machine reservation.
    # Only the authenticated holder who acquired the reservation or a platform SuperAdmin
    # may release it; other callers receive 403 Forbidden. Releasing an already-released
    # or expired reservation is idempotent.
    deleteComputeReservation(req: reservationRef) returns (rep: FleetReservation)
    # Immediately releases an active fleet machine reservation.
    # Only the authenticated holder who acquired the reservation or a platform SuperAdmin
    # may release it; other callers receive 403 Forbidden. Releasing an already-released
    # or expired reservation is idempotent.
    deleteFleetReservation(req: reservationRef) returns (rep: FleetReservation)
    # Cancels a queued or running job on the caller org's GPU queue,
    # checking canonical "gpu" first and falling back to legacy "gpu-jobs" on 404.
    deleteGpuQueueJob(req: jobCancel) returns (rep: jobCanceled)
    # Destroys a DOKS cluster by id and answers 204. ADMIN-GATED, like
    # create. Visor scopes the delete to the org (refuses a foreign id), so this can
    # only ever remove the caller org's own cluster.
    deleteKubernetesCluster(req: k8sClusterRef)
    # Terminates one of the caller org's machines. Visor takes the
    # machine identity as owner+name, and the owner is the validated principal, so a
    # caller can only ever terminate its own tenant's machine. Answers 204.
    deleteMachine(req: machineRef)
    # Removes a node pool from one of the caller org's clusters. The owner
    # scopes the delete to the caller's tenant; provider+clusterId drive the
    # provider-side removal. Answers 204.
    deleteNodePool(req: poolRef)
    # Removes one of the signed-in person's own provider keys. KMS is
    # asked to delete the secret first and the row goes only after it has; if KMS
    # cannot, the answer is 502 and the account stays. Another person's id is 404. A
    # login cannot be deleted here: it goes when the person logs out on its source.
    delete_devices_accounts_by_id(req: AccountRef) returns (rep: AccountDeleted)
    # Unlinks one of the caller's own devices, or, for an org admin acting
    # in their own org, one of the org's fleet devices, and drops its active routing
    # state so nothing dispatches to it. A revoked key cannot link again. An
    # application token is refused: every seat of a fleet holds the same one.
    delete_devices_by_id(req: DeviceRef) returns (rep: DeviceRevoked)
    # Ends a run's hold on a login instance, so the next run can start
    # before the lease lapses. Only the person who holds the lease can release it; any
    # other lease or source is 404.
    delete_devices_by_id_dispatch_by_lease(req: SourceLease) returns (rep: SourceReleased)
    # Deletes everything the signed-in person imported, and their consent.
    # It removes every event and device observation under the caller's own org and subject, and the
    # consent the imports rested on, then audits the erasure with the counts. Nothing of another
    # subject or org is reachable. Erasing nothing answers zeros. Imports are refused again until
    # consent is granted anew. A support session cannot erase.
    delete_link_activity() returns (rep: activityErasure)
    # Logs out one account and stops the sessions it was running.
    # It revokes a single linked account and stops the agent sessions that ran under
    # it, answering with the revoked row and how many sessions stopped. The link is
    # RETAINED with a revoked status rather than deleted, so its usage history and
    # the audit trail survive the log-out — which also means a revoked account still
    # appears in the list, and is excluded from the route plan rather than absent
    # from it. The session stop is narrowed to the revoking user's own sessions on
    # that device, provider and account, and a stop that fails does not fail the
    # revoke: the revoked row is the durable truth. An id that does not exist, or
    # belongs to another user or org, is the same 404.
    delete_link_by_id(req: linkRef) returns (rep: revokeResp)
    # Removes a BYO cluster from the caller org's fleet. It only ever
    # touches BYO clusters — a managed cluster's nodes are removed through the node-pool
    # routes — and answers 404 when the name is not in this org's fleet.
    detachCluster(req: clusterRef) returns (rep: clusterDetached)
    # Returns one cluster's detail: node pools + worker nodes. Visor scopes
    # the lookup to the org (a foreign or missing id resolves to not-found), so a tenant
    # can never read another tenant's cluster by guessing an id.
    getKubernetesCluster(req: k8sClusterRef) returns (rep: clusterDetailView)
    # Returns one of the caller org's machines by its org-scoped name.
    # Visor keys the lookup by owner/name, so an id belonging to another tenant
    # resolves to not-found rather than another org's machine.
    getMachine(req: machineRef) returns (rep: machineView)
    # Returns the agent binding of one of the caller org's
    # machines, or 404 when the machine runs no bot runtime.
    getMachineAgent(req: machineRef) returns (rep: agentBinding)
    # Lists the regions a machine can be launched in.
    # The catalog is GLOBAL — identical for every tenant — so no owner is forwarded
    # upstream. It is still org-gated, because a catalog is a map of what this
    # deployment can spend money in and an anonymous caller has no business reading it.
    get_compute_regions()
    # Lists the machine sizes available to launch, with their specifications.
    # Global and org-gated, exactly as the region catalog is, and for the same reasons.
    get_compute_sizes()
    # Returns the caller's active linked devices, newest heartbeat first.
    # For a person, `scope=team` or `scope=all` also includes non-revoked devices in
    # the same org whose `share_scope` is `team` or `org`, and the org's fleet devices
    # (filtering out unshared providers). An application lists only the devices it
    # linked. Does not include cloud compute VMs or provider API keys.
    get_devices(req: DeviceQuery) returns (rep: DeviceList)
    # Returns provider accounts with the route class each may run under:
    # keys sealed into KMS, and logins/local AI engines reported by linked sources.
    # With `scope=team` or `scope=all`, it also includes same-org accounts explicitly
    # shared with the team/org (`owned: false`), never returning any secret values.
    get_devices_accounts(req: AccountQuery) returns (rep: AccountList)
    # Returns one of the caller's own linked devices (including a revoked
    # one whose state reads `revoked`). A person may also read an active same-org
    # device its owner shared with the team/org, and an active fleet device of the
    # org. Another person's private or revoked device and an unknown id answer the
    # same 404.
    get_devices_by_id(req: DeviceRef) returns (rep: Device)
    # Totals the signed-in person's own reported usage by source,
    # provider, model, day or user between two days, with their latest snapshot per
    # source and provider. An org admin asking by=user gets every person's totals in
    # the org (key is the person's subject) and nothing else of theirs: no source,
    # snapshot, plan or label of another person is readable, and a SuperAdmin has no
    # extra read. For anyone else by=user is their own single row.
    get_devices_usage(req: UsageQuery) returns (rep: UsageView)
    # Lists your linked accounts and the devices they sit on.
    # It answers the caller's own links plus a devices projection of the same rows
    # folded per machine — the cross-machine "AI Providers / Accounts" view. With
    # `scope=team` or `scope=all`, it also includes active (`status='linked'`) links
    # in the same org whose `share_scope` is `team` or `org`, marking `owned: false`
    # on teammates' links. Private links of teammates and links from other orgs are
    # never returned. Revoked own links are INCLUDED rather than dropped, because a
    # logged-out account keeps its usage history and audit trail. Scoped to the
    # caller: a validated principal and a non-empty org, else 403.
    get_link(req: linkListQuery) returns (rep: linkList)
    # Reads the caller's own pilot counters at a fixed watermark.
    # A missing feed is labeled as missing coverage, never inferred from billing.
    get_link_activity_summary(req: activityQuery) returns (rep: activitySummary)
    # Reads one linked account.
    # It answers a single link — its device, provider, account, plan, how it bills,
    # its status and its latest usage snapshot. An id that does not exist, or
    # belongs to another user or org, is the same 404: the scope is a bound
    # predicate on the read, so a wrong id and a foreign id are indistinguishable
    # and neither confirms the other's existence. The static paths on this
    # collection — route, usage, devices — register before this one and win
    # first-match, so a link whose id collided with one of those words could not be
    # addressed here.
    get_link_by_id(req: linkRef) returns (rep: linkView)
    # Shows one machine: its accounts, usage and live sessions.
    # It answers one device — its host and OS labels, every account the caller has
    # signed in on that machine with its latest usage, and how many agent sessions
    # the caller currently has running on it. The device labels come from the
    # most-recently-seen account, since a device is a projection of its links rather
    # than a row of its own. A machine with none of the caller's accounts is 404,
    # which is also the answer when the machine belongs to someone else — the scope
    # makes the two indistinguishable, deliberately. The session count reports 0
    # where the agent plane is not mounted rather than failing the read.
    get_link_devices_by_machine(req: link_machineRef) returns (rep: deviceView)
    # Gets the failover order across your linked accounts.
    # It answers an ordered redundancy plan over the caller's LINKED (not revoked)
    # accounts: each candidate with its remaining rate-limit headroom, whether it is
    # routable right now, how it BILLS (plan or commerce), and a reason when it is
    # not — plus the primary to try first. It is what lets a router fail over from
    # one subscription to another and fall back to the metered API as the
    # always-available backstop, knowing the cost consequence before it dials.
    # It is POLICY, not execution: the plan is computed purely from the usage
    # snapshots already in the registry, never by probing a provider, so it is a
    # total function of the links and costs nothing to ask for. Actually dialing,
    # detecting a live 429 and advancing to the next candidate belongs to the
    # caller. A link with no snapshot counts as full headroom.
    get_link_route() returns (rep: RoutePlan)
    # Shows one provider account's own usage dashboard.
    # It answers the time series for a SINGLE provider account — the windows in
    # range plus the currently-open ones — as that provider's own meter reported it:
    # "my plan is 47% through its 6h window, resets at 14:20". current is the newest
    # instance of each lane (the headline); windows is the history behind it, both
    # computed from ONE deduped read. provider is required; an unknown window class
    # or range is 400, never a quiet fallback to a different one. When no series is
    # available the response is a 200 with available:false and empty lists — an
    # honest "we have no data", which is a different claim from zero usage.
    get_link_usage(req: dashIn) returns (rep: boardResp)
    # Breaks down what the gateway routed through each of your accounts.
    # It answers one row per linked account the GATEWAY actually routed through,
    # plus their total — requests, prompt and completion tokens, and cost. This is
    # the routed ledger, the read twin of the counter the router writes, and it is
    # distinct from both of its neighbours: not the device collector's plan
    # snapshots, and not the org money ledger. The source and scope fields on the
    # response say so on every payload. The same shape answers in the billing
    # namespace, from one shaping function, so the two mounts cannot drift.
    get_link_usage_accounts() returns (rep: AccountsUsage)
    # Shows plan consumption and Hanzo spend side by side.
    # It answers the global usage board over one window: the caller's own linked
    # accounts, metered from each provider's own login, alongside their org's
    # Hanzo-routed inference. These come from different ledgers and mean different
    # things, so every row is LABELLED by source, by scope and by availability, and
    # THE TWO ARE NEVER SUMMED — a plan's percentage is not money, and a provider's
    # own spend is not a Hanzo charge. The rows sit side by side and say what they
    # are.
    # One resolver fixes the window for both halves, so the two sets always cover
    # the same period. range is one of 1h, 24h, 7d or 30d and defaults to 24h;
    # anything else is 400 rather than a silent substitution. A ledger that cannot
    # answer reports available:false instead of a zero that would read as "no usage".
    get_link_usage_summary(req: summaryIn) returns (rep: summaryResp)
    # Returns the caller org's currently connected bot nodes: what each one
    # calls itself, the platform it runs on, its agent version, when its socket was
    # established, and the capabilities and commands it reported.
    # Only this org's nodes are listed — the org is half of every key in the table it
    # reads — and only nodes attached to THIS replica, because the list is of live
    # sockets rather than of registrations. The capability and command lists are the
    # node's own self-report: useful to show, never load-bearing, because what a node
    # may actually be asked to do is decided at the socket against the deployment's
    # allowlist.
    get_node() returns (rep: nodesView)
    # Returns the canonical HIP-0310 §6.1 hanzo-open-ai-market-rates/v1
    # 7-resource reference rate schedule used by SI @ Home nodes and PoUI verifiers.
    # Safe for anonymous read.
    get_node_si_at_home_market_rates() returns (rep: siAtHomeMarketRatesOut)
    # Returns the HIP-0310 / ZIP-0095 SI @ Home & Uniform-Subspace Evo
    # public relay status, canonical Hanzo Mainnet (chainID 36963) contract addresses,
    # uniform-subspace invariants, and live aggregate counters. Safe for anonymous read.
    get_node_si_at_home_status() returns (rep: siAtHomeStatusOut)
    # Returns the caller org's clusters from both sources: the managed
    # clusters projected from Visor's node pools, and the BYO clusters attached to the
    # caller's project. A Visor outage costs the managed half only — the BYO half
    # still lists, because a page that 502s on an optional provider is worse than a
    # page that shows what it can.
    listClusters() returns (rep: clusterList)
    # Returns every BYOC cloud provider registered under the caller's
    # org in Cloud's native Postgres compute store. Secret material is never returned.
    listComputeProviders() returns (rep: providerList)
    # Returns the caller org's active fleet machine reservations
    # (or full history when include_expired=true) alongside computed per-target
    # availability and next_free_at timestamps.
    listComputeReservations(req: listReservationsIn) returns (rep: reservationList)
    # Returns every compute unit the caller's org has, from every source, each
    # carrying its latest utilization: agent run-targets, the BYO machines that dialed
    # in, attached BYO clusters and Visor-provisioned machines.
    # A unit with a live snapshot of its own keeps it; the rest are overlaid from the
    # utilization series, and only when the sample agrees about the SOURCE — two planes
    # could mint the same unit id, and a board must never show one machine's load on
    # another's row. BYO GPU units also carry their gpu-jobs queue depth. Every source
    # is folded in independently: a broken one costs its own rows and nothing else.
    listFleet() returns (rep: fleetBoard)
    # Returns the caller org's active fleet machine reservations
    # (or full history when include_expired=true) alongside computed per-target
    # availability and next_free_at timestamps.
    listFleetReservations(req: listReservationsIn) returns (rep: reservationList)
    # Returns the caller org's utilization series, oldest first.
    # A rejected narrower is a 400 carrying its own reason (the vocabulary is ours and
    # safe to echo); a warehouse failure is logged and answered 503 "unavailable",
    # because a chart that silently reads "no load" when the truth is "we cannot tell"
    # is worse than one that says so. An ABSENT warehouse is different again: it returns
    # an empty series, which renders honestly as "no samples yet".
    listFleetSamples(req: sampleQuery) returns (rep: sampleList)
    # Returns the caller org's BYO machines — the ones that dialed in
    # via `hanzo link` — with everything each host reported about itself. The Machines
    # and GPUs pages fold the same data into their normalized shapes; this is the
    # canonical raw list a fleet view (or the CLI's `status`) reads.
    listFleetWorkers() returns (rep: workerList)
    # Returns one row per physical accelerator the caller's org has, derived
    # from its real GPU machines (the size slug says how many cards a node holds) and
    # from the accelerators BYO workers report through nvidia-smi.
    # Live telemetry is absent on Visor rows because Visor's machine object carries
    # none — an honest omission the console renders as "—", never a fabricated 0.
    listGpus() returns (rep: gpuList)
    # Lists the org's DOKS clusters (Visor, house account) folded with
    # the org's BYO clusters — ONE fleet cluster view under the unified k8s noun. A Visor
    # outage is logged and skipped so a down optional provider never hides the BYO list.
    listKubernetesClusters() returns (rep: clusterList)
    # Returns every DOKS worker node in the org's clusters as a machine —
    # the SAME set the fleet folds in (managedMachines), exposed directly under the k8s
    # noun. House account (hanzo-org cluster tag) + BYOC, deduped by Visor.
    listKubernetesNodes() returns (rep: nodeList)
    # Returns every agent↔machine binding in the caller's org — which
    # machines are running which cloud Agent, with vm's own reconciled status.
    listMachineAgents() returns (rep: bindingList)
    # Returns every machine the caller's org has — Visor's registry, the
    # live DigitalOcean droplets and the DOKS worker nodes (deduped into one union),
    # plus the BYO machines that dialed in via `hanzo link` (provider "byo").
    # A source Visor cannot answer for is logged and skipped, never an error: one
    # wedged upstream must not hide the machines the other sources can see.
    listMachines(req: machineQuery) returns (rep: machineList)
    # Returns the caller org's physical GPUs across all devices (linked
    # /v1/devices nodes, dialed-in BYO workers, and Visor-provisioned cloud GPU
    # machines), each as an independently addressable GPU object. Multi-GPU devices
    # emit one entry per accelerator (index 0..N-1); legacy single-GPU devices
    # synthesize index 0; CPU-only devices emit none.
    # Supports query filters ?device_id=, ?backend=, ?idle=true, ?min_memory_gb=,
    # ?include_offline=true, and ?all=true. By default, duplicate registrations for
    # the same physical (hostname, index, backend) collapse to the freshest active
    # registration and stale offline BYO worker rows are omitted.
    listOrgGpus(req: gpuQuery) returns (rep: orgGPUList)
    # Updates the opt-in sharing scope (`private`, `devices`, `team`, or
    # `org`) of one of the signed-in person's own KMS-sealed API key accounts. Strictly
    # owner-only: another person's account answers 404. Never exposes key values. Audited.
    patch_devices_accounts_by_id_share(req: AccountShare) returns (rep: Account)
    # Turns on or off teammates' jobs running on one of the signed-in person's
    # own active devices. It is the one switch for that: a job a teammate sent runs on a
    # person's machine only when its owner turned this on, and sharing a model or a scope
    # does not. Off at link. Owner-only (another person's device answers 404), refused for
    # the org's fleet, whose devices the org owns, and audited.
    patch_devices_by_id_jobs(req: DeviceJobs) returns (rep: Device)
    # Sets the opt-in sharing scope (`private`, `devices`, `team`, `org`,
    # or `network`) of one of the signed-in person's own active devices. Strictly
    # owner-only: another person's device answers 404. Setting `network` opts only
    # the device's public compute capability into the sandboxed community pool and
    # never exposes personal provider accounts or shell execution. Audited.
    patch_devices_by_id_share(req: DeviceShare) returns (rep: Device)
    # Updates the opt-in sharing scope (`private`, `team`, or `org`) of
    # one of the caller's own linked accounts.
    # Strictly owner-only: another user's or another org's id answers 404 so cross-scope
    # probes cannot confirm existence. Sharing is opt-in and defaults to `private`.
    patch_link_by_id_share(req: shareLinkReq) returns (rep: linkView)
    # Links a device to the caller, or refreshes the device that already
    # holds the same ed25519 device key and answers with its existing id. A person's
    # token links a personal device (desktop, mobile, tablet, browser, cli, or node);
    # the org's application identity links a fleet node the org owns, and links only
    # kind `node`. Identity comes from the validated token, never the body. A person
    # holds at most 25 active devices and links 10 new ones an hour; the org's fleet
    # holds at most 1024 and links 128 an hour.
    post_devices(req: DeviceLink) returns (rep: DeviceLinked)
    # Seals a provider API key into KMS and records a reference to it.
    # KMS keeps the value at kms://orgs/<org>/users/<person>/providers/<provider>/<id>;
    # the row keeps that path, the label and a fingerprint, and nothing else. The value
    # is in no response, log, trace or audit field, and not even the owner can read it
    # back: the gateway resolves it at call time. Only `kind: "key"` is accepted, for a
    # provider that takes a key.
    post_devices_accounts(req: AccountNew) returns (rep: Account)
    # Looks up where a session may run on a linked device and takes
    # the exclusive lease for it; it is the lookup the /v1/dev execution field calls,
    # and frames then flow to the device, not through cloud. It grants when:
    # - the caller owns the device (desktop login with `desktop` class, or desktop/cli
    # `local_ai` engine with `local_ai` class), OR
    # - the caller is a validated member of the SAME org and the owner explicitly
    # shared the device and provider with the `team` or `org`.
    # Cross-org callers and non-owners targeting `private`, `devices`, or revoked
    # devices answer 404 (fail-closed). Every grant and refusal is audited with both
    # caller subject and device owner. A refusal carries `code`: revoked (410),
    # class (403), no_endpoint, offline, not_ready, not_shared (409/403), busy (409).
    post_devices_by_id_dispatch(req: SourceDispatch) returns (rep: SourceRoute)
    # Records that a device is alive and what its providers can do, and
    # answers the interval and usage level. The beat document is signed by the device
    # key, so a stolen token alone cannot impersonate it or rewrite what it reports: a
    # bad or missing signature is 401. A revoked device is answered 410 and should stop
    # beating; its key cannot link again. A device is online for 90 seconds after a
    # beat; beats closer than 10 seconds are refused 429. A fleet device advertises no
    # zap. Providers are state only and carry no token, email or key material.
    post_devices_by_id_heartbeat(req: SourceBeat) returns (rep: SourceBeatReply)
    # Revokes up to 1024 of the org's fleet devices at once, for an org
    # admin acting in their own org; anyone else is 403. Each revoked key cannot link
    # again, and each revoke is audited. An id that names no fleet device of the org
    # is answered in missing, never as another person's device.
    post_devices_revoke(req: FleetRevoke) returns (rep: FleetRevoked)
    # Registers a signed-in AI provider account on a machine.
    # It records that a developer has signed into one provider account on one
    # machine — a Claude Max or ChatGPT Plus subscription, a Hanzo key, a raw
    # provider key — and answers 201 with the stored link. Re-reporting the same
    # (machine, provider, account) UPDATES that link rather than creating a second,
    # so a collector may call this on every heartbeat. machine and provider are
    # required (400 otherwise), as is a valid kind, and every field is
    # length-bounded. Scoped to the caller: a validated principal and a non-empty
    # org, else 403, so a caller writes only their OWN accounts within their own org.
    post_link(req: enrollReq) returns (rep: linkView)
    # Imports explicitly opted-in metadata from an active Muse
    # link in a configured pilot org. Device observations affect source coverage,
    # not event or session identity. No prompts, logs or usage counters are accepted.
    post_link_activity(req: activityBatch) returns (rep: activityReceipt)
    # Records the signed-in person's consent to import Muse activity metadata.
    # The server records it, audited, and an import is accepted only for an account that has it.
    # Asserting consent in a batch grants nothing. Imported events are kept for 90 days from the
    # moment they are stored. Granting again is a no-op that returns the first grant. A support
    # session cannot grant it.
    post_link_activity_consent() returns (rep: activityConsent)
    # Logs out every account on one machine and stops its sessions.
    # It revokes every one of the caller's accounts on one machine and stops the
    # agent sessions they were running, answering with how many of each. This is the
    # "I lost that laptop" button. Revoked links are RETAINED, not deleted, so usage
    # history and the audit trail survive a log-out — the rows come back in the
    # response with their new status. The session stop reaches only the REVOKING
    # user's own sessions, so a shared machine name can never be used to stop a
    # co-tenant's work, and a stop that fails does not fail the revoke: the revoked
    # row is the durable truth and the count then honestly reports fewer. A machine
    # with nothing left to revoke is 404.
    post_link_devices_by_machine_revoke(req: link_machineRef) returns (rep: revokeResp)
    # Reports usage samples from the device collector.
    # It ingests a batch of usage samples and answers with how many were accepted,
    # whether history was durably stored, and the links they refreshed. A report
    # also REFRESHES one link per distinct (machine, provider, account) it names, so
    # a running collector keeps the accounts overview current without a separate
    # registration call.
    # A caller can only ever report for THEMSELVES: org and subject come from the
    # validated bearer, never from the body, so no sample can be attributed to
    # another user or tenant. History is FAIL-SOFT and stored says which happened —
    # a warehouse outage still accepts the report and refreshes the links rather
    # than failing the device, and answers 202 either way. Send either one sample
    # inline or up to 256 in samples; an empty batch or an over-long one is 400, as
    # is a provider, window class or kind outside the closed vocabulary — an
    # unrecognized window is refused rather than rewritten, because a silently
    # reclassified sample would fill a dashboard with a class nobody reported.
    post_link_usage(req: ingestReq) returns (rep: ingestResp)
    # Asks one of the caller org's connected machines to execute a declared
    # command (such as computer control, browser proxy, or local MCP tool call) and
    # returns the node's JSON answer. Projected into POST /v1/mcp so mobile apps,
    # cloud agents, and third-party MCP clients can control linked machines securely
    # under the caller's IAM-validated organization.
    post_node_by_id_call(req: callNodeIn) returns (rep: invokeView)
    # Validates a node identifier and public payout wallet address (0x 40-hex
    # EVM or hanzo1... Bech32, rejecting private keys, mnemonics, and whitespace), records
    # the binding on the relay, and returns a QR pairing URI for PouiSettlement.
    post_node_si_at_home_bind(req: siAtHomeBindIn) returns (rep: siAtHomeBindOut)
    # Validates a Uniform-Subspace Evo contribution (zero routed-expert
    # diffs, orthogonal leak <= 10 ppm, cosine trust >= 2500 bps, valid node ID, 20-byte
    # EVM recipient, non-zero hashes), computes its exact 241+N byte SHA-256 digest
    # matching EvoEpochRegistry.sol and hanzod byte-for-byte, and rejects duplicate
    # replays with 409 Conflict.
    post_node_si_at_home_evo_commit(req: siAtHomeEvoCommitIn) returns (rep: siAtHomeEvoCommitOut)
    # Validates a Proof-of-Useful-Intelligence (PoUI) work receipt,
    # computes its canonical SHA-256 PouiReceiptDomain digest matching PouiSettlement.sol
    # and hanzod byte-for-byte, rejects duplicate replays with 409 Conflict, and accounts
    # the deterministic capped $AI micro-unit reward.
    post_node_si_at_home_receipts(req: siAtHomeReceiptIn) returns (rep: siAtHomeReceiptOut)
    # Records a BYO worker's live GPU utilization into the SAME series the
    # fleet board overlays. The org is the validated principal and source/kind are fixed
    # server-side, so a worker names only its own metrics — never another tenant or
    # another source. Answers 202: the warehouse write is DETACHED (its own bounded
    # context, never in the response path), so a slow or absent warehouse cannot stall a
    # heartbeat.
    recordFleetSample(req: sampleIngest) returns (rep: sampleAccepted)
    # Submits a workload onto the caller org's canonical "gpu" namespace,
    # targeting either a specific GPU/device or the shared org "gpu" lane. Uses the
    # workflow plane's IAM-vouched HMAC seal and org-member admission.
    runGpu(req: gpuRunReq) returns (rep: jobSubmitted)
    # Submits a workload pinned to one GPU ("<device_id>:<index>") or
    # device ("<device_id>") onto the caller org's canonical "gpu" namespace.
    runGpuById(req: gpuRunByIDReq) returns (rep: jobSubmitted)
    # Resizes a node pool to an absolute node count and returns the pool as
    # Visor reports it after the change.
    scaleNodePool(req: poolScale) returns (rep: nodePoolView)
    # Enqueues a job onto the caller org's canonical `gpu` fleet queue —
    # targeting a specific linked machine (`gpu: "dev_…"` → queue `gpu:dev_…`) or broadcasting
    # on `gpu` when `gpu` is omitted. `type` defaults to `research.bench` when
    # omitted. Idempotent on `id`: re-submitting an existing job id returns that job
    # without duplicating or resetting an active claim.
    submitFleetJob(req: jobSubmit) returns (rep: jobSubmitted)
    # Detaches the agent runtime from one of the caller org's
    # machines. The machine stays — this halts the bot, it does not terminate the
    # compute. Answers 204.
    unbindMachineAgent(req: machineRef)
    # Registers or updates a BYOC cloud provider for the caller's org
    # in Cloud's native Postgres compute store. Admin-gated because provider rows
    # authorize infrastructure provisioning.
    upsertComputeProvider(req: providerUpsertReq) returns (rep: providerView)
}

# ---------------------------------------------------------------------
# 79 op(s) here. What follows is what this schema does not carry.
#
# dropped (2) — the value does not cross, and nothing fails:
#   clusterDetailView.clusterView  compute.clusterView  (promoted, not carried)
#   ingestReq.readingReq  link.readingReq  (promoted, not carried)
#
# blocked (6) — the op is absent; the field has no wire form:
#   getFleetJob  gpuJob.Progress  compute.gpuProgress  (reaches one)
#   getGpuQueueJob  gpuJob  compute.gpuJob  (reaches one)
#   getOrgGpu  gpuDetail.ActiveJob  compute.gpuJob  (reaches one)
#   listFleetJobs  jobList.Jobs  []compute.gpuJob  (no wire form)
#   listGpuAlerts  gpuAlertList.Alerts  []interface {}  (no wire form)
#   listGpuQueue  jobList  compute.jobList  (reaches one)
#
# opaque (45) — crosses, arrives without its name:
#   AccountList.Accounts  device.Account (list element)
#   AccountsUsage.Accounts  link.RoutedUsage (list element)
#   AccountsUsage.Total  link.AccountsTotal
#   Device.GPUs  device.DeviceGPU (list element)
#   Device.Providers  device.SourceProvider (list element)
#   DeviceLink.GPUs  device.DeviceGPU (list element)
#   DeviceList.Devices  device.Device (list element)
#   RoutePlan.Candidates  link.RouteCandidate (list element)
#   RoutePlan.Primary  link.RouteCandidate
#   UsageView.Rows  device.UsageRow (list element)
#   UsageView.Snapshots  device.ProviderUsage (list element)
#   activityBatch.Events  link.activityEvent (list element)
#   bindingList.AgentBindings  compute.agentBinding (list element)
#   boardResp.Current  link.readingView (list element)
#   boardResp.Windows  link.readingView (list element)
#   clusterDetailView.Nodes  compute.machineView (list element)
#   clusterList.Clusters  compute.clusterView (list element)
#   clusterList.Degraded  compute.sourceFailure (list element)
#   clusterView.NodePools  compute.nodePoolView (list element)
#   createClusterReq.NodePool  struct { Name string "json:\"name,omitempty\""; Size string "json:\"size\""; Count int "json:\"count\"" }
#   deviceView.Accounts  link.linkView (list element)
#   fleetBoard.Degraded  compute.sourceFailure (list element)
#   fleetBoard.Units  compute.fleetUnit (list element)
#   gpuList.GPUs  compute.gpuView (list element)
#   ingestReq.Samples  link.readingReq (list element)
#   ingestResp.Links  link.linkView (list element)
#   linkList.Devices  link.deviceView (list element)
#   linkList.Links  link.linkView (list element)
#   machineList.Machines  compute.machineView (list element)
#   machineView.Binding  compute.agentBinding
#   nodeList.Nodes  compute.machineView (list element)
#   nodesView.Nodes  node.nodeView (list element)
#   orgGPUList.Degraded  compute.sourceFailure (list element)
#   orgGPUList.GPUs  compute.GPU (list element)
#   providerList.Providers  compute.providerView (list element)
#   reservationList.Availability  compute.TargetAvailability (list element)
#   reservationList.Reservations  compute.FleetReservation (list element)
#   revokeResp.Links  link.linkView (list element)
#   sampleList.Samples  compute.sampleView (list element)
#   siAtHomeStatusOut.Contracts  node.siAtHomeContractsView
#   siAtHomeStatusOut.Subspace  node.siAtHomeSubspaceView
#   summaryResp.Account  link.sourceState
#   summaryResp.Hanzo  link.sourceState
#   summaryResp.Rows  link.totalView (list element)
#   workerList.Workers  compute.byoWorker (list element)
#
# renamed (5) — spelled differently here than on every other surface:
#   get_node_si-at-home_market-rates  ->  get_node_si_at_home_market_rates
#   get_node_si-at-home_status  ->  get_node_si_at_home_status
#   post_node_si-at-home_bind  ->  post_node_si_at_home_bind
#   post_node_si-at-home_evo_commit  ->  post_node_si_at_home_evo_commit
#   post_node_si-at-home_receipts  ->  post_node_si_at_home_receipts
