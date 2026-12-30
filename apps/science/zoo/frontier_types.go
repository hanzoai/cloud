package zoo

import (
	"encoding/json"
	"strings"
)

// frontier_types.go — typed contracts for the Zen 1..8 Frontier LLM Model Zoo
// 12-gate dual-format certification and live tracking plane (/v1/zoo,
// /v1/zoo/generations*, /v1/zoo/models/:id/{status,gates}, POST /v1/zoo/updates).

// ZooGateSpec defines one of the 12 canonical one-gate checks (G1..G12).
type ZooGateSpec struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

// ZooGateResult records the status of one one-gate check (G1..G12) on a format.
type ZooGateResult struct {
	Gate             string   `json:"gate"`
	Name             string   `json:"name"`
	Description      string   `json:"description,omitempty"`
	Status           string   `json:"status"` // pass | fail | running | pending | blocked | stale
	Score            *float64 `json:"score,omitempty"`
	ReceiptRef       string   `json:"receipt_ref,omitempty"`
	MeasuredSHA256   string   `json:"measured_sha256,omitempty"`
	ArtifactRevision string   `json:"artifact_revision,omitempty"`
	Detail           string   `json:"detail,omitempty"`
	UpdatedAt        string   `json:"updated_at,omitempty"`
}

// ZooModelFormat tracks one master or quantized serving format with its 12-gate breakdown.
type ZooModelFormat struct {
	Format           string          `json:"format"`
	Label            string          `json:"label"`
	Role             string          `json:"role"` // master | quantized | specialist
	RequiredForCert  bool            `json:"required_for_cert"`
	HFRepo           string          `json:"hf_repo,omitempty"`
	ArtifactRevision string          `json:"artifact_revision,omitempty"`
	CheckpointSHA256 string          `json:"checkpoint_sha256,omitempty"`
	GateBinary       string          `json:"gate_binary,omitempty"`
	HardwareClass    string          `json:"hardware_class,omitempty"`
	GatesPassed      int             `json:"gates_passed"`
	GatesTotal       int             `json:"gates_total"`
	Certified        bool            `json:"certified"`
	Gates            []ZooGateResult `json:"gates"`
	UpdatedAt        string          `json:"updated_at,omitempty"`
}

// ZooGatesSummary summarizes dual-format 12/12 certification progress for a model.
type ZooGatesSummary struct {
	MasterPassed     int  `json:"master_passed"`
	MasterTotal      int  `json:"master_total"`
	QuantPassed      int  `json:"quant_passed"`
	QuantTotal       int  `json:"quant_total"`
	FormatsCertified int  `json:"formats_certified"`
	FormatsTotal     int  `json:"formats_total"`
	PairedCertified  bool `json:"paired_certified"`
}

// ZooModelProvenance records canonical open-weight lineage and certification policy.
type ZooModelProvenance struct {
	Foundation     string   `json:"foundation,omitempty"`
	License        string   `json:"license,omitempty"`
	HFRepos        []string `json:"hf_repos,omitempty"`
	GatePolicy     string   `json:"gate_policy"`
	HardwareClass  string   `json:"hardware_class,omitempty"`
	SharedWeights  bool     `json:"shared_weights,omitempty"`
	SharedBaseSlug string   `json:"shared_base_slug,omitempty"`
}

// ZooModelRecord is the persisted/seeded canonical model tracking record.
type ZooModelRecord struct {
	ID                string           `json:"id"`
	Name              string           `json:"name"`
	Family            string           `json:"family"`
	FamilySlug        string           `json:"family_slug"`
	Generation        int              `json:"generation,omitempty"`
	Tier              string           `json:"tier"`       // core | specialist
	Visibility        string           `json:"visibility"` // public | private
	Availability      string           `json:"availability"`
	Architecture      string           `json:"architecture,omitempty"`
	Foundation        string           `json:"foundation,omitempty"`
	License           string           `json:"license,omitempty"`
	ContextLength     int              `json:"context_length,omitempty"`
	ThinkingMode      string           `json:"thinking_mode,omitempty"`
	LoopingMode       string           `json:"looping_mode,omitempty"`
	Capabilities      []string         `json:"capabilities,omitempty"`
	Status            string           `json:"status"`
	PairedRequired    bool             `json:"paired_required"`
	Certified         bool             `json:"certified"`
	GatesSummary      *ZooGatesSummary `json:"gates_summary,omitempty"`
	Formats           []ZooModelFormat `json:"formats,omitempty"`
	HFRepos           []string         `json:"hf_repos,omitempty"`
	HardwareClass     string           `json:"hardware_class,omitempty"`
	SharedWeights     bool             `json:"shared_weights,omitempty"`
	SharedWeightsBase string           `json:"shared_weights_base,omitempty"`
	Owner             string           `json:"owner,omitempty"`
	ETA               string           `json:"eta,omitempty"`
	ActiveJobID       string           `json:"active_job_id,omitempty"`
	Blockers          []string         `json:"blockers,omitempty"`
	Notes             string           `json:"notes,omitempty"`
	Publication       PublicationState `json:"publication"`
	UpdatedAt         string           `json:"updated_at,omitempty"`
}

