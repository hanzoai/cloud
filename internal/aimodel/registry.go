package aimodel

import "strings"

// Availability describes where a canonical model can be executed or fetched.
type Availability string

const (
	AvailabilityDownloadable Availability = "downloadable"
	AvailabilityLocal        Availability = "local"
	AvailabilityRemote       Availability = "remote"
)

// CanonicalModel is the normalized metadata contract shared with hanzoai/models
// and served by /v1/models catalog endpoints.
type CanonicalModel struct {
	ID                   string       `json:"id"`
	Name                 string       `json:"name"`
	Family               string       `json:"family"`
	PickerGroup          string       `json:"pickerGroup"`
	Architecture         string       `json:"architecture"`
	Revision             string       `json:"revision"`
	Checksum             string       `json:"checksum,omitempty"`
	HFRepo               string       `json:"hfRepo,omitempty"`
	License              string       `json:"license"`
	Capabilities         []string     `json:"capabilities"`
	ContextLength        int          `json:"contextLength"`
	BackendCompatibility []string     `json:"backendCompatibility"`
	Availability         Availability `json:"availability"`
	Deprecated           bool         `json:"deprecated"`
	HiddenInPicker       bool         `json:"hiddenInPicker"`
	ReplacedBy           string       `json:"replacedBy,omitempty"`
}

// CanonicalFamilies returns the alphabetical top-level Hanzo model families: Enso, Kai, Zen.
func CanonicalFamilies() []string {
	return []string{"Enso", "Kai", "Zen"}
}

