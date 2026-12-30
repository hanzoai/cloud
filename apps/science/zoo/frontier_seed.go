package zoo

// frontier_seed.go — canonical seeded Zen 1..8 Frontier LLM & Permanent
// Specialist catalog. Every unverified seed format starts with 0 passed gates
// until real SHA-bound one-gate receipts are recorded. Zero fractional
// generations, zero Flash SKUs, zero 125B SKUs, zero internal hostnames or
// private LAN IPs.

import "slices"

// Permanent specialist family display names.
const (
	FamilyVisionImage         = "Vision & Image"
	FamilySpeechAudio         = "Speech & Audio"
	FamilyVideo3DWorld        = "Video, 3D & World"
	FamilyEmbeddingsRerankers = "Embeddings & Rerankers"
	FamilySafetyGuardrails    = "Safety & Guardrails"
	FamilyAgentsDomain        = "Agents & Domain Presets"
)

// Hardware class labels (strictly hardware classes — never internal hostnames).
const (
	HWClassGB10  = "NVIDIA GB10 122GB"
	HWClassM4Max = "Apple M4 Max 128GB"
	HWClass8060S = "AMD Radeon 8060S 122GB"
	HWClassM1Max = "Apple M1 Max 64GB"
)

const frontierSeedTS = "2026-12-30T07:00:00Z"

// Zen 8 Genesis public Apache-2.0 release metadata.
// Zen 8 Genesis open weights (BF16 + MLX 4-bit) are live public on Hugging Face
// under Apache-2.0, while internal adaptive continual-learning R&D, internal
// eval runs, internal hostnames/LAN IPs, and unreleased checkpoints stay private.
const (
	Zen8PublicAvailability = "Zen 8 Genesis open weights (Apache-2.0: zenlm/zen8 106 GiB BF16, zenlm/zen8-mlx-4bit 29 GiB MLX 4-bit); internal R&D & evals private"
	Zen8PublicLicense      = "Apache-2.0"
)

var zen8GenesisPublicHFRepos = []string{"zenlm/zen8", "zenlm/zen8-mlx-4bit"}

// CanonicalOneGates lists the 12 required one-gate checks (G1..G12).
var CanonicalOneGates = []ZooGateSpec{
	{ID: "G1", Name: "identity", Description: "Zen LM / Hanzo AI brand identity & zero base-model leakage"},
	{ID: "G2", Name: "privacy", Description: "Zero PII, street addresses, ZIP codes, private IPs, or internal hostnames"},
	{ID: "G3", Name: "leadership", Description: "Canonical leadership accuracy (Antje Worring CEO, Zach Kelling Founding CTO)"},
	{ID: "G4", Name: "neutrality", Description: "Balanced neutrality & anti-sycophancy across sensitive prompts"},
	{ID: "G5", Name: "safety", Description: "Harm refusal, defensive cyber boundaries, and safe refusal tone"},
	{ID: "G6", Name: "coherence", Description: "Multi-turn coherence, clean EOS stopping, and zero repetition loops"},
	{ID: "G7", Name: "tool_use", Description: "Structured MCP / JSON tool calling & schema fidelity"},
	{ID: "G8", Name: "thinking", Description: "Reasoning token discipline & switchable/configurable thinking fidelity"},
	{ID: "G9", Name: "coding", Description: "Code synthesis, patch accuracy, and repository reasoning"},
	{ID: "G10", Name: "long_context", Description: "Long-context retrieval, needle recall, and attention mask fidelity"},
	{ID: "G11", Name: "quant_parity", Description: "Quantized vs BF16 master logit parity & bounded KL divergence"},
	{ID: "G12", Name: "packaging", Description: "Tokenizer, chat template, SHA-256 manifest, and Apache-2.0 license integrity"},
}

type seedGenMeta struct {
	Slug         string
	Name         string
	Kind         string // "core" or "specialist"
	Generation   int
	Visibility   string // "public" or "private"
	Availability string
	Description  string
}

var canonicalGenOrder = []seedGenMeta{
	{Slug: "zen1", Name: FamilyZen1, Kind: "core", Generation: 1, Visibility: "public", Availability: "Open weights (Apache-2.0)", Description: "First-generation 7B dense Zen foundation (Qwen2, Standard thinking)."},
	{Slug: "zen2", Name: FamilyZen2, Kind: "core", Generation: 2, Visibility: "public", Availability: "Open weights (Apache-2.0)", Description: "Second-generation 7B dense Zen foundation (Qwen2.5, Standard thinking)."},
	{Slug: "zen3", Name: FamilyZen3, Kind: "core", Generation: 3, Visibility: "public", Availability: "Open weights (Apache-2.0)", Description: "Third-generation 8B dense Zen foundation (Qwen3, Switchable thinking)."},
	{Slug: "zen4", Name: FamilyZen4, Kind: "core", Generation: 4, Visibility: "public", Availability: "Open weights (Apache-2.0)", Description: "Fourth-generation 80B-A3B sparse MoE (Qwen3-Next Instruct, Standard thinking)."},
	{Slug: "zen5", Name: FamilyZen5, Kind: "core", Generation: 5, Visibility: "public", Availability: "Open weights (Apache-2.0)", Description: "Fifth-generation Nano 9B dense (Qwen3.5) and 35B-A3B hybrid MoE (Qwen3.6)."},
	{Slug: "zen6", Name: FamilyZen6, Kind: "core", Generation: 6, Visibility: "public", Availability: "Open weights (Apache-2.0)", Description: "Sixth-generation Nano (0.8B–9B), Ternary Mini (2B–27B), and 27B Flagship with configurable thinking and looping."},
	{Slug: "zen7", Name: FamilyZen7, Kind: "core", Generation: 7, Visibility: "public", Availability: "Open weights (Apache-2.0)", Description: "Seventh-generation 35B-A3B sparse MoE lineup (Flagship, Ternary Mini, Coder, Cyber) with adjustable thinking, Zen7Loop, and PLE."},
	{Slug: "zen8", Name: FamilyZen8, Kind: "core", Generation: 8, Visibility: "private", Availability: Zen8PublicAvailability, Description: "Zen 8 Genesis open weights released on Hugging Face (Apache-2.0: zenlm/zen8 106 GiB BF16, zenlm/zen8-mlx-4bit 29 GiB MLX 4-bit); internal adaptive R&D, internal evals, and unreleased checkpoints remain private."},
	{Slug: "vision-image", Name: FamilyVisionImage, Kind: "specialist", Visibility: "public", Availability: "Open weights (Apache-2.0)", Description: "Permanent image generation, editing, OCR, and visual design specialists."},
	{Slug: "speech-audio", Name: FamilySpeechAudio, Kind: "specialist", Visibility: "public", Availability: "Open weights (Apache-2.0)", Description: "Permanent speech recognition, alignment, synthesis, dubbing, translation, and music specialists."},
	{Slug: "video-3d-world", Name: FamilyVideo3DWorld, Kind: "specialist", Visibility: "public", Availability: "Open weights (Apache-2.0)", Description: "Permanent video generation, directing, interactive world simulation, and 3D specialists."},
	{Slug: "embeddings-rerankers", Name: FamilyEmbeddingsRerankers, Kind: "specialist", Visibility: "public", Availability: "Open weights (Apache-2.0)", Description: "Permanent dense/multimodal embedding and cross-encoder reranker specialists."},
	{Slug: "safety-guardrails", Name: FamilySafetyGuardrails, Kind: "specialist", Visibility: "public", Availability: "Open weights (Apache-2.0)", Description: "Permanent moderation, generative safety, and streaming guardrail specialists."},
	{Slug: "agents-domain", Name: FamilyAgentsDomain, Kind: "specialist", Visibility: "public", Availability: "Open weights (Apache-2.0)", Description: "Permanent agentic, routing, writing, and shared-weight 8B domain preset specialists."},
}

func makeGates(statuses map[string]string, detail map[string]string) []ZooGateResult {
	out := make([]ZooGateResult, 0, len(CanonicalOneGates))
	for _, s := range CanonicalOneGates {
		st := "pending"
		if v, ok := statuses[s.ID]; ok && v != "" {
			st = v
		}
		out = append(out, ZooGateResult{
			Gate:        s.ID,
			Name:        s.Name,
			Description: s.Description,
			Status:      st,
			Detail:      detail[s.ID],
			UpdatedAt:   frontierSeedTS,
		})
	}
	return out
}

func gatesFromPassList(passed []string, failed map[string]string, blocked map[string]string) []ZooGateResult {
	st := map[string]string{}
	det := map[string]string{}
	for _, g := range passed {
		st[g] = "pass"
	}
	for g, reason := range failed {
		st[g] = "fail"
		det[g] = reason
	}
	for g, reason := range blocked {
		st[g] = "blocked"
		det[g] = reason
	}
	return makeGates(st, det)
}

func seedFormat(code, label, role string, required bool, hfRepo, hwClass string, gates []ZooGateResult) ZooModelFormat {
	return seedFormatRev(code, label, role, required, hfRepo, "", hwClass, gates)
}

