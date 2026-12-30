package zoo

// families_catalog.go — Canonical Global AI Species & Generation Registry.
//
// Covers all 10 top-level AI species (zen, kai, enso, sekai, jin, satori, zoo,
// search, guard, agents) including every core Zen generation (Zen 1 through
// Zen 8, with Zen 8 strictly private/redacted on public reads).
//
// Canonical rules strictly enforced here:
//   - Zero upstream foundation names (enforced by privacy.go redaction regex)
//   - Zero private cluster hostnames (enforced by privacy.go redaction regex)
//   - Zero 2-bit ternary pretenders (true ternary is PTQ1_0 GGUF 1.75 bpw ONLY)
//   - Zero street addresses or ZIP codes (Hanzo AI, Inc. · San Francisco, CA)

// Canonical species identifiers (top-level families on /v1/zoo/families).
const (
	SpeciesZen    = "zen"
	SpeciesKai    = "kai"
	SpeciesEnso   = "enso"
	SpeciesSekai  = "sekai"
	SpeciesJin    = "jin"
	SpeciesSatori = "satori"
	SpeciesZoo    = "zoo"
	SpeciesSearch = "search"
	SpeciesGuard  = "guard"
	SpeciesAgents = "agents"
)

// FormatVariant describes one published or staged weight format / artifact for a generation.
type FormatVariant struct {
	Name        string `json:"name"`
	Format      string `json:"format"`
	Precision   string `json:"precision,omitempty"`
	Size        string `json:"size,omitempty"`
	HFRepo      string `json:"hf_repo,omitempty"`
	HFURL       string `json:"hf_url,omitempty"`
	SHA256Ready bool   `json:"sha256_ready"`
	Status      string `json:"status"`
	Notes       string `json:"notes,omitempty"`
}

// GateStatus tracks dual-format 12/12 hanzo-gate certification progress.
type GateStatus struct {
	Program          string   `json:"program"`
	GateTotal        int      `json:"gate_total"`
	BF16GatesPassed  int      `json:"bf16_gates_passed"`
	QuantGatesPassed int      `json:"quant_gates_passed"`
	Certified        bool     `json:"certified"`
	ReceiptRefs      []string `json:"receipt_refs"`
}

// GenerationRecord is the canonical view of one generation or specialist model line
// inside a top-level AI species.
type GenerationRecord struct {
	ID              string            `json:"id"`
	Family          string            `json:"family"`
	Species         string            `json:"species"`
	ModelFamilyName string            `json:"model_family_name"`
	Name            string            `json:"name"`
	Title           string            `json:"title"`
	Order           int               `json:"order"`
	Stage           string            `json:"stage"`
	Visibility      string            `json:"visibility"`
	Architecture    string            `json:"architecture"`
	ParamsSummary   string            `json:"params_summary"`
	ContextLength   int               `json:"context_length,omitempty"`
	License         string            `json:"license"`
	Owner           string            `json:"owner"`
	Workstream      string            `json:"workstream"`
	Summary         string            `json:"summary"`
	DocsMarkdown    string            `json:"docs_markdown"`
	HFOrg           string            `json:"hf_org,omitempty"`
	HFURL           string            `json:"hf_url,omitempty"`
	SHA256Verified  bool              `json:"sha256_verified"`
	Formats         []FormatVariant   `json:"formats"`
	ModelIDs        []string          `json:"model_ids"`
	Gate            GateStatus        `json:"gate"`
	Blockers        []string          `json:"blockers"`
	NextMilestone   string            `json:"next_milestone,omitempty"`
	Lease           *GenerationLease  `json:"lease,omitempty"`
	Leases          []GenerationLease `json:"leases,omitempty"`
	UpdatedAt       string            `json:"updated_at,omitempty"`
	UpdatedBy       string            `json:"updated_by,omitempty"`
}

// FamilyCatalogEntry defines one of the 10 top-level canonical AI species.
type FamilyCatalogEntry struct {
	ID           string             `json:"id"`
	Species      string             `json:"species"`
	Name         string             `json:"name"`
	Tagline      string             `json:"tagline"`
	Category     string             `json:"category"`
	Order        int                `json:"order"`
	Visibility   string             `json:"visibility"`
	Description  string             `json:"description"`
	Organization string             `json:"organization"`
	HomepageURL  string             `json:"homepage_url,omitempty"`
	Generations  []GenerationRecord `json:"generations"`
}

func hfURL(repo string) string {
	if repo == "" {
		return ""
	}
	return "https://huggingface.co/" + repo
}

// canonicalSpeciesCatalog returns a fresh deep-safe slice of all 10 top-level
// canonical AI species and their generations.
func canonicalSpeciesCatalog() []FamilyCatalogEntry {
	return []FamilyCatalogEntry{
		zenSpecies(),
		kaiSpecies(),
		ensoSpecies(),
		sekaiSpecies(),
		jinSpecies(),
		satoriSpecies(),
		zooSpecies(),
		searchSpecies(),
		guardSpecies(),
		agentsSpecies(),
	}
}

