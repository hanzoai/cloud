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
	Generation           int          `json:"generation,omitempty"`
	PickerGroup          string       `json:"pickerGroup"`
	Architecture         string       `json:"architecture"`
	Revision             string       `json:"revision"`
	Checksum             string       `json:"checksum,omitempty"`
	HFRepo               string       `json:"hfRepo,omitempty"`
	HFRevision           string       `json:"hfRevision,omitempty"`
	Format               string       `json:"format,omitempty"`
	GatesPassed          int          `json:"gatesPassed,omitempty"`
	GatesTotal           int          `json:"gatesTotal,omitempty"`
	GateStatus           string       `json:"gateStatus,omitempty"`
	Stage                string       `json:"stage,omitempty"`
	Visibility           string       `json:"visibility,omitempty"`
	OptInFederated       bool         `json:"optInFederated,omitempty"`
	Certified            bool         `json:"certified"`
	ZooURL               string       `json:"zooUrl,omitempty"`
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

var (
	gwBackends   = []string{"hanzo-gateway", "openai-compatible"}
	edgeBackends = []string{"hanzo-engine", "mlx", "gguf", "ollama", "hanzod"}
)

func zenCore(id, name, group, arch, hfRepo string, ctxLen int, caps, backends []string, avail Availability) CanonicalModel {
	return CanonicalModel{
		ID:                   id,
		Name:                 name,
		Family:               "Zen",
		PickerGroup:          group,
		Architecture:         arch,
		Revision:             "main",
		HFRepo:               hfRepo,
		GatesTotal:           12,
		License:              "Apache-2.0",
		Capabilities:         caps,
		ContextLength:        ctxLen,
		BackendCompatibility: backends,
		Availability:         avail,
	}
}

func withZooMeta(m CanonicalModel, gen int, rev, format string, passed int, gateStatus, zooURL string) CanonicalModel {
	m.Generation = gen
	m.HFRevision = rev
	m.Format = format
	m.GatesPassed = passed
	m.GatesTotal = 12
	m.GateStatus = gateStatus
	m.ZooURL = zooURL
	return m
}

func zenSpecialist(id, name, arch, hfRepo string, ctxLen int, caps []string) CanonicalModel {
	return CanonicalModel{
		ID:                   id,
		Name:                 name,
		Family:               "Zen",
		PickerGroup:          "specialists",
		Architecture:         arch,
		Revision:             "main",
		HFRepo:               hfRepo,
		ZooURL:               "/v1/zoo/models/" + id,
		License:              "Apache-2.0",
		Capabilities:         caps,
		ContextLength:        ctxLen,
		BackendCompatibility: gwBackends,
		Availability:         AvailabilityRemote,
	}
}