var canonicalModels = []CanonicalModel{
	// 1. Enso — Intelligent model routing & orchestration
	{
		ID:                   "enso",
		Name:                 "Enso — Adaptive Routing",
		Family:               "Enso",
		PickerGroup:          "intelligence",
		Architecture:         "Adaptive-Router",
		Revision:             "v1",
		License:              "Hanzo-API",
		Capabilities:         []string{"chat", "code", "vision", "media", "routing"},
		ContextLength:        262144,
		BackendCompatibility: []string{"hanzo-gateway", "openai-compatible"},
		Availability:         AvailabilityRemote,
	},
	// 2. Kai — Structured decision intelligence
	{
		ID:                   "kai",
		Name:                 "Kai — Decision Intelligence",
		Family:               "Kai",
		PickerGroup:          "intelligence",
		Architecture:         "Encoder-PerOption-Scorer",
		Revision:             "v1",
		License:              "Hanzo-API",
		Capabilities:         []string{"decision", "choice", "noul", "score"},
		ContextLength:        65536,
		BackendCompatibility: []string{"hanzo-gateway", "hanzo-decisions"},
		Availability:         AvailabilityRemote,
	},
	// 3. Zen · Flagship (35B-A3B MoE)
	{
		ID:                   "zen7",
		Name:                 "Zen 7 — General Intelligence",
		Family:               "Zen",
		PickerGroup:          "zen-flagship",
		Architecture:         "MoE-35B-A3B",
		Revision:             "main",
		HFRepo:               "zenlm/zen7",
		License:              "Apache-2.0",
		Capabilities:         []string{"chat", "code", "reasoning", "tool-use"},
		ContextLength:        262144,
		BackendCompatibility: []string{"hanzo-gateway", "openai-compatible"},
		Availability:         AvailabilityRemote,
	},
	{
		ID:                   "zen7-coder",
		Name:                 "Zen 7 Coder — Agentic Software Engineering",
		Family:               "Zen",
		PickerGroup:          "zen-flagship",
		Architecture:         "MoE-35B-A3B",
		Revision:             "main",
		HFRepo:               "zenlm/zen7-coder",
		License:              "Apache-2.0",
		Capabilities:         []string{"chat", "code", "agentic-engineering", "tool-use"},
		ContextLength:        262144,
		BackendCompatibility: []string{"hanzo-gateway", "openai-compatible"},
		Availability:         AvailabilityRemote,
	},
	{
		ID:                   "zen7-cyber",
		Name:                 "Zen 7 Cyber — Security Reasoning",
		Family:               "Zen",
		PickerGroup:          "zen-flagship",
		Architecture:         "MoE-35B-A3B",
		Revision:             "main",
		HFRepo:               "zenlm/zen7-cyber",
		License:              "Apache-2.0",
		Capabilities:         []string{"chat", "code", "security", "reasoning"},
		ContextLength:        262144,
		BackendCompatibility: []string{"hanzo-gateway", "openai-compatible"},
		Availability:         AvailabilityRemote,
	},
	// 4. Zen · Edge (Zen 6 Nano 2B/4B/9B — local & edge inference)
	{
		ID:                   "zen6-nano-2b",
		Name:                 "Zen 6 Nano 2B",
		Family:               "Zen",
		PickerGroup:          "zen-edge",
		Architecture:         "Dense-2B",
		Revision:             "main",
		HFRepo:               "zenlm/zen6-nano-2b",
		License:              "Apache-2.0",
		Capabilities:         []string{"chat", "code", "local", "edge"},
		ContextLength:        128000,
		BackendCompatibility: []string{"hanzo-engine", "mlx", "gguf", "ollama", "hanzod"},
		Availability:         AvailabilityDownloadable,
	},
	{
		ID:                   "zen6-nano-4b",
		Name:                 "Zen 6 Nano 4B",
		Family:               "Zen",
		PickerGroup:          "zen-edge",
		Architecture:         "Dense-4B",
		Revision:             "main",
		HFRepo:               "zenlm/zen6-nano-4b",
		License:              "Apache-2.0",
		Capabilities:         []string{"chat", "code", "local", "edge"},
		ContextLength:        128000,
		BackendCompatibility: []string{"hanzo-engine", "mlx", "gguf", "ollama", "hanzod"},
		Availability:         AvailabilityDownloadable,
	},
	{
		ID:                   "zen6-nano-9b",
		Name:                 "Zen 6 Nano 9B",
		Family:               "Zen",
		PickerGroup:          "zen-edge",
		Architecture:         "Dense-9B",
		Revision:             "main",
		HFRepo:               "zenlm/zen6-nano-9b",
		License:              "Apache-2.0",
		Capabilities:         []string{"chat", "code", "reasoning", "local", "edge"},
		ContextLength:        128000,
		BackendCompatibility: []string{"hanzo-engine", "mlx", "gguf", "ollama", "hanzod"},
		Availability:         AvailabilityDownloadable,
	},
	// 5. Zen · Specialists (Embedding, Reranking, Vision, Speech, Guard, Multimodal)
	{
		ID:                   "zen3-embedding",
		Name:                 "Zen Embedding",
		Family:               "Zen",
		PickerGroup:          "specialists",
		Architecture:         "Embedding",
		Revision:             "main",
		License:              "Apache-2.0",
		Capabilities:         []string{"embedding"},
		ContextLength:        32768,
		BackendCompatibility: []string{"hanzo-gateway", "openai-compatible"},
		Availability:         AvailabilityRemote,
	},
	{
		ID:                   "zen3-reranker",
		Name:                 "Zen Reranker",
		Family:               "Zen",
		PickerGroup:          "specialists",
		Architecture:         "Reranker",
		Revision:             "main",
		License:              "Apache-2.0",
		Capabilities:         []string{"reranking"},
		ContextLength:        40960,
		BackendCompatibility: []string{"hanzo-gateway", "openai-compatible"},
		Availability:         AvailabilityRemote,
	},
	{
		ID:                   "zen3-vl",
		Name:                 "Zen Vision",
		Family:               "Zen",
		PickerGroup:          "specialists",
		Architecture:         "MoE-Vision-Language",
		Revision:             "main",
		License:              "Apache-2.0",
		Capabilities:         []string{"chat", "vision"},
		ContextLength:        262144,
		BackendCompatibility: []string{"hanzo-gateway", "openai-compatible"},
		Availability:         AvailabilityRemote,
	},
	{
		ID:                   "zen3-audio",
		Name:                 "Zen Speech",
		Family:               "Zen",
		PickerGroup:          "specialists",
		Architecture:         "ASR-TTS",
		Revision:             "main",
		License:              "Apache-2.0",
		Capabilities:         []string{"speech"},
		ContextLength:        65536,
		BackendCompatibility: []string{"hanzo-gateway", "openai-compatible"},
		Availability:         AvailabilityRemote,
	},
	{
		ID:                   "zen3-guard",
		Name:                 "Zen Guard",
		Family:               "Zen",
		PickerGroup:          "specialists",
		Architecture:         "Dense-4B-Guard",
		Revision:             "main",
		License:              "Apache-2.0",
		Capabilities:         []string{"guard"},
		ContextLength:        65536,
		BackendCompatibility: []string{"hanzo-gateway", "openai-compatible"},
		Availability:         AvailabilityRemote,
	},
	{
		ID:                   "zen3-omni",
		Name:                 "Zen Multimodal",
		Family:               "Zen",
		PickerGroup:          "specialists",
		Architecture:         "Dense-Multimodal",
		Revision:             "main",
		License:              "Apache-2.0",
		Capabilities:         []string{"chat", "vision", "media"},
		ContextLength:        202000,
		BackendCompatibility: []string{"hanzo-gateway", "openai-compatible"},
		Availability:         AvailabilityRemote,
	},
	// 6. Pinned Historical Zen 6 Flagships (backwards compatibility only; never silently substituted)
	{
		ID:                   "zen6",
		Name:                 "Zen 6 — Historical Flagship",
		Family:               "Zen",
		PickerGroup:          "zen-flagship",
		Architecture:         "MoE-Zen6",
		Revision:             "pinned-zen6",
		HFRepo:               "zenlm/zen6",
		License:              "Apache-2.0",
		Capabilities:         []string{"chat", "code", "reasoning"},
		ContextLength:        262144,
		BackendCompatibility: []string{"hanzo-gateway", "openai-compatible"},
		Availability:         AvailabilityRemote,
		Deprecated:           true,
		HiddenInPicker:       true,
		ReplacedBy:           "zen7",
	},
	{
		ID:                   "zen6-max",
		Name:                 "Zen 6 Max — Historical Flagship",
		Family:               "Zen",
		PickerGroup:          "zen-flagship",
		Architecture:         "MoE-Zen6-Max",
		Revision:             "pinned-zen6-max",
		HFRepo:               "zenlm/zen6-max",
		License:              "Apache-2.0",
		Capabilities:         []string{"chat", "code", "vision", "reasoning"},
		ContextLength:        262144,
		BackendCompatibility: []string{"hanzo-gateway", "openai-compatible"},
		Availability:         AvailabilityRemote,
		Deprecated:           true,
		HiddenInPicker:       true,
		ReplacedBy:           "zen7",
	},
	{
		ID:                   "zen6-coder",
		Name:                 "Zen 6 Coder — Historical Code",
		Family:               "Zen",
		PickerGroup:          "zen-flagship",
		Architecture:         "MoE-Zen6-Coder",
		Revision:             "pinned-zen6-coder",
		HFRepo:               "zenlm/zen6-coder",
		License:              "Apache-2.0",
		Capabilities:         []string{"chat", "code"},
		ContextLength:        262144,
		BackendCompatibility: []string{"hanzo-gateway", "openai-compatible"},
		Availability:         AvailabilityRemote,
		Deprecated:           true,
		HiddenInPicker:       true,
		ReplacedBy:           "zen7-coder",
	},
	{
		ID:                   "zen6-flash",
		Name:                 "Zen 6 Flash — Historical Fast",
		Family:               "Zen",
		PickerGroup:          "zen-flagship",
		Architecture:         "Dense-Zen6-Flash",
		Revision:             "pinned-zen6-flash",
		HFRepo:               "zenlm/zen6-flash",
		License:              "Apache-2.0",
		Capabilities:         []string{"chat", "code"},
		ContextLength:        128000,
		BackendCompatibility: []string{"hanzo-gateway", "openai-compatible"},
		Availability:         AvailabilityRemote,
		Deprecated:           true,
		HiddenInPicker:       true,
		ReplacedBy:           "zen6-nano-4b",
	},
}

// CanonicalRegistry returns a defensive copy of all registered models including pinned historical IDs.
func CanonicalRegistry() []CanonicalModel {
	out := make([]CanonicalModel, len(canonicalModels))
	copy(out, canonicalModels)
	return out
}

// PickerModels returns only non-deprecated, picker-visible models in alphabetical family order (Enso -> Kai -> Zen).
func PickerModels() []CanonicalModel {
	out := make([]CanonicalModel, 0, len(canonicalModels))
	for _, m := range canonicalModels {
		if m.HiddenInPicker || m.Deprecated {
			continue
		}
		out = append(out, m)
	}
	return out
}

// ResolveModel looks up a model by exact ID without silently substituting incompatible weights.
func ResolveModel(id string) (CanonicalModel, bool) {
	want := strings.ToLower(strings.TrimSpace(id))
	for _, m := range canonicalModels {
		if m.ID == want {
			return m, true
		}
	}
	return CanonicalModel{}, false
}