func zenSpecies() FamilyCatalogEntry {
	return FamilyCatalogEntry{
		ID:           SpeciesZen,
		Species:      SpeciesZen,
		Name:         "Zen",
		Tagline:      "Core Frontier Language & Multimodal Intelligence (Zen 1 – Zen 8)",
		Category:     "core_intelligence",
		Order:        1,
		Visibility:   "public",
		Description:  "Hanzo AI's flagship open-weight intelligence lineage spanning dense, sparse MoE, true ternary PTQ1_0 (1.75 bpw), and adaptive continual-learning generations.",
		Organization: "Hanzo AI, Inc. · San Francisco, CA",
		HomepageURL:  "https://huggingface.co/zenlm",
		Generations: []GenerationRecord{
			{
				ID:              "zen1",
				Family:          SpeciesZen,
				Species:         SpeciesZen,
				ModelFamilyName: FamilyZen1,
				Name:            "Zen 1",
				Title:           "Zen 1 7B Dense",
				Order:           1,
				Stage:           "public",
				Visibility:      "public",
				Architecture:    "Dense Transformer (7B)",
				ParamsSummary:   "7B dense",
				ContextLength:   32768,
				License:         "Apache-2.0",
				Owner:           "zen-release",
				Workstream:      "Core Lineage Maintenance",
				Summary:         "First-generation Zen 7B dense open-weight model on BF16 master and Apple Silicon MLX 4-bit serving formats; certification status is driven live from cryptographically verified SHA-bound hanzo-gate receipts.",
				DocsMarkdown:    "### Zen 1 (7B Dense)\nFoundational Zen lineage release targeting BF16 master and MLX 4-bit serving weights. Certification status is driven live from cryptographically verified SHA-bound 12/12 `hanzo-gate` receipts and published SHA256SUMS.",
				HFOrg:           "zenlm",
				HFURL:           hfURL("zenlm/zen1"),
				SHA256Verified:  false,
				ModelIDs:        []string{"zen1-7b"},
				Formats: []FormatVariant{
					{Name: "BF16 Master", Format: "BF16", Precision: "bf16", Size: "14.2 GB", HFRepo: "zenlm/zen1", HFURL: hfURL("zenlm/zen1"), SHA256Ready: false, Status: "public"},
					{Name: "MLX 4-bit", Format: "MLX 4-bit", Precision: "4-bit", Size: "4.1 GB", HFRepo: "zenlm/zen1", HFURL: hfURL("zenlm/zen1"), SHA256Ready: false, Status: "public"},
				},
				Gate:          GateStatus{Program: "hanzo-gate-dual-12", GateTotal: 12, BF16GatesPassed: 0, QuantGatesPassed: 0, Certified: false, ReceiptRefs: []string{}},
				Blockers:      []string{},
				NextMilestone: "Maintained LTS archive",
			},
			{
				ID:              "zen2",
				Family:          SpeciesZen,
				Species:         SpeciesZen,
				ModelFamilyName: FamilyZen2,
				Name:            "Zen 2",
				Title:           "Zen 2 7B Dense",
				Order:           2,
				Stage:           "public",
				Visibility:      "public",
				Architecture:    "Dense Transformer (7B)",
				ParamsSummary:   "7B dense",
				ContextLength:   65536,
				License:         "Apache-2.0",
				Owner:           "zen-release",
				Workstream:      "Core Lineage Maintenance",
				Summary:         "Second-generation Zen 7B dense model with expanded context window across BF16 master and MLX 4-bit formats; certification status is driven live from cryptographically verified SHA-bound hanzo-gate receipts.",
				DocsMarkdown:    "### Zen 2 (7B Dense)\nExpanded context and instruction-following upgrade over Zen 1 across BF16 master and MLX 4-bit serving formats. Certification status is driven live from cryptographically verified SHA-bound 12/12 `hanzo-gate` receipts.",
				HFOrg:           "zenlm",
				HFURL:           hfURL("zenlm/zen2"),
				SHA256Verified:  false,
				ModelIDs:        []string{"zen2-7b"},
				Formats: []FormatVariant{
					{Name: "BF16 Master", Format: "BF16", Precision: "bf16", Size: "14.4 GB", HFRepo: "zenlm/zen2", HFURL: hfURL("zenlm/zen2"), SHA256Ready: false, Status: "public"},
					{Name: "MLX 4-bit", Format: "MLX 4-bit", Precision: "4-bit", Size: "4.2 GB", HFRepo: "zenlm/zen2", HFURL: hfURL("zenlm/zen2"), SHA256Ready: false, Status: "public"},
				},
				Gate:          GateStatus{Program: "hanzo-gate-dual-12", GateTotal: 12, BF16GatesPassed: 0, QuantGatesPassed: 0, Certified: false, ReceiptRefs: []string{}},
				Blockers:      []string{},
				NextMilestone: "Maintained LTS archive",
			},
			{
				ID:              "zen3",
				Family:          SpeciesZen,
				Species:         SpeciesZen,
				ModelFamilyName: FamilyZen3,
				Name:            "Zen 3",
				Title:           "Zen 3 8B Dense",
				Order:           3,
				Stage:           "public",
				Visibility:      "public",
				Architecture:    "Dense Transformer (8B)",
				ParamsSummary:   "8B dense",
				ContextLength:   131072,
				License:         "Apache-2.0",
				Owner:           "zen-release",
				Workstream:      "Core Lineage Maintenance",
				Summary:         "Third-generation Zen 8B dense model with 128K context and tool-use alignment across BF16 master and MLX 4-bit formats; certification status is driven live from cryptographically verified SHA-bound hanzo-gate receipts.",
				DocsMarkdown:    "### Zen 3 (8B Dense)\n128K-context dense reasoning and tool-use release targeting BF16 master and MLX 4-bit serving formats. Certification status is driven live from cryptographically verified SHA-bound 12/12 `hanzo-gate` receipts.",
				HFOrg:           "zenlm",
				HFURL:           hfURL("zenlm/zen3"),
				SHA256Verified:  false,
				ModelIDs:        []string{"zen3-8b"},
				Formats: []FormatVariant{
					{Name: "BF16 Master", Format: "BF16", Precision: "bf16", Size: "16.1 GB", HFRepo: "zenlm/zen3", HFURL: hfURL("zenlm/zen3"), SHA256Ready: false, Status: "public"},
					{Name: "MLX 4-bit", Format: "MLX 4-bit", Precision: "4-bit", Size: "4.6 GB", HFRepo: "zenlm/zen3", HFURL: hfURL("zenlm/zen3"), SHA256Ready: false, Status: "public"},
				},
				Gate:          GateStatus{Program: "hanzo-gate-dual-12", GateTotal: 12, BF16GatesPassed: 0, QuantGatesPassed: 0, Certified: false, ReceiptRefs: []string{}},
				Blockers:      []string{},
				NextMilestone: "Maintained LTS archive",
			},
			{
				ID:              "zen4",
				Family:          SpeciesZen,
				Species:         SpeciesZen,
				ModelFamilyName: FamilyZen4,
				Name:            "Zen 4",
				Title:           "Zen 4 80B-A3B MoE",
				Order:           4,
				Stage:           "public",
				Visibility:      "public",
				Architecture:    "Sparse Mixture-of-Experts (80B total / 3B active)",
				ParamsSummary:   "80B total · 3B active",
				ContextLength:   262144,
				License:         "Apache-2.0",
				Owner:           "zen-release",
				Workstream:      "MoE Generation Archive",
				Summary:         "Fourth-generation sparse MoE (80B total, 3B active) across BF16, MLX 4-bit, and AFQ-8 formats; certification status is driven live from cryptographically verified SHA-bound hanzo-gate receipts.",
				DocsMarkdown:    "### Zen 4 (80B-A3B MoE)\nFirst sparse MoE flagship in the Zen lineage. Delivers 80B capacity at 3B active inference cost with full BF16, MLX 4-bit, and AFQ-8 formats.",
				HFOrg:           "zenlm",
				HFURL:           hfURL("zenlm/zen4"),
				SHA256Verified:  false,
				ModelIDs:        []string{"zen4-80b-a3b"},
				Formats: []FormatVariant{
					{Name: "BF16 Master", Format: "BF16", Precision: "bf16", Size: "160 GB", HFRepo: "zenlm/zen4", HFURL: hfURL("zenlm/zen4"), SHA256Ready: false, Status: "public"},
					{Name: "MLX 4-bit / AFQ-8", Format: "MLX 4-bit", Precision: "4-bit / afq-8", Size: "45.0 GB", HFRepo: "zenlm/zen4", HFURL: hfURL("zenlm/zen4"), SHA256Ready: false, Status: "public"},
				},
				Gate:          GateStatus{Program: "hanzo-gate-dual-12", GateTotal: 12, BF16GatesPassed: 0, QuantGatesPassed: 0, Certified: false, ReceiptRefs: []string{}},
				Blockers:      []string{},
				NextMilestone: "Maintained LTS archive",
			},
			{
				ID:              "zen5",
				Family:          SpeciesZen,
				Species:         SpeciesZen,
				ModelFamilyName: FamilyZen5,
				Name:            "Zen 5",
				Title:           "Zen 5 Nano 9B & 35B-A3B MoE",
				Order:           5,
				Stage:           "public",
				Visibility:      "public",
				Architecture:    "Dense 9B Nano + Sparse MoE 35B-A3B",
				ParamsSummary:   "9B Nano · 35B-A3B MoE",
				ContextLength:   262144,
				License:         "Apache-2.0",
				Owner:           "zen-release",
				Workstream:      "Production Serving Fleet",
				Summary:         "Fifth-generation dual-tier release combining Zen 5 Nano 9B (`zenlm/zen5`) and Zen 5 35B-A3B MoE (`zenlm/zen5-gguf`).",
				DocsMarkdown:    "### Zen 5 (Nano 9B & 35B-A3B MoE)\nProduction workhorse generation spanning edge-friendly 9B dense and high-throughput 35B-A3B MoE weights in BF16, MLX 4-bit, and GGUF.",
				HFOrg:           "zenlm",
				HFURL:           hfURL("zenlm/zen5"),
				SHA256Verified:  false,
				ModelIDs:        []string{"zen5-nano-9b", "zen5-35b-a3b"},
				Formats: []FormatVariant{
					{Name: "Zen 5 Nano 9B", Format: "BF16 / MLX 4-bit", Precision: "bf16 / 4-bit", Size: "18.0 GB / 5.4 GB", HFRepo: "zenlm/zen5", HFURL: hfURL("zenlm/zen5"), SHA256Ready: false, Status: "public"},
					{Name: "Zen 5 35B-A3B GGUF", Format: "GGUF", Precision: "Q4_K_M / Q8_0", Size: "21.4 GB", HFRepo: "zenlm/zen5-gguf", HFURL: hfURL("zenlm/zen5-gguf"), SHA256Ready: false, Status: "public"},
				},
				Gate:          GateStatus{Program: "hanzo-gate-dual-12", GateTotal: 12, BF16GatesPassed: 0, QuantGatesPassed: 0, Certified: false, ReceiptRefs: []string{}},
				Blockers:      []string{},
				NextMilestone: "Transition active workloads to Zen 6 / Zen 7",
			},
			{
				ID:              "zen6",
				Family:          SpeciesZen,
				Species:         SpeciesZen,
				ModelFamilyName: FamilyZen6,
				Name:            "Zen 6",
				Title:           "Zen 6 Nano (0.8B–9B), Mini True Ternary & 27B Flagship",
				Order:           6,
				Stage:           "public",
				Visibility:      "public",
				Architecture:    "Dense Scaling Ladder (0.8B, 2B, 4B, 9B, 27B) + True Ternary PTQ1_0",
				ParamsSummary:   "0.8B · 2B · 4B · 9B · 27B",
				ContextLength:   262144,
				License:         "Apache-2.0",
				Owner:           "zen-core",
				Workstream:      "BF16 Master + True Ternary PTQ1_0 QAT",
				Summary:         "Full dense ladder from 0.8B edge Nano to 27B flagship quantized fresh from canonical BF16 masters into NVFP4, MLX 4-bit, GGUF, and QAT-recovered true ternary PTQ1_0 GGUF (1.75 bpw).",
				DocsMarkdown:    "### Zen 6 Ladder\n- **Nano Tier**: `0.8B`, `2B`, `4B`, `9B` BF16 masters quantized to MLX 4-bit and GGUF (`Q4_K_M`/`Q8_0`).\n- **Mini True Ternary**: `PTQ1_0` GGUF (`{-1, 0, +1} * d`, GGML type 143, `1.75 bpw`) recovered via BF16-teacher KL/STE QAT.\n- **Flagship 27B**: BF16, Blackwell NVFP4, MLX 4-bit (`zenlm/zen6-mlx`), and GGUF (`zenlm/zen6-gguf`).",
				HFOrg:           "zenlm",
				HFURL:           hfURL("zenlm/zen6"),
				SHA256Verified:  false,
				ModelIDs:        []string{"zen6-0.8b", "zen6-2b", "zen6-4b", "zen6-9b", "zen6-mini-ptq1_0", "zen6-27b"},
				Formats: []FormatVariant{
					{Name: "Zen 6 BF16 Master", Format: "BF16", Precision: "bf16", Size: "1.6–54 GB", HFRepo: "zenlm/zen6", HFURL: hfURL("zenlm/zen6"), SHA256Ready: false, Status: "public"},
					{Name: "Zen 6 MLX 4-bit", Format: "MLX 4-bit", Precision: "4-bit", Size: "0.5–15.4 GB", HFRepo: "zenlm/zen6-mlx", HFURL: hfURL("zenlm/zen6-mlx"), SHA256Ready: false, Status: "public"},
					{Name: "Zen 6 GGUF", Format: "GGUF", Precision: "Q4_K_M / Q8_0", Size: "0.6–16.8 GB", HFRepo: "zenlm/zen6-gguf", HFURL: hfURL("zenlm/zen6-gguf"), SHA256Ready: false, Status: "public"},
					{Name: "Zen 6 Mini True Ternary", Format: "PTQ1_0 GGUF", Precision: "1.75 bpw ternary", Size: "0.2–2.1 GB", HFRepo: "zenlm/zen6-gguf", HFURL: hfURL("zenlm/zen6-gguf"), SHA256Ready: false, Status: "qat", Notes: "BF16-teacher KL/STE QAT recovery required before promotion"},
				},
				Gate:          GateStatus{Program: "hanzo-gate-dual-12", GateTotal: 12, BF16GatesPassed: 0, QuantGatesPassed: 0, Certified: false, ReceiptRefs: []string{}},
				Blockers:      []string{},
				NextMilestone: "Finalize PTQ1_0 QAT recovery receipts across 0.8B–9B ladder",
			},
			{
				ID:              "zen7",
				Family:          SpeciesZen,
				Species:         SpeciesZen,
				ModelFamilyName: FamilyZen7,
				Name:            "Zen 7",
				Title:           "Zen 7 35B-A3B Flagship, Coder, Cyber & Mini True Ternary",
				Order:           7,
				Stage:           "gating",
				Visibility:      "public",
				Architecture:    "Sparse MoE + Vision + Layer-2 Auxiliary PLE (Shared Routed Experts L16..39)",
				ParamsSummary:   "56.82B total = 36.32B core MoE+vision + 20.50B auxiliary PLE (3B active)",
				ContextLength:   1000000,
				License:         "Apache-2.0",
				Owner:           "zen-flagship",
				Workstream:      "Zen 7 Canonical BF16 → Fresh Quantize-Down + 12/12 Gate",
				Summary:         "Flagship 35B-A3B multimodal MoE with shared backbone inheritance across Base, Coder, Cyber, Loop LoRA adapters, and True Ternary PTQ1_0 Mini (10.35 GB core + 11.52 GB host-RAM PLE).",
				DocsMarkdown:    "### Zen 7 Flagship (`35B-A3B`)\n- **Parameter Breakdown**: `56.82B` total = `36.32B` core MoE + vision + `20.50B` auxiliary Per-Layer Embeddings (`ple_layer_ids=[2]`).\n- **Shared Backbone Inheritance**: Verified gains trained into canonical 16-bit BF16 shared routed experts (`L16..39`, 91% of params) automatically propagate to Base, Coder, Cyber, and Mini with `0 GiB` duplicate expert RAM.\n- **Formats**: Freshly quantized from canonical BF16 into NVFP4, Apple Silicon MLX 4-bit, GGUF (`Q4_K_M`/`Q8_0`), and True Ternary `PTQ1_0` GGUF (`1.75 bpw`, GGML type `143`, `10.35 GB` core + `11.52 GB` host-RAM `PLE-Q4_0.gguf`, `0 GiB` GPU VRAM for PLE).\n- **Specialists**: Zen 7 Coder, Zen 7 Cyber, and Loop LoRA adapters.",
				HFOrg:           "zenlm",
				HFURL:           hfURL("zenlm/zen7-35b-a3b"),
				SHA256Verified:  false,
				ModelIDs:        []string{"zen7-35b-a3b", "zen7-mini-35b-a3b", "zen7-coder", "zen7-cyber"},
				Formats: []FormatVariant{
					{Name: "Zen 7 BF16 Master", Format: "BF16", Precision: "bf16", Size: "113.6 GB", HFRepo: "zenlm/zen7-35b-a3b", HFURL: hfURL("zenlm/zen7-35b-a3b"), SHA256Ready: false, Status: "staged"},
					{Name: "Zen 7 NVFP4", Format: "NVFP4", Precision: "fp4", Size: "22.4 GB", HFRepo: "zenlm/zen7-35b-a3b-nvfp4", HFURL: hfURL("zenlm/zen7-35b-a3b-nvfp4"), SHA256Ready: false, Status: "gating"},
					{Name: "Zen 7 MLX 4-bit", Format: "MLX 4-bit", Precision: "4-bit", Size: "23.1 GB", HFRepo: "zenlm/zen7-35b-a3b-mlx-4bit", HFURL: hfURL("zenlm/zen7-35b-a3b-mlx-4bit"), SHA256Ready: false, Status: "gating"},
					{Name: "Zen 7 GGUF", Format: "GGUF", Precision: "Q4_K_M / Q8_0", Size: "22.8 GB", HFRepo: "zenlm/zen7-35b-a3b-GGUF", HFURL: hfURL("zenlm/zen7-35b-a3b-GGUF"), SHA256Ready: false, Status: "gating"},
					{Name: "Zen 7 Mini True Ternary", Format: "PTQ1_0 GGUF", Precision: "1.75 bpw ternary + host-RAM PLE-Q4_0", Size: "10.35 GB core + 11.52 GB host-RAM PLE", HFRepo: "zenlm/zen7-mini-35b-a3b-GGUF", HFURL: hfURL("zenlm/zen7-mini-35b-a3b-GGUF"), SHA256Ready: false, Status: "qat", Notes: "True ternary PTQ1_0 (GGML type 143) with 0 GiB GPU VRAM PLE offload"},
					{Name: "Zen 7 Coder & Cyber", Format: "BF16 / NVFP4 / MLX 4-bit", Precision: "bf16 / fp4 / 4-bit", Size: "Per-SKU L24..35 dense + shared experts", HFRepo: "zenlm/zen7-35b-a3b-coder", HFURL: hfURL("zenlm/zen7-35b-a3b-coder"), SHA256Ready: false, Status: "gating", Notes: "Includes Loop LoRA adapters"},
				},
				Gate:          GateStatus{Program: "hanzo-gate-dual-12", GateTotal: 12, BF16GatesPassed: 0, QuantGatesPassed: 0, Certified: false, ReceiptRefs: []string{}},
				Blockers:      []string{"Complete Stage-1 TableFree KL QAT before shipping ple_layer_ids=[] variant", "Complete dual-format quant 12/12 receipts for Coder/Cyber"},
				NextMilestone: "12/12 dual-format hanzo-gate certification across Base, Coder, Cyber & Mini PTQ1_0",
			},
			{
				ID:              "zen8",
				Family:          SpeciesZen,
				Species:         SpeciesZen,
				ModelFamilyName: FamilyZen8,
				Name:            "Zen 8",
				Title:           "Zen 8 Genesis (Public Apache-2.0) & Adaptive MoE Research Track",
				Order:           8,
				Stage:           "private",
				Visibility:      "private",
				Architecture:    "Adaptive MoE + NVMe-mmap ML-DSA-65 .plebank + HMEM + 1-bit BitDelta + Satori TTT",
				ParamsSummary:   "Zen 8 Genesis public (106 GiB BF16 · 29 GiB MLX 4-bit) · Adaptive MoE R&D private",
				ContextLength:   2000000,
				License:         "Apache-2.0 (Zen 8 Genesis public weights); internal R&D private",
				Owner:           "hanzo-frontier-research",
				Workstream:      "HIP-0311 Adaptive Track (Weight-Only vs Adaptive Zen 8)",
				Summary:         "Zen 8 Genesis open weights are publicly released under Apache-2.0 on Hugging Face (zenlm/zen8 106 GiB BF16, zenlm/zen8-mlx-4bit 29 GiB MLX 4-bit); internal adaptive continual-learning R&D (HMEM, NVMe-mmap ML-DSA-65 .plebank, 1-bit BitDelta, Satori TTT) and internal evals remain private.",
				DocsMarkdown:    "### Zen 8 Genesis (Public Apache-2.0) & Internal Adaptive R&D Track\n- **Public Open Weights (Apache-2.0)**: `zenlm/zen8` (106 GiB BF16) and `zenlm/zen8-mlx-4bit` (29 GiB MLX 4-bit) on Hugging Face.\n- **Private Internal R&D Track**: Strictly gated internal research under HIP-0311 separating `weight_only` (`HMEM=OFF, PLE=OFF, TTT=OFF`) from `adaptive_zen8` (`HMEM=ON + PLE=ON + TTT=ON`). Internal evals, holdouts, and unreleased checkpoints remain private.",
				HFOrg:           "zenlm",
				HFURL:           hfURL("zenlm/zen8"),
				SHA256Verified:  false,
				ModelIDs:        []string{"zen8-adaptive", "zen8-adaptive-moe"},
				Formats: []FormatVariant{
					{Name: "Zen 8 Genesis BF16", Format: "BF16", Precision: "bf16", Size: "106 GiB", HFRepo: "zenlm/zen8", HFURL: hfURL("zenlm/zen8"), SHA256Ready: false, Status: "public"},
					{Name: "Zen 8 Genesis MLX 4-bit", Format: "MLX 4-bit", Precision: "4-bit", Size: "29 GiB", HFRepo: "zenlm/zen8-mlx-4bit", HFURL: hfURL("zenlm/zen8-mlx-4bit"), SHA256Ready: false, Status: "public"},
					{Name: "Adaptive .plebank + BitDelta (Internal R&D)", Format: ".plebank + BitDelta", Precision: "ML-DSA-65 signed + 1-bit delta", Size: "0.0 GiB VRAM NVMe-mmap (Private R&D)", SHA256Ready: false, Status: "research"},
				},
				Gate:          GateStatus{Program: "hanzo-gate-dual-12", GateTotal: 12, BF16GatesPassed: 0, QuantGatesPassed: 0, Certified: false, ReceiptRefs: []string{}},
				Blockers:      []string{"Sealed holdout qualification under HIP-0311"},
				NextMilestone: "Paired weight_only vs adaptive_zen8 preregistered evaluation",
			},
		},
	}
}

