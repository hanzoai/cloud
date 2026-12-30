package zoo

import (
	"encoding/json"
	"strings"
)

// Canonical model families / species exposed by /v1/zoo.
const (
	FamilyZen1              = "Zen 1"
	FamilyZen2              = "Zen 2"
	FamilyZen3              = "Zen 3"
	FamilyZen4              = "Zen 4"
	FamilyZen5              = "Zen 5"
	FamilyZen6              = "Zen 6"
	FamilyZen7              = "Zen 7"
	FamilyZen8              = "Zen 8"
	FamilyKai               = "Kai"
	FamilyEnso              = "Enso"
	FamilySekai             = "Sekai"
	FamilyJin               = "Jin"
	FamilySatori            = "Satori"
	FamilyZoo               = "Zoo"
	FamilySearch            = "Search"
	FamilyGuard             = "Guard"
	FamilyAgents            = "Agents"
	FamilyFrontierBaselines = "Frontier Baselines"

	// Backwards-compatible alias kept for legacy consumers.
	FamilySatoriJinKaiEnso = "Satori / Jin / Kai / Enso / Sekai"
)

// Canonical model derivation relations in the Zoo lineage DAG.
const (
	RelationRoot           = "root"
	RelationFinetune       = "finetune"
	RelationAdapter        = "adapter"
	RelationMerge          = "merge"
	RelationQuantized      = "quantized"
	RelationFederatedDelta = "federated_delta"
	RelationPretrain       = "pretrain"
)

// Canonical upstream parent kinds in the Zoo lineage DAG.
const (
	ParentKindBaseModel         = "base_model"
	ParentKindMergedParent      = "merged_parent"
	ParentKindPretrainingCorpus = "pretraining_corpus"
)

// Canonical artifact kinds in the zoo.network Open Network Social Commons.
const (
	ArtifactKindWeight  = "weight"
	ArtifactKindMem     = "mem"
	ArtifactKindAgent   = "agent"
	ArtifactKindDataset = "dataset"
	ArtifactKindPolicy  = "policy"
	ArtifactKindSystem  = "system"
	ArtifactKindStudy   = "study"
)

// Canonical MemoryBank kinds.
const (
	MemoryKindMemEpisodic     = "mem_episodic"
	MemoryKindSemanticSkills  = "semantic_skills"
	MemoryKindNeuralEditDelta = "neural_edit_delta"
	MemoryKindVerifiedTraces  = "verified_traces"
)

// Canonical scopes for commons artifacts and memory banks.
const (
	ScopeZooNetwork   = "zoo.network"
	ScopeOrganization = "organization"
	ScopePersonal     = "personal"
)

// PrivacyGuaranteeOptIn states the non-negotiable local-first publication rule.
const PrivacyGuaranteeOptIn = "opt_in_explicit_publish_only"

// ── Health ───────────────────────────────────────────────────────────────────

type noIn struct{}

// UpstreamStatus reports readiness of one composed upstream dependency.
type UpstreamStatus struct {
	// Status is ready, degraded, or unavailable.
	Status string `json:"status"`
	// Detail gives a concise diagnostic when degraded or unavailable.
	Detail string `json:"detail,omitempty"`
	// LatencyMS is the last probe duration in milliseconds when measured.
	LatencyMS int64 `json:"latency_ms,omitempty"`
}

// HealthUpstreams summarizes live readiness of research, models, and chain readers.
type HealthUpstreams struct {
	Research UpstreamStatus `json:"research"`
	Models   UpstreamStatus `json:"models"`
	Chain    UpstreamStatus `json:"chain"`
}

// HealthOut is returned by GET /v1/zoo/health.
type HealthOut struct {
	// OK is true whenever the embedded /v1/zoo plugin is mounted and serving.
	OK bool `json:"ok"`
	// Subsystem names the subsystem ("zoo").
	Subsystem string `json:"subsystem"`
	// Upstreams summarizes live readiness of composed sources.
	Upstreams HealthUpstreams `json:"upstreams"`
}

// ── Shared query & overview types ────────────────────────────────────────────

// ScopeIn carries optional visibility and organization selectors shared across
// read endpoints. IncludePrivate is strictly IAM/SuperAdmin gated.
type ScopeIn struct {
	// Org optionally selects the target organization (defaults to the public org
	// "hanzo" for public reads, or the caller's acting org when authenticated).
	Org string `json:"org"`
	// IncludePrivate requests private lab runs, studies, datasets, and org/personal
	// memory banks. Refused 403 unless the caller is a SuperAdmin (owner=="admin")
	// or authenticated into the target organization.
	IncludePrivate bool `json:"include_private"`
}

// ModelFamilySummary counts Zoo models across canonical families.
type ModelFamilySummary struct {
	Total    int            `json:"total"`
	ByFamily map[string]int `json:"by_family"`
}