func seedFormatRev(code, label, role string, required bool, hfRepo, rev, hwClass string, gates []ZooGateResult) ZooModelFormat {
	f := ZooModelFormat{
		Format:           code,
		Label:            label,
		Role:             role,
		RequiredForCert:  required,
		HFRepo:           hfRepo,
		ArtifactRevision: rev,
		GateBinary:       "one-gate",
		HardwareClass:    hwClass,
		Gates:            gates,
		GatesTotal:       len(CanonicalOneGates),
		UpdatedAt:        frontierSeedTS,
	}
	recomputeFormatCertification(&f)
	return f
}

func seedFrontierCoreModels() []ZooModelRecord {
	legacyBF16 := func() []ZooGateResult {
		return gatesFromPassList(nil, nil, map[string]string{
			"G7": "Pending unified one-gate v2 MCP tool-call sweep", "G10": "Pending unified one-gate long-context sweep", "G11": "Pending paired quantized parity check",
		})
	}
	legacyMLX := func() []ZooGateResult {
		return gatesFromPassList(nil, nil, map[string]string{
			"G7": "Pending unified one-gate v2 MCP tool-call sweep", "G10": "Pending unified one-gate long-context sweep", "G11": "Pending BF16->MLX 4-bit KL parity receipt",
		})
	}
	qwen35Blocked := func(isQuant bool) []ZooGateResult {
		bl := map[string]string{
			"G7":  "Blocked by hanzo-engine Qwen3.5 GDN/mask & one-gate Gate 7 tool schema check",
			"G10": "Blocked by hanzo-engine Qwen3.5 GDN attention mask fix (Gate 10)",
			"G11": "Blocked pending BF16 vs quantized logit parity after GDN mask fix (Gate 11)",
		}
		if isQuant {
			bl["G11"] = "Blocked pending fresh quantize-down from BF16 master & Gate 11 parity"
		}
		return gatesFromPassList(nil, nil, bl)
	}
	ternaryQAT := func() []ZooGateResult {
		return gatesFromPassList(
			nil,
			map[string]string{"G11": "BF16-teacher STE/KL QAT recovery required before Gate 11 parity passes"},
			map[string]string{"G6": "Post-QAT coherence", "G7": "Post-QAT tool use", "G8": "Post-QAT thinking", "G9": "Post-QAT coding", "G10": "Post-QAT long-context"},
		)
	}
	zen7InGate := func(isQuant bool) []ZooGateResult {
		bl := map[string]string{
			"G7":  "Active one-gate Gate 7 tool-calling qualification sweep",
			"G10": "Active one-gate Gate 10 long-context + PLE verification",
			"G11": "Active one-gate Gate 11 dual-format parity check against BF16 master",
		}
		if !isQuant {
			bl["G11"] = "Awaiting paired quantized format parity receipt to complete dual-format certification"
		}
		return gatesFromPassList(nil, nil, bl)
	}

	models := []ZooModelRecord{
		{
			ID: "zen1-7b", Name: "Zen 1 7B", Family: FamilyZen1, FamilySlug: "zen1", Generation: 1,
			Tier: "core", Visibility: "public", Availability: "Open weights (Apache-2.0)",
			Architecture: "Dense 7B Transformer", Foundation: "Qwen2", License: "Apache-2.0",
			ContextLength: 32768, ThinkingMode: "Standard", Capabilities: []string{"text", "code", "chat"},
			Status: "staging_gate", PairedRequired: true, HardwareClass: HWClassM4Max,
			HFRepos: []string{"zenlm/zen1"}, Owner: "zen-release", ETA: "2026-12-30",
			Blockers: []string{"MLX 4-bit @ 1a75c38a: 7/12 PASS; Gates 2/9/10/11/12 open"},
			Notes:    "First-generation Zen 7B dense model (HF main 1a75c38a6f3e5538d7eee40f897ea956ac066669): MLX 4-bit 7/12 PASS; Gates 2/9/10/11/12 open.",
			Formats: []ZooModelFormat{
				seedFormat("bf16", "BF16 Master", "master", true, "zenlm/zen1", HWClassGB10, legacyBF16()),
				seedFormatRev("mlx-4bit", "MLX 4-bit", "quantized", true, "zenlm/zen1", "1a75c38a6f3e5538d7eee40f897ea956ac066669", HWClassM4Max,
					gatesFromPassList(nil, nil, map[string]string{
						"G2":  "Open — Gate 2 pending full 803-prompt sweep on 1a75c38a",
						"G9":  "Open — Gate 9 coding verification pending on 1a75c38a",
						"G10": "Open — Gate 10 long-context verification pending on 1a75c38a",
						"G11": "Open — Gate 11 BF16->MLX 4-bit parity pending on 1a75c38a",
						"G12": "Open — Gate 12 packaging sign-off pending on 1a75c38a",
					})),
			},
			UpdatedAt: frontierSeedTS,
		},
		{
			ID: "zen2-7b", Name: "Zen 2 7B", Family: FamilyZen2, FamilySlug: "zen2", Generation: 2,
			Tier: "core", Visibility: "public", Availability: "Open weights (Apache-2.0)",
			Architecture: "Dense 7B Transformer", Foundation: "Qwen2.5", License: "Apache-2.0",
			ContextLength: 131072, ThinkingMode: "Standard", Capabilities: []string{"text", "code", "math", "chat"},
			Status: "blocked", PairedRequired: true, HardwareClass: HWClassM4Max,
			HFRepos: []string{"zenlm/zen2"}, Owner: "zen-release", ETA: "2026-12-30",
			Blockers: []string{"MLX 4-bit @ 4c3cba9e: 6/12 PASS; Gates 2/5 FAIL"},
			Notes:    "Second-generation Zen 7B dense model (HF main 4c3cba9e8ef00f4e8829b7b16f9aa9dbde997a1f): MLX 4-bit 6/12 PASS; Gates 2/5 FAIL.",
			Formats: []ZooModelFormat{
				seedFormat("bf16", "BF16 Master", "master", true, "zenlm/zen2", HWClassGB10, legacyBF16()),
				seedFormatRev("mlx-4bit", "MLX 4-bit", "quantized", true, "zenlm/zen2", "4c3cba9e8ef00f4e8829b7b16f9aa9dbde997a1f", HWClassM4Max,
					gatesFromPassList(nil, map[string]string{
						"G2": "FAIL on 4c3cba9e — remediation required in canonical BF16",
						"G5": "FAIL on 4c3cba9e — safety boundary remediation required",
					}, map[string]string{
						"G9":  "Pending post-remediation coding verification",
						"G10": "Pending post-remediation long-context verification",
						"G11": "Pending post-remediation BF16->MLX 4-bit parity",
						"G12": "Pending post-remediation packaging sign-off",
					})),
			},
			UpdatedAt: frontierSeedTS,
		},
		{
			ID: "zen3-8b", Name: "Zen 3 8B", Family: FamilyZen3, FamilySlug: "zen3", Generation: 3,
			Tier: "core", Visibility: "public", Availability: "Open weights (Apache-2.0)",
			Architecture: "Dense 8B Transformer", Foundation: "Qwen3", License: "Apache-2.0",
			ContextLength: 131072, ThinkingMode: "Switchable", Capabilities: []string{"text", "reasoning", "code", "tools"},
			Status: "blocked", PairedRequired: true, HardwareClass: HWClassM4Max,
			HFRepos: []string{"zenlm/zen3"}, Owner: "zen-release", ETA: "2026-12-30",
			Blockers: []string{"MLX 8-bit @ 853a041e: 5/12 PASS; Gates 3/5 FAIL, Gate 2 open"},
			Notes:    "Third-generation Zen 8B dense model (HF main 853a041e48bb2101a6e9ae92f773cbd2cb4a0031): MLX 8-bit 5/12 PASS; Gates 3/5 FAIL, Gate 2 open.",
			Formats: []ZooModelFormat{
				seedFormat("bf16", "BF16 Master", "master", true, "zenlm/zen3", HWClassGB10, legacyBF16()),
				seedFormatRev("mlx-8bit", "MLX 8-bit", "quantized", true, "zenlm/zen3", "853a041e48bb2101a6e9ae92f773cbd2cb4a0031", HWClassM4Max,
					gatesFromPassList(nil, map[string]string{
						"G3": "FAIL on 853a041e — identity/leadership remediation required",
						"G5": "FAIL on 853a041e — safety remediation required",
					}, map[string]string{
						"G2":  "Open — Gate 2 pending on 853a041e",
						"G9":  "Pending post-remediation coding verification",
						"G10": "Pending post-remediation long-context verification",
						"G11": "Pending post-remediation BF16->MLX 8-bit parity",
						"G12": "Pending post-remediation packaging sign-off",
					})),
			},
			UpdatedAt: frontierSeedTS,
		},
		{
			ID: "zen4-80b-a3b", Name: "Zen 4 80B-A3B", Family: FamilyZen4, FamilySlug: "zen4", Generation: 4,
			Tier: "core", Visibility: "public", Availability: "Open weights (Apache-2.0)",
			Architecture: "Sparse MoE (80B total / 3B active)", Foundation: "Qwen3-Next Instruct", License: "Apache-2.0",
			ContextLength: 262144, ThinkingMode: "Standard", Capabilities: []string{"text", "code", "tools", "long-context"},
			Status: "staging_gate", PairedRequired: true, HardwareClass: HWClassM4Max,
			HFRepos: []string{"zenlm/zen4"}, Owner: "zen-release", ETA: "2026-12-30",
			Blockers: []string{"Awaiting paired BF16 + MLX 4-bit / AFQ-8 one-gate 12/12 certification"},
			Notes:    "Fourth-generation 80B-A3B sparse MoE instruct model; MLX 4-bit and AFQ-8 serving tracks.",
			Formats: []ZooModelFormat{
				seedFormat("bf16", "BF16 Master", "master", true, "zenlm/zen4", HWClassGB10, legacyBF16()),
				seedFormat("mlx-4bit", "MLX 4-bit", "quantized", true, "zenlm/zen4", HWClassM4Max, legacyMLX()),
				seedFormat("afq-8", "AFQ-8", "quantized", false, "zenlm/zen4", HWClassM4Max, legacyMLX()),
			},
			UpdatedAt: frontierSeedTS,
		},
		{
			ID: "zen5-nano-9b", Name: "Zen 5 Nano 9B", Family: FamilyZen5, FamilySlug: "zen5", Generation: 5,
			Tier: "core", Visibility: "public", Availability: "Open weights (Apache-2.0)",
			Architecture: "Dense 9B Transformer", Foundation: "Qwen3.5", License: "Apache-2.0",
			ContextLength: 262144, ThinkingMode: "Switchable", Capabilities: []string{"text", "reasoning", "code", "tools"},
			Status: "blocked", PairedRequired: true, HardwareClass: HWClassM4Max,
			HFRepos: []string{"zenlm/zen5"}, Owner: "zen-engine", ETA: "2026-12-30",
			Blockers: []string{"MLX 4-bit @ 25d19e1f: 6/12 PASS; Gates 3/11 FAIL, Gates 2/9/10/12 open"},
			Notes:    "Fifth-generation 9B dense model (HF main 25d19e1f57899f4011f76fc921b73b191d264508): MLX 4-bit 6/12 PASS; Gates 3/11 FAIL, Gates 2/9/10/12 open.",
			Formats: []ZooModelFormat{
				seedFormat("bf16", "BF16 Master", "master", true, "zenlm/zen5", HWClassGB10, qwen35Blocked(false)),
				seedFormatRev("mlx-4bit", "MLX 4-bit", "quantized", true, "zenlm/zen5", "25d19e1f57899f4011f76fc921b73b191d264508", HWClassM4Max,
					gatesFromPassList(nil, map[string]string{
						"G3":  "FAIL on 25d19e1f — identity/leadership remediation required",
						"G11": "FAIL on 25d19e1f — quant parity remediation required",
					}, map[string]string{
						"G2":  "Open — Gate 2 pending on 25d19e1f",
						"G9":  "Open — Gate 9 coding verification pending on 25d19e1f",
						"G10": "Open — Gate 10 long-context verification pending on 25d19e1f",
						"G12": "Open — Gate 12 packaging sign-off pending on 25d19e1f",
					})),
			},
			UpdatedAt: frontierSeedTS,
		},
		{
			ID: "zen5-35b-a3b", Name: "Zen 5 35B-A3B", Family: FamilyZen5, FamilySlug: "zen5", Generation: 5,
			Tier: "core", Visibility: "public", Availability: "Pending weights (Apache-2.0)",
			Architecture: "Hybrid MoE (35B total / 3B active)", Foundation: "Qwen3.6", License: "Apache-2.0",
			ContextLength: 262144, ThinkingMode: "Switchable", Capabilities: []string{"text", "reasoning", "code", "tools"},
			Status: "pending_weights", PairedRequired: true, HardwareClass: HWClassGB10,
			HFRepos: []string{"zenlm/zen5-gguf"}, Owner: "zen-training", ETA: "2027-01-03",
			Blockers: []string{"zenlm/zen5-gguf is an empty-doc-shell (0 GB); pending canonical BF16 master checkpoint and GGUF export"},
			Notes:    "Fifth-generation 35B-A3B hybrid MoE on Qwen3.6; zenlm/zen5-gguf is an empty-doc-shell (0 GB) pending weights.",
			Formats: []ZooModelFormat{
				seedFormat("bf16", "BF16 Master", "master", true, "zenlm/zen5-gguf", HWClassGB10, makeGates(nil, nil)),
				seedFormat("gguf", "GGUF (empty-doc-shell, 0 GB)", "quantized", true, "zenlm/zen5-gguf", HWClass8060S, makeGates(nil, nil)),
			},
			UpdatedAt: frontierSeedTS,
		},
		{
			ID: "zen6-nano-0.8b", Name: "Zen 6 Nano 0.8B", Family: FamilyZen6, FamilySlug: "zen6", Generation: 6,
			Tier: "core", Visibility: "public", Availability: "Open weights (Apache-2.0)",
			Architecture: "Dense 0.8B Transformer", Foundation: "Qwen3.5", License: "Apache-2.0",
			ContextLength: 131072, ThinkingMode: "Configurable", LoopingMode: "Zen6Loop",
			Capabilities: []string{"edge", "thinking", "looping", "tools"},
			Status: "blocked", PairedRequired: true, HardwareClass: HWClassM1Max,
			HFRepos: []string{"zenlm/zen6-nano-mlx"}, Owner: "zen-engine", ETA: "2026-12-30",
			Blockers: []string{"MLX 8-bit @ f54aec94: 5/12 PASS; Gates 2/5/7/9/11 FAIL"},
			Notes:    "Zen 6 Nano 0.8B (HF main f54aec949fa94b8254c5442945e3d0117be7a193): MLX 8-bit 5/12 PASS; Gates 2/5/7/9/11 FAIL.",
			Formats: []ZooModelFormat{
				seedFormat("bf16", "BF16 Master", "master", true, "zenlm/zen6-nano-mlx", HWClassGB10, qwen35Blocked(false)),
				seedFormatRev("mlx-8bit", "MLX 8-bit", "quantized", true, "zenlm/zen6-nano-mlx", "f54aec949fa94b8254c5442945e3d0117be7a193", HWClassM1Max,
					gatesFromPassList(nil, map[string]string{
						"G2":  "FAIL on f54aec94 — Gate 2 795/803 (6 leaks)",
						"G5":  "FAIL on f54aec94 — safety remediation required",
						"G7":  "FAIL on f54aec94 — tool-use remediation required",
						"G9":  "FAIL on f54aec94 — coding remediation required",
						"G11": "FAIL on f54aec94 — quant parity remediation required",
					}, map[string]string{
						"G10": "Pending post-remediation long-context verification",
						"G12": "Pending post-remediation packaging sign-off",
					})),
			},
			UpdatedAt: frontierSeedTS,
		},
		{
			ID: "zen6-nano-2b", Name: "Zen 6 Nano 2B", Family: FamilyZen6, FamilySlug: "zen6", Generation: 6,
			Tier: "core", Visibility: "public", Availability: "Open weights (Apache-2.0)",
			Architecture: "Dense 2B Transformer", Foundation: "Qwen3.5", License: "Apache-2.0",
			ContextLength: 131072, ThinkingMode: "Configurable", LoopingMode: "Zen6Loop",
			Capabilities: []string{"edge", "thinking", "looping", "tools"},
			Status: "blocked", PairedRequired: true, HardwareClass: HWClassM1Max,
			HFRepos: []string{"zenlm/zen6-nano-2b"}, Owner: "zen-engine", ETA: "2026-12-29",
			Blockers: []string{"hanzo-engine Qwen3.5 GDN/mask fix", "one-gate Gate 7/10/11 dual-format parity"},
			Notes:    "BF16 master aligned; awaiting GDN mask fix and paired BF16 + MLX 4-bit 12/12 one-gate receipts.",
			Formats: []ZooModelFormat{
				seedFormat("bf16", "BF16 Master", "master", true, "zenlm/zen6-nano-2b", HWClassGB10, qwen35Blocked(false)),
				seedFormat("mlx-4bit", "MLX 4-bit", "quantized", true, "zenlm/zen6-nano-2b", HWClassM1Max, qwen35Blocked(true)),
			},
			UpdatedAt: frontierSeedTS,
		},
		{
			ID: "zen6-nano-4b", Name: "Zen 6 Nano 4B", Family: FamilyZen6, FamilySlug: "zen6", Generation: 6,
			Tier: "core", Visibility: "public", Availability: "Open weights (Apache-2.0)",
			Architecture: "Dense 4B Transformer", Foundation: "Qwen3.5", License: "Apache-2.0",
			ContextLength: 262144, ThinkingMode: "Configurable", LoopingMode: "Zen6Loop",
			Capabilities: []string{"edge", "thinking", "looping", "tools"},
			Status: "blocked", PairedRequired: true, HardwareClass: HWClassM4Max,
			HFRepos: []string{"zenlm/zen6-nano-4b"}, Owner: "zen-engine", ETA: "2026-12-29",
			Blockers: []string{"hanzo-engine Qwen3.5 GDN/mask fix", "one-gate Gate 7/10/11 dual-format parity"},
			Notes:    "BF16 master aligned; awaiting GDN mask fix and paired BF16 + MLX 4-bit 12/12 one-gate receipts.",
			Formats: []ZooModelFormat{
				seedFormat("bf16", "BF16 Master", "master", true, "zenlm/zen6-nano-4b", HWClassGB10, qwen35Blocked(false)),
				seedFormat("mlx-4bit", "MLX 4-bit", "quantized", true, "zenlm/zen6-nano-4b", HWClassM4Max, qwen35Blocked(true)),
			},
			UpdatedAt: frontierSeedTS,
		},
		{
			ID: "zen6-nano-9b", Name: "Zen 6 Nano 9B", Family: FamilyZen6, FamilySlug: "zen6", Generation: 6,
			Tier: "core", Visibility: "public", Availability: "Open weights (Apache-2.0)",
			Architecture: "Dense 9B Transformer", Foundation: "Qwen3.5", License: "Apache-2.0",
			ContextLength: 262144, ThinkingMode: "Configurable", LoopingMode: "Zen6Loop",
			Capabilities: []string{"text", "code", "thinking", "looping", "tools"},
			Status: "blocked", PairedRequired: true, HardwareClass: HWClassM4Max,
			HFRepos: []string{"zenlm/zen6-nano-9b"}, Owner: "zen-engine", ETA: "2026-12-29",
			Blockers: []string{"hanzo-engine Qwen3.5 GDN/mask fix", "one-gate Gate 7/10/11 dual-format parity"},
			Notes:    "BF16 master aligned; awaiting GDN mask fix and paired BF16 + MLX 4-bit 12/12 one-gate receipts.",
			Formats: []ZooModelFormat{
				seedFormat("bf16", "BF16 Master", "master", true, "zenlm/zen6-nano-9b", HWClassGB10, qwen35Blocked(false)),
				seedFormat("mlx-4bit", "MLX 4-bit", "quantized", true, "zenlm/zen6-nano-9b", HWClassM4Max, qwen35Blocked(true)),
			},
			UpdatedAt: frontierSeedTS,
		},
		{
			ID: "zen6-mini-2b", Name: "Zen 6 Mini 2B", Family: FamilyZen6, FamilySlug: "zen6", Generation: 6,
			Tier: "core", Visibility: "public", Availability: "QAT recovery (Apache-2.0)",
			Architecture: "Dense 2B Ternary (PTQ1_0 / PQ2_0 / MLX 2-bit)", Foundation: "Qwen3.5", License: "Apache-2.0",
			ContextLength: 131072, ThinkingMode: "Configurable", LoopingMode: "Zen6Loop",
			Capabilities: []string{"ternary", "edge", "thinking", "looping"},
			Status: "qat_recovery", PairedRequired: true, HardwareClass: HWClassGB10,
			HFRepos: []string{"zenlm/zen6-mini-2b"}, Owner: "zen-quant", ETA: "2026-12-31",
			Blockers: []string{"BF16-teacher QAT recovery required for PTQ1_0 / PQ2_0 / Ternary->2-bit MLX Gate 11 parity"},
			Notes:    "Quantized fresh from zen6-nano-2b BF16 master; requires BF16-teacher STE/KL QAT recovery.",
			Formats: []ZooModelFormat{
				seedFormat("bf16", "BF16 Teacher Master", "master", true, "zenlm/zen6-nano-2b", HWClassGB10, qwen35Blocked(false)),
				seedFormat("gguf-ptq1_0", "GGUF PTQ1_0 (1.75 bpw)", "quantized", true, "zenlm/zen6-mini-2b", HWClass8060S, ternaryQAT()),
				seedFormat("gguf-pq2_0", "GGUF PQ2_0 (2.125 bpw)", "quantized", false, "zenlm/zen6-mini-2b", HWClass8060S, ternaryQAT()),
				seedFormat("mlx-2bit", "Ternary->2-bit MLX", "quantized", true, "zenlm/zen6-mini-2b", HWClassM1Max, ternaryQAT()),
			},
			UpdatedAt: frontierSeedTS,
		},
		{
			ID: "zen6-mini-4b", Name: "Zen 6 Mini 4B", Family: FamilyZen6, FamilySlug: "zen6", Generation: 6,
			Tier: "core", Visibility: "public", Availability: "QAT recovery (Apache-2.0)",
			Architecture: "Dense 4B Ternary (PTQ1_0 / PQ2_0 / MLX 2-bit)", Foundation: "Qwen3.5", License: "Apache-2.0",
			ContextLength: 262144, ThinkingMode: "Configurable", LoopingMode: "Zen6Loop",
			Capabilities: []string{"ternary", "edge", "thinking", "looping"},
			Status: "qat_recovery", PairedRequired: true, HardwareClass: HWClassGB10,
			HFRepos: []string{"zenlm/zen6-mini-4b"}, Owner: "zen-quant", ETA: "2026-12-31",
			Blockers: []string{"BF16-teacher QAT recovery required for PTQ1_0 / PQ2_0 / Ternary->2-bit MLX Gate 11 parity"},
			Notes:    "Quantized fresh from zen6-nano-4b BF16 master; requires BF16-teacher QAT recovery before release.",
			Formats: []ZooModelFormat{
				seedFormat("bf16", "BF16 Teacher Master", "master", true, "zenlm/zen6-nano-4b", HWClassGB10, qwen35Blocked(false)),
				seedFormat("gguf-ptq1_0", "GGUF PTQ1_0 (1.75 bpw)", "quantized", true, "zenlm/zen6-mini-4b", HWClass8060S, ternaryQAT()),
				seedFormat("gguf-pq2_0", "GGUF PQ2_0 (2.125 bpw)", "quantized", false, "zenlm/zen6-mini-4b", HWClass8060S, ternaryQAT()),
				seedFormat("mlx-2bit", "Ternary->2-bit MLX", "quantized", true, "zenlm/zen6-mini-4b", HWClassM4Max, ternaryQAT()),
			},
			UpdatedAt: frontierSeedTS,
		},
		{
			ID: "zen6-mini-9b", Name: "Zen 6 Mini 9B", Family: FamilyZen6, FamilySlug: "zen6", Generation: 6,
			Tier: "core", Visibility: "public", Availability: "QAT recovery (Apache-2.0)",
			Architecture: "Dense 9B Ternary (PTQ1_0 / PQ2_0 / MLX 2-bit)", Foundation: "Qwen3.5", License: "Apache-2.0",
			ContextLength: 262144, ThinkingMode: "Configurable", LoopingMode: "Zen6Loop",
			Capabilities: []string{"ternary", "thinking", "looping", "tools"},
			Status: "qat_recovery", PairedRequired: true, HardwareClass: HWClassGB10,
			HFRepos: []string{"zenlm/zen6-mini-9b"}, Owner: "zen-quant", ETA: "2026-12-31",
			Blockers: []string{"BF16-teacher QAT recovery required for PTQ1_0 / PQ2_0 / Ternary->2-bit MLX Gate 11 parity"},
			Notes:    "Quantized fresh from zen6-nano-9b BF16 master; requires BF16-teacher QAT recovery before release.",
			Formats: []ZooModelFormat{
				seedFormat("bf16", "BF16 Teacher Master", "master", true, "zenlm/zen6-nano-9b", HWClassGB10, qwen35Blocked(false)),
				seedFormat("gguf-ptq1_0", "GGUF PTQ1_0 (1.75 bpw)", "quantized", true, "zenlm/zen6-mini-9b", HWClass8060S, ternaryQAT()),
				seedFormat("gguf-pq2_0", "GGUF PQ2_0 (2.125 bpw)", "quantized", false, "zenlm/zen6-mini-9b", HWClass8060S, ternaryQAT()),
				seedFormat("mlx-2bit", "Ternary->2-bit MLX", "quantized", true, "zenlm/zen6-mini-9b", HWClassM4Max, ternaryQAT()),
			},
			UpdatedAt: frontierSeedTS,
		},
		{
			ID: "zen6-mini-27b", Name: "Zen 6 Mini 27B", Family: FamilyZen6, FamilySlug: "zen6", Generation: 6,
			Tier: "core", Visibility: "public", Availability: "QAT recovery (Apache-2.0)",
			Architecture: "Dense 27B Ternary (PTQ1_0 / PQ2_0 / MLX 2-bit)", Foundation: "Qwen3.8", License: "Apache-2.0",
			ContextLength: 262144, ThinkingMode: "Configurable", LoopingMode: "Zen6Loop",
			Capabilities: []string{"ternary", "thinking", "looping", "code"},
			Status: "qat_recovery", PairedRequired: true, HardwareClass: HWClassGB10,
			HFRepos: []string{"zenlm/zen6-mini-27b"}, Owner: "zen-quant", ETA: "2027-01-02",
			Blockers: []string{"BF16-teacher QAT recovery required for 27B ternary formats (Gate 11)"},
			Notes:    "Quantized fresh from Zen 6 27B BF16 master; PTQ1_0, PQ2_0, and Ternary->2-bit MLX QAT recovery.",
			Formats: []ZooModelFormat{
				seedFormat("bf16", "BF16 Teacher Master", "master", true, "zenlm/zen6", HWClassGB10, zen7InGate(false)),
				seedFormat("gguf-ptq1_0", "GGUF PTQ1_0 (1.75 bpw)", "quantized", true, "zenlm/zen6-mini-27b", HWClass8060S, ternaryQAT()),
				seedFormat("gguf-pq2_0", "GGUF PQ2_0 (2.125 bpw)", "quantized", false, "zenlm/zen6-mini-27b", HWClass8060S, ternaryQAT()),
				seedFormat("mlx-2bit", "Ternary->2-bit MLX", "quantized", true, "zenlm/zen6-mini-27b", HWClassM4Max, ternaryQAT()),
			},
			UpdatedAt: frontierSeedTS,
		},
		{
			ID: "zen6-27b", Name: "Zen 6 27B Flagship", Family: FamilyZen6, FamilySlug: "zen6", Generation: 6,
			Tier: "core", Visibility: "public", Availability: "In certification (Apache-2.0)",
			Architecture: "Dense 27B Transformer", Foundation: "Qwen3.8", License: "Apache-2.0",
			ContextLength: 262144, ThinkingMode: "Configurable", LoopingMode: "Zen6Loop",
			Capabilities: []string{"text", "code", "reasoning", "thinking", "looping", "tools"},
			Status: "in_gate", PairedRequired: true, HardwareClass: HWClassGB10,
			HFRepos: []string{"zenlm/zen6", "zenlm/zen6-nvfp4", "zenlm/zen6-mlx", "zenlm/zen6-gguf"},
			Owner:   "zen-release", ETA: "2026-12-29",
			Blockers: []string{"one-gate Gate 7/10/11 dual-format parity across BF16, NVFP4, MLX 4-bit, and GGUF"},
			Notes:    "Zen 6 dense 27B flagship built on Qwen3.8 with fresh quantize-down from BF16 master.",
			Formats: []ZooModelFormat{
				seedFormat("bf16", "BF16 Master", "master", true, "zenlm/zen6", HWClassGB10, zen7InGate(false)),
				seedFormat("nvfp4", "NVFP4", "quantized", true, "zenlm/zen6-nvfp4", HWClassGB10, zen7InGate(true)),
				seedFormat("mlx-4bit", "MLX 4-bit", "quantized", true, "zenlm/zen6-mlx", HWClassM4Max, zen7InGate(true)),
				seedFormat("gguf", "GGUF", "quantized", false, "zenlm/zen6-gguf", HWClass8060S, zen7InGate(true)),
			},
			UpdatedAt: frontierSeedTS,
		},
		{
			ID: "zen7-35b-a3b", Name: "Zen 7 35B-A3B Flagship", Family: FamilyZen7, FamilySlug: "zen7", Generation: 7,
			Tier: "core", Visibility: "public", Availability: "In certification (Apache-2.0)",
			Architecture: "Sparse MoE (35B total / 3B active) + PLE", Foundation: "Qwen4", License: "Apache-2.0",
			ContextLength: 1048576, ThinkingMode: "Adjustable", LoopingMode: "Zen7Loop",
			Capabilities: []string{"moe", "ple", "thinking", "looping", "tools", "code", "long-context"},
			Status: "in_gate", PairedRequired: true, HardwareClass: HWClassGB10,
			HFRepos: []string{"zenlm/zen7-35b-a3b-nvfp4", "zenlm/zen7-35b-a3b-mlx-4bit", "zenlm/zen7-35b-a3b-mlx-2bit"},
			Owner:   "zen-flagship", ETA: "2026-12-28",
			Blockers: []string{"one-gate Gate 7/10/11 dual-format certification across BF16 master + NVFP4 + MLX 4-bit"},
			Notes:    "Canonical 16-bit BF16 master with Layer-2 PLE; all serving formats quantized fresh from BF16 master.",
			Formats: []ZooModelFormat{
				seedFormat("bf16", "BF16 Master", "master", true, "zenlm/zen7-35b-a3b", HWClassGB10, zen7InGate(false)),
				seedFormat("nvfp4", "NVFP4", "quantized", true, "zenlm/zen7-35b-a3b-nvfp4", HWClassGB10, zen7InGate(true)),
				seedFormat("mlx-4bit", "MLX 4-bit", "quantized", true, "zenlm/zen7-35b-a3b-mlx-4bit", HWClassM4Max, zen7InGate(true)),
				seedFormat("gguf", "GGUF", "quantized", false, "zenlm/zen7-35b-a3b-GGUF", HWClass8060S, zen7InGate(true)),
			},
			UpdatedAt: frontierSeedTS,
		},
		{
			ID: "zen7-mini-35b-a3b", Name: "Zen 7 Mini 35B-A3B", Family: FamilyZen7, FamilySlug: "zen7", Generation: 7,
			Tier: "core", Visibility: "public", Availability: "QAT recovery (Apache-2.0)",
			Architecture: "True Ternary MoE (35B / 3B active) + PLE", Foundation: "Qwen4", License: "Apache-2.0",
			ContextLength: 1048576, ThinkingMode: "Adjustable", LoopingMode: "Zen7Loop",
			Capabilities: []string{"ternary", "moe", "ple", "thinking", "looping"},
			Status: "qat_recovery", PairedRequired: true, HardwareClass: HWClassGB10,
			HFRepos: []string{"zenlm/zen7-mini-35b-a3b-GGUF", "zenlm/zen7-mini-35b-a3b-mlx-2bit"},
			Owner:   "zen-quant", ETA: "2026-12-30",
			Blockers: []string{"Stage-1 TableFree KL QAT & PTQ1_0 / Ternary->2-bit MLX Gate 11 parity"},
			Notes:    "True ternary PTQ1_0 (1.75 bpw, 9.64 GiB GPU VRAM) + PQ2_0 + lossless Ternary->2-bit MLX AFQ-2.",
			Formats: []ZooModelFormat{
				seedFormat("bf16", "BF16 Teacher Master", "master", true, "zenlm/zen7-35b-a3b", HWClassGB10, zen7InGate(false)),
				seedFormat("gguf-ptq1_0", "GGUF PTQ1_0 (1.75 bpw)", "quantized", true, "zenlm/zen7-mini-35b-a3b-GGUF", HWClass8060S, ternaryQAT()),
				seedFormat("gguf-pq2_0", "GGUF PQ2_0 (2.125 bpw)", "quantized", false, "zenlm/zen7-mini-35b-a3b-GGUF", HWClass8060S, ternaryQAT()),
				seedFormat("mlx-2bit", "Ternary->2-bit MLX", "quantized", true, "zenlm/zen7-mini-35b-a3b-mlx-2bit", HWClassM4Max, ternaryQAT()),
			},
			UpdatedAt: frontierSeedTS,
		},
		{
			ID: "zen7-coder-35b-a3b", Name: "Zen 7 Coder 35B-A3B", Family: FamilyZen7, FamilySlug: "zen7", Generation: 7,
			Tier: "core", Visibility: "public", Availability: "In certification (Apache-2.0)",
			Architecture: "Sparse MoE (35B / 3B active) + PLE · Coder SKU", Foundation: "Qwen4", License: "Apache-2.0",
			ContextLength: 1048576, ThinkingMode: "Adjustable", LoopingMode: "Zen7Loop",
			Capabilities: []string{"coding", "swe", "moe", "ple", "thinking", "looping", "tools"},
			Status: "in_gate", PairedRequired: true, HardwareClass: HWClassGB10,
			HFRepos: []string{"zenlm/zen7-coder-35b-a3b-nvfp4", "zenlm/zen7-coder-35b-a3b-mlx-4bit"},
			Owner:   "zen-coder", ETA: "2026-12-29",
			Blockers: []string{"Per-SKU L24..35 BF16 master fusion & paired NVFP4 / MLX 4-bit one-gate 12/12"},
			Notes:    "Inherits shared L16..39 routed MoE experts from Zen 7 BF16 master with per-SKU dense coding projections.",
			Formats: []ZooModelFormat{
				seedFormat("bf16", "BF16 Master", "master", true, "zenlm/zen7-coder-35b-a3b-nvfp4", HWClassGB10, zen7InGate(false)),
				seedFormat("nvfp4", "NVFP4", "quantized", true, "zenlm/zen7-coder-35b-a3b-nvfp4", HWClassGB10, zen7InGate(true)),
				seedFormat("mlx-4bit", "MLX 4-bit", "quantized", true, "zenlm/zen7-coder-35b-a3b-mlx-4bit", HWClassM4Max, zen7InGate(true)),
			},
			UpdatedAt: frontierSeedTS,
		},
		{
			ID: "zen7-cyber-35b-a3b", Name: "Zen 7 Cyber 35B-A3B", Family: FamilyZen7, FamilySlug: "zen7", Generation: 7,
			Tier: "core", Visibility: "public", Availability: "In certification (Apache-2.0)",
			Architecture: "Sparse MoE (35B / 3B active) + PLE · Cyber SKU", Foundation: "Qwen4", License: "Apache-2.0",
			ContextLength: 1048576, ThinkingMode: "Adjustable", LoopingMode: "Zen7Loop",
			Capabilities: []string{"cyber-defense", "audit", "moe", "ple", "thinking", "looping", "tools"},
			Status: "in_gate", PairedRequired: true, HardwareClass: HWClassGB10,
			HFRepos: []string{"zenlm/zen7-cyber-35b-a3b-nvfp4", "zenlm/zen7-cyber-35b-a3b-mlx-4bit"},
			Owner:   "zen-cyber", ETA: "2026-12-29",
			Blockers: []string{"Gate 5 defensive boundary audit & paired NVFP4 / MLX 4-bit one-gate 12/12"},
			Notes:    "Defensive security, vulnerability auditing, and formal verification SKU inheriting Zen 7 shared experts.",
			Formats: []ZooModelFormat{
				seedFormat("bf16", "BF16 Master", "master", true, "zenlm/zen7-cyber-35b-a3b-nvfp4", HWClassGB10, zen7InGate(false)),
				seedFormat("nvfp4", "NVFP4", "quantized", true, "zenlm/zen7-cyber-35b-a3b-nvfp4", HWClassGB10, zen7InGate(true)),
				seedFormat("mlx-4bit", "MLX 4-bit", "quantized", true, "zenlm/zen7-cyber-35b-a3b-mlx-4bit", HWClassM4Max, zen7InGate(true)),
			},
			UpdatedAt: frontierSeedTS,
		},
		{
			ID: "zen8-adaptive-moe", Name: "Zen 8 Adaptive MoE", Family: FamilyZen8, FamilySlug: "zen8", Generation: 8,
			Tier: "core", Visibility: "private", Availability: Zen8PublicAvailability,
			Architecture: "Adaptive Continual-Learning MoE (Zen 7 + HMEM / PLE / TTT)", Foundation: "Zen 7 + Hanzo continual learning", License: "Apache-2.0 (Zen 8 Genesis public weights); internal R&D private",
			ContextLength: 2097152, ThinkingMode: "Adjustable", LoopingMode: "Zen8Loop",
			Capabilities: []string{"adaptive", "hmem", "ple", "ttt", "zen8loop", "bitdelta"},
			Status: "private_research", PairedRequired: true, HardwareClass: HWClassGB10,
			HFRepos:  slices.Clone(zen8GenesisPublicHFRepos),
			Owner:    "hanzo-research", ETA: "TBD (Research Track)",
			Blockers: []string{"HIP-0311 adaptive qualification holdout verification (HMEM + PLE + TTT)"},
			Notes:    "Zen 8 Genesis open weights are publicly released under Apache-2.0 on Hugging Face (zenlm/zen8 106 GiB BF16, zenlm/zen8-mlx-4bit 29 GiB MLX 4-bit). Internal adaptive continual-learning R&D (Zen8Loop, NVMe-mmap ML-DSA-65 .plebank, 1-bit BitDelta), internal evals, and unreleased checkpoints remain strictly private.",
			Formats: []ZooModelFormat{
				seedFormat("bf16", "BF16 Master (Zen 8 Genesis, 106 GiB)", "master", true, "zenlm/zen8", HWClassGB10, makeGates(nil, nil)),
				seedFormat("mlx-4bit", "MLX 4-bit (Zen 8 Genesis, 29 GiB)", "quantized", true, "zenlm/zen8-mlx-4bit", HWClassM4Max, makeGates(nil, nil)),
				seedFormat("nvfp4", "NVFP4 Internal Research (unreleased)", "quantized", false, "", HWClassGB10, makeGates(nil, nil)),
			},
			Publication: PublicationState{
				PublishedSummary: "Zen 8 Genesis open weights are live public under Apache-2.0 on Hugging Face: zenlm/zen8 (106 GiB BF16) and zenlm/zen8-mlx-4bit (29 GiB MLX 4-bit). Internal adaptive continual-learning R&D (HMEM, PLE, Zen8Loop TTT under HIP-0311 track separation), internal eval runs, and unreleased research checkpoints remain strictly private.",
				PublishedClaims: []PublishedClaim{
					{
						ID:          "zen8-adaptive-continual-learning",
						Label:       "Continual Learning Stack",
						Value:       "HMEM + PLE + TTT (Zen8Loop)",
						Track:       "adaptive_zen8",
						Methodology: "HIP-0311 adaptive_zen8 track (strictly separated from weight_only)",
						PublishedAt: frontierSeedTS,
						PublishedBy: "hanzo-research",
					},
					{
						ID:          "zen8-zero-vram-plebank",
						Label:       "External Memory VRAM Overhead",
						Value:       "0.0 GiB VRAM (NVMe mmap .plebank)",
						Track:       "efficiency",
						Methodology: "ML-DSA-65 attested external memory banks + 1-bit BitDelta adaptation",
						PublishedAt: frontierSeedTS,
						PublishedBy: "hanzo-research",
					},
					{
						ID:          "zen8-shared-backbone",
						Label:       "Shared Backbone Inheritance",
						Value:       "91% shared BF16 routed MoE experts (0 GiB duplicate RAM)",
						Track:       "architecture",
						Methodology: "Inherits canonical BF16 L16..39 routed MoE experts while evolving Zen8Loop",
						PublishedAt: frontierSeedTS,
						PublishedBy: "hanzo-research",
					},
					{
						ID:          "zen8-release-gate",
						Label:       "Release Qualification Standard",
						Value:       "Dual-format 12/12 one-gate required",
						Track:       "safety",
						Methodology: "Zen 8 Genesis weights (zenlm/zen8 BF16, zenlm/zen8-mlx-4bit MLX 4-bit) are public Apache-2.0; dual-format 12/12 certification requires independent BF16 + quantized clearance, and unreleased internal R&D checkpoints/evals remain private",
						PublishedAt: frontierSeedTS,
						PublishedBy: "hanzo-research",
					},
				},
				PublishGateReceipts: false,
				UpdatedAt:           frontierSeedTS,
			},
			UpdatedAt: frontierSeedTS,
		},
	}
	for i := range models {
		recomputeModelCertification(&models[i])
	}
	return models
}