func retiredZen(id, name, group, arch, rev, hfRepo string, ctxLen int, caps []string, replacedBy string) CanonicalModel {
	return CanonicalModel{
		ID:                   id,
		Name:                 name,
		Family:               "Zen",
		PickerGroup:          group,
		Architecture:         arch,
		Revision:             rev,
		HFRepo:               hfRepo,
		License:              "Apache-2.0",
		Capabilities:         caps,
		ContextLength:        ctxLen,
		BackendCompatibility: gwBackends,
		Availability:         AvailabilityRemote,
		Deprecated:           true,
		HiddenInPicker:       true,
		ReplacedBy:           replacedBy,
	}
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
		ZooURL:               "/v1/zoo/families/enso",
		License:              "Hanzo-API",
		Capabilities:         []string{"chat", "code", "vision", "media", "routing"},
		ContextLength:        262144,
		BackendCompatibility: gwBackends,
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
		ZooURL:               "/v1/zoo/families/kai",
		License:              "Hanzo-API",
		Capabilities:         []string{"decision", "choice", "noul", "score"},
		ContextLength:        65536,
		BackendCompatibility: []string{"hanzo-gateway", "hanzo-decisions"},
		Availability:         AvailabilityRemote,
	},
	// 3. Zen 8 · Public Live Research (Opt-In Federated Evolution on zoo.network; certified=false)
	{
		ID:                   "zen8",
		Name:                 "Zen 8 — Live Research (Opt-In Federated Evolution)",
		Family:               "Zen",
		Generation:           8,
		PickerGroup:          "zen-flagship",
		Architecture:         "Adaptive-MoE-HMEM-PLE-TTT",
		Revision:             "live_research",
		Format:               "bf16",
		GatesPassed:          0,
		GatesTotal:           12,
		GateStatus:           "live_research (zen8-evolve-r0 weights publish only after 12/12 dual-format hanzo-gate PASS)",
		Stage:                "live_research",
		Visibility:           "public",
		OptInFederated:       true,
		Certified:            false,
		ZooURL:               "/v1/zoo/families/zen/generations/zen8",
		License:              "Apache-2.0",
		Capabilities:         []string{"chat", "code", "reasoning", "continual-learning", "opt-in-federated"},
		ContextLength:        2000000,
		BackendCompatibility: gwBackends,
		Availability:         AvailabilityRemote,
	},
	// 4. Zen 7 · Flagship & Mini (35B-A3B MoE + PLE)
	withZooMeta(zenCore("zen7", "Zen 7 — General Intelligence", "zen-flagship", "MoE-35B-A3B", "zenlm/zen7-35b-a3b", 1048576, []string{"chat", "code", "reasoning", "tool-use"}, gwBackends, AvailabilityRemote), 7, "", "bf16", 0, "in_gate (v2h KL consolidation)", "/v1/zoo/models/zen7-35b-a3b"),
	withZooMeta(zenCore("zen7-mini", "Zen 7 Mini — True Ternary MoE", "zen-flagship", "Ternary-MoE-35B-A3B", "zenlm/zen7-mini-35b-a3b-GGUF", 1048576, []string{"chat", "code", "reasoning", "ternary"}, gwBackends, AvailabilityRemote), 7, "", "ptq1_0-gguf", 0, "qat_recovery (BF16-teacher QAT)", "/v1/zoo/models/zen7-mini-35b-a3b"),
	withZooMeta(zenCore("zen7-coder", "Zen 7 Coder — Agentic Software Engineering", "zen-flagship", "MoE-35B-A3B", "zenlm/zen7-coder-35b-a3b-nvfp4", 1048576, []string{"chat", "code", "agentic-engineering", "tool-use"}, gwBackends, AvailabilityRemote), 7, "", "nvfp4", 0, "in_gate (dual-format pending)", "/v1/zoo/models/zen7-coder-35b-a3b"),
	withZooMeta(zenCore("zen7-cyber", "Zen 7 Cyber — Security Reasoning", "zen-flagship", "MoE-35B-A3B", "zenlm/zen7-cyber-35b-a3b-nvfp4", 1048576, []string{"chat", "code", "security", "reasoning"}, gwBackends, AvailabilityRemote), 7, "", "nvfp4", 0, "in_gate (dual-format pending)", "/v1/zoo/models/zen7-cyber-35b-a3b"),
	// 4. Zen 6 · Core, Mini & Edge Nano (0.8B / 2B / 4B / 9B / 27B)
	withZooMeta(zenCore("zen6", "Zen 6 — 27B Dense Flagship", "zen-flagship", "Dense-27B", "zenlm/zen6", 262144, []string{"chat", "code", "reasoning", "tool-use"}, gwBackends, AvailabilityRemote), 6, "", "bf16", 0, "in_gate (dual-format pending)", "/v1/zoo/models/zen6-27b"),
	withZooMeta(zenCore("zen6-mini", "Zen 6 Mini — True Ternary", "zen-edge", "Ternary-Dense", "zenlm/zen6-mini-9b", 262144, []string{"chat", "code", "ternary", "edge"}, edgeBackends, AvailabilityDownloadable), 6, "", "ptq1_0-gguf", 0, "qat_recovery", "/v1/zoo/models/zen6-mini-9b"),
	withZooMeta(zenCore("zen6-nano", "Zen 6 Nano — Edge Series", "zen-edge", "Dense-Nano", "zenlm/zen6-nano-4b", 262144, []string{"chat", "code", "local", "edge"}, edgeBackends, AvailabilityDownloadable), 6, "", "mlx-4bit", 0, "in_gate", "/v1/zoo/models/zen6-nano-4b"),
	withZooMeta(zenCore("zen6-nano-0.8b", "Zen 6 Nano 0.8B", "zen-edge", "Dense-0.8B", "zenlm/zen6-nano-mlx", 131072, []string{"chat", "code", "local", "edge"}, edgeBackends, AvailabilityDownloadable), 6, "f54aec949fa94b8254c5442945e3d0117be7a193", "mlx-8bit", 5, "remediating (5/12 pass; G2/G5/G7/G9/G11 fail)", "/v1/zoo/models/zen6-nano-0.8b"),
	withZooMeta(zenCore("zen6-nano-2b", "Zen 6 Nano 2B", "zen-edge", "Dense-2B", "zenlm/zen6-nano-2b", 131072, []string{"chat", "code", "local", "edge"}, edgeBackends, AvailabilityDownloadable), 6, "", "mlx-4bit", 0, "in_gate", "/v1/zoo/models/zen6-nano-2b"),
	withZooMeta(zenCore("zen6-nano-4b", "Zen 6 Nano 4B", "zen-edge", "Dense-4B", "zenlm/zen6-nano-4b", 262144, []string{"chat", "code", "local", "edge"}, edgeBackends, AvailabilityDownloadable), 6, "", "mlx-4bit", 0, "in_gate", "/v1/zoo/models/zen6-nano-4b"),
	withZooMeta(zenCore("zen6-nano-9b", "Zen 6 Nano 9B", "zen-edge", "Dense-9B", "zenlm/zen6-nano-9b", 262144, []string{"chat", "code", "reasoning", "local", "edge"}, edgeBackends, AvailabilityDownloadable), 6, "", "mlx-4bit", 0, "in_gate", "/v1/zoo/models/zen6-nano-9b"),
	// 5. Zen 1..5 · Public Open-Weight Lineage Generations
	withZooMeta(zenCore("zen5", "Zen 5 — Nano 9B & 35B-A3B Hybrid MoE", "zen-lineage", "Hybrid-MoE-35B-A3B", "zenlm/zen5", 262144, []string{"chat", "code", "reasoning", "tool-use"}, gwBackends, AvailabilityDownloadable), 5, "25d19e1f57899f4011f76fc921b73b191d264508", "mlx-4bit", 6, "remediating (6/12 pass; G3/G11 fail; G2/G9/G10/G12 open; zen5-gguf empty-doc-shell 0 GB)", "/v1/zoo/models/zen5-nano-9b"),
	withZooMeta(zenCore("zen4", "Zen 4 — 80B-A3B Sparse MoE", "zen-lineage", "MoE-80B-A3B", "zenlm/zen4", 262144, []string{"chat", "code", "tool-use"}, gwBackends, AvailabilityDownloadable), 4, "", "mlx-4bit", 0, "staging_gate (dual-format pending)", "/v1/zoo/models/zen4-80b-a3b"),
	withZooMeta(zenCore("zen3", "Zen 3 — 8B Dense Foundation", "zen-lineage", "Dense-8B", "zenlm/zen3", 131072, []string{"chat", "code", "reasoning", "tool-use"}, edgeBackends, AvailabilityDownloadable), 3, "853a041e48bb2101a6e9ae92f773cbd2cb4a0031", "mlx-8bit", 5, "remediating (5/12 pass; G3/G5 fail; G2 open)", "/v1/zoo/models/zen3-8b"),
	withZooMeta(zenCore("zen2", "Zen 2 — 7B Dense Foundation", "zen-lineage", "Dense-7B", "zenlm/zen2", 131072, []string{"chat", "code", "math"}, edgeBackends, AvailabilityDownloadable), 2, "4c3cba9e8ef00f4e8829b7b16f9aa9dbde997a1f", "mlx-4bit", 6, "remediating (6/12 pass; G2/G5 fail)", "/v1/zoo/models/zen2-7b"),
	withZooMeta(zenCore("zen1", "Zen 1 — 7B Dense Foundation", "zen-lineage", "Dense-7B", "zenlm/zen1", 32768, []string{"chat", "code"}, edgeBackends, AvailabilityDownloadable), 1, "1a75c38a6f3e5538d7eee40f897ea956ac066669", "mlx-4bit", 7, "in_gate (7/12 pass; G2/G9/G10/G11/G12 open)", "/v1/zoo/models/zen1-7b"),
	// 6. Zen · Permanent Specialists (no generation prefixes)
	zenSpecialist("zen-image", "Zen Image", "Diffusion-Image", "zenlm/zen-image", 4096, []string{"image-generation", "vision"}),
	zenSpecialist("zen-asr", "Zen ASR", "Speech-To-Text", "zenlm/zen-asr", 65536, []string{"asr", "speech-to-text"}),
	zenSpecialist("zen-tts", "Zen TTS", "Neural-TTS", "zenlm/zen-tts-1.7b", 65536, []string{"tts", "speech"}),
	zenSpecialist("zen-video", "Zen Video", "Diffusion-Video", "zenlm/zen-video-t2v", 4096, []string{"video-generation"}),
	zenSpecialist("zen-director", "Zen Director", "Video-Director", "zenlm/zen-director", 16384, []string{"video-generation", "editing"}),
	zenSpecialist("zen-3d", "Zen 3D", "3D-Generator", "zenlm/zen-3d", 4096, []string{"3d", "mesh"}),
	zenSpecialist("zen-world", "Zen World", "Spatial-World-Simulator", "zenlm/zen-world", 32768, []string{"world-model", "simulation"}),
	zenSpecialist("zen-embedding", "Zen Embedding", "Embedding", "zenlm/zen-embedding-4B", 32768, []string{"embedding"}),
	zenSpecialist("zen-reranker", "Zen Reranker", "Reranker", "zenlm/zen-reranker-4B", 40960, []string{"reranking"}),
	zenSpecialist("zen-guard", "Zen Guard", "Safety-Guardrail", "zenlm/zen-guard-8b", 65536, []string{"guard", "safety"}),
	zenSpecialist("zen-musician", "Zen Musician", "Audio-Music-Transformer", "zenlm/zen-musician", 16384, []string{"music", "audio-generation"}),
	zenSpecialist("zen-dub-live", "Zen Dub Live", "Speech-To-Speech-Dubbing", "zenlm/zen-dub-live", 32768, []string{"dubbing", "speech"}),
	zenSpecialist("zen-translator", "Zen Translator", "Multilingual-Translation", "zenlm/zen-translator", 32768, []string{"translation", "speech"}),
	zenSpecialist("zen-vl", "Zen Vision", "MoE-Vision-Language", "zenlm/zen-designer-235b-a22b-instruct", 262144, []string{"chat", "vision"}),
	zenSpecialist("zen-ocr", "Zen OCR", "Document-OCR", "zenlm/zen-ocr", 65536, []string{"vision", "ocr"}),
	zenSpecialist("zen-voice", "Zen Voice", "Conversational-Voice", "zenlm/zen-voice-mini", 65536, []string{"speech", "voice"}),
	zenSpecialist("zen-voice-mini", "Zen Voice Mini", "Compact-Voice", "zenlm/zen-voice-mini", 65536, []string{"speech", "voice", "edge"}),
	// 7. Retired Legacy Aliases (hidden from picker and public /v1/models; kept only
	// for pinned ResolveModel lookups without silent weight substitution).
	retiredZen("zen6-max", "Zen 6 Max — Retired Alias", "zen-flagship", "MoE-Zen6-Max", "pinned-zen6-max", "zenlm/zen6-max", 262144, []string{"chat", "code", "vision", "reasoning"}, "zen7"),
	retiredZen("zen6-coder", "Zen 6 Coder — Retired Alias", "zen-flagship", "MoE-Zen6-Coder", "pinned-zen6-coder", "zenlm/zen6-coder", 262144, []string{"chat", "code"}, "zen7-coder"),
	retiredZen("zen6-flash", "Zen 6 Flash — Retired Alias", "zen-flagship", "Dense-Zen6-Flash", "pinned-zen6-flash", "zenlm/zen6-flash", 128000, []string{"chat", "code"}, "zen6-nano-4b"),
	retiredZen("zen7-flash", "Zen 7 Flash — Retired Alias", "zen-flagship", "MoE-Zen7-Flash", "pinned-zen7-flash", "zenlm/zen7-flash", 1048576, []string{"chat", "code"}, "zen7-mini"),
	retiredZen("zen-bolt", "Zen Bolt — Retired Alias", "zen-flagship", "Fast-Legacy", "pinned-zen-bolt", "zenlm/zen-bolt", 1000000, []string{"chat"}, "zen7-mini"),
	retiredZen("zen3-image", "Zen 3 Image — Retired Alias", "specialists", "Diffusion-Image", "pinned-zen3-image", "zenlm/zen3-image", 4096, []string{"image-generation"}, "zen-image"),
	retiredZen("zen3-tts", "Zen 3 TTS — Retired Alias", "specialists", "Neural-TTS", "pinned-zen3-tts", "zenlm/zen3-tts", 65536, []string{"tts", "speech"}, "zen-tts"),
	retiredZen("zen3-embedding", "Zen 3 Embedding — Retired Alias", "specialists", "Embedding", "pinned-zen3-embedding", "zenlm/zen3-embedding", 32768, []string{"embedding"}, "zen-embedding"),
	retiredZen("zen3-reranker", "Zen 3 Reranker — Retired Alias", "specialists", "Reranker", "pinned-zen3-reranker", "zenlm/zen3-reranker", 40960, []string{"reranking"}, "zen-reranker"),
	retiredZen("zen3-vl", "Zen 3 Vision — Retired Alias", "specialists", "MoE-Vision-Language", "pinned-zen3-vl", "zenlm/zen3-vl", 262144, []string{"chat", "vision"}, "zen-vl"),
	retiredZen("zen3-audio", "Zen 3 Audio — Retired Alias", "specialists", "ASR-TTS", "pinned-zen3-audio", "zenlm/zen3-audio", 65536, []string{"speech"}, "zen-tts"),
	retiredZen("zen3-guard", "Zen 3 Guard — Retired Alias", "specialists", "Dense-4B-Guard", "pinned-zen3-guard", "zenlm/zen3-guard", 65536, []string{"guard"}, "zen-guard"),
	retiredZen("zen3-omni", "Zen 3 Multimodal — Retired Alias", "specialists", "Dense-Multimodal", "pinned-zen3-omni", "zenlm/zen3-omni", 202000, []string{"chat", "vision", "media"}, "zen-vl"),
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
		if m.HiddenInPicker || m.Deprecated || IsRetiredOrPrivateZen(m.ID) {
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