// SatoriMilestone tracks honest progress across Satori M0..M5.
type SatoriMilestone struct {
	ID           string   `json:"id"`
	Title        string   `json:"title"`
	Status       string   `json:"status"`
	EvidenceRuns int      `json:"evidence_runs"`
	StudyIDs     []string `json:"study_ids"`
	Summary      string   `json:"summary"`
}

// FederatedOverview summarizes open network federated training status.
type FederatedOverview struct {
	Mode           string   `json:"mode"`
	RecordedRounds int      `json:"recorded_rounds"`
	Specs          []string `json:"specs"`
	GovernanceURL  string   `json:"governance_url"`
}

// MemoryBankOverview summarizes cross-model shared memory banks and social commons.
type MemoryBankOverview struct {
	Total           int    `json:"total"`
	PublicCount     int    `json:"public_count"`
	Endpoint        string `json:"endpoint"`
	CommonsTotal    int    `json:"commons_total"`
	CommonsPublic   int    `json:"commons_public"`
	CommonsEndpoint string `json:"commons_endpoint"`
	MarketplaceURL  string `json:"marketplace_url"`
}

// ChainOverview summarizes live Zoo/Hanzo chain and Quasar consensus status.
type ChainOverview struct {
	Status          string `json:"status"`
	ZooChainID      int64  `json:"zoo_chain_id"`
	ZooHeight       uint64 `json:"zoo_height"`
	ZooHasQuorum    bool   `json:"zoo_has_quorum"`
	HanzoChainID    int64  `json:"hanzo_chain_id"`
	HanzoHeight     uint64 `json:"hanzo_height"`
	HanzoHasQuorum  bool   `json:"hanzo_has_quorum"`
	QChainHeight    uint64 `json:"qchain_height"`
	QuasarHasQuorum bool   `json:"quasar_has_quorum"`
	StateRoot       string `json:"state_root,omitempty"`
}

// OverviewOut is returned by GET /v1/zoo/overview.
type OverviewOut struct {
	Visibility            string             `json:"visibility"`
	Models                ModelFamilySummary `json:"models"`
	StudiesTotal          int                `json:"studies_total"`
	RunsTotal             int                `json:"runs_total"`
	DatasetsTotal         int                `json:"datasets_total"`
	ConfirmedImprovements int                `json:"confirmed_improvements"`
	Falsifications        int                `json:"falsifications"`
	ScientificCredit      int                `json:"scientific_credit"`
	SatoriMilestones      []SatoriMilestone  `json:"satori_milestones"`
	Federated             FederatedOverview  `json:"federated"`
	MemoryBanks           MemoryBankOverview `json:"memory_banks"`
	Chain                 ChainOverview      `json:"chain"`
	Realtime              ZooRealtime        `json:"realtime"`
	FamiliesEndpoint      string             `json:"families_endpoint,omitempty"`
	SpecimensEndpoint     string             `json:"specimens_endpoint,omitempty"`
	Governance            *GovernanceLinks   `json:"governance,omitempty"`
}

// ── Models ───────────────────────────────────────────────────────────────────

// ModelsIn filters GET /v1/zoo/models.
type ModelsIn struct {
	Family         string `json:"family"`
	Tier           string `json:"tier"`
	Status         string `json:"status"`
	Q              string `json:"q"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// ModelIDIn identifies one model for GET /v1/zoo/models/:id.
type ModelIDIn struct {
	ID             string `json:"id" path:"id"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// ModelPricing carries public per-1M token pricing when listed in the catalog.
type ModelPricing struct {
	PromptPer1MUSD     float64 `json:"prompt_per_1m_usd"`
	CompletionPer1MUSD float64 `json:"completion_per_1m_usd"`
	Free               bool    `json:"free"`
}

// ModelRadar holds normalized 0..100 capability axes derived strictly from real
// benchmark and telemetry measurements. Every unmeasured axis is explicit JSON
// null — NEVER fabricated.
type ModelRadar struct {
	Math              *float64 `json:"math"`
	Science           *float64 `json:"science"`
	Coding            *float64 `json:"coding"`
	Speed             *float64 `json:"speed"`
	Efficiency        *float64 `json:"efficiency"`
	Safety            *float64 `json:"safety"`
	ContinualLearning *float64 `json:"continual_learning"`
}

// BenchmarkScore records one verified or observed benchmark score for a model.
type BenchmarkScore struct {
	Score      float64  `json:"score"`
	Unit       string   `json:"unit"`
	Metric     string   `json:"metric"`
	DeltaPP    *float64 `json:"delta_pp"`
	RunID      string   `json:"run_id"`
	Completion string   `json:"completion"`
	Verified   bool     `json:"verified"`
	MeasuredAt string   `json:"measured_at,omitempty"`
}

// ModelTelemetry holds measured runtime performance metrics when present in runs.
type ModelTelemetry struct {
	TokPerSec *float64 `json:"tok_per_sec,omitempty"`
	TTFTMS    *float64 `json:"ttft_ms,omitempty"`
	RSSGB     *float64 `json:"rss_gb,omitempty"`
	KVCacheGB *float64 `json:"kv_cache_gb,omitempty"`
}

// RunRef is a compact linked run summary embedded on a model record.
type RunRef struct {
	ID         string `json:"id"`
	Benchmark  string `json:"benchmark"`
	Study      string `json:"study,omitempty"`
	Domain     string `json:"domain"`
	Outcome    string `json:"outcome"`
	Completion string `json:"completion"`
	When       string `json:"when,omitempty"`
}

// MemoryBankRef links a model to a compatible cross-model shared memory bank.
type MemoryBankRef struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Kind          string `json:"kind"`
	Scope         string `json:"scope"`
	SchemaVersion string `json:"schema_version"`
	Verified      bool   `json:"verified"`
	Endpoint      string `json:"endpoint"`
}