func kaiSpecies() FamilyCatalogEntry {
	return FamilyCatalogEntry{
		ID:           SpeciesKai,
		Species:      SpeciesKai,
		Name:         "Kai",
		Tagline:      "Typed Decision Programs & Calibrated Probabilistic Reasoning",
		Category:     "decision_intelligence",
		Order:        2,
		Visibility:   "public",
		Description:  "Typed decision program encoders and deep probabilistic reasoning engines exposed on POST /v1/decisions with 7 language SDKs and 18 production recipes.",
		Organization: "Hanzo AI, Inc. · San Francisco, CA",
		HomepageURL:  "https://api.hanzo.ai",
		Generations: []GenerationRecord{
			{
				ID:              "kai-1",
				Family:          SpeciesKai,
				Species:         SpeciesKai,
				ModelFamilyName: FamilyKai,
				Name:            "Kai-1",
				Title:           "Kai-1 Typed Decision Program",
				Order:           1,
				Stage:           "public",
				Visibility:      "public",
				Architecture:    "Typed Decision Encoder (ModernBERT-large / mmBERT-base)",
				ParamsSummary:   "395M encoder",
				ContextLength:   8192,
				License:         "Apache-2.0",
				Owner:           "kai-team",
				Workstream:      "POST /v1/decisions Production API",
				Summary:         "Live calibrated yes/no, choice, and rubric scoring over explicit evidence via POST /v1/decisions with Python, TypeScript, Go, Rust, Java, Kotlin, and PHP SDKs plus 18 recipes.",
				DocsMarkdown:    "### Kai-1 (`hanzoai/kai-1`)\nCalibrated typed decision program model served live on `api.hanzo.ai` (`POST /v1/decisions`). Wire-compatible with OpenRouter Decisions API and backed by 7 official SDKs and 18 production recipes.",
				HFOrg:           "hanzoai",
				HFURL:           hfURL("hanzoai/kai-1"),
				SHA256Verified:  false,
				ModelIDs:        []string{"kai-1", "hanzoai/kai-1"},
				Formats: []FormatVariant{
					{Name: "Kai-1 Safetensors", Format: "BF16 / FP16", Precision: "bf16", Size: "0.8 GB", HFRepo: "hanzoai/kai-1", HFURL: hfURL("hanzoai/kai-1"), SHA256Ready: false, Status: "public"},
				},
				Gate:          GateStatus{Program: "hanzo-gate-dual-12", GateTotal: 12, BF16GatesPassed: 0, QuantGatesPassed: 0, Certified: false, ReceiptRefs: []string{}},
				Blockers:      []string{},
				NextMilestone: "Expand calibrated decision benchmarks across 18 recipes",
			},
			{
				ID:              "kai-1-multilingual",
				Family:          SpeciesKai,
				Species:         SpeciesKai,
				ModelFamilyName: FamilyKai,
				Name:            "Kai-1 Multilingual",
				Title:           "Kai-1 Multilingual Decision Encoder",
				Order:           2,
				Stage:           "public",
				Visibility:      "public",
				Architecture:    "Multilingual Typed Decision Encoder (mmBERT-base)",
				ParamsSummary:   "307M encoder",
				ContextLength:   8192,
				License:         "Apache-2.0",
				Owner:           "kai-team",
				Workstream:      "Global Compliance & Classification",
				Summary:         "Cross-lingual calibrated decision model supporting 100+ languages over explicit structured evidence.",
				DocsMarkdown:    "### Kai-1 Multilingual\nMultilingual decision encoder for global moderation, KYC/compliance triage, and cross-lingual rubric evaluation.",
				HFOrg:           "hanzoai",
				HFURL:           hfURL("hanzoai/kai-1-multilingual"),
				SHA256Verified:  false,
				ModelIDs:        []string{"kai-1-multilingual"},
				Formats: []FormatVariant{
					{Name: "Kai-1 Multilingual", Format: "BF16", Precision: "bf16", Size: "0.6 GB", HFRepo: "hanzoai/kai-1-multilingual", HFURL: hfURL("hanzoai/kai-1-multilingual"), SHA256Ready: false, Status: "public"},
				},
				Gate:          GateStatus{Program: "hanzo-gate-dual-12", GateTotal: 12, BF16GatesPassed: 0, QuantGatesPassed: 0, Certified: false, ReceiptRefs: []string{}},
				Blockers:      []string{},
				NextMilestone: "Continuous ECE calibration monitoring",
			},
			{
				ID:              "kai-1-agent",
				Family:          SpeciesKai,
				Species:         SpeciesKai,
				ModelFamilyName: FamilyKai,
				Name:            "Kai-1 Agent",
				Title:           "Kai-1 Agent Action & Tool Decision Engine",
				Order:           3,
				Stage:           "public",
				Visibility:      "public",
				Architecture:    "Agentic Policy Decision Encoder",
				ParamsSummary:   "395M encoder",
				ContextLength:   8192,
				License:         "Apache-2.0",
				Owner:           "kai-team",
				Workstream:      "Agent Verification & Guarded Execution",
				Summary:         "Sub-10ms calibrated verification gate for autonomous tool selection, human-in-the-loop escalation, and policy adherence.",
				DocsMarkdown:    "### Kai-1 Agent\nTrained on verified tool-call trajectories to calibrate action risk and escalation probabilities in autonomous workflows.",
				HFOrg:           "hanzoai",
				HFURL:           hfURL("hanzoai/kai-1-agent"),
				SHA256Verified:  false,
				ModelIDs:        []string{"kai-1-agent"},
				Formats: []FormatVariant{
					{Name: "Kai-1 Agent", Format: "BF16", Precision: "bf16", Size: "0.8 GB", HFRepo: "hanzoai/kai-1-agent", HFURL: hfURL("hanzoai/kai-1-agent"), SHA256Ready: false, Status: "public"},
				},
				Gate:          GateStatus{Program: "hanzo-gate-dual-12", GateTotal: 12, BF16GatesPassed: 0, QuantGatesPassed: 0, Certified: false, ReceiptRefs: []string{}},
				Blockers:      []string{},
				NextMilestone: "Integrate native MCP approval scoring",
			},
			{
				ID:              "jev",
				Family:          SpeciesKai,
				Species:         SpeciesKai,
				ModelFamilyName: FamilyKai,
				Name:            "Jev 1.13",
				Title:           "Jev Deep Probabilistic Reasoning (`typesafe/jev-1.13`)",
				Order:           4,
				Stage:           "public",
				Visibility:      "public",
				Architecture:    "Deep Probabilistic Decision Program",
				ParamsSummary:   "Probabilistic reasoning engine",
				ContextLength:   32768,
				License:         "Commercial / API",
				Owner:           "kai-team",
				Workstream:      "High-Stakes Probabilistic Decisions",
				Summary:         "Deep probabilistic reasoning partner model supported natively alongside Kai-1 on POST /v1/decisions and all 18 recipes.",
				DocsMarkdown:    "### Jev (`typesafe/jev-1.13`)\nDeep probabilistic reasoning engine selectable via `KAI_MODEL` across all 18 cookbook recipes and `POST /v1/decisions`.",
				SHA256Verified:  false,
				ModelIDs:        []string{"typesafe/jev-1.13", "jev-1.13"},
				Formats: []FormatVariant{
					{Name: "API Endpoint", Format: "Cloud API", Precision: "native", Size: "Managed", SHA256Ready: false, Status: "public"},
				},
				Gate:          GateStatus{Program: "hanzo-gate-dual-12", GateTotal: 12, BF16GatesPassed: 0, QuantGatesPassed: 0, Certified: false, ReceiptRefs: []string{}},
				Blockers:      []string{},
				NextMilestone: "Maintained live on api.hanzo.ai",
			},
		},
	}
}