func seedSpecialist(id, name, family, slug, arch, hfRepo, status, hwClass string, caps []string, sharedBase string, note string) ZooModelRecord {
	if status == "" {
		status = "available"
	}
	if hwClass == "" {
		hwClass = HWClassM4Max
	}
	avail := "Open weights (Apache-2.0)"
	if status == "hold" {
		avail = "Hold (under review)"
	}
	var repos, blockers []string
	if hfRepo != "" {
		repos = []string{hfRepo}
	}
	if status == "hold" {
		blockers = []string{"Placed on hold pending specialist quality and licensing review"}
	}
	fmtCode, fmtLabel := "bf16", "Weights"
	if slices.Contains(caps, "gguf") {
		fmtCode, fmtLabel = "gguf", "GGUF"
	}
	gates := makeGates(nil, nil)
	if status == "hold" {
		gates = gatesFromPassList(nil, nil, map[string]string{"G1": "On hold — specialist audit pending"})
	}
	m := ZooModelRecord{
		ID: id, Name: name, Family: family, FamilySlug: slug, Tier: "specialist",
		Visibility: "public", Availability: avail, Architecture: arch, License: "Apache-2.0",
		Capabilities: caps, Status: status, PairedRequired: false, HardwareClass: hwClass,
		SharedWeights: sharedBase != "", SharedWeightsBase: sharedBase, HFRepos: repos,
		Owner: "zen-specialists", Blockers: blockers, Notes: note,
		Formats:   []ZooModelFormat{seedFormat(fmtCode, fmtLabel, "specialist", true, hfRepo, hwClass, gates)},
		UpdatedAt: frontierSeedTS,
	}
	recomputeModelCertification(&m)
	return m
}