// ZooModel represents one model in the unified Model Zoo.
type ZooModel struct {
	ID                string                    `json:"id"`
	Name              string                    `json:"name"`
	Family            string                    `json:"family"`
	FamilySlug        string                    `json:"family_slug,omitempty"`
	Generation        int                       `json:"generation,omitempty"`
	Tier              string                    `json:"tier,omitempty"`
	Visibility        string                    `json:"visibility,omitempty"`
	Availability      string                    `json:"availability,omitempty"`
	Architecture      string                    `json:"architecture,omitempty"`
	Foundation        string                    `json:"foundation,omitempty"`
	ContextLength     int                       `json:"context_length,omitempty"`
	ThinkingMode      string                    `json:"thinking_mode,omitempty"`
	LoopingMode       string                    `json:"looping_mode,omitempty"`
	Capabilities      []string                  `json:"capabilities,omitempty"`
	HardwareClass     string                    `json:"hardware_class,omitempty"`
	SharedWeights     bool                      `json:"shared_weights,omitempty"`
	SharedWeightsBase string                    `json:"shared_weights_base,omitempty"`
	PairedRequired    bool                      `json:"paired_required,omitempty"`
	Certified         bool                      `json:"certified"`
	GatesSummary      *ZooGatesSummary          `json:"gates_summary,omitempty"`
	Formats           []ZooModelFormat          `json:"formats,omitempty"`
	HFRepos           []string                  `json:"hf_repos,omitempty"`
	Blockers          []string                  `json:"blockers,omitempty"`
	Owner             string                    `json:"owner,omitempty"`
	ETA               string                    `json:"eta,omitempty"`
	ActiveJobID         string                    `json:"active_job_id,omitempty"`
	Notes               string                    `json:"notes,omitempty"`
	PublishedSummary    string                    `json:"published_summary,omitempty"`
	PublishedClaims     []PublishedClaim          `json:"published_claims,omitempty"`
	PublishGateReceipts bool                      `json:"publish_gate_receipts,omitempty"`
	Publication         *PublicationState         `json:"publication,omitempty"`
	UpdatedAt           string                    `json:"updated_at,omitempty"`
	Pricing           *ModelPricing             `json:"pricing,omitempty"`
	Status            string                    `json:"status"`
	License           string                    `json:"license,omitempty"`
	Radar             ModelRadar                `json:"radar"`
	Benchmarks        map[string]BenchmarkScore `json:"benchmarks"`
	Telemetry         *ModelTelemetry           `json:"telemetry,omitempty"`
	RecentRuns        []RunRef                  `json:"recent_runs"`
	SharedMemoryBanks []MemoryBankRef           `json:"shared_memory_banks,omitempty"`
	redacted          bool
}

// MarshalJSON strictly limits public wire output for private research models
// (e.g. Zen 8) to {id, name, status, availability} plus allowlisted public
// Genesis release pointers (license, hf_repos) when publicly released, with
// zero internal R&D metrics, claims, formats, hostnames, or LAN IPs.
func (m ZooModel) MarshalJSON() ([]byte, error) {
	if m.redacted {
		avail := strings.TrimSpace(m.Availability)
		if avail == "" {
			avail = publicRedactedAvailability(m.ID, m.FamilySlug)
		}
		return json.Marshal(struct {
			ID           string   `json:"id"`
			Name         string   `json:"name"`
			Status       string   `json:"status"`
			Availability string   `json:"availability"`
			License      string   `json:"license,omitempty"`
			HFRepos      []string `json:"hf_repos,omitempty"`
		}{
			ID:           m.ID,
			Name:         m.Name,
			Status:       "private_research",
			Availability: avail,
			License:      m.License,
			HFRepos:      m.HFRepos,
		})
	}
	type alias ZooModel
	return json.Marshal(alias(m))
}

// ModelsOut is returned by GET /v1/zoo/models.
type ModelsOut struct {
	Visibility string         `json:"visibility"`
	Data       []ZooModel     `json:"data"`
	Total      int            `json:"total"`
	ByFamily   map[string]int `json:"by_family"`
}