func ensoSpecies() FamilyCatalogEntry {
	return FamilyCatalogEntry{
		ID:           SpeciesEnso,
		Species:      SpeciesEnso,
		Name:         "Enso",
		Tagline:      "Intelligent Model Router, Policy Control Plane & Disaggregated Orchestration",
		Category:     "routing_orchestration",
		Order:        3,
		Visibility:   "public",
		Description:  "Capability, cost, latency, and trust-aware model routing and failover orchestration across Zen, Kai, Jin, and partner frontier models.",
		Organization: "Hanzo AI, Inc. · San Francisco, CA",
		HomepageURL:  "https://api.hanzo.ai",
		Generations: []GenerationRecord{
			{
				ID:              "enso-router",
				Family:          SpeciesEnso,
				Species:         SpeciesEnso,
				ModelFamilyName: FamilyEnso,
				Name:            "Enso Router",
				Title:           "Enso Adaptive Multi-Tier Router",
				Order:           1,
				Stage:           "public",
				Visibility:      "public",
				Architecture:    "Adaptive Capability/Cost/Latency/Trust Router",
				ParamsSummary:   "Multi-tier routing engine",
				ContextLength:   1000000,
				License:         "Apache-2.0",
				Owner:           "enso-platform",
				Workstream:      "Disaggregated Routing & Failover",
				Summary:         "Dynamically routes inference traffic across local Zen weights, cloud clusters, and specialist models with deterministic SLA failover.",
				DocsMarkdown:    "### Enso Router\nRoutes requests by task complexity, latency budget, cost ceiling, and data residency policy with live health scoring.",
				SHA256Verified:  false,
				ModelIDs:        []string{"enso-router", "enso-flash"},
				Formats: []FormatVariant{
					{Name: "Native Rust Control Plane", Format: "Rust Binary", Precision: "native", Size: "Embedded", SHA256Ready: false, Status: "public"},
				},
				Gate:          GateStatus{Program: "hanzo-gate-dual-12", GateTotal: 12, BF16GatesPassed: 0, QuantGatesPassed: 0, Certified: false, ReceiptRefs: []string{}},
				Blockers:      []string{},
				NextMilestone: "Adaptive Zen 7/Mini ternary tier autoscaling",
			},
			{
				ID:              "enso-policy",
				Family:          SpeciesEnso,
				Species:         SpeciesEnso,
				ModelFamilyName: FamilyEnso,
				Name:            "Enso Policy",
				Title:           "Enso Policy Control Plane",
				Order:           2,
				Stage:           "public",
				Visibility:      "public",
				Architecture:    "Declarative Routing & Budget Policy Engine",
				ParamsSummary:   "Policy compiler",
				License:         "Apache-2.0",
				Owner:           "enso-platform",
				Workstream:      "Enterprise Governance & Compliance",
				Summary:         "Enforces per-organization model allowlists, spend ceilings, PII residency, and fallback policies at the API gateway.",
				DocsMarkdown:    "### Enso Policy\nZero-latency policy enforcement for multi-tenant model routing, compliance boundaries, and automatic failover rules.",
				SHA256Verified:  false,
				ModelIDs:        []string{"enso-policy"},
				Formats: []FormatVariant{
					{Name: "Policy Engine", Format: "Rust / ZAP", Precision: "native", Size: "Embedded", SHA256Ready: false, Status: "public"},
				},
				Gate:          GateStatus{Program: "hanzo-gate-dual-12", GateTotal: 12, BF16GatesPassed: 0, QuantGatesPassed: 0, Certified: false, ReceiptRefs: []string{}},
				Blockers:      []string{},
				NextMilestone: "Zero-trust attestable routing receipts",
			},
			{
				ID:              "zen-router-0.6b",
				Family:          SpeciesEnso,
				Species:         SpeciesEnso,
				ModelFamilyName: FamilyEnso,
				Name:            "Zen Router 0.6B",
				Title:           "Zen Router 0.6B Intent & Difficulty Classifier",
				Order:           3,
				Stage:           "public",
				Visibility:      "public",
				Architecture:    "Ultra-Light Dense Transformer (0.6B)",
				ParamsSummary:   "0.6B dense",
				ContextLength:   32768,
				License:         "Apache-2.0",
				Owner:           "enso-platform",
				Workstream:      "Sub-5ms Preflight Routing",
				Summary:         "Lightweight 0.6B neural router predicting task difficulty, modality requirements, and optimal target model in single-digit milliseconds.",
				DocsMarkdown:    "### Zen Router 0.6B\nDedicated 0.6B preflight classifier powering Enso Router's automatic difficulty and modality routing.",
				HFOrg:           "zenlm",
				HFURL:           hfURL("zenlm/zen-router-0.6b"),
				SHA256Verified:  false,
				ModelIDs:        []string{"zen-router-0.6b"},
				Formats: []FormatVariant{
					{Name: "BF16 Master", Format: "BF16", Precision: "bf16", Size: "1.2 GB", HFRepo: "zenlm/zen-router-0.6b", HFURL: hfURL("zenlm/zen-router-0.6b"), SHA256Ready: false, Status: "public"},
					{Name: "GGUF Q8_0", Format: "GGUF", Precision: "Q8_0", Size: "0.65 GB", HFRepo: "zenlm/zen-router-0.6b", HFURL: hfURL("zenlm/zen-router-0.6b"), SHA256Ready: false, Status: "public"},
				},
				Gate:          GateStatus{Program: "hanzo-gate-dual-12", GateTotal: 12, BF16GatesPassed: 0, QuantGatesPassed: 0, Certified: false, ReceiptRefs: []string{}},
				Blockers:      []string{},
				NextMilestone: "Add PTQ1_0 edge router build",
			},
		},
	}
}