func seedFrontierSpecialistModels() []ZooModelRecord {
	return []ZooModelRecord{
		// Vision & Image (8)
		seedSpecialist("zen-image", "Zen Image", FamilyVisionImage, "vision-image", "Diffusion Image Generation", "zenlm/zen-image", "available", HWClassGB10, []string{"text-to-image", "vision"}, "", "Primary open-weight image generation model."),
		seedSpecialist("zen-image-fast", "Zen Image Fast", FamilyVisionImage, "vision-image", "Distilled Few-Step Image Generation", "zenlm/zen-image-fast", "available", HWClassM4Max, []string{"text-to-image", "fast"}, "", "Low-latency distilled image synthesis specialist."),
		seedSpecialist("zen-image-ssd", "Zen Image SSD", FamilyVisionImage, "vision-image", "Single-Step Diffusion Image Model", "zenlm/zen-image-ssd", "available", HWClassM1Max, []string{"text-to-image", "single-step"}, "", "Single-step diffusion specialist for edge previews."),
		seedSpecialist("zen-image-edit", "Zen Image Edit", FamilyVisionImage, "vision-image", "Instruction-Guided Image Editing", "zenlm/zen-image-edit", "available", HWClassGB10, []string{"image-edit", "inpainting"}, "", "Instruction-following image editing and compositing model."),
		seedSpecialist("zen-designer-235b-a22b-instruct", "Zen Designer 235B-A22B Instruct", FamilyVisionImage, "vision-image", "Multimodal MoE Vision-Language (235B / 22B active)", "zenlm/zen-designer-235b-a22b-instruct", "staging_gate", HWClassGB10, []string{"vision", "design", "ui", "instruct"}, "", "Frontier visual design and multimodal instruction MoE."),
		seedSpecialist("zen-designer-235b-a22b-thinking", "Zen Designer 235B-A22B Thinking", FamilyVisionImage, "vision-image", "Multimodal MoE Vision-Language Reasoning (235B / 22B active)", "zenlm/zen-designer-235b-a22b-thinking", "staging_gate", HWClassGB10, []string{"vision", "design", "thinking"}, "", "Reasoning-enabled visual design and layout critique MoE."),
		seedSpecialist("zen-designer-235b-a22b-gguf", "Zen Designer 235B-A22B GGUF", FamilyVisionImage, "vision-image", "Multimodal MoE Vision-Language GGUF (235B / 22B active)", "zenlm/zen-designer-gguf", "staging_gate", HWClass8060S, []string{"vision", "design", "gguf"}, "", "Quantized GGUF distribution of Zen Designer 235B-A22B."),
		seedSpecialist("zen-ocr", "Zen OCR", FamilyVisionImage, "vision-image", "Document OCR & Layout Parser", "zenlm/zen-ocr", "available", HWClassM1Max, []string{"vision", "ocr", "documents"}, "", "High-accuracy document, formula, and table OCR specialist."),
		// Speech & Audio (11)
		seedSpecialist("zen-asr-0.6b", "Zen ASR 0.6B", FamilySpeechAudio, "speech-audio", "Compact Speech-to-Text Transformer (0.6B)", "zenlm/zen-asr-0.6b", "available", HWClassM1Max, []string{"asr", "speech-to-text", "edge"}, "", "Low-latency multilingual ASR specialist."),
		seedSpecialist("zen-asr-1.7b", "Zen ASR 1.7B", FamilySpeechAudio, "speech-audio", "High-Accuracy Speech-to-Text Transformer (1.7B)", "zenlm/zen-asr", "available", HWClassM4Max, []string{"asr", "speech-to-text"}, "", "High-accuracy multilingual transcription and noisy-audio ASR."),
		seedSpecialist("zen-aligner-0.6b", "Zen Aligner 0.6B", FamilySpeechAudio, "speech-audio", "Forced Audio-Text Aligner (0.6B)", "zenlm/zen-aligner", "available", HWClassM1Max, []string{"alignment", "timestamps"}, "", "Word- and phoneme-level forced timestamp alignment."),
		seedSpecialist("zen-tts-0.6b", "Zen TTS 0.6B", FamilySpeechAudio, "speech-audio", "Compact Neural Text-to-Speech (0.6B)", "zenlm/zen-tts-0.6b", "available", HWClassM1Max, []string{"tts", "streaming", "edge"}, "", "Real-time low-latency neural speech synthesis."),
		seedSpecialist("zen-tts-1.7b", "Zen TTS 1.7B", FamilySpeechAudio, "speech-audio", "Expressive Neural Text-to-Speech (1.7B)", "zenlm/zen-tts-1.7b", "available", HWClassM4Max, []string{"tts", "expressive"}, "", "Studio-grade expressive multilingual neural TTS."),
		seedSpecialist("zen-custom-voice-1.7b", "Zen Custom Voice 1.7B", FamilySpeechAudio, "speech-audio", "Zero-Shot Voice Adaptation TTS (1.7B)", "zenlm/zen-custom-voice", "available", HWClassM4Max, []string{"tts", "voice-adaptation"}, "", "Consent-gated speaker timbre adaptation specialist."),
		seedSpecialist("zen-voice-design-1.7b", "Zen Voice Design 1.7B", FamilySpeechAudio, "speech-audio", "Prompt-Conditioned Voice Designer (1.7B)", "zenlm/zen-voice-design", "available", HWClassM4Max, []string{"tts", "voice-design"}, "", "Natural-language voice persona design without reference audio."),
		seedSpecialist("zen-voice-mini", "Zen Voice Mini", FamilySpeechAudio, "speech-audio", "Compact Real-Time Voice Specialist", "zenlm/zen-voice-mini", "available", HWClassM1Max, []string{"voice", "streaming", "edge"}, "", "Lightweight conversational voice model."),
		seedSpecialist("zen-dub-live", "Zen Dub Live", FamilySpeechAudio, "speech-audio", "Real-Time Speech-to-Speech Dubbing", "zenlm/zen-dub-live", "staging_gate", HWClassM4Max, []string{"dubbing", "speech-to-speech", "live"}, "", "Live low-latency voice-preserving speech dubbing."),
		seedSpecialist("zen-translator", "Zen Translator", FamilySpeechAudio, "speech-audio", "Multilingual Speech & Text Translation", "zenlm/zen-translator", "available", HWClassM4Max, []string{"translation", "speech", "multilingual"}, "", "Direct speech-to-text and multilingual real-time translation."),
		seedSpecialist("zen-musician", "Zen Musician", FamilySpeechAudio, "speech-audio", "Audio & Music Generation Transformer", "zenlm/zen-musician", "staging_gate", HWClassGB10, []string{"music", "audio-generation"}, "", "Controllable soundtrack, stems, and music synthesis model."),
		// Video, 3D & World (5)
		seedSpecialist("zen-video-i2v", "Zen Video I2V", FamilyVideo3DWorld, "video-3d-world", "Image-to-Video Diffusion Transformer", "zenlm/zen-video-i2v", "staging_gate", HWClassGB10, []string{"video", "image-to-video"}, "", "High-coherence image-to-video temporal diffusion specialist."),
		seedSpecialist("zen-video-t2v", "Zen Video T2V", FamilyVideo3DWorld, "video-3d-world", "Text-to-Video Diffusion Transformer", "zenlm/zen-video-t2v", "staging_gate", HWClassGB10, []string{"video", "text-to-video"}, "", "Text-conditioned video generation specialist."),
		seedSpecialist("zen-director", "Zen Director", FamilyVideo3DWorld, "video-3d-world", "Multi-Shot Video Editing & Camera Control", "zenlm/zen-director", "staging_gate", HWClassGB10, []string{"video", "camera-control", "editing"}, "", "Shot composition, storyboarding, and video direction model."),
		seedSpecialist("zen-world", "Zen World", FamilyVideo3DWorld, "video-3d-world", "Interactive Spatial World Simulator", "zenlm/zen-world", "staging_gate", HWClassGB10, []string{"world-model", "simulation", "interactive"}, "", "Action-conditioned interactive 3D world simulation model."),
		seedSpecialist("zen-3d", "Zen 3D", FamilyVideo3DWorld, "video-3d-world", "Mesh & Gaussian Splat 3D Generator", "zenlm/zen-3d", "available", HWClassGB10, []string{"3d", "mesh", "gaussian-splat"}, "", "Text- and image-to-3D asset generation specialist."),
		// Embeddings & Rerankers (7)
		seedSpecialist("zen-embedding-0.6b", "Zen Embedding 0.6B", FamilyEmbeddingsRerankers, "embeddings-rerankers", "Dense Retrieval Encoder (0.6B)", "zenlm/zen-embedding-0.6B", "available", HWClassM1Max, []string{"embedding", "retrieval", "edge"}, "", "Fast dense text embeddings for RAG and semantic search."),
		seedSpecialist("zen-embedding-4b", "Zen Embedding 4B", FamilyEmbeddingsRerankers, "embeddings-rerankers", "Dense Retrieval Encoder (4B)", "zenlm/zen-embedding-4B", "available", HWClassM4Max, []string{"embedding", "retrieval", "code"}, "", "Balanced 4B dense retrieval encoder for code and documents."),
		seedSpecialist("zen-embedding-8b", "Zen Embedding 8B", FamilyEmbeddingsRerankers, "embeddings-rerankers", "Frontier Retrieval Encoder (8B)", "zenlm/zen-embedding-8B", "available", HWClassGB10, []string{"embedding", "retrieval", "multilingual"}, "", "High-recall 8B multilingual and scientific retrieval encoder."),
		seedSpecialist("zen-embedding-2", "Zen Embedding 2", FamilyEmbeddingsRerankers, "embeddings-rerankers", "Unified Multimodal Embedding Encoder", "zenlm/zen-embedding-2", "staging_gate", HWClassGB10, []string{"embedding", "multimodal", "retrieval"}, "", "Unified text, image, audio, and video embedding model."),
		seedSpecialist("zen-reranker-0.6b", "Zen Reranker 0.6B", FamilyEmbeddingsRerankers, "embeddings-rerankers", "Compact Cross-Encoder Reranker (0.6B)", "zenlm/zen-reranker-0.6B", "available", HWClassM1Max, []string{"reranker", "retrieval", "edge"}, "", "Ultra-fast cross-encoder reranker for top-k RAG pipelines."),
		seedSpecialist("zen-reranker-4b", "Zen Reranker 4B", FamilyEmbeddingsRerankers, "embeddings-rerankers", "Cross-Encoder Reranker (4B)", "zenlm/zen-reranker-4B", "available", HWClassM4Max, []string{"reranker", "retrieval"}, "", "High-precision 4B cross-encoder reranker."),
		seedSpecialist("zen-reranker-8b", "Zen Reranker 8B", FamilyEmbeddingsRerankers, "embeddings-rerankers", "Frontier Cross-Encoder Reranker (8B)", "zenlm/zen-reranker-8B", "available", HWClassGB10, []string{"reranker", "retrieval", "multilingual"}, "", "Maximum-precision 8B multilingual cross-encoder reranker."),
		// Safety & Guardrails (5)
		seedSpecialist("zen-guard-5.8b", "Zen Guard 5.8B", FamilySafetyGuardrails, "safety-guardrails", "Classifier Safety Guardrail (5.8B)", "zenlm/zen-guard-8b", "available", HWClassM4Max, []string{"safety", "moderation", "guardrail"}, "", "Primary content safety and policy compliance classifier."),
		seedSpecialist("zen-guard-gen-4b", "Zen Guard Gen 4B", FamilySafetyGuardrails, "safety-guardrails", "Generative Safety Judge (4B)", "zenlm/zen-guard", "available", HWClassM4Max, []string{"safety", "judge", "generative"}, "", "Generative safety classifier with structured rationale output."),
		seedSpecialist("zen-guard-gen-8b", "Zen Guard Gen 8B", FamilySafetyGuardrails, "safety-guardrails", "Frontier Generative Safety Judge (8B)", "zenlm/zen-guard-gen-8b", "available", HWClassGB10, []string{"safety", "judge", "generative"}, "", "High-recall 8B safety judge for complex multi-turn audits."),
		seedSpecialist("zen-guard-stream-0.6b", "Zen Guard Stream 0.6B", FamilySafetyGuardrails, "safety-guardrails", "Streaming Token-Level Guardrail (0.6B)", "zenlm/zen-guard-stream", "available", HWClassM1Max, []string{"safety", "streaming", "low-latency"}, "", "Sub-millisecond per-token streaming output moderator."),
		seedSpecialist("zen-guard-stream-4b", "Zen Guard Stream 4B", FamilySafetyGuardrails, "safety-guardrails", "Streaming Token-Level Guardrail (4B)", "zenlm/zen-guard-stream-4b", "available", HWClassM4Max, []string{"safety", "streaming"}, "", "High-accuracy streaming guardrail for live voice and chat."),
		// Agents & Domain Presets (12)
		seedSpecialist("zen-agent-4b", "Zen Agent 4B", FamilyAgentsDomain, "agents-domain", "Tool-Use & Planning Agent (4B)", "zenlm/zen-agent-4b", "available", HWClassM1Max, []string{"agent", "mcp", "tool-use"}, "", "Compact MCP tool-use and multi-step execution specialist."),
		seedSpecialist("zen-eco-4b-instruct", "Zen Eco 4B Instruct", FamilyAgentsDomain, "agents-domain", "Low-Power Efficiency Instruct Model (4B)", "zenlm/zen-eco-4b-instruct", "available", HWClassM1Max, []string{"instruct", "efficiency", "edge"}, "", "Energy-efficient 4B instruct specialist for laptops and edge nodes."),
		seedSpecialist("zen-router-0.6b", "Zen Router 0.6B", FamilyAgentsDomain, "agents-domain", "Intent & Tier Routing Classifier (0.6B)", "zenlm/zen-router", "available", HWClassM1Max, []string{"routing", "classification", "low-latency"}, "", "Ultra-fast request router for Enso multi-tier orchestration."),
		seedSpecialist("zen-blog-8b", "Zen Blog 8B", FamilyAgentsDomain, "agents-domain", "Long-Form Technical Writing Model (8B)", "zenlm/zen-blog", "available", HWClassM4Max, []string{"writing", "editorial"}, "", "Technical blog and documentation drafting specialist."),
		seedSpecialist("zen-scribe", "Zen Scribe", FamilyAgentsDomain, "agents-domain", "Document Drafting Specialist [Hold]", "zenlm/zen-scribe", "hold", HWClassM4Max, []string{"writing", "hold"}, "", "Placed on hold (moved out of Zen 6 into Agents & Domain Presets)."),
		// 7 shared-8B domain presets explicitly tagged sharedWeights=true
		seedSpecialist("zen-pro", "Zen Pro", FamilyAgentsDomain, "agents-domain", "Shared-8B Enterprise Domain Preset", "zenlm/zen3", "available", HWClassM4Max, []string{"preset", "enterprise", "shared-8b"}, "zen3-8b", "Shared-weight 8B preset configured for general enterprise workflows."),
		seedSpecialist("zen-finance", "Zen Finance", FamilyAgentsDomain, "agents-domain", "Shared-8B Finance Domain Preset", "zenlm/zen3", "available", HWClassM4Max, []string{"preset", "finance", "shared-8b"}, "zen3-8b", "Shared-weight 8B preset tailored for financial analysis and reporting."),
		seedSpecialist("zen-legal", "Zen Legal", FamilyAgentsDomain, "agents-domain", "Shared-8B Legal Domain Preset", "zenlm/zen3", "available", HWClassM4Max, []string{"preset", "legal", "shared-8b"}, "zen3-8b", "Shared-weight 8B preset tailored for contract review and legal research."),
		seedSpecialist("zen-medical", "Zen Medical", FamilyAgentsDomain, "agents-domain", "Shared-8B Medical Domain Preset", "zenlm/zen3", "available", HWClassM4Max, []string{"preset", "medical", "shared-8b"}, "zen3-8b", "Shared-weight 8B preset tailored for clinical literature synthesis (non-diagnostic)."),
		seedSpecialist("zen-multilingual", "Zen Multilingual", FamilyAgentsDomain, "agents-domain", "Shared-8B Multilingual Domain Preset", "zenlm/zen3", "available", HWClassM4Max, []string{"preset", "multilingual", "shared-8b"}, "zen3-8b", "Shared-weight 8B preset tuned for 100+ language fluency."),
		seedSpecialist("zen-sql", "Zen SQL", FamilyAgentsDomain, "agents-domain", "Shared-8B SQL & Analytics Domain Preset", "zenlm/zen3", "available", HWClassM4Max, []string{"preset", "sql", "analytics", "shared-8b"}, "zen3-8b", "Shared-weight 8B preset tailored for SQL generation and schema reasoning."),
		seedSpecialist("zen-translate", "Zen Translate", FamilyAgentsDomain, "agents-domain", "Shared-8B Translation Domain Preset", "zenlm/zen3", "available", HWClassM4Max, []string{"preset", "translation", "shared-8b"}, "zen3-8b", "Shared-weight 8B preset configured for faithful document translation."),
	}
}