// ModelDetailOut is returned by GET /v1/zoo/models/:id.
type ModelDetailOut struct {
	Visibility string              `json:"visibility"`
	Model      ZooModel            `json:"model"`
	Provenance *ZooModelProvenance `json:"provenance,omitempty"`
	Updates    []ZooUpdateEntry    `json:"updates,omitempty"`
}

// ── Datasets ─────────────────────────────────────────────────────────────────

// DatasetsIn filters GET /v1/zoo/datasets.
type DatasetsIn struct {
	Domain         string `json:"domain"`
	Q              string `json:"q"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// DatasetSplit describes one named split of a dataset/benchmark corpus.
type DatasetSplit struct {
	Name       string `json:"name"`
	Items      int    `json:"items"`
	Definition string `json:"definition,omitempty"`
}

// ZooDataset represents one indexed training or evaluation dataset/corpus.
type ZooDataset struct {
	ID                    string         `json:"id"`
	Name                  string         `json:"name"`
	Domain                string         `json:"domain"`
	Splits                []DatasetSplit `json:"splits"`
	ItemCount             int            `json:"item_count"`
	DecontaminationStatus string         `json:"decontamination_status"`
	ArtifactSHA256s       []string       `json:"artifact_sha256s"`
	LinkedStudies         []string       `json:"linked_studies"`
	LinkedRuns            []string       `json:"linked_runs"`
	License               string         `json:"license,omitempty"`
	Origin                string         `json:"origin,omitempty"`
	Tags                  []string       `json:"tags"`
	Visibility            string         `json:"visibility"`
}

// DatasetsOut is returned by GET /v1/zoo/datasets.
type DatasetsOut struct {
	Visibility string       `json:"visibility"`
	Data       []ZooDataset `json:"data"`
	Total      int          `json:"total"`
}

// ── Runs ─────────────────────────────────────────────────────────────────────

// RunsIn filters and paginates GET /v1/zoo/runs.
type RunsIn struct {
	Domain         string `json:"domain"`
	Model          string `json:"model"`
	Study          string `json:"study"`
	Benchmark      string `json:"benchmark"`
	Scientist      string `json:"scientist"`
	Outcome        string `json:"outcome"`
	Q              string `json:"q"`
	Limit          int    `json:"limit"`
	Cursor         string `json:"cursor"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// ZooMeasure is one measured quantity on a run.
type ZooMeasure struct {
	Category string   `json:"category"`
	Metric   string   `json:"metric"`
	Value    float64  `json:"value"`
	Lo       *float64 `json:"lo,omitempty"`
	Hi       *float64 `json:"hi,omitempty"`
	N        *int     `json:"n,omitempty"`
	Of       *int     `json:"of,omitempty"`
}

// ZooRun represents one canonical training, evolution, inference, systems, or
// benchmark run in the Zoo explorer.
type ZooRun struct {
	ID            string       `json:"id"`
	Domain        string       `json:"domain"`
	Model         string       `json:"model"`
	Study         string       `json:"study,omitempty"`
	Benchmark     string       `json:"benchmark"`
	Split         string       `json:"split,omitempty"`
	Scientist     string       `json:"scientist,omitempty"`
	Outcome       string       `json:"outcome"`
	Completion    string       `json:"completion"`
	Visibility    string       `json:"visibility"`
	Baseline      bool         `json:"baseline,omitempty"`
	Measures      []ZooMeasure `json:"measures"`
	DatasetDigest string       `json:"dataset_digest,omitempty"`
	When          string       `json:"when,omitempty"`
	Ended         string       `json:"ended,omitempty"`
	Notes         string       `json:"notes,omitempty"`
}

// RunsOut is returned by GET /v1/zoo/runs.
type RunsOut struct {
	Visibility string   `json:"visibility"`
	Data       []ZooRun `json:"data"`
	Total      int      `json:"total"`
	NextCursor string   `json:"next_cursor,omitempty"`
}

// ── Federated (ZIP-0410 / ZIP-0423) ──────────────────────────────────────────

// ZIPSpec links a canonical Zoo Improvement Proposal governing open training.
type ZIPSpec struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Summary string `json:"summary"`
	URL     string `json:"url"`
}

// FederatedRound records one observed federated / DSO round from research runs.
type FederatedRound struct {
	ID            string  `json:"id"`
	Study         string  `json:"study,omitempty"`
	Model         string  `json:"model"`
	Benchmark     string  `json:"benchmark,omitempty"`
	Outcome       string  `json:"outcome"`
	Completion    string  `json:"completion"`
	Score         float64 `json:"score,omitempty"`
	Metric        string  `json:"metric,omitempty"`
	ArtifactHash  string  `json:"artifact_hash,omitempty"`
	Verified      bool    `json:"verified"`
	When          string  `json:"when,omitempty"`
}