// ValidClaimTracks enumerates the allowed editorial publication tracks (HIP-0311).
var ValidClaimTracks = map[string]bool{
	"weight_only":   true,
	"adaptive_zen8": true,
	"architecture":  true,
	"efficiency":    true,
	"safety":        true,
}

// PublishedClaim is one explicitly curated editorial claim approved for external display.
type PublishedClaim struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Value       string `json:"value"`
	Track       string `json:"track"` // "weight_only" | "adaptive_zen8" | "architecture" | "efficiency" | "safety"
	Methodology string `json:"methodology,omitempty"`
	ReceiptRef  string `json:"receipt_ref,omitempty"`
	PublishedAt string `json:"published_at"`
	PublishedBy string `json:"published_by,omitempty"`
}

// PublicationState holds the editorial publication gate state for a Frontier model.
type PublicationState struct {
	PublishedSummary    string           `json:"published_summary,omitempty"`
	PublishedClaims     []PublishedClaim `json:"published_claims,omitempty"`
	PublishGateReceipts bool             `json:"publish_gate_receipts"`
	UpdatedAt           string           `json:"updated_at,omitempty"`
}

// ZooPublishClaimIn upserts one curated claim via POST /v1/zoo/models/:id/publish.
type ZooPublishClaimIn struct {
	ID          string `json:"id,omitempty"`
	Label       string `json:"label"`
	Value       string `json:"value"`
	Track       string `json:"track"` // "weight_only" | "adaptive_zen8" | "architecture" | "efficiency" | "safety"
	Methodology string `json:"methodology,omitempty"`
	ReceiptRef  string `json:"receipt_ref,omitempty"`
}

// ZooPublishUpdateIn updates a model's editorial publication gate via POST /v1/zoo/models/:id/publish.
type ZooPublishUpdateIn struct {
	ID                  string              `json:"id" path:"id"`
	PublishedSummary    *string             `json:"published_summary,omitempty"`
	PublishedClaims     []ZooPublishClaimIn `json:"published_claims,omitempty"`
	PublishGateReceipts *bool               `json:"publish_gate_receipts,omitempty"`
}

// ZooPublishDeleteIn retracts one published claim via DELETE /v1/zoo/models/:id/publish/:claim_id.
type ZooPublishDeleteIn struct {
	ID      string `json:"id" path:"id"`
	ClaimID string `json:"claim_id" path:"claim_id"`
}

// ZooGenerationSummary aggregates one core generation (zen1..zen8) or specialist family.
type ZooGenerationSummary struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	Kind            string   `json:"kind"` // core | specialist
	Generation      int      `json:"generation,omitempty"`
	Visibility      string   `json:"visibility"`
	Status          string   `json:"status"`
	Availability    string   `json:"availability"`
	Description     string   `json:"description,omitempty"`
	ModelsTotal     int      `json:"models_total"`
	ModelsCertified int      `json:"models_certified"`
	FormatsTotal    int      `json:"formats_total"`
	FormatsPassed   int      `json:"formats_passed"`
	GatesPassed     int      `json:"gates_passed"`
	GatesTotal      int      `json:"gates_total"`
	OpenBlockers    int      `json:"open_blockers"`
	Blockers        []string `json:"blockers,omitempty"`
	ETA             string   `json:"eta,omitempty"`
	redacted        bool
}

// MarshalJSON strictly limits public wire output for private research
// generations (Zen 8) to {id, name, status, availability}.
func (s ZooGenerationSummary) MarshalJSON() ([]byte, error) {
	if s.redacted {
		avail := strings.TrimSpace(s.Availability)
		if avail == "" {
			avail = publicRedactedAvailability(s.ID, s.ID)
		}
		return json.Marshal(struct {
			ID           string `json:"id"`
			Name         string `json:"name"`
			Status       string `json:"status"`
			Availability string `json:"availability"`
		}{
			ID:           s.ID,
			Name:         s.Name,
			Status:       "private_research",
			Availability: avail,
		})
	}
	type alias ZooGenerationSummary
	return json.Marshal(alias(s))
}

// ZooGenerationsOut is returned by GET /v1/zoo/generations.
type ZooGenerationsOut struct {
	Visibility  string                 `json:"visibility"`
	Core        []ZooGenerationSummary `json:"core"`
	Specialists []ZooGenerationSummary `json:"specialists"`
	Total       int                    `json:"total"`
}

