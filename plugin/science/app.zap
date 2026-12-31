# Generated from typed ops. Do not edit.
# Every struct and method below is derived from one op's In and Out, and
# every offset from the layout the op-call plane encodes against.

package science

struct ActivityView {
    Subject   text        @0
    ID        text        @8
    From      text        @16
    To        text        @24
    Days      list<bytes> @32
    Totals    bytes       @40
    Available bool        @48
    Source    text        @56
    Note      text        @64
}

struct AgentDeleteIn {
    AgentID text @0
    Org     text @8
}

struct AgentDeleteOut {
    Deleted bool @0
    AgentID text @8
    Status  text @16
}

struct AgentHeartbeatIn {
    Org            text  @0
    AgentHeartbeat bytes @8
}

struct AgentHeartbeatOut {
    Visibility text  @0
    Agent      bytes @8
}

struct Analysis {
    Trial               text        @0
    Metric              text        @8
    Alpha               f64         @16
    Outcomes            list<bytes> @24
    Winner              text        @32
    ExposedTotal        i64         @40
    PolicyVersions      list<u64>   @48
    LegacyFallbackCount i64         @56
}

struct BenchmarkBoardOut {
    Entries       list<bytes> @0
    Total         i64         @8
    VerifiedOnly  bool        @16
    DAODefaultPct i64         @24
}

struct BenchmarkCardOut {
    Entry   bytes @0
    Receipt bytes @8
}

struct BenchmarkChallengeIn {
    WorkKind text @0
    Model    text @8
    Quant    text @16
}

struct BenchmarkChallengeOut {
    ChallengeID text @0
    WorkID      text @8
    WorkKind    text @16
    Suite       text @24
    Nonce       text @32
    Payload     text @40
    Model       text @48
    Quant       text @56
    MinTokens   i64  @64
    IssuedAt    i64  @72
    ExpiresAt   i64  @80
}

struct BenchmarkIDIn {
    ID text @0
}

struct BenchmarkListQuery {
    GPUVendor         text @0
    GPUArch           text @8
    Model             text @16
    Quant             text @24
    IncludeUnverified text @32
    Limit             i64  @40
}

struct BenchmarkRun {
    Eval      text        @0
    Benchmark text        @8
    Status    text        @16
    Items     i64         @24
    Created   text        @32
    Updated   text        @40
    Arms      list<bytes> @48
    Pair      bytes       @56
    Reason    text        @64
}

struct BenchmarkSubmitIn {
    ChallengeID              text @0
    Nonce                    text @8
    DeviceID                 text @16
    SigAlg                   text @24
    PQPublicKey              text @32
    Signature                text @40
    BinarySHA256             text @48
    BinaryVersion            text @56
    OutputSHA256             text @64
    OutputSample             text @72
    HardwareAttestationQuote text @80
    GPUVendor                text @88
    GPUName                  text @96
    GPUArch                  text @104
    GPUCount                 i64  @112
    VRAMMB                   i64  @120
    DriverVersion            text @128
    RuntimeBackend           text @136
    CPUArch                  text @144
    RAMGB                    i64  @152
    OS                       text @160
    Model                    text @168
    Quant                    text @176
    EngineVersion            text @184
    ContextLen               i64  @192
    PrefillTokPerSec         f64  @200
    DecodeTokPerSec          f64  @208
    TTFTMs                   f64  @216
    TotalTokens              i64  @224
    VRAMPeakMB               i64  @232
}

struct BenchmarkSubmitOut {
    Submission bytes @0
    Receipt    bytes @8
    Rank       i64   @16
    ShareURL   text  @24
}

struct BenchmarkSummaryOut {
    Cohorts list<bytes> @0
    Total   i64         @8
}

struct BenchmarksIn {
    Project        text @0
    Q              text @8
    Org            text @16
    IncludePrivate bool @24
}

struct BenchmarksOut {
    Visibility text        @0
    Data       list<bytes> @8
    Total      i64         @16
}

struct BetaBoard {
    Rows      list<bytes> @0
    You       bytes       @8
    Of        i64         @16
    Tokens    bool        @24
    Referrals bool        @25
}

struct Board {
    Scope   bytes       @0
    Range   bytes       @8
    Totals  bytes       @16
    Series  list<bytes> @24
    ByModel list<bytes> @32
    Other   bytes       @40
    Latency bytes       @48
}

struct BountyAwardIn {
    ID           text @0
    Org          text @8
    User         text @16
    Handle       text @24
    Email        text @32
    Kind         text @40
    Target       text @48
    Summary      text @56
    Points       i64  @64
    CreditsCents i64  @72
}

struct BountyAwardOut {
    Award     bytes @0
    Hunter    bytes @8
    EmailSent bool  @16
}

struct BountyBoard {
    Available    bool        @0
    Hunters      list<bytes> @8
    RecentAwards list<bytes> @16
    Self         bytes       @24
}

struct CanonicalBenchmarkSpec {
    ID                             text       @0
    ProgramID                      text       @8
    Name                           text       @16
    Version                        text       @24
    Description                    text       @32
    Tracks                         list<text> @40
    AblationArms                   list<text> @48
    EfficiencyAndAttributionFields list<text> @56
    RequiredIntegrityGates         list<text> @64
}

struct CanonicalProtocolSpec {
    ID                     text       @0
    Name                   text       @8
    Version                text       @16
    Description            text       @24
    LoopSteps              list<text> @32
    HardInvariants         bytes      @40
    RequiredIntegrityGates list<text> @48
    ExpectedRunsEndpoint   text       @56
    FairQueueName          text       @64
}

struct ChainOut {
    Status       text        @0
    Cached       bool        @8
    FetchedAt    text        @16
    Detail       text        @24
    ZooMainnet   bytes       @32
    HanzoMainnet bytes       @40
    QChain       bytes       @48
    Quasar       bytes       @56
    PoAIAnchors  list<bytes> @64
    Governance   bytes       @72
}

struct ChallengesIn {
    Status         text @0
    Domain         text @8
    Q              text @16
    Org            text @24
    IncludePrivate bool @32
}

struct ChallengesOut {
    Visibility text        @0
    Data       list<bytes> @8
    Total      i64         @16
}

struct ClaimLeaseIn {
    Family     text @0
    Gen        text @8
    Org        text @16
    Holder     text @24
    AgentID    text @32
    Work       text @40
    Node       text @48
    JobID      text @56
    Track      text @64
    Mode       text @72
    TTLSeconds i64  @80
    Force      bool @88
}

struct CommonsArtifact {
    ID                 text       @0
    Kind               text       @8
    SubKind            text       @16
    Name               text       @24
    Description        text       @32
    Creator            text       @40
    Scope              text       @48
    CompatibleModels   list<text> @56
    ParentSHA256       text       @64
    ArtifactSHA256     text       @72
    VerificationStatus text       @80
    SchemaVersion      text       @88
    EntryCount         i64        @96
    LinkedStudies      list<text> @104
    Tags               list<text> @112
    Monetization       bytes      @120
    PrivacyGuarantee   text       @128
}

struct CommonsIDIn {
    ID             text @0
    Org            text @8
    IncludePrivate bool @16
}

struct CommonsIn {
    Kind            text @0
    CompatibleModel text @8
    Q               text @16
    Org             text @24
    IncludePrivate  bool @32
}

struct ConfirmWeightAuditIn {
    Family       text @0
    Gen          text @8
    Org          text @16
    ArtifactKey  text @24
    WeightSHA256 text @32
    Confirmed    bool @40
    Note         text @48
}

struct ContributionsIn {
    Kind           text @0
    Contributor    text @8
    Domain         text @16
    Q              text @24
    Org            text @32
    IncludePrivate bool @40
}

struct ContributionsOut {
    Visibility text        @0
    Data       list<bytes> @8
    Total      i64         @16
}

struct DAOAllocationUpdate {
    DAODefaultPct i64 @0
}

struct DatasetsIn {
    Domain         text @0
    Q              text @8
    Org            text @16
    IncludePrivate bool @24
}

struct DatasetsOut {
    Visibility text        @0
    Data       list<bytes> @8
    Total      i64         @16
}

struct EvaluationsIn {
    Model          text @0
    Benchmark      text @8
    Study          text @16
    Split          text @24
    Outcome        text @32
    Q              text @40
    Org            text @48
    IncludePrivate bool @56
}

struct EvaluationsOut {
    Visibility text        @0
    Data       list<bytes> @8
    Total      i64         @16
}

struct EvolutionRoundOut {
    Visibility text  @0
    Network    text  @8
    Round      bytes @16
}

struct EvolutionRoundsOut {
    Visibility  text        @0
    Network     text        @8
    ActiveRound bytes       @16
    Rounds      list<bytes> @24
    Total       i64         @32
}

struct ExperimentsIn {
    Project        text @0
    Kind           text @8
    Subject        text @16
    Status         text @24
    Q              text @32
    Org            text @40
    IncludePrivate bool @48
}

struct ExperimentsOut {
    Visibility text        @0
    Data       list<bytes> @8
    Total      i64         @16
}

struct FamiliesIn {
    Species        text @0
    Family         text @8
    Q              text @16
    Org            text @24
    IncludePrivate bool @32
}

struct FamilyIDIn {
    Family         text @0
    Org            text @8
    IncludePrivate bool @16
}

struct FederatedOut {
    Visibility     text        @0
    Mode           text        @8
    Specifications list<bytes> @16
    Rounds         list<bytes> @24
    TotalRounds    i64         @32
    Aggregation    bytes       @40
    GovernanceURL  text        @48
}

struct FleetIn {
    Org         text @0
    Status      text @8
    TargetModel text @16
    MachineID   text @24
    Phase       text @32
}

struct FleetOut {
    GeneratedAt text        @0
    Org         text        @8
    Visibility  text        @16
    Summary     bytes       @24
    Agents      list<bytes> @32
    Alerts      list<bytes> @40
    Leases      list<bytes> @48
}

struct GalaxyView {
    Available bool       @0
    Center    bytes      @8
    Bands     list<text> @16
    Stars     bytes      @24
    Self      text       @32
}

struct GenerationIDIn {
    Family         text @0
    Gen            text @8
    Org            text @16
    IncludePrivate bool @24
}

struct HealthOut {
    OK        bool  @0
    Subsystem text  @8
    Upstreams bytes @16
}

struct HypothesesIn {
    Project        text @0
    Status         text @8
    Q              text @16
    Org            text @24
    IncludePrivate bool @32
}

struct HypothesesOut {
    Visibility text        @0
    Data       list<bytes> @8
    Total      i64         @16
}

struct LeaderboardView {
    Scope     text        @0
    Subject   text        @8
    Metric    text        @16
    Period    text        @24
    Start     text        @32
    End       text        @40
    Rows      list<bytes> @48
    Self      bytes       @56
    Total     i64         @64
    Available bool        @72
    Source    text        @80
}

struct LeaseOut {
    Visibility text  @0
    Lease      bytes @8
}

struct ListEvolutionDeltasIn {
    RoundID text @0
    Status  text @8
    Limit   i64  @16
}

struct MemoryBank {
    ID               text       @0
    Name             text       @8
    Description      text       @16
    Scope            text       @24
    Kind             text       @32
    CompatibleModels list<text> @40
    SchemaVersion    text       @48
    EntryCount       i64        @56
    ArtifactSHA256   text       @64
    LinkedStudies    list<text> @72
    Verified         bool       @80
    Monetization     bytes      @88
    PrivacyGuarantee text       @96
}

struct MemoryBankIDIn {
    ID             text @0
    Org            text @8
    IncludePrivate bool @16
}