// AggregationStatus summarizes Byzantine aggregation & verification receipts.
type AggregationStatus struct {
	Algorithm        string `json:"algorithm"`
	VerifiedReceipts int    `json:"verified_receipts"`
	RejectedReceipts int    `json:"rejected_receipts"`
	PendingReceipts  int    `json:"pending_receipts"`
}

// FederatedOut is returned by GET /v1/zoo/federated.
type FederatedOut struct {
	Visibility     string            `json:"visibility"`
	Mode           string            `json:"mode"`
	Specifications []ZIPSpec         `json:"specifications"`
	Rounds         []FederatedRound  `json:"rounds"`
	TotalRounds    int               `json:"total_rounds"`
	Aggregation    AggregationStatus `json:"aggregation"`
	GovernanceURL  string            `json:"governance_url"`
}

// ── Chain ────────────────────────────────────────────────────────────────────

// ChainNetworkState reports live consensus status for one Lux/Zoo/Hanzo L1.
type ChainNetworkState struct {
	Key            string   `json:"key"`
	Brand          string   `json:"brand"`
	Network        string   `json:"network"`
	NetworkID      uint32   `json:"network_id"`
	ChainID        int64    `json:"chain_id"`
	GenesisHash    string   `json:"genesis_hash,omitempty"`
	Aliases        []string `json:"aliases,omitempty"`
	Height         uint64   `json:"height"`
	Quorum         int      `json:"quorum"`
	CommitteeSize  int      `json:"committee_size"`
	PeersConnected int      `json:"peers_connected"`
	PeersExpected  int      `json:"peers_expected"`
	HasQuorum      bool     `json:"has_quorum"`
}

// QChainState summarizes the Quantum chain tip and epoch commitment root.
type QChainState struct {
	Height              uint64 `json:"height"`
	TipHash             string `json:"tip_hash,omitempty"`
	Epoch               uint64 `json:"epoch"`
	EpochCommitmentRoot string `json:"epoch_commitment_root,omitempty"`
}

// QuasarServiceLease reports an active HA KV or SQL leadership lease.
type QuasarServiceLease struct {
	Service string `json:"service"`
	Epoch   uint64 `json:"epoch"`
	OwnerID string `json:"owner_id"`
}

// QuasarState reports Quasar consensus height, quorum, state root, and HA leases.
type QuasarState struct {
	Height                uint64              `json:"height"`
	HeadHash              string              `json:"head_hash,omitempty"`
	StateRoot             string              `json:"state_root,omitempty"`
	PublicStateHash       string              `json:"public_state_hash,omitempty"`
	QuorumTerm            uint64              `json:"quorum_term"`
	HasQuorum             bool                `json:"has_quorum"`
	CommitteeMembersAlive int                 `json:"committee_members_alive"`
	QuorumThreshold       int                 `json:"quorum_threshold"`
	KV                    *QuasarServiceLease `json:"kv,omitempty"`
	SQL                   *QuasarServiceLease `json:"sql,omitempty"`
}

// PoAIAnchor is one Proof-of-AI claim the Hanzo chain settled, read from the
// Credited log of its mint. Anyone can check it against the chain by Tx.
type PoAIAnchor struct {
	Claim       string `json:"claim"`
	ChainID     int64  `json:"chain_id"`
	Block       uint64 `json:"block"`
	Tx          string `json:"tx"`
	User        string `json:"user"`
	Provider    string `json:"provider"`
	UserWei     string `json:"user_wei"`
	ProviderWei string `json:"provider_wei"`
	SettledAt   string `json:"settled_at,omitempty"`
}

// ZooGovernanceContract binds a live on-chain DAO Safe, NetworkParamsV1, and
// voting portal to a specific chain ID.
type ZooGovernanceContract struct {
	ChainID       int64  `json:"chain_id"`
	DAOSafe       string `json:"dao_safe,omitempty"`
	NetworkParams string `json:"network_params,omitempty"`
	VoteURL       string `json:"vote_url"`
	ProposalsURL  string `json:"proposals_url,omitempty"`
}

// ZooVoteURLs lists canonical voting portals across Zoo, Hanzo, and Lux DAOs.
type ZooVoteURLs struct {
	Zoo   string `json:"zoo"`
	Hanzo string `json:"hanzo"`
	Lux   string `json:"lux"`
}

// GovernanceLinks points to canonical ZIP governance, live DAO contracts, and
// Zoo Model Lineage endpoints.
type GovernanceLinks struct {
	ZIPsURL           string                 `json:"zips_url"`
	NetworkURL        string                 `json:"network_url"`
	KeyZIPs           []string               `json:"key_zips"`
	VoteURLs          *ZooVoteURLs           `json:"vote_urls,omitempty"`
	ZooDAO            *ZooGovernanceContract `json:"zoo_dao,omitempty"`
	HanzoGovernor     *ZooGovernanceContract `json:"hanzo_governor,omitempty"`
	LuxDAO            *ZooGovernanceContract `json:"lux_dao,omitempty"`
	FamiliesEndpoint  string                 `json:"families_endpoint,omitempty"`
	SpecimensEndpoint string                 `json:"specimens_endpoint,omitempty"`
}