// ZooGenerationDetailIn selects one generation or specialist family for GET /v1/zoo/generations/:gen.
type ZooGenerationDetailIn struct {
	Gen            string `json:"gen" path:"gen"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// ZooGenerationDetailOut is returned by GET /v1/zoo/generations/:gen.
type ZooGenerationDetailOut struct {
	Visibility string               `json:"visibility"`
	Generation ZooGenerationSummary `json:"generation"`
	Models     []ZooModel           `json:"models"`
	Updates    []ZooUpdateEntry     `json:"updates,omitempty"`
}

// ZooKPIs holds top-level Model Zoo KPIs for GET /v1/zoo and the live dashboard.
type ZooKPIs struct {
	CoreModelsTotal       int `json:"core_models_total"`
	CoreGenerations       int `json:"core_generations"`
	DualFormatCertified   int `json:"dual_format_certified"`
	SpecialistModelsTotal int `json:"specialist_models_total"`
	SpecialistFamilies    int `json:"specialist_families"`
	GlobalSpeciesTotal    int `json:"global_species_total"`
	OpenBlockers          int `json:"open_blockers"`
	ActiveJobs            int `json:"active_jobs"`
	ObservedScienceModels int `json:"observed_science_models"`
	RecentUpdatesCount    int `json:"recent_updates_count"`
}

// ZooGPUSummary summarizes hardware classes and active job counts.
type ZooGPUSummary struct {
	Status       string   `json:"status"`
	ActiveJobs   int      `json:"active_jobs"`
	QueuedJobs   int      `json:"queued_jobs"`
	HardwareSets []string `json:"hardware_classes"`
}

// ZooHomeOut is returned by GET /v1/zoo.
type ZooHomeOut struct {
	Visibility    string                 `json:"visibility"`
	GeneratedAt   string                 `json:"generated_at"`
	DashboardURL  string                 `json:"dashboard_url"`
	Realtime      ZooRealtime            `json:"realtime"`
	GatePolicy    string                 `json:"gate_policy"`
	GateSpecs     []ZooGateSpec          `json:"gate_specs"`
	KPIs          ZooKPIs                `json:"kpis"`
	Generations   []ZooGenerationSummary `json:"generations"`
	Specialists   []ZooGenerationSummary `json:"specialists"`
	RecentUpdates []ZooUpdateEntry       `json:"recent_updates"`
	GPU           ZooGPUSummary          `json:"gpu"`
}

// ZooUpdateEntry is one chronological milestone/status/gate entry in the live feed.
type ZooUpdateEntry struct {
	ID         string `json:"id"`
	Family     string `json:"family,omitempty"`
	ModelSlug  string `json:"model_slug,omitempty"`
	Kind       string `json:"kind"` // milestone | gate | status | blocker | release | note
	Title      string `json:"title"`
	Message    string `json:"message"`
	Actor      string `json:"actor"`
	ReceiptRef string `json:"receipt_ref,omitempty"`
	Visibility string `json:"visibility"`
	CreatedAt  string `json:"created_at"`
}

// ZooUpdatePostIn posts a shared milestone/progress update via POST /v1/zoo/updates.
type ZooUpdatePostIn struct {
	Family     string `json:"family,omitempty"`
	ModelSlug  string `json:"model_slug,omitempty"`
	Kind       string `json:"kind,omitempty"`
	Title      string `json:"title"`
	Message    string `json:"message"`
	ReceiptRef string `json:"receipt_ref,omitempty"`
	Visibility string `json:"visibility,omitempty"`
}

// ZooStatusUpdateIn updates release status, owner, ETA, blockers, active job, or notes.
// Direct certified mutations are forbidden and rejected with 422.
type ZooStatusUpdateIn struct {
	ID            string    `json:"id" path:"id"`
	Status        string    `json:"status,omitempty"`
	Certified     *bool     `json:"certified,omitempty"`
	Owner         string    `json:"owner,omitempty"`
	ETA           string    `json:"eta,omitempty"`
	Blockers      *[]string `json:"blockers,omitempty"`
	ActiveJobID   *string   `json:"active_job_id,omitempty"`
	HardwareClass string    `json:"hardware_class,omitempty"`
	Notes         *string   `json:"notes,omitempty"`
	Summary       string    `json:"summary,omitempty"`
}

// ZooGatePatch updates one one-gate check (G1..G12) for a specific format.
type ZooGatePatch struct {
	Gate             string   `json:"gate"`
	Status           string   `json:"status"` // pass | fail | running | pending | blocked
	Score            *float64 `json:"score,omitempty"`
	ReceiptRef       string   `json:"receipt_ref,omitempty"`
	MeasuredSHA256   string   `json:"measured_sha256,omitempty"`
	ArtifactRevision string   `json:"artifact_revision,omitempty"`
	Detail           string   `json:"detail,omitempty"`
	Certified        *bool    `json:"certified,omitempty"`
}

// ZooGateUpdateIn upserts one or more one-gate results via POST /v1/zoo/models/:id/gates.
// Direct certified mutations are forbidden and rejected with 422.
type ZooGateUpdateIn struct {
	ID               string         `json:"id" path:"id"`
	Format           string         `json:"format"`
	Label            string         `json:"label,omitempty"`
	Role             string         `json:"role,omitempty"`
	GateBinary       string         `json:"gate_binary,omitempty"`
	ArtifactRevision string         `json:"artifact_revision,omitempty"`
	CheckpointSHA256 string         `json:"checkpoint_sha256,omitempty"`
	HardwareClass    string         `json:"hardware_class,omitempty"`
	HFRepo           string         `json:"hf_repo,omitempty"`
	Certified        *bool          `json:"certified,omitempty"`
	Gates            []ZooGatePatch `json:"gates"`
	Note             string         `json:"note,omitempty"`
}