struct MemoryBanksIn {
    Kind            text @0
    CompatibleModel text @8
    Q               text @16
    Org             text @24
    IncludePrivate  bool @32
}

struct MemoryBanksOut {
    Visibility text        @0
    Data       list<bytes> @8
    Total      i64         @16
}

struct ModelArtifactsOut {
    Visibility   text        @0
    ID           text        @8
    Name         text        @16
    Family       text        @24
    Status       text        @32
    Availability text        @40
    Certified    bool        @48
    Data         list<bytes> @56
    Total        i64         @64
}

struct ModelIDIn {
    ID             text @0
    Org            text @8
    IncludePrivate bool @16
}

struct ModelsIn {
    Family         text @0
    Tier           text @8
    Status         text @16
    Q              text @24
    Org            text @32
    IncludePrivate bool @40
}

struct NetworkOut {
    Visibility         text  @0
    Network            text  @8
    ChainID            i64   @16
    HanzoChainID       i64   @24
    Asset              text  @32
    Chain              bytes @40
    Federated          bytes @48
    CommonsTotal       i64   @56
    MemoryBanksTotal   i64   @64
    ContributionsTotal i64   @72
    ChallengesTotal    i64   @80
    VerificationsTotal i64   @88
    RewardsTotal       i64   @96
    Governance         bytes @104
    Endpoints          bytes @112
}

struct OptimizationsIn {
    Model          text @0
    Domain         text @8
    Study          text @16
    Q              text @24
    Org            text @32
    IncludePrivate bool @40
}

struct OptimizationsOut {
    Visibility text        @0
    Data       list<bytes> @8
    Total      i64         @16
}

struct PapersIn {
    Study          text @0
    Q              text @8
    Org            text @16
    IncludePrivate bool @24
}

struct PapersOut {
    Visibility text        @0
    Data       list<bytes> @8
    Total      i64         @16
}

struct PayoutsOut {
    Receipts                 list<bytes> @0
    TotalGrossMicroUSD       i64         @8
    TotalContributorMicroUSD i64         @16
    TotalResearchMicroUSD    i64         @24
    Allocation               bytes       @32
}

struct Preset {
    Name  text       @0
    Owner text       @8
    Arms  list<text> @16
    Rank  list<text> @24
    Panel i64        @32
    Note  text       @40
    At    bytes      @48
    By    text       @56
}

struct Program {
    Project          text       @0
    ID               text       @8
    Name             text       @16
    Owner            text       @24
    Charter          text       @32
    ComputeBudgetUSD f64        @40
    ComputeSpentUSD  f64        @48
    AcceptancePolicy bytes      @56
    Surfaces         list<text> @64
    BuiltIn          bool       @72
    CreatedBy        text       @80
    CreatedAt        text       @88
    UpdatedAt        text       @96
}

struct PulseView {
    Available bool        @0
    Days      list<text>  @8
    Hours     list<text>  @16
    Tokens    bytes       @24
    Orgs      bytes       @32
    Signups   bytes       @40
    Referred  bytes       @48
    Models    bytes       @56
    Variety   bytes       @64
    Tries     list<bytes> @72
    Missing   list<text>  @80
}

struct ReceiptsIn {
    Kind           text @0
    Model          text @8
    RunID          text @16
    Q              text @24
    Org            text @32
    IncludePrivate bool @40
}

struct ReceiptsOut {
    Visibility text        @0
    Data       list<bytes> @8
    Total      i64         @16
}

struct ReleaseIndexIn {
    Species        text @0
    Family         text @8
    Status         text @16
    Confirmed      text @24
    Org            text @32
    IncludePrivate bool @40
}

struct ReleaseIndexOut {
    Visibility text        @0
    Summary    bytes       @8
    Data       list<bytes> @16
    ByLineage  list<bytes> @24
    Total      i64         @32
}

struct ReleaseLeaseIn {
    Family       text @0
    Gen          text @8
    Org          text @16
    Holder       text @24
    AgentID      text @32
    Track        text @40
    FencingToken i64  @48
    Force        bool @56
}

struct ReleasesIn {
    Family         text @0
    Model          text @8
    Status         text @16
    Certified      text @24
    Q              text @32
    Org            text @40
    IncludePrivate bool @48
}

struct ReleasesOut {
    Visibility text        @0
    Summary    bytes       @8
    Data       list<bytes> @16
    Total      i64         @24
}

struct RenewLeaseIn {
    Family       text @0
    Gen          text @8
    Org          text @16
    Holder       text @24
    AgentID      text @32
    Track        text @40
    FencingToken i64  @48
    TTLSeconds   i64  @56
    Work         text @64
    Node         text @72
    JobID        text @80
}

struct ReplicationsIn {
    Model          text @0
    Benchmark      text @8
    ReplicatedFrom text @16
    Org            text @24
    IncludePrivate bool @32
}

struct ReplicationsOut {
    Visibility text        @0
    Data       list<bytes> @8
    Total      i64         @16
}

struct ResearchAllocationUpdate {
    ResearchAllocationPct i64 @0
}

struct ResearchAllocationView {
    ResearchAllocationPct i64  @0
    ContributorPct        i64  @8
    DAODefaultPct         i64  @16
    Source                text @24
    UpdatedAt             i64  @32
}

struct RewardsIn {
    Status         text @0
    Kind           text @8
    Recipient      text @16
    Org            text @24
    IncludePrivate bool @32
}

struct RewardsOut {
    Visibility       text        @0
    Asset            text        @8
    ChainID          i64         @16
    CreatorShareBPS  i64         @24
    ProtocolShareBPS i64         @32
    SettledOnChain   i64         @40
    LedgerRecorded   i64         @48
    Data             list<bytes> @56
    Total            i64         @64
}

struct RunsIn {
    Domain         text @0
    Model          text @8
    Study          text @16
    Benchmark      text @24
    Scientist      text @32
    Outcome        text @40
    Q              text @48
    Limit          i64  @56
    Cursor         text @64
    Org            text @72
    IncludePrivate bool @80
}

struct RunsOut {
    Visibility text        @0
    Data       list<bytes> @8
    Total      i64         @16
    NextCursor text        @24
}

struct ScopeIn {
    Org            text @0
    IncludePrivate bool @8
}

struct StandingView {
    Available bool        @0
    Total     i64         @8
    Scored    i64         @16
    Locked    i64         @24
    Rows      list<bytes> @32
    Self      bytes       @40
}

struct Study {
    Project             text        @0
    ID                  text        @8
    ProgramID           text        @16
    Title               text        @24
    Question            text        @32
    Mode                text        @40
    ParentStudyID       text        @48
    ExpectedRuns        list<bytes> @56
    PreregistrationHash text        @64
    PreregisteredAt     text        @72
    CreatedBy           text        @80
    CreatedAt           text        @88
    UpdatedAt           text        @96
}

struct StudyReconciliation {
    Study                    bytes       @0
    ReadyForConfirmatory     bool        @8
    Blocks                   list<text>  @16
    Expected                 list<bytes> @24
    Complete                 i64         @32
    Missing                  i64         @40
    FailedOrPartial          i64         @48
    TotalOperations          i64         @56
    ConfirmedImprovements    i64         @64
    FalsificationDiscoveries i64         @72
    ScientificCredit         i64         @80
}

struct Topology {
    Subsystem              text        @0
    DuplicateEvidenceStore bool        @8
    Surfaces               list<text>  @16
    StudyModes             list<text>  @24
    Operations             list<bytes> @32
    Programs               list<text>  @40
    Benchmarks             list<text>  @48
    Protocols              list<text>  @56
}

struct Trial {
    Project       text        @0
    ID            text        @8
    Name          text        @16
    SubjectKind   text        @24
    FlagKey       text        @32
    ExposureEvent text        @40
    MetricEvent   text        @48
    Arms          list<bytes> @56
    PolicyVersion u64         @64
    Status        text        @72
    Winner        text        @80
    CreatedBy     text        @88
    CreatedAt     text        @96
    DecidedBy     text        @104
    DecidedAt     text        @112
}

struct UpdateGenerationIn {
    Family           text        @0
    Gen              text        @8
    Org              text        @16
    Stage            text        @24
    Visibility       text        @32
    Owner            text        @40
    Workstream       text        @48
    Summary          text        @56
    DocsMarkdown     text        @64
    NextMilestone    text        @72
    SHA256Verified   list<bool>  @80
    BF16GatesPassed  list<i64>   @88
    QuantGatesPassed list<i64>   @96
    GateTotal        list<i64>   @104
    GateProgram      text        @112
    ReceiptRefs      list<text>  @120
    Formats          list<bytes> @128
    Blockers         list<text>  @136
    FencingToken     i64         @144
    Holder           text        @152
    Track            text        @160
}

struct UpdatesIn {
    Species        text @0
    Family         text @8
    Generation     text @16
    Kind           text @24
    Limit          i64  @32
    Org            text @40
    IncludePrivate bool @48
}

struct UpsertEvolutionRoundIn {
    RoundID              text      @0
    ModelID              text      @8
    Family               text      @16
    Generation           text      @24
    Status               text      @32
    BaseCheckpointSHA256 text      @40
    PromotionGate        text      @48
    MinCosine            list<f64> @56
    MaxRelFrob           list<f64> @64
    TrimFraction         list<f64> @72
    MaxNormRatio         list<f64> @80
    TargetSubspace       text      @88
    Description          text      @96
}

struct UpsertWeightAuditIn {
    Family        text      @0
    Gen           text      @8
    Org           text      @16
    ArtifactKey   text      @24
    Format        text      @32
    HFRepo        text      @40
    HFRevision    text      @48
    WeightSHA256  text      @56
    HFSHA256Match bool      @64
    DecodeTokS    list<f64> @72
    TTFTMS        list<f64> @80
    PeakVRAMGiB   list<f64> @88
    GateProgram   text      @96
    GatesPassed   i64       @104
    GatesTotal    i64       @112
    Track         text      @120
    Visibility    text      @128
    Checks        bytes     @136
}

struct VerificationsIn {
    Kind           text @0
    Status         text @8
    Model          text @16
    Org            text @24
    IncludePrivate bool @32
}

struct VerificationsOut {
    Visibility text        @0
    Data       list<bytes> @8
    Total      i64         @16
}

struct WeightAuditOut {
    Visibility text  @0
    Audit      bytes @8
}

struct ZooAncestorsOut {
    SpecimenID         text        @0
    Visibility         text        @8
    Ancestors          list<bytes> @16
    Edges              list<bytes> @24
    RootBaseModels     list<text>  @32
    PretrainingCorpora list<text>  @40
    MergedParents      list<text>  @48
    MaxDepth           i64         @56
    LineageSummary     bytes       @64
}

struct ZooClaimsIn {
    Model          text @0
    Track          text @8
    Kind           text @16
    Q              text @24
    Org            text @32
    IncludePrivate bool @40
}

struct ZooClaimsOut {
    Visibility text        @0
    Data       list<bytes> @8
    Total      i64         @16
}

struct ZooDescendantsIn {
    ID             text @0
    Relation       text @8
    Org            text @16
    IncludePrivate bool @24
}

struct ZooDescendantsOut {
    SpecimenID       text        @0
    RelationFilter   text        @8
    Visibility       text        @16
    Descendants      list<bytes> @24
    Edges            list<bytes> @32
    CountsByRelation bytes       @40
    Total            i64         @48
}