// ChainOut is returned by GET /v1/zoo/chain.
type ChainOut struct {
	Status       string             `json:"status"`
	Cached       bool               `json:"cached"`
	FetchedAt    string             `json:"fetched_at,omitempty"`
	Detail       string             `json:"detail,omitempty"`
	ZooMainnet   *ChainNetworkState `json:"zoo_mainnet,omitempty"`
	HanzoMainnet *ChainNetworkState `json:"hanzo_mainnet,omitempty"`
	QChain       *QChainState       `json:"qchain,omitempty"`
	Quasar       *QuasarState       `json:"quasar,omitempty"`
	PoAIAnchors  []PoAIAnchor       `json:"poai_anchors"`
	Governance   GovernanceLinks    `json:"governance"`
}

// ── Shared Memory Banks & Open Network Social Commons (zoo.network) ──────────

// MonetizationSpec describes how an artifact or shared memory bank settles
// royalties on zoo.network (Zoo L1 chainId 200200, ZOO asset).
// Never includes fabricated revenue or fake transaction counts.
type MonetizationSpec struct {
	Network          string  `json:"network"`
	ChainID          int64   `json:"chain_id"`
	Asset            string  `json:"asset"`
	Model            string  `json:"model"`
	CreatorShareBPS  int     `json:"creator_share_bps"`
	ProtocolShareBPS int     `json:"protocol_share_bps"`
	SettlementStatus string  `json:"settlement_status"`
	OnChainAnchor    *string `json:"on_chain_anchor"`
	MarketplaceURL   string  `json:"marketplace_url"`
}

// MemoryBank represents a cross-model Shared Memory Bank mountable across
// compatible Zoo models and monetizable on zoo.network.
type MemoryBank struct {
	ID               string           `json:"id"`
	Name             string           `json:"name"`
	Description      string           `json:"description"`
	Scope            string           `json:"scope"`
	Kind             string           `json:"kind"`
	CompatibleModels []string         `json:"compatible_models"`
	SchemaVersion    string           `json:"schema_version"`
	EntryCount       int              `json:"entry_count"`
	ArtifactSHA256   string           `json:"artifact_sha256,omitempty"`
	LinkedStudies    []string         `json:"linked_studies"`
	Verified         bool             `json:"verified"`
	Monetization     MonetizationSpec `json:"monetization"`
	PrivacyGuarantee string           `json:"privacy_guarantee"`
}

// MemoryBanksIn filters GET /v1/zoo/memory-banks.
type MemoryBanksIn struct {
	Kind            string `json:"kind"`
	CompatibleModel string `json:"compatible_model"`
	Q               string `json:"q"`
	Org             string `json:"org"`
	IncludePrivate  bool   `json:"include_private"`
}