func sekaiSpecies() FamilyCatalogEntry {
	return FamilyCatalogEntry{
		ID:           SpeciesSekai,
		Species:      SpeciesSekai,
		Name:         "Sekai",
		Tagline:      "Interactive World Models, Spatial 3D & Video Simulation",
		Category:     "world_and_video",
		Order:        4,
		Visibility:   "public",
		Description:  "Interactive 3D environments, spatial asset synthesis, image-to-video generation, and controllable cinematic direction.",
		Organization: "Hanzo AI, Inc. · San Francisco, CA",
		HomepageURL:  "https://huggingface.co/zenlm",
		Generations: []GenerationRecord{
			{
				ID:              "sekai-world",
				Family:          SpeciesSekai,
				Species:         SpeciesSekai,
				ModelFamilyName: FamilySekai,
				Name:            "Sekai / Zen World",
				Title:           "Sekai Interactive World Model (`zen-world`)",
				Order:           1,
				Stage:           "staged",
				Visibility:      "public",
				Architecture:    "Interactive Action-Conditioned World Simulator",
				ParamsSummary:   "Interactive world model",
				License:         "Apache-2.0 / Research",
				Owner:           "sekai-lab",
				Workstream:      "Real-Time Interactive World Simulation",
				Summary:         "Action-conditioned interactive world simulation for navigable 3D spaces, physics consistency, and embodied agent environments.",
				DocsMarkdown:    "### Sekai / Zen World\nReal-time navigable world simulator supporting camera/action control and persistent scene state.",
				HFOrg:           "zenlm",
				HFURL:           hfURL("zenlm/zen-world"),
				SHA256Verified:  false,
				ModelIDs:        []string{"sekai-world", "zen-world"},
				Formats: []FormatVariant{
					{Name: "Sekai World Checkpoint", Format: "BF16", Precision: "bf16", Size: "Staged", HFRepo: "zenlm/zen-world", HFURL: hfURL("zenlm/zen-world"), SHA256Ready: false, Status: "staged"},
				},
				Gate:          GateStatus{Program: "hanzo-gate-dual-12", GateTotal: 12, BF16GatesPassed: 0, QuantGatesPassed: 0, Certified: false, ReceiptRefs: []string{}},
				Blockers:      []string{"Complete temporal coherence benchmark suite"},
				NextMilestone: "24fps interactive WebRTC world preview",
			},
			{
				ID:              "zen-3d",
				Family:          SpeciesSekai,
				Species:         SpeciesSekai,
				ModelFamilyName: FamilySekai,
				Name:            "Zen 3D",
				Title:           "Zen 3D Spatial & Mesh Synthesis",
				Order:           2,
				Stage:           "public",
				Visibility:      "public",
				Architecture:    "Multi-View Diffusion + PBR Mesh Reconstruction",
				ParamsSummary:   "3D asset generator",
				License:         "Apache-2.0",
				Owner:           "sekai-lab",
				Workstream:      "3D Asset & Gaussian Splat Generation",
				Summary:         "Generates watertight PBR 3D meshes and Gaussian splats from text prompts or single reference images.",
				DocsMarkdown:    "### Zen 3D\nText-to-3D and image-to-3D generation outputting GLB/USDZ meshes with physically based materials.",
				HFOrg:           "zenlm",
				HFURL:           hfURL("zenlm/zen-3d"),
				SHA256Verified:  false,
				ModelIDs:        []string{"zen-3d"},
				Formats: []FormatVariant{
					{Name: "Zen 3D BF16", Format: "BF16", Precision: "bf16", Size: "8.4 GB", HFRepo: "zenlm/zen-3d", HFURL: hfURL("zenlm/zen-3d"), SHA256Ready: false, Status: "public"},
				},
				Gate:          GateStatus{Program: "hanzo-gate-dual-12", GateTotal: 12, BF16GatesPassed: 0, QuantGatesPassed: 0, Certified: false, ReceiptRefs: []string{}},
				Blockers:      []string{},
				NextMilestone: "Direct scene composition inside Sekai World",
			},
			{
				ID:              "zen-video-i2v",
				Family:          SpeciesSekai,
				Species:         SpeciesSekai,
				ModelFamilyName: FamilySekai,
				Name:            "Zen Video I2V",
				Title:           "Zen Video Image-to-Video Generator",
				Order:           3,
				Stage:           "public",
				Visibility:      "public",
				Architecture:    "DiT Spatio-Temporal Flow Matching",
				ParamsSummary:   "14B DiT video",
				License:         "Apache-2.0",
				Owner:           "sekai-lab",
				Workstream:      "Generative Video & Motion",
				Summary:         "High-fidelity image-to-video and keyframe transition synthesis with synchronized motion control.",
				DocsMarkdown:    "### Zen Video I2V\nDiT flow-matching video model supporting first-frame, first+last frame, and motion-guided video generation.",
				HFOrg:           "zenlm",
				HFURL:           hfURL("zenlm/zen-video-i2v"),
				SHA256Verified:  false,
				ModelIDs:        []string{"zen-video-i2v"},
				Formats: []FormatVariant{
					{Name: "Zen Video I2V BF16", Format: "BF16", Precision: "bf16", Size: "28.0 GB", HFRepo: "zenlm/zen-video-i2v", HFURL: hfURL("zenlm/zen-video-i2v"), SHA256Ready: false, Status: "public"},
				},
				Gate:          GateStatus{Program: "hanzo-gate-dual-12", GateTotal: 12, BF16GatesPassed: 0, QuantGatesPassed: 0, Certified: false, ReceiptRefs: []string{}},
				Blockers:      []string{},
				NextMilestone: "NVFP4 real-time video distillation",
			},
			{
				ID:              "zen-director",
				Family:          SpeciesSekai,
				Species:         SpeciesSekai,
				ModelFamilyName: FamilySekai,
				Name:            "Zen Director",
				Title:           "Zen Director Multi-Shot Scene Orchestrator",
				Order:           4,
				Stage:           "public",
				Visibility:      "public",
				Architecture:    "Camera & Storyboard Control Model",
				ParamsSummary:   "Director control plane",
				License:         "Apache-2.0",
				Owner:           "sekai-lab",
				Workstream:      "Studio Creative Pipeline",
				Summary:         "Plans multi-shot camera trajectories, character continuity, and lighting cues across Zen Video I2V and Sekai scenes.",
				DocsMarkdown:    "### Zen Director\nMulti-shot storyboard and camera choreography engine integrating with Hanzo Studio video pipelines.",
				HFOrg:           "zenlm",
				HFURL:           hfURL("zenlm/zen-director"),
				SHA256Verified:  false,
				ModelIDs:        []string{"zen-director"},
				Formats: []FormatVariant{
					{Name: "Zen Director", Format: "BF16", Precision: "bf16", Size: "6.2 GB", HFRepo: "zenlm/zen-director", HFURL: hfURL("zenlm/zen-director"), SHA256Ready: false, Status: "public"},
				},
				Gate:          GateStatus{Program: "hanzo-gate-dual-12", GateTotal: 12, BF16GatesPassed: 0, QuantGatesPassed: 0, Certified: false, ReceiptRefs: []string{}},
				Blockers:      []string{},
				NextMilestone: "Synchronized audio-visual multi-shot timelines",
			},
		},
	}
}