struct ZooGateUpdateIn {
    ID               text        @0
    Format           text        @8
    Label            text        @16
    Role             text        @24
    GateBinary       text        @32
    ArtifactRevision text        @40
    CheckpointSHA256 text        @48
    HardwareClass    text        @56
    HFRepo           text        @64
    Certified        list<bool>  @72
    Gates            list<bytes> @80
    Note             text        @88
}

struct ZooGenerationDetailIn {
    Gen            text @0
    Org            text @8
    IncludePrivate bool @16
}

struct ZooGenerationsOut {
    Visibility  text        @0
    Core        list<bytes> @8
    Specialists list<bytes> @16
    Total       i64         @24
}

struct ZooHomeOut {
    Visibility    text        @0
    GeneratedAt   text        @8
    DashboardURL  text        @16
    Realtime      bytes       @24
    GatePolicy    text        @32
    GateSpecs     list<bytes> @40
    KPIs          bytes       @48
    Generations   list<bytes> @56
    Specialists   list<bytes> @64
    RecentUpdates list<bytes> @72
    GPU           bytes       @80
}

struct ZooPublishDeleteIn {
    ID      text @0
    ClaimID text @8
}

struct ZooPublishUpdateIn {
    ID                  text        @0
    PublishedSummary    list<text>  @8
    PublishedClaims     list<bytes> @16
    PublishGateReceipts list<bool>  @24
}

struct ZooSpecimenIDIn {
    ID             text @0
    Org            text @8
    IncludePrivate bool @16
}

struct ZooStatusUpdateIn {
    ID            text       @0
    Status        text       @8
    Certified     list<bool> @16
    Owner         text       @24
    ETA           text       @32
    Blockers      list<text> @40
    ActiveJobID   list<text> @48
    HardwareClass text       @56
    Notes         list<text> @64
    Summary       text       @72
}

struct ZooUpdateEntry {
    ID         text @0
    Family     text @8
    ModelSlug  text @16
    Kind       text @24
    Title      text @32
    Message    text @40
    Actor      text @48
    ReceiptRef text @56
    Visibility text @64
    CreatedAt  text @72
}

struct ZooUpdatePostIn {
    Family     text @0
    ModelSlug  text @8
    Kind       text @16
    Title      text @24
    Message    text @32
    ReceiptRef text @40
    Visibility text @48
}

struct activityQuery {
    Subject text @0
    ID      text @8
    From    text @16
    To      text @24
}

struct analyzeQuery {
    ID    text @0
    Start text @8
    End   text @16
    Days  i64  @24
    Alpha f64  @32
}

struct assignQuery {
    ID      text @0
    Subject text @8
    Props   text @16
}

struct assignment {
    Trial         text  @0
    Subject       text  @8
    Arm           text  @16
    On            bool  @24
    Payload       bytes @32
    PolicyVersion u64   @40
}

struct backfillQuery {
    Before text @0
    Force  text @8
}

struct backfillResult {
    Status       text @0
    SeededBefore text @8
    Forced       bool @16
}

struct benchmarkCatalog {
    Data  list<bytes> @0
    Total i64         @8
}

struct benchmarkQuery {
    Benchmark text @0
}

struct benchmarkRef {
    ID text @0
}

struct benchmarkSpecList {
    Data  list<bytes> @0
    Total i64         @8
}

struct betaQuery {
    Limit i64 @0
}

struct boardQuery {
    Range    text @0
    Interval text @8
}

struct bountyQuery {
    Limit i64 @0
}

struct claimsIn {
    Benchmark text @0
    Model     text @8
    Provider  text @16
    Source    text @24
    Protocol  text @32
    Org       text @40
}

struct claimsOut {
    Data  list<bytes> @0
    Total i64         @8
}

struct compareQuery {
    Benchmark text @0
    A         text @8
    B         text @16
}

struct createBody {
    ID            text        @0
    Name          text        @8
    SubjectKind   text        @16
    FlagKey       text        @24
    ExposureEvent text        @32
    MetricEvent   text        @40
    Arms          list<bytes> @48
}

struct creditsFilter {
    ProgramID       text @0
    StudyID         text @8
    ExperimentGroup text @16
}

struct datasetRef {
    Name text @0
}

struct decideBody {
    ID     text @0
    Winner text @8
}

struct evaluatorList {
    Data list<bytes> @0
}

struct evaluatorReq {
    Name      text @0
    Model     text @8
    Criteria  text @16
    ScoreName text @24
}

struct evaluatorView {
    Name      text @0
    Model     text @8
    Criteria  text @16
    ScoreName text @24
    CreatedAt text @32
    UpdatedAt text @40
}

struct experimentList {
    Data  list<bytes> @0
    Total i64         @8
}

struct experimentRef {
    ID text @0
}

struct health {
    OK        bool @0
    Subsystem text @8
}

struct historyIn {
    Benchmark text @0
    Model     text @8
}

struct historyOut {
    Benchmark text        @0
    Data      list<bytes> @8
    Total     i64         @16
}

struct idRef {
    ID text @0
}

struct importIn {
    Benchmark text        @0
    Model     text        @8
    Run       text        @16
    At        text        @24
    Data      list<bytes> @32
}

struct importOut {
    Imported  i64  @0
    Benchmark text @8
    Model     text @16
    Run       text @24
    Score     f64  @32
    Claim     f64  @40
    Source    text @48
}

struct itemPage {
    Dataset text @0
}

struct leaderboard {
    Benchmark text        @0
    Direction text        @8
    Rows      list<bytes> @16
}

struct leaderboard_boardQuery {
    Scope  text @0
    Metric text @8
    Period text @16
    Limit  i64  @24
}

struct measurements {
    Org   text        @0
    By    text        @8
    Model text        @16
    Data  list<bytes> @24
}

struct operationFilter {
    ProgramID       text @0
    RunID           text @8
    StudyID         text @16
    BenchmarkID     text @24
    CandidateID     text @32
    AgentModel      text @40
    AgentHarness    text @48
    MCPClient       text @56
    ExperimentGroup text @64
    Kind            text @72
    Status          text @80
}

struct optinView {
    User bytes @0
    Org  bytes @8
}

struct orgOptinReq {
    Listed  bool @0
    Display text @8
}

struct orgOptinView {
    Listed    bool @0
    Display   text @8
    CanManage bool @16
}

struct page {
    Limit i64 @0
}

struct pairing {
    Benchmark    text @0
    A            text @8
    B            text @16
    NCommon      i64  @24
    ACorrect     i64  @32
    BCorrect     i64  @40
    RescueAOverB i64  @48
    RescueBOverA i64  @56
    NetAMinusB   i64  @64
    McnemarP     f64  @72
}

struct presetList {
    Data list<bytes> @0
}

struct presetStored {
    ServedAs text  @0
    Preset   bytes @8
    Note     text  @16
}

struct programIn {
    ID               text       @0
    Name             text       @8
    Owner            text       @16
    Charter          text       @24
    ComputeBudgetUSD f64        @32
    ComputeSpentUSD  f64        @40
    AcceptancePolicy bytes      @48
    Surfaces         list<text> @56
}

struct programList {
    Data  list<bytes> @0
    Total i64         @8
}

struct promoteIn {
    Org       text @0
    Benchmark text @8
    Model     text @16
    Source    text @24
    Protocol  text @32
}

struct promoteOut {
    Promoted  i64         @0
    Unchanged i64         @8
    From      text        @16
    Rejected  list<text>  @24
    Data      list<bytes> @32
}

struct protocolSpecList {
    Data  list<bytes> @0
    Total i64         @8
}

struct putClaimsIn {
    Data       list<bytes> @0
    Visibility text        @8
}

struct putClaimsOut {
    Recorded   i64        @0
    Rejected   list<text> @8
    Org        text       @16
    Visibility text       @24
}

struct runFilter {
    Dataset text @0
}

struct runIDRef {
    RunID text @0
}

struct runRequest {
    Dataset        text       @0
    Benchmark      text       @8
    Arms           list<text> @16
    N              i64        @24
    Candidate      text       @32
    Hypothesis     text       @40
    Study          text       @48
    Model          text       @56
    RunName        text       @64
    Limit          i64        @72
    Judge          bytes      @80
    Ref            bytes      @88
    Authorization  text       @96
    IdempotencyKey text       @104
}

struct runSummary {
    Dataset    text        @0
    Model      text        @8
    JudgeModel text        @16
    RunName    text        @24
    Items      i64         @32
    Scored     i64         @40
    AvgScore   f64         @48
    Results    list<bytes> @56
    Eval       text        @64
    Status     text        @72
}

struct runs {
    Data list<bytes> @0
}

struct scienceHealthOut {
    OK        bool @0
    Subsystem text @8
}

struct scoreConfigList {
    Data list<bytes> @0
}

struct scoreConfigReq {
    Name       text       @0
    DataType   text       @8
    MinValue   list<f64>  @16
    MaxValue   list<f64>  @24
    Categories list<text> @32
}

struct scoreConfigView {
    Name       text       @0
    DataType   text       @8
    MinValue   list<f64>  @16
    MaxValue   list<f64>  @24
    Categories list<text> @32
    CreatedAt  text       @40
    UpdatedAt  text       @48
}

struct scoreFilter {
    Name        text @0
    RunName     text @8
    TraceID     text @16
    RunID       text @24
    StudyID     text @32
    BenchmarkID text @40
    CandidateID text @48
}

struct scoreList {
    Data list<bytes> @0
}

struct scoreReq {
    Name        text      @0
    TraceID     text      @8
    RunName     text      @16
    Dataset     text      @24
    ItemID      text      @32
    DataType    text      @40
    Value       list<f64> @48
    StringValue text      @56
    Comment     text      @64
    Ref         bytes     @72
}

struct scoreView {
    ID          text  @0
    Name        text  @8
    TraceID     text  @16
    RunName     text  @24
    DataType    text  @32
    Value       f64   @40
    StringValue text  @48
    Comment     text  @56
    Ref         bytes @64
    Timestamp   text  @72
}

struct studyFilter {
    ProgramID text @0
    Mode      text @8
}

struct studyIn {
    ID            text        @0
    ProgramID     text        @8
    Title         text        @16
    Question      text        @24
    Mode          text        @32
    ParentStudyID text        @40
    ExpectedRuns  list<bytes> @48
}

struct studyList {
    Data  list<bytes> @0
    Total i64         @8
}

struct suite {
    Benchmarks  list<text> @0
    Model       text       @8
    Force       bool       @16
    RunID       text       @24
    StudyID     text       @32
    CandidateID text       @40
}

struct traceFilter {
    SessionID   text @0
    RunName     text @8
    Dataset     text @16
    RunID       text @24
    StudyID     text @32
    BenchmarkID text @40
    CandidateID text @48
}

struct userOptinReq {
    Listed bool @0
    Handle text @8
}

struct userOptinView {
    Listed bool @0
    Handle text @8
    CanSet bool @16
}