// MemoryBankIDIn identifies one shared memory bank for GET /v1/zoo/memory-banks/:id.
type MemoryBankIDIn struct {
	ID             string `json:"id" path:"id"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// MemoryBanksOut is returned by GET /v1/zoo/memory-banks.
type MemoryBanksOut struct {
	Visibility string       `json:"visibility"`
	Data       []MemoryBank `json:"data"`
	Total      int          `json:"total"`
}

// CommonsArtifact represents any shareable AI artifact in the zoo.network Open
// Network Social Commons (weights, mem / .mem, agents, datasets, policies, systems, studies).
type CommonsArtifact struct {
	ID                 string           `json:"id"`
	Kind               string           `json:"kind"`
	SubKind            string           `json:"sub_kind,omitempty"`
	Name               string           `json:"name"`
	Description        string           `json:"description"`
	Creator            string           `json:"creator"`
	Scope              string           `json:"scope"`
	CompatibleModels   []string         `json:"compatible_models"`
	ParentSHA256       string           `json:"parent_sha256,omitempty"`
	ArtifactSHA256     string           `json:"artifact_sha256,omitempty"`
	VerificationStatus string           `json:"verification_status"`
	SchemaVersion      string           `json:"schema_version,omitempty"`
	EntryCount         int              `json:"entry_count,omitempty"`
	LinkedStudies      []string         `json:"linked_studies"`
	Tags               []string         `json:"tags"`
	Monetization       MonetizationSpec `json:"monetization"`
	PrivacyGuarantee   string           `json:"privacy_guarantee"`
}

// CommonsIn filters GET /v1/zoo/commons.
type CommonsIn struct {
	Kind            string `json:"kind"`
	CompatibleModel string `json:"compatible_model"`
	Q               string `json:"q"`
	Org             string `json:"org"`
	IncludePrivate  bool   `json:"include_private"`
}

// CommonsIDIn identifies one commons artifact for GET /v1/zoo/commons/:id.
type CommonsIDIn struct {
	ID             string `json:"id" path:"id"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// CommonsOut is returned by GET /v1/zoo/commons.
type CommonsOut struct {
	Visibility string            `json:"visibility"`
	Data       []CommonsArtifact `json:"data"`
	Total      int               `json:"total"`
	ByKind     map[string]int    `json:"by_kind"`
}

// ── Model Lineage & Open Evolution Taxonomy ──────────────────────────────────

// ZooBaseModelRef summarizes a root/base specimen belonging to a model family.
type ZooBaseModelRef struct {
	ID                   string `json:"id"`
	Name                 string `json:"name"`
	Architecture         string `json:"architecture,omitempty"`
	Status               string `json:"status"`
	License              string `json:"license,omitempty"`
	ParameterCount       *int64 `json:"parameter_count"`
	ActiveParameterCount *int64 `json:"active_parameter_count"`
	ParameterLabel       string `json:"parameter_label,omitempty"`
	SpecimenEndpoint     string `json:"specimen_endpoint"`
}

// ZooFamilyGovernance links a model family to its on-chain DAO governance and
// specification proposals.
type ZooFamilyGovernance struct {
	DAOSafe           string                 `json:"dao_safe,omitempty"`
	NetworkParams     string                 `json:"network_params,omitempty"`
	VoteURL           string                 `json:"vote_url"`
	ChainID           int64                  `json:"chain_id"`
	ProposalsEndpoint string                 `json:"proposals_endpoint"`
	Specs             []string               `json:"specs"`
	ZooDAO            *ZooGovernanceContract `json:"zoo_dao,omitempty"`
	HanzoGovernor     *ZooGovernanceContract `json:"hanzo_governor,omitempty"`
}

// ZooEvolutionSummary counts observed derivations by canonical relation and
// verified evaluation/training runs within a model family.
type ZooEvolutionSummary struct {
	Finetune     int `json:"finetune"`
	Adapter      int `json:"adapter"`
	Merge        int `json:"merge"`
	Quantized    int `json:"quantized"`
	VerifiedRuns int `json:"verified_runs"`
}

// ZooSpecimenIDIn identifies one specimen for GET /v1/zoo/specimens/:id and
// GET /v1/zoo/specimens/:id/ancestors.
type ZooSpecimenIDIn struct {
	// ID is the canonical specimen or checkpoint identifier (URL-unescaped, case-insensitive fallback).
	ID string `json:"id" path:"id"`
	// Org optionally selects the target organization.
	Org string `json:"org"`
	// IncludePrivate requests private lab checkpoints and internal base-model edges (403 unless authorized).
	IncludePrivate bool `json:"include_private"`
}

// ZooSpecimenWeights carries strictly observed weight artifact metadata (never fabricated).
type ZooSpecimenWeights struct {
	ArtifactSHA256 string `json:"artifact_sha256,omitempty"`
	ContentSHA256  string `json:"content_sha256,omitempty"`
	Format         string `json:"format,omitempty"`
	Precision      string `json:"precision,omitempty"`
	SizeBytes      *int64 `json:"size_bytes,omitempty"`
	URI            string `json:"uri,omitempty"`
}

// ZooSpecimenParent records one explicit upstream lineage edge from a parent
// base model, merged parent, or pretraining corpus.
type ZooSpecimenParent struct {
	ParentID string `json:"parent_id"`
	Kind     string `json:"kind"`
	Relation string `json:"relation"`
}

// ZooLineagePolicy summarizes license compatibility, decontamination status, and
// whether open downstream derivation is permitted.
type ZooLineagePolicy struct {
	LicenseCompatible     bool   `json:"license_compatible"`
	DecontaminationStatus string `json:"decontamination_status"`
	DerivationAllowed     bool   `json:"derivation_allowed"`
}

// ZooSpecimenGovernance binds a specimen to live verified DAO governance and
// optional on-chain Proof-of-AI anchor receipt.
type ZooSpecimenGovernance struct {
	DAOSafe           string                 `json:"dao_safe,omitempty"`
	NetworkParams     string                 `json:"network_params,omitempty"`
	VoteURL           string                 `json:"vote_url"`
	ChainID           int64                  `json:"chain_id"`
	ProposalsEndpoint string                 `json:"proposals_endpoint"`
	PoAIAnchor        string                 `json:"poai_anchor,omitempty"`
	ZooDAO            *ZooGovernanceContract `json:"zoo_dao,omitempty"`
	HanzoGovernor     *ZooGovernanceContract `json:"hanzo_governor,omitempty"`
}

// ZooSpecimenOut is returned by GET /v1/zoo/specimens/:id.
type ZooSpecimenOut struct {
	ID                   string                    `json:"id"`
	Name                 string                    `json:"name"`
	Family               string                    `json:"family"`
	FamilyID             string                    `json:"family_id"`
	Architecture         string                    `json:"architecture,omitempty"`
	Status               string                    `json:"status"`
	License              string                    `json:"license,omitempty"`
	ParameterCount       *int64                    `json:"parameter_count"`
	ActiveParameterCount *int64                    `json:"active_parameter_count"`
	ParameterLabel       string                    `json:"parameter_label,omitempty"`
	Weights              ZooSpecimenWeights        `json:"weights"`
	DatasetTags          []string                  `json:"dataset_tags"`
	Parents              []ZooSpecimenParent       `json:"parents"`
	DerivationRelation   string                    `json:"derivation_relation"`
	LineagePolicy        ZooLineagePolicy          `json:"lineage_policy"`
	Governance           ZooSpecimenGovernance     `json:"governance"`
	Benchmarks           map[string]BenchmarkScore `json:"benchmarks"`
	RecentRuns           []RunRef                  `json:"recent_runs"`
	SharedMemoryBanks    []MemoryBankRef           `json:"shared_memory_banks,omitempty"`
	Visibility           string                    `json:"visibility"`
}

// ZooLineageEdge represents one directed derivation edge (from parent -> to child).
type ZooLineageEdge struct {
	From     string `json:"from"`
	To       string `json:"to"`
	Relation string `json:"relation"`
	Kind     string `json:"kind"`
}

// ZooAncestorNode describes one upstream ancestor reached during BFS traversal.
type ZooAncestorNode struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Kind           string   `json:"kind"`
	Relation       string   `json:"relation"`
	Depth          int      `json:"depth"`
	DirectParentOf []string `json:"direct_parent_of"`
	License        string   `json:"license,omitempty"`
	ParameterCount *int64   `json:"parameter_count"`
	DatasetTags    []string `json:"dataset_tags"`
	ArtifactSHA256 string   `json:"artifact_sha256,omitempty"`
}