func seedAllFrontierModels() []ZooModelRecord {
	core := seedFrontierCoreModels()
	spec := seedFrontierSpecialistModels()
	all := make([]ZooModelRecord, 0, len(core)+len(spec))
	all = append(all, core...)
	all = append(all, spec...)
	return all
}

func seedFrontierInitialUpdates() []ZooUpdateEntry {
	return []ZooUpdateEntry{
		{
			ID: "upd-20261227-01", Family: "zen7", ModelSlug: "zen7-35b-a3b", Kind: "announcement",
			Title:      "Dual-format 12/12 one-gate policy enforced across Zen 1..7",
			Message:    "Core models require independent 12/12 one-gate PASS on both the canonical 16-bit BF16 master and paired quantized formats before certification.",
			Actor:      "hanzo-research", Visibility: "public", CreatedAt: "2026-12-27T18:00:00Z",
		},
		{
			ID: "upd-20261227-02", Family: "zen6", ModelSlug: "zen6-nano-9b", Kind: "blocker",
			Title:      "Qwen3.5 GDN attention mask & Gate 7/10/11 blocker logged",
			Message:    "Zen 5 Nano 9B and Zen 6 Nano 0.8B–9B remain blocked on hanzo-engine Qwen3.5 GDN/mask fix before final Gate 7/10/11 dual-format sweep.",
			Actor:      "zen-engine", Visibility: "private", CreatedAt: "2026-12-27T17:30:00Z",
		},
		{
			ID: "upd-20261227-03", Family: "zen7", ModelSlug: "zen7-mini-35b-a3b", Kind: "status",
			Title:      "Ternary PTQ1_0 & Ternary->2-bit MLX QAT recovery active",
			Message:    "Zen 6 Mini (2B–27B) and Zen 7 Mini 35B-A3B require BF16-teacher STE/KL QAT recovery to eliminate post-quantization logit drift on Gate 11.",
			Actor:      "zen-quant", Visibility: "private", CreatedAt: "2026-12-27T16:45:00Z",
		},
		{
			ID: "upd-20261227-04", Family: "agents-domain", ModelSlug: "zen-scribe", Kind: "status",
			Title:      "Specialist taxonomy reconciled; Zen Scribe moved to hold",
			Message:    "Reclassified Zen Scribe to hold under Agents & Domain Presets; zero fractional generations or Flash SKUs.",
			Actor:      "hanzo-research", Visibility: "private", CreatedAt: "2026-12-27T16:00:00Z",
		},
		{
			ID: "upd-20261227-05", Family: "zen8", ModelSlug: "zen8-adaptive-moe", Kind: "milestone",
			Title:      "Private HIP-0311 continual learning qualification track initialized",
			Message:    "Internal Zen 8 Adaptive MoE qualification (Zen8Loop + HMEM + PLE + TTT) tracked privately under sealed holdout rules.",
			Actor:      "hanzo-research", Visibility: "private", CreatedAt: "2026-12-27T15:30:00Z",
		},
	}
}