interface science {
    # Removes the named dataset of the caller's org AND all of its
    # examples, in one transaction.
    # This is not a detach: the examples are gone with the set, so a dataset cannot
    # be resurrected by re-creating the name. A name this org does not have is 404 —
    # never a silent success — and a name belonging to another tenant is the same
    # 404, because the delete is predicated on the validated org. Requires a
    # validated principal; 401 without one. Runs and scores already recorded against
    # the dataset are telemetry events and are NOT deleted with it.
    delete_eval_datasets_by_name(req: datasetRef)
    # Cleanly deregisters an autonomous agent session and
    # broadcasts an internal-only agent_heartbeat completion frame.
    delete_zoo_agents_by_agent_id(req: AgentDeleteIn) returns (rep: AgentDeleteOut)
    # Is the canonical benchmarks this arena reads — the id, title, axis, item
    # count, upstream source and direction of each, with native marking the ones the
    # standardized harness runs today. The first 14 are the public set every major
    # provider reports; the next 4 are the tests coding agents are judged on —
    # DeepSWE, Terminal-Bench 4.0, SWE-Atlas QnA and SWE-Bench Pro v2 — published as
    # claims; the rest are the Decision Suite, scored by Kai's own harness and
    # published as claims citing the research run each number came from.
    # direction is "higher" or "lower": which way a score improves, and so which way
    # the leaderboard orders its rows. Every score is a percentage; a latency is a
    # fact about serving and lives in the research plane's runs, not here.
    # These ids are the vocabulary the rest of the surface takes: a run and a claim
    # name them, and the leaderboard and compare read them from ?benchmark=. The
    # catalog is deployment-wide and identical for every caller — there is no tenant
    # in it.
    get_benchmark_catalog() returns (rep: benchmarkCatalog)
    # Lists the effective claims the caller may read, each labelled with the
    # org that made it and the user who recorded it.
    # Anyone reads the public claims. A signed-in caller also reads its own org's
    # private ones. No caller reads another org's private claims — a SuperAdmin
    # acting in that org included, since acting in an org is not membership of it.
    # Rows under org "admin" are the platform's own curated readings: the compiled
    # seed and any correction a SuperAdmin wrote.
    # Effective values only. The history of a key lives in the append-only file and
    # is not what this op is for; a list that returned every superseded row would
    # make the common question the hard one.
    get_benchmark_claims(req: claimsIn) returns (rep: claimsOut)
    # Is the ONLY valid arm-vs-arm test: it pairs the two models on the items
    # BOTH completed, and answers rescue and damage counts with an exact-McNemar p.
    # Pairing is what prevents the subset artifact — comparing one model's easy subset
    # against another's full run — so n_common, not either arm's own coverage, is the
    # number to read this by.
    # Both a and b are required. The benchmark defaults to gpqa_diamond.
    get_benchmark_compare(req: compareQuery) returns (rep: pairing)
    # Returns each model's measured score per run over time, oldest first,
    # with the change between runs.
    # This is the counterweight to a leaderboard: the board shows the latest run
    # because that is what "how good is it" means, and a single latest number cannot
    # distinguish a model that has always been strong from one that just improved,
    # or from one that regressed after a provider changed something. Both matter for
    # routing, and only one of them is visible on a board.
    # Runs with no id — attempts recorded before runs existed — group under the
    # empty run, which is honestly what they are: one undated measurement.
    get_benchmark_history(req: historyIn) returns (rep: historyOut)
    # Answers one row per model for the benchmark named — what our own
    # harness measured, beside what the vendor claims, and the gap between them.
    # The gap is the point of the arena; provider-reported claims have run materially
    # hot against one standardized harness.
    # The two planes are NEVER blended, and that is the rule to read the rows by: a
    # model we have measured but no vendor has claimed for shows published null, a
    # model with only a claim shows measured null, and gap exists only where both do.
    # Published, Claims, Spread and Mean read the platform's own public claims (org
    # "admin") and nothing else, whoever asks. Other orgs' claims are at
    # /v1/benchmark/claims, labelled, and reach this board only when a SuperAdmin
    # publishes them: writing under org admin, or promoting an org's public claims
    # with POST /v1/benchmark/claims/promote, which keeps the org they came from in
    # the row's from.
    # Rows are best first. A benchmark whose score improves downward — a false-alarm
    # rate, a share of answers that moved — is ordered lowest first, and the answer
    # says which with direction.
    # n is coverage and is not decoration: two measured numbers taken over different
    # item counts are not comparable, so read the row's n before reading its accuracy.
    get_benchmark_leaderboard(req: benchmarkQuery) returns (rep: leaderboard)
    # Are the router blends available to compose from — a named set of model
    # arms, the rank they escalate through and the panel width that bounds fan-out —
    # each named for the model layer as enso-<name>.
    # The first row is the reference blend: a worked example written in models we
    # name, published as an example of the FORM. It is deliberately not the
    # composition of a Hanzo-served tier — the tier name exists to abstract that — so
    # fork it and swap arms by what the leaderboard measures on your own tasks rather
    # than reading it as a disclosure.
    # The rows after it are the caller's org's stored blends, by name, the latest
    # version of each. Anyone reads the reference; only a member of the org reads the
    # org's own, and a SuperAdmin acting in an org it does not belong to reads what a
    # stranger reads.
    get_benchmark_presets() returns (rep: presetList)
    # Is the judges your org has defined, each with its judge model,
    # criteria and the score name it writes under.
    # Requires a validated principal; 401 without one, and the listing is filtered on
    # the validated org.
    get_eval_evaluators(req: page) returns (rep: evaluatorList)
    # Is your org's AI overview board over a window: totals
    # (generations, prompt and completion tokens, cost in cents, errors, success
    # rate, distinct models and users), a gap-filled time series, a per-model
    # breakdown with the long tail folded into "other", and latency percentiles read
    # from the GenAI spans.
    # The window the answer was actually computed over is echoed back, so a client
    # never has to infer it. A platform admin sees the board across ALL orgs;
    # everyone else sees their own.
    # The board is HONEST-EMPTY where it cannot be computed: with no datastore wired,
    # or under a named project scope the usage ledger does not yet carry, it answers a
    # valid board with zero totals and a flat series rather than a fabricated number
    # or a 500. Requires a validated principal; 401 without one.
    get_eval_metrics(req: boardQuery) returns (rep: Board)
    # Is the score shapes your org has declared — each name's data
    # type, its numeric bounds and its allowed categories.
    # Requires a validated principal; 401 without one, and the listing is filtered on
    # the validated org.
    get_eval_rubrics(req: page) returns (rep: scoreConfigList)
    # Is your past runs and how they scored — the dataset and model, the
    # judge model, how many examples were attempted and how many scored, the average
    # score, and when it happened.
    # Requires a validated principal; 401 without one, and rows are filtered on the
    # validated org. These records come from the metastore rather than the datastore,
    # so they are readable on a deployment with no telemetry wired — but a run's
    # traces and scores are not.
    get_eval_runs(req: runFilter) returns (rep: runs)
    # Answers a benchmark run of the caller's org: its status, and
    # once graded each arm's counts, share and Wilson interval, the pair's exact
    # McNemar p, and the ledger ids and receipts. It never carries an item, a prompt,
    # a gold answer or a completion; the items are sealed. Any run that is not the
    # caller org's is 404, which is what another tenant's run looks like from here.
    get_eval_runs_by_id(req: benchmarkRef) returns (rep: BenchmarkRun)
    # Is the score events your org has recorded, narrowed by any of name,
    # runName and traceId.
    # The org is bound as an authoritative predicate on the query, never taken from a
    # header, so a filter can narrow the caller's own scores but can never widen past
    # them. Requires a validated principal; 401 without one. Scores live in the
    # datastore, so a deployment with none wired answers 503 rather than an empty
    # page that would read as "no scores".
    get_eval_scores(req: scoreFilter) returns (rep: scoreList)
    # Is every experiment in the caller's org, with its variants, status and
    # decision, ordered by project then id.
    # Scoped to the org resolved from the validated principal — a distinct org is a
    # distinct physical store, so no query here can reach another tenant's rows — and
    # further narrowed to the caller's project scope when the credential carries one.
    # A principal with NO project scope sees the org's experiments across all of its
    # projects, which is the answer a reader most often expects to be filtered and is
    # not.
    # Requires a validated principal; refuses without one rather than answering an
    # empty list.
    get_experiment() returns (rep: experimentList)
    # Is one experiment's definition and lifecycle: variants, weights, control
    # arm, status and winner.
    # It reads the registry row only — the definition and the decision, never live
    # measurements. Assignment lives in the flags plane and outcomes in analytics;
    # this is the value that names both.
    # Scoped to the caller's org and project from the validated principal, so another
    # tenant's experiment of the same id is simply not found. An id that is not a
    # legal slug is answered the same way, without a store read — the shape check and
    # the existence check are one answer, so neither leaks the other.
    get_experiment_by_id(req: experimentRef) returns (rep: Trial)
    # Is the variant one subject is bucketed into, and the payload that
    # variant carries.
    # The bucketing is a deterministic hash of the subject under the experiment's
    # current policy version. Whenever the subject is enrolled (on=true, non-empty
    # variant), assign persists an immutable ExperimentExposure fact stamped with
    # the active policy version so future analysis attributes the subject to the
    # exact arm it saw even if rollout weights or targeting rules later change.
    # An empty variant with on false is not an error — it means the flag returned
    # nothing for this subject, so the subject is not enrolled. A flags engine that is
    # unavailable refuses rather than defaulting to an arm. Requires a validated
    # principal, and the experiment must exist in the caller's org and project.
    get_experiment_by_id_assign(req: assignQuery) returns (rep: assignment)
    # Is whether the experiments subsystem is mounted and serving in this
    # process.
    # It answers unconditionally. It proves exactly one thing — that this binary
    # registered the experiments routes and is dispatching them — and deliberately no
    # more: it reads no principal, opens no per-org registry, and touches neither the
    # flags engine nor the analytics plane, so a 200 here says nothing about whether a
    # given tenant's store will open or whether an analysis can run. It is the only
    # route on this surface that needs no org.
    # The static path is registered ahead of the /:id read, so it always wins the
    # first-match scan. "health" is a legal experiment id, which means an experiment
    # created under that id can never be fetched by id — pick another.
    get_experiment_health() returns (rep: health)
    # Ranks AI usage over a window, either the users of the caller's own org
    # or organizations against each other, and always reports the caller's own standing
    # even when it falls outside the returned page. Identities are private by default: a
    # caller sees themselves, plus the peers or orgs that opted into public listing, and
    # only an admin sees their own org's members named. Cross-org spend is restricted to
    # platform admins. When the warehouse is not connected the board answers empty with
    # available=false rather than a fabricated rank.
    get_leaderboard(req: leaderboard_boardQuery) returns (rep: LeaderboardView)
    # Returns the per-day usage series for ONE authorized subject — the points a
    # contribution heatmap and a timeline are drawn from, gap-filled so every day in the
    # range is present. Authorization is resolved server-side from the validated
    # principal, so a caller can never widen the subject past what they are entitled to:
    # a non-admin reads only themselves and their own org. subject=project answers empty
    # with a note, because the usage ledger records no project column yet. When the
    # warehouse is not connected the series answers empty with available=false rather
    # than fabricated days.
    get_leaderboard_activity(req: activityQuery) returns (rep: ActivityView)
    # Returns the signed-in caller's active open-research allocation
    # split (defaulting to the DAO policy of 20% open research / 80% contributor payout).
    get_leaderboard_allocation() returns (rep: ResearchAllocationView)
    # Returns the ranked Fastest Tokens/sec hardware leaderboard ordered
    # by decode_tok_per_sec descending. Filters to verified signed-binary / TEE-attested
    # runs by default so unverified builds cannot climb the official rankings.
    get_leaderboard_benchmarks(req: BenchmarkListQuery) returns (rep: BenchmarkBoardOut)
    # Returns one public shareable benchmark result card by id, including
    # its global rank, hardware specs, trust tier, and public PoAI research-split summary.
    get_leaderboard_benchmarks_by_id(req: BenchmarkIDIn) returns (rep: BenchmarkCardOut)
    # Aggregates verified (signed_binary / tee_attested) benchmark
    # telemetry by (gpu_arch, gpu_name, runtime_backend, model, quant, engine_version),
    # returning sample counts, median/max decode tok/s, median prefill tok/s, and median TTFT.
    get_leaderboard_benchmarks_summary() returns (rep: BenchmarkSummaryOut)
    # Ranks everyone on the hanzo.ai/beta waitlist by one score: 1 per star
    # on GitHub verified for the record and 1 per founder link followed, plus 1 per org
    # that signed up with its referral code, plus 20 per such org that has made metered
    # spend, plus 1 per 100,000 tokens the person used, all time. Ties go to the earlier
    # application. Share clicks count for nothing.
    # Everyone who ever applied is on it. A form filed before the person had an
    # account is a row of its own (no name, score 0, the day it was filed) until their
    # account's record claims it, and the record then begins when the form did.
    # A row is named only for a person who opted into the public board (PUT
    # /v1/leaderboard/optin); the caller always sees their own row named. Tokens are a
    # range on every row and exact on a named row and the caller's. `tokens` and
    # `referrals` say whether the warehouse and the referral service answered; a
    # term that did not is left out of every score alike.
    # A named handler, not a closure, so zipdoc can lift this prose into the registry.
    get_leaderboard_beta(req: betaQuery) returns (rep: BetaBoard)
    # Returns the ranked bug hunters and bounty contributors, and the recent bug and
    # bounty awards. It is public: no credential is needed, and a signed-in reader also
    # gets their own standing. Only an org that listed itself is named, under the handle it
    # chose, and only an org on the standing's line (confirmed, and not one the platform
    # holds for itself) is ranked; every score is the standing's own. Nothing is typed in:
    # every row is an award in the ledger.
    get_leaderboard_bounty(req: bountyQuery) returns (rep: BountyBoard)
    # Returns every ranked org as a star, for a page to draw the community as a galaxy: each
    # star holds its band in the reward program's level table, a coarse size (a factor of
    # two), the star of the org that referred it, if any, and, only for the ranks the reader
    # has earned a view of, its exact points and the name the standing shows for it. The
    # window is the standing's: a signed-in reader sees their own star, five ranks below it
    # and as many above as their points have earned; a reader who is not signed in sees the
    # last ranks, where a newcomer starts. Every other star has `points` of -1 and no name,
    # and is still drawn. The stars are columns of equal length, best first, and `center` is
    # the tokens used and the orgs active in the last 24 hours. A star's id is opaque: it is
    # the same wherever this answer mentions that star, names no org, and is replaced on the
    # next read, about a minute later. A signed-in reader gets `self`, the id of their own
    # star. Names are the standing's: masked in the middle, whole where the org listed
    # itself, empty where it withdrew. No org id, handle or email is sent. No credential is
    # needed to read it.
    get_leaderboard_galaxy() returns (rep: GalaxyView)
    # Returns the caller's own public-listing preference and their org's,
    # each with whether the caller may change it. Public listing is opt-in and private
    # by default, so a fresh caller reads listed=false for both.
    get_leaderboard_optin() returns (rep: optinView)
    # Returns the signed-in caller's settled PoAI benchmark/mining receipts
    # and cumulative contributor vs open-research totals.
    get_leaderboard_payouts() returns (rep: PayoutsOut)
    # Returns how fast the platform is being used and is spreading, as counts by day for
    # thirty days and by hour for the last day: tokens used, orgs active, orgs signed up,
    # orgs that came through a referral link, orgs using a model for the first time (with
    # the models most tried), and how many different models were in use (variety). Every
    # series is read from where cloud records it; one that cannot be read is left out and
    # named in `missing`, and the ones nothing records today (orgs trying a product,
    # shares) are always named there. Counts only: no org, no name. No credential is
    # needed to read it.
    get_leaderboard_pulse() returns (rep: PulseView)
    # Returns the public board of who has used and built the most on Hanzo, shown as a
    # window around the reader. Every org IAM holds is ranked, by points: tokens used,
    # referrals, verified stars, follows and bounty awards. A signed-in reader sees their own rank, the ranks
    # just below it and as many above it as their points have earned; the rest are
    # counted in `locked` and never sent. A reader who is not signed in sees the last
    # ranks, where a newcomer starts. Names are masked in the middle; the reader's own is
    # whole, an org that listed itself is whole, and one that withdrew has none. No
    # credential is needed to read it.
    get_leaderboard_standing() returns (rep: StandingView)
    # Returns the canonical model-agnostic Hanzo Science benchmark
    # specifications (including recursive-si-v1 with its 6 tracks, 6 ablation arms,
    # and efficiency/attribution schema).
    get_science_benchmarks() returns (rep: benchmarkSpecList)
    # Returns one canonical Hanzo Science benchmark specification by id.
    get_science_benchmarks_by_id(req: idRef) returns (rep: CanonicalBenchmarkSpec)
    # Reports liveness of the /v1/science composition surface.
    get_science_health() returns (rep: scienceHealthOut)
    # Returns every Hanzo Science program for the caller's org and
    # project, overlaying tenant customizations onto the canonical eight default programs.
    get_science_programs() returns (rep: programList)
    # Returns one Hanzo Science program by slug.
    get_science_programs_by_id(req: idRef) returns (rep: Program)
    # Returns all canonical model-agnostic Hanzo Science autopilot
    # protocol specifications (including surgical-1by1-autopilot-v1).
    get_science_protocols() returns (rep: protocolSpecList)
    # Returns one canonical Hanzo Science autopilot protocol specification by id.
    get_science_protocols_by_id(req: idRef) returns (rep: CanonicalProtocolSpec)
    # Lists scientific studies in the caller's org and project.
    get_science_studies(req: studyFilter) returns (rep: studyList)
    # Returns one study definition by id.
    get_science_studies_by_id(req: idRef) returns (rep: Study)
    # Reconciles a study's pre-registered expected runs against all
    # append-only operations recorded for it, preserving failed and partial runs visibly.
    get_science_studies_by_id_reconcile(req: idRef) returns (rep: StudyReconciliation)
    # Returns the Unified Hanzo Science composition map linking the nine
    # canonical operations (design..publish) onto the eight existing Hanzo APIs
    # with zero duplicate evidence databases.
    get_science_topology() returns (rep: Topology)
    # Returns the full Frontier LLM Model Zoo overview summary (KPIs, all 8
    # generations zen1..zen8, specialist family counts, recent updates, and
    # hardware classes). Browsers sending Accept: text/html receive the dashboard.
    get_zoo(req: ScopeIn) returns (rep: ZooHomeOut)
    # Returns canonical benchmark specifications and live observed
    # run coverage from the Science Ledger.
    get_zoo_benchmarks(req: BenchmarksIn) returns (rep: BenchmarksOut)
    # Returns live on-chain Zoo/Hanzo L1 and Quasar consensus state (15s TTL
    # cached, graceful degradation on timeout), the newest Proof-of-AI claims the
    # Hanzo chain settled, and ZIP links.
    get_zoo_chain() returns (rep: ChainOut)
    # Returns open scientific challenges and benchmark tracks
    # grounded in live Science Ledger studies and benchmarks.
    get_zoo_challenges(req: ChallengesIn) returns (rep: ChallengesOut)
    # Returns curated editorial claims (excluding private Zen 8 on
    # public reads) and verified scientific discovery claims from the Science Ledger.
    get_zoo_claims(req: ZooClaimsIn) returns (rep: ZooClaimsOut)
    # Returns one Open Network Social Commons artifact by ID.
    get_zoo_commons_by_id(req: CommonsIDIn) returns (rep: CommonsArtifact)
    # Returns verified scientific, commons, and on-chain PoAI contributions.
    get_zoo_contributions(req: ContributionsIn) returns (rep: ContributionsOut)
    # Indexes training & evaluation datasets referenced across visible
    # research studies, benchmarks, runs, and artifacts.
    get_zoo_datasets(req: DatasetsIn) returns (rep: DatasetsOut)
    # Returns visible benchmark evaluation records from the Science Ledger.
    get_zoo_evaluations(req: EvaluationsIn) returns (rep: EvaluationsOut)
    # Serves GET /v1/zoo/evolution/rounds — public list of Zen 8
    # federated evolution rounds with truthful delta counts and active round pointer.
    get_zoo_evolution_rounds() returns (rep: EvolutionRoundsOut)
    # Serves GET /v1/zoo/evolution/rounds/active — auto-discovery
    # endpoint for opted-in `zoo.network` nodes.
    get_zoo_evolution_rounds_active() returns (rep: EvolutionRoundOut)
    # Returns visible experiment records from the Science Ledger.
    get_zoo_experiments(req: ExperimentsIn) returns (rep: ExperimentsOut)
    # Returns open network federated training & DSO status (ZIP-0410 /
    # ZIP-0423), honestly distinguishing spec_and_reference from live_rounds.
    get_zoo_federated(req: ScopeIn) returns (rep: FederatedOut)
    # Returns the authenticated Autonomous Science Fleet summary, live
    # agent attribution table, correlated active leases, and structured alerts.
    get_zoo_fleet(req: FleetIn) returns (rep: FleetOut)
    # Returns all 8 core generations (zen1..zen8) and all 6
    # permanent specialist families with aggregate gate, format, and release progress.
    get_zoo_generations(req: ScopeIn) returns (rep: ZooGenerationsOut)
    # Reports liveness of /v1/zoo and live readiness of its composed
    # upstream sources (research, models, and chain).
    get_zoo_health() returns (rep: HealthOut)
    # Returns registered research hypotheses/studies from the Science
    # Ledger with linked run, confirmation, falsification, and replication counts.
    get_zoo_hypotheses(req: HypothesesIn) returns (rep: HypothesesOut)
    # Returns cross-model Shared Memory Banks mountable across
    # compatible Zoo models and monetizable on zoo.network.
    get_zoo_memory_banks(req: MemoryBanksIn) returns (rep: MemoryBanksOut)
    # Returns one Shared Memory Bank by ID, enforcing scope visibility.
    get_zoo_memory_banks_by_id(req: MemoryBankIDIn) returns (rep: MemoryBank)
    # Returns verified formats, weight audits, HF repositories,
    # and linked Science Ledger artifacts for one model ID. Strictly redacts
    # private Zen 8 on public reads.
    get_zoo_models_by_id_artifacts(req: ModelIDIn) returns (rep: ModelArtifactsOut)
    # Returns the unified Open Intelligence Network overview across
    # commons, federated DSO rounds, contributions, challenges, verifications,
    # PoAI rewards, and live chain state.
    get_zoo_network(req: ScopeIn) returns (rep: NetworkOut)
    # Returns recorded model, quantization, evolution, and
    # inference optimization runs/experiments from the Science Ledger.
    get_zoo_optimizations(req: OptimizationsIn) returns (rep: OptimizationsOut)
    # Returns recorded papers, manuscript artifacts, and benchmark
    # citations from the Science Ledger (returns empty list when none are recorded).
    get_zoo_papers(req: PapersIn) returns (rep: PapersOut)
    # Returns verifiable gate receipts (publicly gated behind
    # dual-format certification + publish_gate_receipts), weight audit digests,
    # Science Ledger evidence/artifact digests, and on-chain PoAI anchors.
    get_zoo_receipts(req: ReceiptsIn) returns (rep: ReceiptsOut)
    # Returns the complete flat and lineage-indexed Release Audit
    # Matrix across every visible AI species and generation (Zen 1–8 + specialist
    # species), combining catalog weights, per-weight audit checks, active leases,
    # and confirmation sign-offs while strictly enforcing privacy isolation.
    get_zoo_release_index(req: ReleaseIndexIn) returns (rep: ReleaseIndexOut)
    # Returns model release certification records derived strictly
    # from paired G1-G12 gates, matching artifact revision, and publication policy.
    # Strictly excludes private Zen 8 on public reads.
    get_zoo_releases(req: ReleasesIn) returns (rep: ReleasesOut)
    # Returns independent replication runs from the Science Ledger.
    get_zoo_replications(req: ReplicationsIn) returns (rep: ReplicationsOut)
    # Returns settled on-chain PoAI rewards and Science Ledger
    # scientific credit entries (crediting both confirmed improvements and
    # falsifications without fabricating token payouts).
    get_zoo_rewards(req: RewardsIn) returns (rep: RewardsOut)
    # Provides a filterable, cursor-paginated explorer across all visible
    # training, evolution, inference, systems, memory, federated, and benchmark runs.
    get_zoo_runs(req: RunsIn) returns (rep: RunsOut)
    # Performs a cycle-safe upstream BFS walk over a
    # specimen's base models, merged parents, and pretraining corpora with
    # transitive license and decontamination summaries.
    get_zoo_specimens_by_id_ancestors(req: ZooSpecimenIDIn) returns (rep: ZooAncestorsOut)
    # Performs a cycle-safe downstream walk over derived
    # specimens (finetune, adapter, merge, quantized), supporting optional
    # ?relation= filtering (returns 422 on invalid relation).
    get_zoo_specimens_by_id_descendants(req: ZooDescendantsIn) returns (rep: ZooDescendantsOut)
    # Returns independent weight audit, provenance, replication,
    # and on-chain PoAI verification records.
    get_zoo_verifications(req: VerificationsIn) returns (rep: VerificationsOut)
    # Records a verified bug report or bounty PR award on the leaderboard,
    # opts the recipient's handle into public listing, and sends a celebratory email
    # announcing their points, AI credits, and updated leaderboard rank. SuperAdmin only.
    post_admin_leaderboard_bounty(req: BountyAwardIn) returns (rep: BountyAwardOut)
    # Seeds the derived usage rollup from ledger history — the rows written
    # before the incremental view existed, which that view can never capture. SuperAdmin
    # only. Because the rollup accumulates, a second unguarded run would double every
    # day it re-reads, so it refuses with 409 when the rollup already holds rows unless
    # force=true is passed; forcing WILL double-count.
    post_admin_leaderboard_rollup(req: backfillQuery) returns (rep: backfillResult)
    # Stores the per-item rows of a published run, so the board's
    # measured column, history and compare read the items behind a number the
    # platform already publishes.
    # Only a SuperAdmin acting in org admin may import; anyone else is refused 403,
    # and the refusal is audited.
    # The rows are FOR A CLAIM: the platform must publish a claim for the model on
    # the benchmark whose source names the run (a research run URL whose id is run),
    # and the rows must score that claim to within 0.05 points, or the import is
    # refused 422 saying which. A run is imported once (409 after), every item id is
    # unique and carries an answer, and a lower-is-better benchmark is refused 422:
    # its score is a rate the board does not read as accuracy.
    # The trail takes the import's intent, naming the run and its counts, before the
    # first row lands.
    post_benchmark_attempts(req: importIn) returns (rep: importOut)
    # Records claims for the caller's org: one to correct a number, many to
    # import a leaderboard. Any signed-in caller may write; a caller with no verified
    # principal is refused 401.
    # The org and the author are the verified caller's. Nothing in the body names
    # either, and a body that tries is not read. Claims are private to that org unless
    # visibility is "public". Writing as org "admin" curates the leaderboard, so it
    # takes a SuperAdmin; anyone else acting there is refused 403, and the refusal is
    # audited.
    # Every row must carry a Source, because a claim without its citation is a
    # number nobody can check, and a benchmark id from /catalog, because an unknown
    # id would sit in the store invisible to every read. A row names its benchmark,
    # model, provider and protocol in at most 128 characters each, cites a source of
    # at most 2048 bytes, and scores a percentage from 0 to 100; a row outside that is
    # rejected by number.
    # A request carries at most 500 rows in at most 1 MiB (413 past either), and an
    # org writes at most 2000 rows per UTC day (429 past that, and nothing from the
    # request is written).
    # The trail takes the call's intent, naming every row, BEFORE the first row
    # lands; a trail that cannot take it answers 503 and nothing is written. A second
    # record then names which rows were stored and which failed.
    # Writes are append-only, so this never destroys the value it replaces. A
    # vendor restating a score leaves both rows on disk, which is how the restating
    # itself becomes visible.
    post_benchmark_claims(req: putClaimsIn) returns (rep: putClaimsOut)
    # Publishes an org's public claims onto the leaderboard: each one that
    # matches is copied, as it stands, into the platform's own claims, with the org it
    # came from kept in from.
    # Publication is a SuperAdmin act. The board is the platform's reading, so an
    # org's claim — public or not — never reaches it on its own; this is how one
    # does, on purpose and on the record. Only a SuperAdmin acting in org admin may
    # call it. Anyone else is refused 403, a SuperAdmin acting in another org
    # included, and the refusal is audited.
    # It reads only the org's PUBLIC claims, the same rows anyone reads at
    # /v1/benchmark/claims?org=; a private claim is not the platform's to publish. The
    # copy keeps the benchmark, provider, model, score, protocol and source, so the
    # published number is the filed number and the citation still names the run it
    # came from. A claim already published exactly as it stands is counted unchanged
    # and written again never, so promoting twice is free; one the org has restated
    # since is published at its new value.
    # The org's daily write bound applies to the platform's rows, and the trail
    # takes the call's intent, naming every row, before the first lands.
    post_benchmark_claims_promote(req: promoteIn) returns (rep: promoteOut)
    # Stores a router blend for the caller's org — its name, its arms, the
    # rank they escalate through and the panel fan-out width — and answers with the
    # stored blend and the enso-<name> it would be resolved under.
    # Storing is not serving: the model layer resolves no stored preset, and the
    # answer's note says so.
    # Any signed-in caller may compose; a caller with no verified principal is refused
    # 401. Owner, At and By are the server's, whatever the body says, so a blend is
    # never stored as another org's. Posting a name the org already holds replaces
    # that blend; an org holds at most 100 names and stores at most 500 versions per
    # UTC day (429 past that).
    # Defaults fill the shape rather than refusing it: an omitted rank becomes the arms
    # in declared order and a panel below 1 becomes 1. A blend with no name or no arms
    # is a 400. A name is the part after enso-: 1 to 64 lowercase letters, digits and
    # inner hyphens, never one of Hanzo's own tiers (auto, flash, pro, ultra, free,
    # embed) and never beginning with enso-, or it is a 422. So is a blend of more
    # than 32 arms, an arm named twice or past 128 characters, a rank naming an arm
    # the blend does not declare, a panel wider than the rank, or a note past 1024
    # characters.
    post_benchmark_presets(req: Preset) returns (rep: presetStored)
    # Answers what the arena already holds for a model on each benchmark asked
    # about, and spends nothing.
    # For a benchmark the store holds attempts for, the answer is the model's latest
    # run — its id, when it was recorded, its accuracy and how many items it covered
    # — served from the attempts already recorded. A measurement held is never run
    # again from here.
    # For a benchmark it holds none for, nothing is queued, because this arena has
    # no executor: the answer says so and names the harness that measures the
    # benchmark, or, where none here does, the import a published run's items take.
    # There is no flag to force a run, because nothing here would act on it.
    # Any signed-in caller may ask; a caller with no verified principal is refused
    # 401. The answer names the caller's verified org and user — nothing in the
    # body names either — and stores nothing.
    # Validation is up front and total — a request with no model is a 400, one with
    # no benchmarks is a 400, and any benchmark id outside the catalog is a 422
    # naming exactly which ids were unknown.
    post_benchmark_runs(req: suite) returns (rep: measurements)
    # Saves a reusable judge for the caller's org — the judge model
    # and the written criteria it grades against — and answers 201 with it.
    # Like a dataset, the NAME is the key: re-posting a name edits that judge rather
    # than adding a second one. Requires a validated principal; 401 without one.
    post_eval_evaluators(req: evaluatorReq) returns (rep: evaluatorView)
    # Defines the shape of one score name for the caller's org and
    # answers 201 with it.
    # This is the integrity contract, not documentation: once a rubric exists for a
    # name, every score recorded under that name is checked against it and the
    # rubric's data type is AUTHORITATIVE — a caller cannot claim a different one.
    # Out-of-range values, unlisted labels and non-finite numbers are refused at
    # write time.
    # A CATEGORICAL rubric with no categories is 400, as is a non-finite bound or a
    # minValue above maxValue. Requires a validated principal; 401 without one.
    post_eval_rubrics(req: scoreConfigReq) returns (rep: scoreConfigView)
    # Runs a real evaluation and answers the summary when it is finished —
    # this is synchronous work, not a job id.
    # For each ACTIVE example in the dataset it calls the model under test, records a
    # trace, calls the LLM-as-judge, and records the judge's score with its
    # reasoning. The answer carries the per-item results (item id, trace id, score,
    # output or error) alongside items, scored and avgScore.
    # The dataset must belong to the caller's org (404 otherwise) and must have at
    # least one ACTIVE example (422 otherwise).
    # A body that names a `benchmark` instead of a dataset starts a benchmark run: the
    # cloud draws the items from a registry the caller cannot read, has a worker answer
    # them, grades the answers with the registry's pinned grader and files the verdicts
    # in the research ledger, which derives every number. It answers 202 with the eval
    # id and the run is read back with GET /v1/eval/runs/{id}. A caller sends no item,
    # no score, no grader and no time, and has no field to.
    # It runs as YOU: the caller's own Authorization bearer drives the model gateway,
    # so a request without one is 401 rather than a run made anonymously or under a
    # service identity. Only a non-reversible hash of that credential is recorded on
    # the traces.
    # Bounded and honest about it: an org may have at most 4 runs in flight and the
    # fifth is 429 rather than queued, and the whole run is capped at 10 minutes —
    # examples past the deadline come back with an error instead of a score, and
    # scored counts only real successes. A run where NOTHING scored answers 502, not
    # a 200 that looks like an evaluation. A run must be able to persist what it
    # produces, so a deployment with no datastore wired is 503 up front. Requires a
    # validated principal; 401 without one.
    post_eval_runs(req: runRequest) returns (rep: runSummary)
    # Files one score event for the caller's org and answers 201 with it.
    # This is how human review and out-of-band graders land beside the automatic
    # ones: name the score, give it a value (or a stringValue for a categorical
    # label), and attach it to a trace, a run, a dataset example, or any combination.
    # Scores are validated fail-closed. A value must be FINITE — NaN and Inf are 400
    # — and if the org has declared a rubric for this name, that rubric decides the
    # type and the value must satisfy it: inside the numeric bounds, or one of the
    # allowed categories. A caller cannot override the declared type by sending a
    # different dataType.
    # A score is TELEMETRY, not metadata, so it needs the datastore: a deployment
    # with none wired answers 503 rather than accepting a score it cannot persist.
    # Requires a validated principal; 401 without one, and the org is stamped from
    # the validated claim rather than read off the body.
    post_eval_scores(req: scoreReq) returns (rep: scoreView)
    # Registers a controlled experiment AND puts its assignment flag live, in
    # that order, so the arms start bucketing subjects the moment this returns 201 —
    # the flag is created active at 100% rollout, with each variant weighted as
    # declared. There is no separate start call; creating IS starting.
    # A variant carries an opaque payload this primitive never interprets: a feature
    # config, an ad-creative id, a subject line, a model id.
    # Requires a validated principal, and refuses without one. The org and project are
    # taken from that principal and the creator is stamped from the credential — none
    # of the three is a body field, so an experiment cannot be filed against another
    # tenant. An id already used in this project is a conflict, never a silent
    # overwrite: re-creating would stomp the assignment flag of a run in progress.
    # It fails closed on the flag write. An experiment whose assignment flag does not
    # exist would assign nobody, so if that write fails nothing is registered.
    post_experiment(req: createBody) returns (rep: Trial)
    # Is per-variant conversion, lift and statistical significance against
    # the control arm.
    # It reads per-subject outcomes from the analytics plane over a window, folds them
    # into per-variant samples, and returns each arm's exposed count, conversions,
    # rate, lift versus control, two-proportion z, two-tailed p-value and whether it
    # clears alpha. Arms with no data still appear with zero exposed, so the read is
    # complete over the experiment's declared arms; the control arm sorts first. The
    # pooled-variance estimator is used and the p-value is exact; a degenerate
    # comparison (an empty arm, no variance) answers z 0 and p 1 — not significant,
    # never an error.
    # Only EXPOSED subjects are counted, and each is attributed strictly from its
    # recorded immutable ExperimentExposure fact (first exposure per subject wins,
    # preserving historical PolicyVersion cohorts across rollout weight changes,
    # targeting updates, and winner promotion). Legacy pre-exposure rows without a
    # recorded exposure fact fall back to live flag evaluation and are explicitly
    # counted in legacyFallbackCount. A subject that cannot be placed is dropped
    # rather than allowed to poison the fold.
    # The winner in the response is ADVISORY — the significant, control-beating arm
    # with the highest rate, or empty when inconclusive. It promotes nothing; the
    # decision is a separate, explicit act.
    # Every plane read is scoped to the caller's org. Per-variant samples are also
    # written to the research evidence plane as immutable ab rows, best-effort: the
    # analysis is still returned if that write fails, because the samples are
    # recomputable, and the failure is logged rather than swallowed.
    post_experiment_by_id_analyze(req: analyzeQuery) returns (rep: Analysis)
    # Promotes one variant to the whole rollout and records who decided.
    # It rewrites the assignment flag so the named winner serves 100% of the rollout
    # and every other arm 0%, preserving the flag's targeting groups and payloads,
    # then stamps the experiment decided with the winner, the deciding credential and
    # the time. This is a production behaviour change that takes effect immediately
    # for every subject the flag evaluates.
    # It requires an ORG ADMIN of the caller's own org — a stricter gate than the rest
    # of this surface, matching the flags write plane, because promoting is a flag
    # write. The admin check runs AFTER the experiment is found, so a caller from
    # another tenant is answered not-found rather than forbidden and learns nothing
    # about what exists.
    # An experiment whose assignment flag has gone missing is a conflict rather than a
    # silent no-op — there is nothing to promote.
    # Deciding is terminal. An experiment that is already decided answers 409 and
    # keeps its recorded winner. Nothing here reverts the flag to its original
    # weights either, so an experiment cannot be un-decided through this route —
    # restoring a split means writing the flag definition back through the flags
    # plane.
    post_experiment_by_id_decide(req: decideBody) returns (rep: Trial)
    # Verifies an IAM-linked, challenge-bound useful-work benchmark
    # submission, enforces Ed25519 device signature + official release SHA-256 + server
    # wall-clock plausibility, ranks the GPU on the Fastest Tokens/sec leaderboard, and
    # atomically settles the PoAI work receipt with the caller's open-research split.
    post_leaderboard_benchmarks(req: BenchmarkSubmitIn) returns (rep: BenchmarkSubmitOut)
    # Dispatches a single-use 60s-TTL real useful open-network
    # work challenge (inference, open-research eval, or training step) for an authenticated
    # contributor to execute on their linked Hanzo executable.
    post_leaderboard_benchmarks_challenge(req: BenchmarkChallengeIn) returns (rep: BenchmarkChallengeOut)
    # Registers or updates a Hanzo Science program (owner, charter,
    # compute budget, and acceptance policy) for the caller's org and project.
    post_science_programs(req: programIn) returns (rep: Program)
    # Registers or updates a scientific study while strictly enforcing
    # epistemic mode invariants: exploratory studies can NEVER silently become
    # confirmatory, replication, or qualification studies, and confirmatory-class
    # studies freeze a deterministic pre-registration hash.
    post_science_studies(req: studyIn) returns (rep: Study)
    # Upserts an autonomous agent heartbeat into OrgStore and
    # broadcasts an internal-only agent_heartbeat SSE event.
    post_zoo_agents_heartbeat(req: AgentHeartbeatIn) returns (rep: AgentHeartbeatOut)
    # Serves POST /v1/zoo/evolution/rounds — strictly admin-authenticated
    # (SuperAdmin or hanzo org admin via requireFrontierWriter) to open or update a round.
    post_zoo_evolution_rounds(req: UpsertEvolutionRoundIn) returns (rep: EvolutionRoundOut)
    # Upserts a per-weight audit record strictly bound to
    # weight_sha256, rejects 2-bit ternary pretenders (422), automatically flags
    # stale/copied receipts when measured_sha256 != weight_sha256, and broadcasts
    # an event-driven SSE audit_updated event.
    post_zoo_families_by_family_generations_by_gen_audits(req: UpsertWeightAuditIn) returns (rep: WeightAuditOut)
    # Atomically claims or idempotently renews a generation
    # lease (exclusive when track=="", or parallel branch track when track!="")
    # with TTL and a monotonically increasing fencing token.
    post_zoo_families_by_family_generations_by_gen_claim(req: ClaimLeaseIn) returns (rep: LeaseOut)
    # Records or revokes explicit release sign-off for a
    # specific audited weight artifact, verifying weight_sha256 matches the
    # current audited digest (409 Conflict on digest mismatch or stale checks).
    post_zoo_families_by_family_generations_by_gen_confirm(req: ConfirmWeightAuditIn) returns (rep: WeightAuditOut)
    # Atomically releases an active generation lease when
    # holder and fencing_token match (or SuperAdmin sets force: true).
    post_zoo_families_by_family_generations_by_gen_release(req: ReleaseLeaseIn) returns (rep: LeaseOut)
    # Atomically extends an active lease if and only if the
    # caller matches both holder and current fencing_token and the lease is live.
    post_zoo_families_by_family_generations_by_gen_renew(req: RenewLeaseIn) returns (rep: LeaseOut)
    # Appends a chronological milestone or operator update to the
    # shared Zoo feed and broadcasts an update_posted event to live SSE clients.
    post_zoo_updates(req: ZooUpdatePostIn) returns (rep: ZooUpdateEntry)
    # Sets the DAO default open-research allocation percentage (0..100%).
    # SuperAdmin / DAO governance only.
    put_admin_leaderboard_allocation_dao(req: DAOAllocationUpdate) returns (rep: ResearchAllocationView)
    # Updates the signed-in caller's open-research allocation
    # percentage (0..100%) applied to all subsequent verified PoAI work receipts.
    put_leaderboard_allocation(req: ResearchAllocationUpdate) returns (rep: ResearchAllocationView)
    # Sets the CALLER's own public-listing preference on the leaderboard.
    # Self only: the row written is keyed by the caller's validated ledger identity, so
    # this can never edit another member's visibility whatever the request says. A
    # caller opting in with no handle is given their username, so a listed row never
    # renders as "Anonymous" to its own owner.
    put_leaderboard_optin(req: userOptinReq) returns (rep: userOptinView)
    # Sets the ORG's listing on the cross-org global board. Only an admin of
    # the caller's own org — an org admin or a platform SuperAdmin — may change it, and
    # the org written is the caller's validated tenant, never a value from the request.
    # Listing consents to publishing the org's usage VOLUME; cross-org spend stays
    # restricted to platform admins regardless.
    put_leaderboard_optin_org(req: orgOptinReq) returns (rep: orgOptinView)
}