// ZooLineageSummary aggregates transitive license and decontamination findings
// across an ancestor walk.
type ZooLineageSummary struct {
	TransitiveLicenses    []string `json:"transitive_licenses"`
	LicenseCompatible     bool     `json:"license_compatible"`
	DecontaminationStatus string   `json:"decontamination_status"`
	CycleDetected         bool     `json:"cycle_detected"`
	TotalAncestors        int      `json:"total_ancestors"`
}

// ZooAncestorsOut is returned by GET /v1/zoo/specimens/:id/ancestors.
type ZooAncestorsOut struct {
	SpecimenID         string            `json:"specimen_id"`
	Visibility         string            `json:"visibility"`
	Ancestors          []ZooAncestorNode `json:"ancestors"`
	Edges              []ZooLineageEdge  `json:"edges"`
	RootBaseModels     []string          `json:"root_base_models"`
	PretrainingCorpora []string          `json:"pretraining_corpora"`
	MergedParents      []string          `json:"merged_parents"`
	MaxDepth           int               `json:"max_depth"`
	LineageSummary     ZooLineageSummary `json:"lineage_summary"`
}

// ZooDescendantsIn filters GET /v1/zoo/specimens/:id/descendants.
type ZooDescendantsIn struct {
	// ID is the root specimen identifier whose downstream branches are traversed.
	ID string `json:"id" path:"id"`
	// Relation optionally filters descendants by derivation relation: finetune, adapter, merge, or quantized.
	Relation string `json:"relation"`
	// Org optionally selects the target organization.
	Org string `json:"org"`
	// IncludePrivate requests private lab checkpoints and internal branches (403 unless authorized).
	IncludePrivate bool `json:"include_private"`
}

// ZooDescendantNode describes one downstream derived specimen.
type ZooDescendantNode struct {
	ID             string             `json:"id"`
	Name           string             `json:"name"`
	Family         string             `json:"family"`
	Relation       string             `json:"relation"`
	Depth          int                `json:"depth"`
	ParentID       string             `json:"parent_id"`
	License        string             `json:"license,omitempty"`
	ParameterCount *int64             `json:"parameter_count"`
	Weights        ZooSpecimenWeights `json:"weights"`
	DatasetTags    []string           `json:"dataset_tags"`
}

// ZooRelationCounts summarizes descendant counts across the four canonical
// derivation relations.
type ZooRelationCounts struct {
	Finetune  int `json:"finetune"`
	Adapter   int `json:"adapter"`
	Merge     int `json:"merge"`
	Quantized int `json:"quantized"`
}

// ZooDescendantsOut is returned by GET /v1/zoo/specimens/:id/descendants.
type ZooDescendantsOut struct {
	SpecimenID       string              `json:"specimen_id"`
	RelationFilter   string              `json:"relation_filter,omitempty"`
	Visibility       string              `json:"visibility"`
	Descendants      []ZooDescendantNode `json:"descendants"`
	Edges            []ZooLineageEdge    `json:"edges"`
	CountsByRelation ZooRelationCounts   `json:"counts_by_relation"`
	Total            int                 `json:"total"`
}