# ---------------------------------------------------------------------
# 104 op(s) here. What follows is what this schema does not carry.
#
# dropped (5) — the value does not cross, and nothing fails:
#   Preset.At  time.Time  (empty message)
#   itemPage.page  eval.page  (promoted, not carried)
#   runFilter.page  eval.page  (promoted, not carried)
#   scoreFilter.page  eval.page  (promoted, not carried)
#   traceFilter.page  eval.page  (promoted, not carried)
#
# blocked (39) — the op is absent; the field has no wire form:
#   delete_zoo_models_by_id_publish_by_claim_id  ModelDetailOut.Model  zoo.ZooModel  (reaches one)
#   get_eval_datasets  datasetList.Data  []eval.datasetView  (no wire form)
#   get_eval_datasets_by_name  datasetView.Metadata  map[string]interface {}  (map)
#   get_eval_datasets_by_name_items  itemList.Data  []eval.itemView  (no wire form)
#   get_eval_traces  traceList.Data  []eval.traceView  (no wire form)
#   get_science_credits  ScientificCreditsOut.Agents  []science.AgentCreditRow  (no wire form)
#   get_science_operations  operationList.Data  []science.Operation  (no wire form)
#   get_science_runs_by_run_id  Run.Lineage  science.RunLineage  (reaches one)
#   get_zoo_commons  CommonsOut.ByKind  map[string]int  (map)
#   get_zoo_evolution_deltas  EvolutionDeltasOut.Deltas  []zoo.EvolutionDeltaReceipt  (no wire form)
#   get_zoo_families  FamiliesOut.Data  []zoo.FamilySummary  (no wire form)
#   get_zoo_families_by_family  FamilyDetailOut.Family  zoo.FamilySummary  (reaches one)
#   get_zoo_families_by_family  FamilyDetailOut.RecentUpdates  []zoo.StatusUpdate  (no wire form)
#   get_zoo_families_by_family_generations_by_gen  GenerationDetailOut.Benchmarks  map[string]zoo.BenchmarkScore  (map)
#   get_zoo_families_by_family_generations_by_gen  GenerationDetailOut.RecentUpdates  []zoo.StatusUpdate  (no wire form)
#   get_zoo_generations_by_gen  ZooGenerationDetailOut.Models  []zoo.ZooModel  (no wire form)
#   get_zoo_models  ModelsOut.ByFamily  map[string]int  (map)
#   get_zoo_models  ModelsOut.Data  []zoo.ZooModel  (no wire form)
#   get_zoo_models_by_id  ModelDetailOut  zoo.ModelDetailOut  (reaches one)
#   get_zoo_models_by_id_lineage  ModelLineageOut.Specimen  zoo.ZooSpecimenOut  (reaches one)
#   get_zoo_overview  OverviewOut.Models  zoo.ModelFamilySummary  (reaches one)
#   get_zoo_specimens_by_id  ZooSpecimenOut.Benchmarks  map[string]zoo.BenchmarkScore  (map)
#   get_zoo_updates  UpdatesOut.Data  []zoo.StatusUpdate  (no wire form)
#   post_eval_datasets  datasetReq.Metadata  map[string]interface {}  (map)
#   post_eval_datasets  datasetView  eval.datasetView  (reaches one)
#   post_eval_datasets_by_name_items  itemReq.Metadata  map[string]interface {}  (map)
#   post_eval_datasets_by_name_items  itemView.Expected  interface {}  (any)
#   post_eval_datasets_by_name_items  itemView.Input  interface {}  (any)
#   post_eval_datasets_by_name_items  itemView.Metadata  map[string]interface {}  (map)
#   post_science_operations  Operation.Integrity  science.IntegrityAttestation  (reaches one)
#   post_science_operations  operationIn.Integrity  science.IntegrityAttestation  (reaches one)
#   post_zoo_evolution_deltas  EvolutionDeltaOut.Delta  zoo.EvolutionDeltaReceipt  (reaches one)
#   post_zoo_evolution_deltas  FederatedDeltaEnvelope.LocalEvalSummary  map[string]interface {}  (map)
#   post_zoo_families_by_family_generations_by_gen_updates  PostUpdateIn.Metrics  map[string]interface {}  (map)
#   post_zoo_families_by_family_generations_by_gen_updates  PostUpdateOut.Update  zoo.StatusUpdate  (reaches one)
#   post_zoo_models_by_id_gates  ModelDetailOut  zoo.ModelDetailOut  (reaches one)
#   post_zoo_models_by_id_publish  ModelDetailOut  zoo.ModelDetailOut  (reaches one)
#   post_zoo_models_by_id_status  ModelDetailOut  zoo.ModelDetailOut  (reaches one)
#   put_zoo_families_by_family_generations_by_gen  GenerationDetailOut  zoo.GenerationDetailOut  (reaches one)
#
# opaque (145) — crosses, arrives without its name:
#   ActivityView.Days  leaderboard.ActivityPoint (list element)
#   ActivityView.Totals  leaderboard.ActivityTotals
#   AgentHeartbeatIn.AgentHeartbeat  zoo.AgentHeartbeat
#   AgentHeartbeatOut.Agent  zoo.AgentHeartbeat
#   Analysis.Outcomes  experiment.Outcome (list element)
#   BenchmarkBoardOut.Entries  leaderboard.BenchmarkEntry (list element)
#   BenchmarkCardOut.Entry  leaderboard.BenchmarkEntry
#   BenchmarkCardOut.Receipt  leaderboard.PoAIReceipt
#   BenchmarkRun.Arms  eval.BenchmarkArm (list element)
#   BenchmarkRun.Pair  eval.BenchmarkPair
#   BenchmarkSubmitOut.Receipt  leaderboard.PoAIReceipt
#   BenchmarkSubmitOut.Submission  leaderboard.BenchmarkEntry
#   BenchmarkSummaryOut.Cohorts  leaderboard.HardwareSummaryRow (list element)
#   BenchmarksOut.Data  zoo.ZooBenchmarkSummary (list element)
#   BetaBoard.Rows  leaderboard.BetaRow (list element)
#   BetaBoard.You  leaderboard.BetaRow
#   Board.ByModel  eval.ModelStat (list element)
#   Board.Latency  eval.LatencyStat
#   Board.Other  eval.ModelStat
#   Board.Range  eval.BoardRange
#   Board.Scope  eval.BoardScope
#   Board.Series  eval.BoardPoint (list element)
#   Board.Totals  eval.BoardTotals
#   BountyAwardOut.Award  leaderboard.BountyAwardView
#   BountyAwardOut.Hunter  leaderboard.BountyHunter
#   BountyBoard.Hunters  leaderboard.BountyHunter (list element)
#   BountyBoard.RecentAwards  leaderboard.BountyAwardView (list element)
#   BountyBoard.Self  leaderboard.BountyHunter
#   CanonicalProtocolSpec.HardInvariants  science.ProtocolHardInvariants
#   ChainOut.Governance  zoo.GovernanceLinks
#   ChainOut.HanzoMainnet  zoo.ChainNetworkState
#   ChainOut.PoAIAnchors  zoo.PoAIAnchor (list element)
#   ChainOut.QChain  zoo.QChainState
#   ChainOut.Quasar  zoo.QuasarState
#   ChainOut.ZooMainnet  zoo.ChainNetworkState
#   ChallengesOut.Data  zoo.ZooChallenge (list element)
#   CommonsArtifact.Monetization  zoo.MonetizationSpec
#   ContributionsOut.Data  zoo.ZooContribution (list element)
#   DatasetsOut.Data  zoo.ZooDataset (list element)
#   EvaluationsOut.Data  zoo.ZooEvaluation (list element)
#   EvolutionRoundOut.Round  zoo.EvolutionRound
#   EvolutionRoundsOut.ActiveRound  zoo.EvolutionRound
#   EvolutionRoundsOut.Rounds  zoo.EvolutionRound (list element)
#   ExperimentsOut.Data  zoo.ZooExperiment (list element)
#   FederatedOut.Aggregation  zoo.AggregationStatus
#   FederatedOut.Rounds  zoo.FederatedRound (list element)
#   FederatedOut.Specifications  zoo.ZIPSpec (list element)
#   FleetOut.Agents  zoo.AgentHeartbeat (list element)
#   FleetOut.Alerts  zoo.FleetAlert (list element)
#   FleetOut.Leases  zoo.GenerationLease (list element)
#   FleetOut.Summary  zoo.FleetSummary
#   GalaxyView.Center  leaderboard.GalaxyCenter
#   GalaxyView.Stars  leaderboard.GalaxyStars
#   HealthOut.Upstreams  zoo.HealthUpstreams
#   HypothesesOut.Data  zoo.ZooHypothesis (list element)
#   LeaderboardView.Rows  leaderboard.LeaderboardRow (list element)
#   LeaderboardView.Self  leaderboard.SelfRank
#   LeaseOut.Lease  zoo.GenerationLease
#   MemoryBank.Monetization  zoo.MonetizationSpec
#   MemoryBanksOut.Data  zoo.MemoryBank (list element)
#   ModelArtifactsOut.Data  zoo.ModelArtifactEntry (list element)
#   NetworkOut.Chain  zoo.ChainOverview
#   NetworkOut.Endpoints  zoo.NetworkEndpoints
#   NetworkOut.Federated  zoo.FederatedOverview
#   NetworkOut.Governance  zoo.GovernanceLinks
#   OptimizationsOut.Data  zoo.ZooOptimization (list element)
#   PapersOut.Data  zoo.ZooPaper (list element)
#   PayoutsOut.Allocation  leaderboard.ResearchAllocationView
#   PayoutsOut.Receipts  leaderboard.PoAIReceipt (list element)
#   Preset.At  time.Time
#   Program.AcceptancePolicy  science.AcceptancePolicy
#   PulseView.Models  leaderboard.PulseSeries
#   PulseView.Orgs  leaderboard.PulseSeries
#   PulseView.Referred  leaderboard.PulseSeries
#   PulseView.Signups  leaderboard.PulseSeries
#   PulseView.Tokens  leaderboard.PulseSeries
#   PulseView.Tries  leaderboard.PulseTally (list element)
#   PulseView.Variety  leaderboard.PulseSeries
#   ReceiptsOut.Data  zoo.ZooReceipt (list element)
#   ReleaseIndexOut.ByLineage  zoo.ReleaseIndexGroup (list element)
#   ReleaseIndexOut.Data  zoo.ReleaseIndexEntry (list element)
#   ReleaseIndexOut.Summary  zoo.ReleaseIndexSummary
#   ReleasesOut.Data  zoo.ZooReleaseEntry (list element)
#   ReleasesOut.Summary  zoo.ReleasesSummary
#   ReplicationsOut.Data  zoo.ZooReplication (list element)
#   RewardsOut.Data  zoo.ZooRewardEntry (list element)
#   RunsOut.Data  zoo.ZooRun (list element)
#   StandingView.Rows  leaderboard.StandingRow (list element)
#   StandingView.Self  leaderboard.StandingSelf
#   Study.ExpectedRuns  science.PlannedRun (list element)
#   StudyReconciliation.Expected  science.ExpectedRunState (list element)
#   StudyReconciliation.Study  science.Study
#   Topology.Operations  science.OperationBinding (list element)
#   Trial.Arms  experiment.Arm (list element)
#   UpdateGenerationIn.Formats  zoo.FormatVariant (list element)
#   UpsertWeightAuditIn.Checks  zoo.WeightAuditChecks
#   VerificationsOut.Data  zoo.ZooVerification (list element)
#   WeightAuditOut.Audit  zoo.WeightAudit
#   ZooAncestorsOut.Ancestors  zoo.ZooAncestorNode (list element)
#   ZooAncestorsOut.Edges  zoo.ZooLineageEdge (list element)
#   ZooAncestorsOut.LineageSummary  zoo.ZooLineageSummary
#   ZooClaimsOut.Data  zoo.ZooClaimEntry (list element)
#   ZooDescendantsOut.CountsByRelation  zoo.ZooRelationCounts
#   ZooDescendantsOut.Descendants  zoo.ZooDescendantNode (list element)
#   ZooDescendantsOut.Edges  zoo.ZooLineageEdge (list element)
#   ZooGateUpdateIn.Gates  zoo.ZooGatePatch (list element)
#   ZooGenerationsOut.Core  zoo.ZooGenerationSummary (list element)
#   ZooGenerationsOut.Specialists  zoo.ZooGenerationSummary (list element)
#   ZooHomeOut.GPU  zoo.ZooGPUSummary
#   ZooHomeOut.GateSpecs  zoo.ZooGateSpec (list element)
#   ZooHomeOut.Generations  zoo.ZooGenerationSummary (list element)
#   ZooHomeOut.KPIs  zoo.ZooKPIs
#   ZooHomeOut.Realtime  zoo.ZooRealtime
#   ZooHomeOut.RecentUpdates  zoo.ZooUpdateEntry (list element)
#   ZooHomeOut.Specialists  zoo.ZooGenerationSummary (list element)
#   ZooPublishUpdateIn.PublishedClaims  zoo.ZooPublishClaimIn (list element)
#   benchmarkCatalog.Data  benchmark.Benchmark (list element)
#   benchmarkSpecList.Data  science.CanonicalBenchmarkSpec (list element)
#   claimsOut.Data  benchmark.ClaimRow (list element)
#   createBody.Arms  experiment.Arm (list element)
#   evaluatorList.Data  eval.evaluatorView (list element)
#   experimentList.Data  experiment.Trial (list element)
#   historyOut.Data  benchmark.ModelHistory (list element)
#   importIn.Data  benchmark.Item (list element)
#   leaderboard.Rows  benchmark.LeaderRow (list element)
#   measurements.Data  benchmark.measurement (list element)
#   optinView.Org  leaderboard.orgOptinView
#   optinView.User  leaderboard.userOptinView
#   presetList.Data  benchmark.Preset (list element)
#   presetStored.Preset  benchmark.Preset
#   programIn.AcceptancePolicy  science.AcceptancePolicy
#   programList.Data  science.Program (list element)
#   promoteOut.Data  benchmark.ClaimRow (list element)
#   protocolSpecList.Data  science.CanonicalProtocolSpec (list element)
#   putClaimsIn.Data  benchmark.Claim (list element)
#   runRequest.Judge  eval.judgeSpec
#   runRequest.Ref  eval.RunRef
#   runSummary.Results  eval.itemResult (list element)
#   runs.Data  eval.runRecord (list element)
#   scoreConfigList.Data  eval.scoreConfigView (list element)
#   scoreList.Data  eval.scoreView (list element)
#   scoreReq.Ref  eval.RunRef
#   scoreView.Ref  eval.RunRef
#   studyIn.ExpectedRuns  science.PlannedRun (list element)
#   studyList.Data  science.Study (list element)
#
# renamed (3) — spelled differently here than on every other surface:
#   get_zoo_memory-banks  ->  get_zoo_memory_banks
#   get_zoo_memory-banks_by_id  ->  get_zoo_memory_banks_by_id
#   get_zoo_release-index  ->  get_zoo_release_index
