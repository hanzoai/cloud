package zoo

// lineage.go — Model Lineage & Open Evolution Taxonomy projection.
//
// Composes a cycle-safe specimen & family DAG strictly from CatalogModelEntry,
// ResearchData (runs, studies, benchmarks, artifacts, experiments), and a small
// canonical public registry for Zoo Labs / Zen open-weight root architectures.
// Zero duplicated storage, zero fabricated counts or SHA-256 digests, and
// fail-closed public redaction.

import (
	"encoding/json"
	"math"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

const (
	luxChainID         int64 = 96369
	zooVoteURL               = "https://zoo.vote"
	hanzoVoteURL             = "https://hanzo.vote"
	luxVoteURL               = "https://lux.vote"
	zooDAOSafe               = "0x477e95EED743D6f48d72887dFe23c3d1ba70925a"
	zooNetworkParamsV1       = "0xec54363b76a045b1B4ADeec852351372B5FbBf77"
	luxDAOSafe               = "0x52a11c180d1FC59003F12768e51591F0a5f15CC7"
	luxNetworkParamsV1       = "0x9E93B320372c61b15B2c62051dd210b306E22149"
)

func liveGovernanceLinks() GovernanceLinks {
	return GovernanceLinks{
		ZIPsURL:    zipsGovernanceURL,
		NetworkURL: zooNetworkURL,
		KeyZIPs:    []string{"ZIP-0410", "ZIP-0423"},
		VoteURLs: &ZooVoteURLs{
			Zoo:   zooVoteURL,
			Hanzo: hanzoVoteURL,
			Lux:   luxVoteURL,
		},
		ZooDAO:            zooDAOContract(),
		HanzoGovernor:     hanzoGovernorContract(),
		LuxDAO:            luxDAOContract(),
		FamiliesEndpoint:  "/v1/zoo/families",
		SpecimensEndpoint: "/v1/zoo/specimens/{id}",
	}
}

func zooDAOContract() *ZooGovernanceContract {
	return &ZooGovernanceContract{
		ChainID:       zooChainID,
		DAOSafe:       zooDAOSafe,
		NetworkParams: zooNetworkParamsV1,
		VoteURL:       zooVoteURL,
		ProposalsURL:  zooVoteURL + "/proposals",
	}
}

func hanzoGovernorContract() *ZooGovernanceContract {
	return &ZooGovernanceContract{
		ChainID:      hanzoChainID,
		VoteURL:      hanzoVoteURL,
		ProposalsURL: hanzoVoteURL + "/proposals",
	}
}

func luxDAOContract() *ZooGovernanceContract {
	return &ZooGovernanceContract{
		ChainID:       luxChainID,
		DAOSafe:       luxDAOSafe,
		NetworkParams: luxNetworkParamsV1,
		VoteURL:       luxVoteURL,
		ProposalsURL:  luxVoteURL + "/proposals",
	}
}

func speciesIDForFamily(family string) string {
	switch family {
	case FamilyZen1, FamilyZen2, FamilyZen3, FamilyZen4, FamilyZen5, FamilyZen6, FamilyZen7, FamilyZen8:
		return SpeciesZen
	case FamilyKai:
		return SpeciesKai
	case FamilyEnso:
		return SpeciesEnso
	case FamilySekai:
		return SpeciesSekai
	case FamilyJin:
		return SpeciesJin
	case FamilySatori:
		return SpeciesSatori
	case FamilyZoo:
		return SpeciesZoo
	case FamilySearch:
		return SpeciesSearch
	case FamilyGuard:
		return SpeciesGuard
	case FamilyAgents:
		return SpeciesAgents
	default:
		return "frontier-baselines"
	}
}

func familyIDForName(family string) string {
	switch family {
	case FamilyZen8:
		return "zen-8"
	case FamilyZen7:
		return "zen-7"
	case FamilyZen6:
		return "zen-6"
	case FamilyZen5:
		return "zen-5"
	case FamilyZen4:
		return "zen-4"
	case FamilyZen3:
		return "zen-3"
	case FamilyZen2:
		return "zen-2"
	case FamilyZen1:
		return "zen-1"
	case FamilyKai:
		return SpeciesKai
	case FamilyEnso:
		return SpeciesEnso
	case FamilySekai:
		return SpeciesSekai
	case FamilyJin:
		return SpeciesJin
	case FamilySatori:
		return SpeciesSatori
	case FamilyZoo:
		return SpeciesZoo
	case FamilySearch:
		return SpeciesSearch
	case FamilyGuard:
		return SpeciesGuard
	case FamilyAgents:
		return SpeciesAgents
	default:
		return "frontier-baselines"
	}
}

func rootArchitectureForSpecies(speciesID string) string {
	switch speciesID {
	case SpeciesZen:
		return "Open-Weight Frontier Sparse MoE / Transformer (Zen 1–7)"
	case SpeciesKai:
		return "Typed Decision Program / Probabilistic Encoder"
	case SpeciesEnso:
		return "Adaptive Multi-Tier Router & Policy Plane"
	case SpeciesSekai:
		return "Interactive World / 3D / Video Model"
	case SpeciesJin:
		return "Unified Multimodal Transformer (Vision / Audio)"
	case SpeciesSatori:
		return "Latent-TTT / Continual Adaptation & HMEM"
	case SpeciesZoo:
		return "Open Network Collaborative & Federated Models (ZIP-0410 / ZIP-0423)"
	case SpeciesSearch:
		return "Dense & Multimodal Retrieval / Cross-Encoder"
	case SpeciesGuard:
		return "Safety, Alignment & Streaming Guardrail"
	case SpeciesAgents:
		return "Autonomous Tool-Use / Domain Specialist"
	default:
		return "External Reference Baseline Models"
	}
}

func defaultLicenseForSpecies(speciesID string) string {
	switch speciesID {
	case SpeciesSatori, SpeciesKai, SpeciesEnso, SpeciesSekai, SpeciesJin:
		return "Hanzo Open Research"
	case SpeciesZen, SpeciesZoo, SpeciesSearch, SpeciesGuard, SpeciesAgents:
		return "Apache-2.0"
	default:
		return "Third-Party / Proprietary Reference"
	}
}

func isOpenWeightSpecies(speciesID string) bool {
	return speciesID != "frontier-baselines" && speciesID != ""
}

func governanceForSpecies(speciesID string) ZooFamilyGovernance {
	switch speciesID {
	case SpeciesSatori, SpeciesKai, SpeciesEnso, SpeciesSekai, SpeciesJin:
		return ZooFamilyGovernance{
			VoteURL:           hanzoVoteURL,
			ChainID:           hanzoChainID,
			ProposalsEndpoint: hanzoVoteURL + "/proposals",
			Specs:             []string{"HIP-1482", "HIP-1504", "ZIP-0410"},
			ZooDAO:            zooDAOContract(),
			HanzoGovernor:     hanzoGovernorContract(),
		}
	default: // Zen, Zoo, Search, Guard, Agents, Frontier Baselines
		return ZooFamilyGovernance{
			DAOSafe:           zooDAOSafe,
			NetworkParams:     zooNetworkParamsV1,
			VoteURL:           zooVoteURL,
			ChainID:           zooChainID,
			ProposalsEndpoint: zooVoteURL + "/proposals",
			Specs:             []string{"ZIP-0410", "ZIP-0423", "HIP-1504"},
			ZooDAO:            zooDAOContract(),
			HanzoGovernor:     hanzoGovernorContract(),
		}
	}
}

func specimenGovernanceFor(family, poaiAnchor string) ZooSpecimenGovernance {
	fg := governanceForSpecies(speciesIDForFamily(family))
	return ZooSpecimenGovernance{
		DAOSafe:           fg.DAOSafe,
		NetworkParams:     fg.NetworkParams,
		VoteURL:           fg.VoteURL,
		ChainID:           fg.ChainID,
		ProposalsEndpoint: fg.ProposalsEndpoint,
		PoAIAnchor:        poaiAnchor,
		ZooDAO:            fg.ZooDAO,
		HanzoGovernor:     fg.HanzoGovernor,
	}
}

// canonicalRootSeed defines a verified public open-weight root specimen so
// /v1/zoo/families and /v1/zoo/specimens/{id} work cleanly out of the box
// without fabricating benchmark scores, fake revenue, or fake SHA-256 digests.
type canonicalRootSeed struct {
	ID                   string
	Name                 string
	Family               string
	Architecture         string
	Status               string
	License              string
	ParameterCount       *int64
	ActiveParameterCount *int64
	ParameterLabel       string
	Weights              ZooSpecimenWeights
	DatasetTags          []string
	Parents              []ZooSpecimenParent
}

func int64Ptr(v int64) *int64 { return &v }

var canonicalPublicRootSeeds = []canonicalRootSeed{
	{
		ID:                   "zen7-35b-a3b",
		Name:                 "Zen 7 35B-A3B",
		Family:               FamilyZen7,
		Architecture:         "Sparse MoE Transformer (35B total / 3B active)",
		Status:               "active",
		License:              "Apache-2.0",
		ParameterCount:       int64Ptr(35_000_000_000),
		ActiveParameterCount: int64Ptr(3_000_000_000),
		ParameterLabel:       "35B-A3B",
		Weights: ZooSpecimenWeights{
			Format:    "safetensors",
			Precision: "bf16",
			URI:       "https://huggingface.co/zenlm/zen7-35b-a3b",
		},
		DatasetTags: []string{"open-weights", "zen7-open-pretrain"},
		Parents: []ZooSpecimenParent{
			{ParentID: "corpus:zen7-open-pretrain", Kind: ParentKindPretrainingCorpus, Relation: RelationPretrain},
		},
	},
	{
		ID:           "zen6-base",
		Name:         "Zen 6 Base",
		Family:       FamilyZen6,
		Architecture: "Open-Weight Frontier Transformer / MoE",
		Status:       "active",
		License:      "Apache-2.0",
		Weights: ZooSpecimenWeights{
			Format: "safetensors",
			URI:    "https://huggingface.co/zenlm",
		},
		DatasetTags: []string{"open-weights", "zen6-open-pretrain"},
		Parents: []ZooSpecimenParent{
			{ParentID: "corpus:zen6-open-pretrain", Kind: ParentKindPretrainingCorpus, Relation: RelationPretrain},
		},
	},
	{
		ID:           "satori-base",
		Name:         "Satori Latent-TTT",
		Family:       FamilySatori,
		Architecture: "Latent-TTT / Continual Adaptation & HMEM",
		Status:       "active",
		License:      "Hanzo Open Research",
		DatasetTags:  []string{"continual-adaptation", "latent-ttt"},
		Parents: []ZooSpecimenParent{
			{ParentID: "corpus:satori-continual-corpus", Kind: ParentKindPretrainingCorpus, Relation: RelationPretrain},
		},
	},
	{
		ID:           "jin-base",
		Name:         "Jin Multimodal",
		Family:       FamilyJin,
		Architecture: "Unified Multimodal Transformer (Vision / Audio)",
		Status:       "active",
		License:      "Hanzo Open Research",
		DatasetTags:  []string{"multimodal-open-corpus"},
		Parents: []ZooSpecimenParent{
			{ParentID: "corpus:jin-multimodal-corpus", Kind: ParentKindPretrainingCorpus, Relation: RelationPretrain},
		},
	},
	{
		ID:           "kai-2",
		Name:         "Kai 2",
		Family:       FamilyKai,
		Architecture: "Typed Decision Program / Probabilistic Encoder",
		Status:       "active",
		License:      "Hanzo Open Research",
		DatasetTags:  []string{"decision-routing-corpus"},
		Parents: []ZooSpecimenParent{
			{ParentID: "corpus:kai-decision-corpus", Kind: ParentKindPretrainingCorpus, Relation: RelationPretrain},
		},
	},
	{
		ID:           "enso-base",
		Name:         "Enso Adaptive Router",
		Family:       FamilyEnso,
		Architecture: "Adaptive Multi-Tier Router & Policy Plane",
		Status:       "active",
		License:      "Hanzo Open Research",
		DatasetTags:  []string{"adaptive-routing-traces"},
		Parents: []ZooSpecimenParent{
			{ParentID: "corpus:enso-routing-corpus", Kind: ParentKindPretrainingCorpus, Relation: RelationPretrain},
		},
	},
	{
		ID:           "sekai-base",
		Name:         "Sekai World Model",
		Family:       FamilySekai,
		Architecture: "Interactive World / 3D / Video Model",
		Status:       "active",
		License:      "Hanzo Open Research",
		DatasetTags:  []string{"world-simulation-corpus"},
		Parents: []ZooSpecimenParent{
			{ParentID: "corpus:sekai-world-corpus", Kind: ParentKindPretrainingCorpus, Relation: RelationPretrain},
		},
	},
	{
		ID:           "zoo-commons-base",
		Name:         "Zoo Open Commons Base",
		Family:       FamilyZoo,
		Architecture: "Open Network Collaborative / DeSci Model",
		Status:       "active",
		License:      "Apache-2.0",
		DatasetTags:  []string{"open-commons", "zip-0410-dso"},
		Parents: []ZooSpecimenParent{
			{ParentID: "corpus:zoo-open-commons", Kind: ParentKindPretrainingCorpus, Relation: RelationPretrain},
		},
	},
}

// ── Parameter Parsing (strictly evidenced, never fabricated) ─────────────────

var (
	moeParamPattern   = regexp.MustCompile(`(?i)(?:^|[-_/])(\d+(?:\.\d+)?)([bm])-a(\d+(?:\.\d+)?)([bm])(?:$|[-_/])`)
	denseParamPattern = regexp.MustCompile(`(?i)(?:^|[-_/])(\d+(?:\.\d+)?)([bm])(?:$|[-_/])`)
)

func parseParameterEvidence(text string) (total *int64, active *int64, label string) {
	if m := moeParamPattern.FindStringSubmatch(text); len(m) == 5 {
		tVal, ok1 := scaleParamCount(m[1], m[2])
		aVal, ok2 := scaleParamCount(m[3], m[4])
		if ok1 && ok2 {
			lbl := strings.ToUpper(m[1]+m[2]) + "-A" + strings.ToUpper(m[3]+m[4])
			return int64Ptr(tVal), int64Ptr(aVal), lbl
		}
	}
	if m := denseParamPattern.FindStringSubmatch(text); len(m) == 3 {
		tVal, ok := scaleParamCount(m[1], m[2])
		if ok {
			lbl := strings.ToUpper(m[1] + m[2])
			return int64Ptr(tVal), nil, lbl
		}
	}
	return nil, nil, ""
}

func scaleParamCount(numStr, unit string) (int64, bool) {
	f, err := strconv.ParseFloat(numStr, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
		return 0, false
	}
	switch strings.ToLower(unit) {
	case "b":
		return int64(math.Round(f * 1_000_000_000)), true
	case "m":
		return int64(math.Round(f * 1_000_000)), true
	default:
		return 0, false
	}
}

// ── Relation Classification & Validation ─────────────────────────────────────

func isValidDescendantRelationFilter(rel string) bool {
	switch rel {
	case RelationFinetune, RelationAdapter, RelationMerge, RelationQuantized, RelationFederatedDelta:
		return true
	default:
		return false
	}
}

func normalizeDerivationRelation(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case RelationFinetune, "sft", "ft", "rl", "rlhf", "dpo", "grpo", "distill", "instruct":
		return RelationFinetune
	case RelationAdapter, "lora", "qlora", "dora", "peft":
		return RelationAdapter
	case RelationMerge, "merged", "ties", "dare", "slerp":
		return RelationMerge
	case RelationQuantized, "quant", "quantize", "gguf", "awq", "gptq", "fp8", "fp4", "int4", "int8":
		return RelationQuantized
	case RelationFederatedDelta, "federated-delta", "federated", "dso", "posi":
		return RelationFederatedDelta
	case RelationPretrain, "pretraining":
		return RelationPretrain
	case RelationRoot, "base":
		return RelationRoot
	default:
		return ""
	}
}

func inferRelationFromSuffix(suffix string) string {
	low := strings.ToLower(strings.TrimSpace(suffix))
	if low == "" {
		return ""
	}
	switch {
	case containsAny(low, "lora", "qlora", "dora", "adapter", "peft"):
		return RelationAdapter
	case containsAny(low, "q4", "q5", "q6", "q8", "int4", "int8", "fp8", "fp4", "awq", "gptq", "gguf", "4bit", "8bit", "quant"):
		return RelationQuantized
	case containsAny(low, "merge", "merged", "ties", "dare", "slerp", "franken"):
		return RelationMerge
	case containsAny(low, "sft", "ft", "finetune", "instruct", "chat", "coder", "code", "math", "reasoning", "rlhf", "grpo", "dpo", "rl", "distill"):
		return RelationFinetune
	default:
		return ""
	}
}

func inferFormatAndPrecisionFromID(id string) (format, precision string) {
	low := strings.ToLower(id)
	switch {
	case strings.Contains(low, "gguf"):
		format = "gguf"
	case strings.Contains(low, "mlx"):
		format = "mlx"
	case containsAny(low, "lora", "qlora", "adapter"):
		format = "lora-safetensors"
	case strings.Contains(low, "awq"):
		format = "awq"
	case strings.Contains(low, "gptq"):
		format = "gptq"
	}
	switch {
	case containsAny(low, "q4_k_m", "q4km", "-q4", "_q4", "4bit", "int4", "fp4"):
		precision = "int4"
	case containsAny(low, "q8", "8bit", "int8"):
		precision = "int8"
	case strings.Contains(low, "fp8"):
		precision = "fp8"
	case strings.Contains(low, "fp16"):
		precision = "fp16"
	case strings.Contains(low, "bf16"):
		precision = "bf16"
	}
	return format, precision
}

func isOpenPermissiveLicense(lic string) bool {
	low := strings.ToLower(strings.TrimSpace(lic))
	if low == "" {
		return false
	}
	return containsAny(low, "apache", "mit", "bsd", "cc-by", "hanzo open research", "open weights", "open-weight")
}

func isHexDigest(s string) bool {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(strings.ToLower(s), "sha256:") {
		return true
	}
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return true
}

func isSafePublicURI(raw string) bool {
	u := strings.TrimSpace(raw)
	if u == "" {
		return false
	}
	low := strings.ToLower(u)
	if !(strings.HasPrefix(low, "https://") || strings.HasPrefix(low, "http://") ||
		strings.HasPrefix(low, "hf://") || strings.HasPrefix(low, "oci://") ||
		strings.HasPrefix(low, "s3://") || strings.HasPrefix(low, "ipfs://")) {
		return false
	}
	return sanitizePublicText(u) == u
}

func isPrivateRestrictedSpecimenID(id string) bool {
	low := strings.ToLower(strings.TrimSpace(id))
	return isRedactedBaseModel(low)
}

// ── Specimen Graph Construction ──────────────────────────────────────────────

type specimenNode struct {
	out           ZooSpecimenOut
	tags          map[string]bool
	parentSet     map[string]ZooSpecimenParent // key: parent_id|kind|relation
	explicitRel   string
	poaiAnchor    string
	decontamFlag  bool
	decontamClean bool
	isCanonical   bool
}

type specimenGraph struct {
	nodes    map[string]*specimenNode // canonical ID -> node
	datasets map[string]ZooDataset    // dataset ID -> dataset
	children map[string][]ZooLineageEdge
	public   bool
}

func buildSpecimenGraph(catalog []CatalogModelEntry, research ResearchData, publicOnly bool) *specimenGraph {
	return buildSpecimenGraphScoped(catalog, research, publicOnly, publicOnly)
}

func buildSpecimenGraphScoped(catalog []CatalogModelEntry, research ResearchData, publicOnly, hidePrivateResearch bool) *specimenGraph {
	hidePriv := publicOnly || hidePrivateResearch
	g := &specimenGraph{
		nodes:    map[string]*specimenNode{},
		datasets: map[string]ZooDataset{},
		children: map[string][]ZooLineageEdge{},
		public:   publicOnly,
	}

	vis := visibilityLabel(!publicOnly)

	for _, ds := range buildZooDatasets(research) {
		g.datasets[ds.ID] = ds
	}

	ensure := func(id string) *specimenNode {
		key := strings.TrimSpace(id)
		if key == "" {
			return nil
		}
		if hidePriv && isPrivateRestrictedSpecimenID(key) {
			return nil
		}
		if n, ok := g.nodes[key]; ok {
			return n
		}
		fam := classifyModelFamily(key, "", "")
		pTotal, pActive, pLabel := parseParameterEvidence(key)
		fmtHint, precHint := inferFormatAndPrecisionFromID(key)
		n := &specimenNode{
			out: ZooSpecimenOut{
				ID:                   key,
				Name:                 key,
				Family:               fam,
				FamilyID:             familyIDForName(fam),
				Architecture:         inferModelArchitecture(key, fam),
				Status:               "observed",
				License:              inferModelLicense(fam, key),
				ParameterCount:       pTotal,
				ActiveParameterCount: pActive,
				ParameterLabel:       pLabel,
				Weights: ZooSpecimenWeights{
					Format:    fmtHint,
					Precision: precHint,
				},
				DatasetTags:        []string{},
				Parents:            []ZooSpecimenParent{},
				DerivationRelation: RelationRoot,
				Benchmarks:         map[string]BenchmarkScore{},
				RecentRuns:         []RunRef{},
				Visibility:         vis,
			},
			tags:      map[string]bool{},
			parentSet: map[string]ZooSpecimenParent{},
		}
		g.nodes[key] = n
		return n
	}

	addParent := func(n *specimenNode, parentID, kind, rel string) {
		parentID = strings.TrimSpace(parentID)
		if n == nil || parentID == "" {
			return
		}
		if hidePriv && isPrivateRestrictedSpecimenID(parentID) {
			return
		}
		if kind == "" {
			switch rel {
			case RelationMerge:
				kind = ParentKindMergedParent
			case RelationPretrain:
				kind = ParentKindPretrainingCorpus
			default:
				kind = ParentKindBaseModel
			}
		}
		if rel == "" {
			switch kind {
			case ParentKindMergedParent:
				rel = RelationMerge
			case ParentKindPretrainingCorpus:
				rel = RelationPretrain
			default:
				rel = RelationFinetune
			}
		}
		k := parentID + "|" + kind + "|" + rel
		n.parentSet[k] = ZooSpecimenParent{
			ParentID: parentID,
			Kind:     kind,
			Relation: rel,
		}
	}

	// 1. Seed canonical public open-weight root families.
	for _, seed := range canonicalPublicRootSeeds {
		n := ensure(seed.ID)
		if n == nil {
			continue
		}
		n.isCanonical = true
		n.out.Name = seed.Name
		n.out.Family = seed.Family
		n.out.FamilyID = familyIDForName(seed.Family)
		n.out.Architecture = seed.Architecture
		n.out.Status = seed.Status
		n.out.License = seed.License
		if seed.ParameterCount != nil {
			n.out.ParameterCount = int64Ptr(*seed.ParameterCount)
		}
		if seed.ActiveParameterCount != nil {
			n.out.ActiveParameterCount = int64Ptr(*seed.ActiveParameterCount)
		}
		if seed.ParameterLabel != "" {
			n.out.ParameterLabel = seed.ParameterLabel
		}
		mergeWeights(&n.out.Weights, seed.Weights, publicOnly)
		for _, tag := range seed.DatasetTags {
			n.tags[tag] = true
		}
		for _, p := range seed.Parents {
			addParent(n, p.ParentID, p.Kind, p.Relation)
		}
	}

	// 2. Merge live ZooModels (catalog + visible research runs + benchmarks + shared memory banks).
	models := buildZooModelsScoped(catalog, research, nil, publicOnly, hidePriv)
	for _, m := range models {
		n := ensure(m.ID)
		if n == nil {
			continue
		}
		if m.Name != "" && (!n.isCanonical || m.Name != m.ID) {
			n.out.Name = m.Name
		}
		n.out.Family = m.Family
		n.out.FamilyID = familyIDForName(m.Family)
		if m.Architecture != "" {
			n.out.Architecture = m.Architecture
		}
		if m.Status != "" {
			n.out.Status = m.Status
		}
		if m.License != "" && n.out.License == "" {
			n.out.License = m.License
		}
		if len(m.Benchmarks) > 0 {
			n.out.Benchmarks = m.Benchmarks
		}
		if len(m.RecentRuns) > 0 {
			n.out.RecentRuns = m.RecentRuns
		}
		if len(m.SharedMemoryBanks) > 0 {
			n.out.SharedMemoryBanks = m.SharedMemoryBanks
		}
	}

	// 3. Enrich specimens from ResearchData.Runs (dataset tags, decontamination, candidate lineage).
	runToSystem := map[string]string{}
	for _, r := range research.Runs {
		sys := strings.TrimSpace(r.System)
		if sys == "" {
			continue
		}
		if publicOnly && isPrivateRestrictedSpecimenID(sys) {
			continue
		}
		runToSystem[r.ID] = sys
		n := ensure(sys)
		if n == nil {
			continue
		}
		if r.Benchmark != "" && !(publicOnly && isRedactedBaseModel(r.Benchmark)) {
			n.tags[r.Benchmark] = true
			if ds, ok := g.datasets[r.Benchmark]; ok {
				for _, dt := range ds.Tags {
					if !strings.HasPrefix(dt, "metric:") && !(publicOnly && isRedactedBaseModel(dt)) {
						n.tags[dt] = true
					}
				}
			}
		}
		if r.HoldoutInfluencedSelection || strings.EqualFold(r.DiscoveryKind, "contamination_finding") || strings.EqualFold(r.DiscoveryKind, "leaked_holdout") {
			n.decontamFlag = true
		} else if r.ProvenanceClean != nil && *r.ProvenanceClean {
			n.decontamClean = true
		}
		if cand := strings.TrimSpace(r.Candidate); cand != "" && !strings.EqualFold(cand, sys) && !isHexDigest(cand) {
			if !(publicOnly && isPrivateRestrictedSpecimenID(cand)) {
				rel := inferRelationFromSuffix(sys + " " + r.ID + " " + r.Study)
				if rel == "" {
					rel = RelationFinetune
				}
				kind := ParentKindBaseModel
				if rel == RelationMerge {
					kind = ParentKindMergedParent
				}
				addParent(n, cand, kind, rel)
			}
		}
	}

	// 4. Enrich specimens from ResearchData.Experiments (explicit lineage metadata,
	//    merged parents, pretraining corpora, weights, exact parameter counts, license).
	for _, e := range research.Experiments {
		subj := strings.TrimSpace(e.Subject)
		if subj == "" {
			continue
		}
		if publicOnly && (isPrivateRestrictedSpecimenID(subj) || isRedactedBaseModel(e.ID) || isRedactedBaseModel(e.Task)) {
			continue
		}
		n := ensure(subj)
		if n == nil {
			continue
		}
		if e.Status != "" && n.out.Status == "observed" {
			n.out.Status = e.Status
		}
		for _, tag := range e.Tags {
			t := strings.TrimSpace(tag)
			if t == "" || (publicOnly && isRedactedBaseModel(t)) {
				continue
			}
			if publicOnly {
				t = sanitizePublicText(t)
			}
			if t != "" {
				n.tags[t] = true
			}
		}
		if len(e.Meta) == 0 {
			continue
		}
		var meta map[string]any
		if err := json.Unmarshal(e.Meta, &meta); err != nil {
			continue
		}
		if v := metaString(meta, "name"); v != "" {
			if publicOnly {
				v = sanitizePublicText(v)
			}
			if v != "" && !(publicOnly && isRedactedBaseModel(v)) {
				n.out.Name = v
			}
		}
		if v := metaString(meta, "architecture"); v != "" {
			if publicOnly {
				v = sanitizePublicText(v)
			}
			if v != "" {
				n.out.Architecture = v
			}
		}
		if v := metaString(meta, "license"); v != "" {
			n.out.License = v
		}
		if v := metaString(meta, "status"); v != "" {
			n.out.Status = v
		}
		if v, ok := metaInt64(meta, "parameter_count"); ok && v > 0 {
			n.out.ParameterCount = int64Ptr(v)
		}
		if v, ok := metaInt64(meta, "active_parameter_count"); ok && v > 0 {
			n.out.ActiveParameterCount = int64Ptr(v)
		}
		if v := metaString(meta, "parameter_label"); v != "" {
			n.out.ParameterLabel = v
		}
		if v := normalizeDerivationRelation(metaString(meta, "derivation_relation", "relation")); v != "" {
			n.explicitRel = v
		}
		if v := metaString(meta, "poai_anchor"); v != "" {
			n.poaiAnchor = v
		}
		if v := strings.ToLower(metaString(meta, "decontamination_status")); v == "flagged" {
			n.decontamFlag = true
		} else if v == "verified_clean" {
			n.decontamClean = true
		}

		// Weights metadata from experiment Meta (strictly observed).
		w := ZooSpecimenWeights{
			ArtifactSHA256: metaString(meta, "artifact_sha256"),
			ContentSHA256:  metaString(meta, "content_sha256"),
			Format:         metaString(meta, "format", "weights_format"),
			Precision:      metaString(meta, "precision", "quantization"),
			URI:            metaString(meta, "uri", "weights_uri"),
		}
		if sb, ok := metaInt64(meta, "size_bytes"); ok && sb > 0 {
			w.SizeBytes = int64Ptr(sb)
		}
		if wm, ok := meta["weights"].(map[string]any); ok {
			nw := ZooSpecimenWeights{
				ArtifactSHA256: metaString(wm, "artifact_sha256"),
				ContentSHA256:  metaString(wm, "content_sha256"),
				Format:         metaString(wm, "format"),
				Precision:      metaString(wm, "precision"),
				URI:            metaString(wm, "uri"),
			}
			if sb, ok := metaInt64(wm, "size_bytes"); ok && sb > 0 {
				nw.SizeBytes = int64Ptr(sb)
			}
			mergeWeights(&w, nw, publicOnly)
		}
		mergeWeights(&n.out.Weights, w, publicOnly)

		// Single parent_id / base_model.
		if pid := metaString(meta, "parent_id", "base_model", "parent_model"); pid != "" {
			rel := n.explicitRel
			if rel == "" || rel == RelationRoot {
				rel = inferRelationFromSuffix(subj + " " + e.Kind + " " + e.Task)
			}
			if rel == "" {
				rel = RelationFinetune
			}
			kind := ParentKindBaseModel
			if rel == RelationMerge {
				kind = ParentKindMergedParent
			}
			addParent(n, pid, kind, rel)
		}

		// Explicit merged_parents list.
		for _, mp := range metaStringSlice(meta, "merged_parents") {
			addParent(n, mp, ParentKindMergedParent, RelationMerge)
			if n.explicitRel == "" {
				n.explicitRel = RelationMerge
			}
		}

		// Explicit structured parents array.
		if rawParents, ok := meta["parents"].([]any); ok {
			for _, item := range rawParents {
				switch pv := item.(type) {
				case string:
					rel := n.explicitRel
					if rel == "" || rel == RelationRoot {
						rel = RelationFinetune
					}
					addParent(n, pv, ParentKindBaseModel, rel)
				case map[string]any:
					pid := metaString(pv, "parent_id", "id")
					pKind := strings.ToLower(metaString(pv, "kind"))
					pRel := normalizeDerivationRelation(metaString(pv, "relation"))
					addParent(n, pid, pKind, pRel)
				}
			}
		}

		// Pretraining corpora & dataset tags.
		for _, corpus := range metaStringSlice(meta, "pretraining_corpora", "corpora") {
			if publicOnly && isRedactedBaseModel(corpus) {
				continue
			}
			addParent(n, corpus, ParentKindPretrainingCorpus, RelationPretrain)
			n.tags[strings.TrimPrefix(corpus, "corpus:")] = true
		}
		for _, dt := range metaStringSlice(meta, "dataset_tags", "datasets") {
			if publicOnly && isRedactedBaseModel(dt) {
				continue
			}
			if publicOnly {
				dt = sanitizePublicText(dt)
			}
			if dt != "" {
				n.tags[dt] = true
			}
		}
	}

	// 5. Enrich weights & PoAI anchors strictly from ResearchData.Artifacts.
	for _, a := range research.Artifacts {
		targetID := ""
		if a.RunID != "" {
			targetID = runToSystem[a.RunID]
		}
		if targetID == "" && a.ArtifactID != "" {
			for sid := range g.nodes {
				if strings.EqualFold(a.ArtifactID, sid) ||
					strings.EqualFold(a.ArtifactID, "weight-"+sid) ||
					strings.EqualFold(a.ArtifactID, "weights-"+sid) ||
					strings.EqualFold(a.ArtifactID, "checkpoint-"+sid) {
					targetID = sid
					break
				}
			}
		}
		if targetID == "" {
			continue
		}
		n, ok := g.nodes[targetID]
		if !ok {
			continue
		}
		low := strings.ToLower(a.Kind + " " + a.ArtifactID + " " + a.MediaType)
		if containsAny(low, "poai", "anchor", "receipt") {
			if n.poaiAnchor == "" && a.SHA256 != "" {
				n.poaiAnchor = a.SHA256
			}
		}
		if containsAny(low, "weight", "checkpoint", "model", "lora", "adapter", "merge", "quant", "gguf", "safetensors", "mlx") {
			w := ZooSpecimenWeights{
				ArtifactSHA256: a.SHA256,
				ContentSHA256:  a.ContentSHA256,
				Format:         inferArtifactFormat(a.MediaType, a.Kind, a.Ref),
			}
			if a.UncompressedSize > 0 {
				w.SizeBytes = int64Ptr(a.UncompressedSize)
			}
			if (isSafePublicURI(a.Ref) && !isRedactedBaseModel(a.Ref)) || (!publicOnly && strings.Contains(a.Ref, "://")) {
				w.URI = a.Ref
			}
			mergeWeights(&n.out.Weights, w, publicOnly)
		}
	}

	// 6. Infer unambiguous prefix-based derivation edges when a specimen has no
	//    explicit non-corpus parent (e.g. "zen7-35b-a3b-lora-math" -> "zen7-35b-a3b").
	allIDs := make([]string, 0, len(g.nodes))
	for id := range g.nodes {
		allIDs = append(allIDs, id)
	}
	sort.Strings(allIDs)

	for _, id := range allIDs {
		n := g.nodes[id]
		if hasModelParent(n.parentSet) {
			continue
		}
		lowID := strings.ToLower(id)
		bestParent := ""
		bestSuffix := ""
		for _, cand := range allIDs {
			if cand == id {
				continue
			}
			lowCand := strings.ToLower(cand)
			if len(lowCand) >= len(lowID) {
				continue
			}
			if strings.HasPrefix(lowID, lowCand+"-") || strings.HasPrefix(lowID, lowCand+"_") || strings.HasPrefix(lowID, lowCand+"/") {
				if len(cand) > len(bestParent) {
					bestParent = cand
					bestSuffix = id[len(cand)+1:]
				}
			}
		}
		if bestParent != "" {
			rel := n.explicitRel
			if rel == "" || rel == RelationRoot {
				rel = inferRelationFromSuffix(bestSuffix)
			}
			if rel != "" && rel != RelationRoot && rel != RelationPretrain {
				kind := ParentKindBaseModel
				if rel == RelationMerge {
					kind = ParentKindMergedParent
				}
				addParent(n, bestParent, kind, rel)
			}
		}
	}

	// 7. Finalize every specimen's sorted parents, dataset_tags, derivation_relation,
	//    reverse child adjacency list, lineage_policy, and governance.
	for _, id := range allIDs {
		n := g.nodes[id]
		parents := make([]ZooSpecimenParent, 0, len(n.parentSet))
		for _, p := range n.parentSet {
			parents = append(parents, p)
		}
		sort.Slice(parents, func(i, j int) bool {
			if parents[i].Kind != parents[j].Kind {
				return parents[i].Kind < parents[j].Kind
			}
			if parents[i].ParentID != parents[j].ParentID {
				return parents[i].ParentID < parents[j].ParentID
			}
			return parents[i].Relation < parents[j].Relation
		})
		n.out.Parents = parents
		n.out.DatasetTags = sortedKeys(n.tags)
		n.out.DerivationRelation = derivePrimaryRelation(n.explicitRel, parents)
		n.out.Governance = specimenGovernanceFor(n.out.Family, n.poaiAnchor)

		if publicOnly {
			n.out.Name = sanitizePublicText(n.out.Name)
			n.out.Architecture = sanitizePublicText(n.out.Architecture)
		}

		// Register reverse edges (parent -> child) for /descendants traversal.
		for _, p := range parents {
			if p.Kind == ParentKindPretrainingCorpus || p.Relation == RelationPretrain {
				continue
			}
			g.children[p.ParentID] = append(g.children[p.ParentID], ZooLineageEdge{
				From:     p.ParentID,
				To:       id,
				Relation: p.Relation,
				Kind:     p.Kind,
			})
		}
	}
	for pid := range g.children {
		sort.Slice(g.children[pid], func(i, j int) bool {
			if g.children[pid][i].To != g.children[pid][j].To {
				return g.children[pid][i].To < g.children[pid][j].To
			}
			return g.children[pid][i].Relation < g.children[pid][j].Relation
		})
	}

	// Compute transitive lineage_policy after adjacency lists are finalized.
	for _, id := range allIDs {
		n := g.nodes[id]
		n.out.LineagePolicy = g.computeLineagePolicy(id)
	}

	return g
}

func hasModelParent(parents map[string]ZooSpecimenParent) bool {
	for _, p := range parents {
		if p.Kind != ParentKindPretrainingCorpus && p.Relation != RelationPretrain {
			return true
		}
	}
	return false
}

func derivePrimaryRelation(explicit string, parents []ZooSpecimenParent) string {
	if explicit != "" && explicit != RelationPretrain {
		return explicit
	}
	hasMerge := false
	hasQuant := false
	hasAdapter := false
	hasFinetune := false
	for _, p := range parents {
		switch p.Relation {
		case RelationMerge:
			hasMerge = true
		case RelationQuantized:
			hasQuant = true
		case RelationAdapter:
			hasAdapter = true
		case RelationFinetune:
			hasFinetune = true
		}
	}
	switch {
	case hasMerge:
		return RelationMerge
	case hasQuant:
		return RelationQuantized
	case hasAdapter:
		return RelationAdapter
	case hasFinetune:
		return RelationFinetune
	default:
		return RelationRoot
	}
}

func mergeWeights(dst *ZooSpecimenWeights, src ZooSpecimenWeights, publicOnly bool) {
	if dst.ArtifactSHA256 == "" && src.ArtifactSHA256 != "" {
		dst.ArtifactSHA256 = src.ArtifactSHA256
	}
	if dst.ContentSHA256 == "" && src.ContentSHA256 != "" {
		dst.ContentSHA256 = src.ContentSHA256
	}
	if dst.Format == "" && src.Format != "" {
		dst.Format = src.Format
	}
	if dst.Precision == "" && src.Precision != "" {
		dst.Precision = src.Precision
	}
	if dst.SizeBytes == nil && src.SizeBytes != nil && *src.SizeBytes > 0 {
		dst.SizeBytes = int64Ptr(*src.SizeBytes)
	}
	if dst.URI == "" && src.URI != "" {
		if !publicOnly || (isSafePublicURI(src.URI) && !isRedactedBaseModel(src.URI)) {
			dst.URI = src.URI
		}
	}
}

func inferArtifactFormat(mediaType, kind, ref string) string {
	low := strings.ToLower(mediaType + " " + kind + " " + ref)
	switch {
	case strings.Contains(low, "safetensors"):
		if containsAny(low, "lora", "adapter") {
			return "lora-safetensors"
		}
		return "safetensors"
	case strings.Contains(low, "gguf"):
		return "gguf"
	case strings.Contains(low, "mlx"):
		return "mlx"
	case strings.Contains(low, "onnx"):
		return "onnx"
	case containsAny(low, "lora", "adapter"):
		return "lora-safetensors"
	default:
		return ""
	}
}

func (g *specimenGraph) lookup(rawID string) (*specimenNode, bool) {
	want := strings.TrimSpace(rawID)
	if decoded, err := url.PathUnescape(want); err == nil && decoded != "" {
		want = decoded
	}
	if want == "" {
		return nil, false
	}
	if g.public && isPrivateRestrictedSpecimenID(want) {
		return nil, false
	}
	if n, ok := g.nodes[want]; ok {
		return n, true
	}
	for id, n := range g.nodes {
		if strings.EqualFold(id, want) {
			return n, true
		}
	}
	return nil, false
}

func (g *specimenGraph) computeLineagePolicy(id string) ZooLineagePolicy {
	n, ok := g.nodes[id]
	if !ok {
		return ZooLineagePolicy{
			LicenseCompatible:     false,
			DecontaminationStatus: "unverified",
			DerivationAllowed:     false,
		}
	}
	derivationAllowed := isOpenPermissiveLicense(n.out.License)
	anc := g.walkAncestors(id)

	decontam := anc.LineageSummary.DecontaminationStatus
	if n.decontamFlag {
		decontam = "flagged"
	} else if decontam == "unverified" && n.decontamClean {
		decontam = "verified_clean"
	}

	licCompat := anc.LineageSummary.LicenseCompatible
	if n.out.Family == FamilyFrontierBaselines && !derivationAllowed {
		licCompat = false
	}

	return ZooLineagePolicy{
		LicenseCompatible:     licCompat,
		DecontaminationStatus: decontam,
		DerivationAllowed:     derivationAllowed,
	}
}

// ── FamilySummary Enrichment for GET /v1/zoo/families ────────────────────────

func (g *specimenGraph) enrichFamilySummary(fs *FamilySummary, research ResearchData) {
	if fs == nil {
		return
	}
	speciesID := fs.ID
	if speciesID == "" {
		speciesID = fs.Species
	}
	fs.RootArchitecture = rootArchitectureForSpecies(speciesID)
	fs.OpenWeight = isOpenWeightSpecies(speciesID)
	fs.DefaultLicense = defaultLicenseForSpecies(speciesID)
	fs.Governance = governanceForSpecies(speciesID)

	matched := make([]*specimenNode, 0)
	for _, n := range g.nodes {
		if speciesIDForFamily(n.out.Family) == speciesID {
			matched = append(matched, n)
		}
	}
	sort.Slice(matched, func(i, j int) bool {
		return matched[i].out.ID < matched[j].out.ID
	})

	baseModels := make([]ZooBaseModelRef, 0)
	var evo ZooEvolutionSummary
	for _, n := range matched {
		switch n.out.DerivationRelation {
		case RelationFinetune:
			evo.Finetune++
		case RelationAdapter:
			evo.Adapter++
		case RelationMerge:
			evo.Merge++
		case RelationQuantized:
			evo.Quantized++
		default:
			baseModels = append(baseModels, ZooBaseModelRef{
				ID:                   n.out.ID,
				Name:                 n.out.Name,
				Architecture:         n.out.Architecture,
				Status:               n.out.Status,
				License:              n.out.License,
				ParameterCount:       n.out.ParameterCount,
				ActiveParameterCount: n.out.ActiveParameterCount,
				ParameterLabel:       n.out.ParameterLabel,
				SpecimenEndpoint:     "/v1/zoo/specimens/" + url.PathEscape(n.out.ID),
			})
		}
	}

	for _, r := range research.Runs {
		sys := strings.TrimSpace(r.System)
		if sys == "" || (g.public && isPrivateRestrictedSpecimenID(sys)) {
			continue
		}
		if r.Completion == "complete" && (len(r.EvidenceRefs) > 0 || classifyRunOutcome(r) == "confirmed_improvement") {
			fam := classifyModelFamily(sys, "", "")
			if n, ok := g.nodes[sys]; ok {
				fam = n.out.Family
			}
			if speciesIDForFamily(fam) == speciesID {
				evo.VerifiedRuns++
			}
		}
	}

	fs.BaseModels = baseModels
	fs.SpecimenCount = len(matched)
	fs.EvolutionSummary = evo
}

// ── Cycle-Safe Upstream Ancestor Walk (BFS) ──────────────────────────────────

func (g *specimenGraph) walkAncestors(rootID string) ZooAncestorsOut {
	type qItem struct {
		id    string
		depth int
	}

	rootNode := g.nodes[rootID]
	visited := map[string]bool{rootID: true}
	ancByID := map[string]*ZooAncestorNode{}
	directOf := map[string]map[string]bool{}
	seenEdge := map[string]bool{}
	edges := []ZooLineageEdge{}
	mergedSet := map[string]bool{}
	corporaSet := map[string]bool{}
	licenseSet := map[string]bool{}
	anyFlagged := false
	anyClean := false
	anyIncompatibleParent := false

	if rootNode != nil {
		if rootNode.out.License != "" {
			licenseSet[rootNode.out.License] = true
		}
		if rootNode.decontamFlag {
			anyFlagged = true
		}
		if rootNode.decontamClean {
			anyClean = true
		}
	}

	cycleDetected := g.hasUpstreamCycle(rootID)

	queue := []qItem{{id: rootID, depth: 0}}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]

		cn, ok := g.nodes[cur.id]
		if !ok {
			continue
		}
		for _, p := range cn.out.Parents {
			if g.public && isPrivateRestrictedSpecimenID(p.ParentID) {
				continue
			}

			edgeKey := p.ParentID + "|" + cur.id + "|" + p.Relation + "|" + p.Kind
			if !seenEdge[edgeKey] {
				seenEdge[edgeKey] = true
				edges = append(edges, ZooLineageEdge{
					From:     p.ParentID,
					To:       cur.id,
					Relation: p.Relation,
					Kind:     p.Kind,
				})
			}

			if p.ParentID == rootID {
				cycleDetected = true
				continue
			}

			if directOf[p.ParentID] == nil {
				directOf[p.ParentID] = map[string]bool{}
			}
			directOf[p.ParentID][cur.id] = true

			if p.Kind == ParentKindMergedParent || p.Relation == RelationMerge {
				mergedSet[p.ParentID] = true
			}
			if p.Kind == ParentKindPretrainingCorpus || p.Relation == RelationPretrain {
				corporaSet[p.ParentID] = true
			}

			nextDepth := cur.depth + 1
			if existing, ok := ancByID[p.ParentID]; ok {
				if nextDepth < existing.Depth {
					existing.Depth = nextDepth
				}
			} else {
				an := g.buildAncestorNode(p, nextDepth)
				ancByID[p.ParentID] = &an
				if an.License != "" {
					licenseSet[an.License] = true
				}
				if pn, hasPN := g.nodes[p.ParentID]; hasPN {
					if pn.decontamFlag {
						anyFlagged = true
					}
					if pn.decontamClean {
						anyClean = true
					}
					if pn.out.Family == FamilyFrontierBaselines && !isOpenPermissiveLicense(pn.out.License) {
						anyIncompatibleParent = true
					}
				} else if ds, hasDS := g.datasets[strings.TrimPrefix(p.ParentID, "corpus:")]; hasDS {
					if ds.DecontaminationStatus == "flagged" {
						anyFlagged = true
					} else if ds.DecontaminationStatus == "verified_clean" {
						anyClean = true
					}
				}
			}

			if !visited[p.ParentID] {
				visited[p.ParentID] = true
				if _, isSpecimen := g.nodes[p.ParentID]; isSpecimen && p.Kind != ParentKindPretrainingCorpus {
					queue = append(queue, qItem{id: p.ParentID, depth: nextDepth})
				}
			}
		}
	}

	ancestors := make([]ZooAncestorNode, 0, len(ancByID))
	rootBaseSet := map[string]bool{}
	maxDepth := 0
	for id, an := range ancByID {
		an.DirectParentOf = sortedKeys(directOf[id])
		if an.Depth > maxDepth {
			maxDepth = an.Depth
		}
		ancestors = append(ancestors, *an)

		if an.Kind != ParentKindPretrainingCorpus {
			if pn, ok := g.nodes[id]; !ok || !hasModelParent(pn.parentSet) {
				rootBaseSet[id] = true
			}
		}
	}

	sort.Slice(ancestors, func(i, j int) bool {
		if ancestors[i].Depth != ancestors[j].Depth {
			return ancestors[i].Depth < ancestors[j].Depth
		}
		return ancestors[i].ID < ancestors[j].ID
	})
	sortEdges(edges)

	decontam := "unverified"
	if anyFlagged {
		decontam = "flagged"
	} else if anyClean {
		decontam = "verified_clean"
	}

	return ZooAncestorsOut{
		SpecimenID:         rootID,
		Visibility:         visibilityLabel(!g.public),
		Ancestors:          ancestors,
		Edges:              edges,
		RootBaseModels:     sortedKeys(rootBaseSet),
		PretrainingCorpora: sortedKeys(corporaSet),
		MergedParents:      sortedKeys(mergedSet),
		MaxDepth:           maxDepth,
		LineageSummary: ZooLineageSummary{
			TransitiveLicenses:    sortedKeys(licenseSet),
			LicenseCompatible:     !anyIncompatibleParent,
			DecontaminationStatus: decontam,
			CycleDetected:         cycleDetected,
			TotalAncestors:        len(ancestors),
		},
	}
}

func (g *specimenGraph) hasUpstreamCycle(startID string) bool {
	color := map[string]uint8{}
	var dfs func(id string) bool
	dfs = func(id string) bool {
		color[id] = 1
		if n, ok := g.nodes[id]; ok {
			for _, p := range n.out.Parents {
				if p.Kind == ParentKindPretrainingCorpus {
					continue
				}
				if g.public && isPrivateRestrictedSpecimenID(p.ParentID) {
					continue
				}
				switch color[p.ParentID] {
				case 1:
					return true
				case 0:
					if _, exists := g.nodes[p.ParentID]; exists {
						if dfs(p.ParentID) {
							return true
						}
					}
				}
			}
		}
		color[id] = 2
		return false
	}
	return dfs(startID)
}

func (g *specimenGraph) buildAncestorNode(p ZooSpecimenParent, depth int) ZooAncestorNode {
	if pn, ok := g.nodes[p.ParentID]; ok {
		return ZooAncestorNode{
			ID:             pn.out.ID,
			Name:           pn.out.Name,
			Kind:           p.Kind,
			Relation:       p.Relation,
			Depth:          depth,
			DirectParentOf: []string{},
			License:        pn.out.License,
			ParameterCount: pn.out.ParameterCount,
			DatasetTags:    slices.Clone(pn.out.DatasetTags),
			ArtifactSHA256: pn.out.Weights.ArtifactSHA256,
		}
	}
	dsKey := strings.TrimPrefix(p.ParentID, "corpus:")
	if ds, ok := g.datasets[dsKey]; ok {
		sha := ""
		if len(ds.ArtifactSHA256s) > 0 {
			sha = ds.ArtifactSHA256s[0]
		}
		return ZooAncestorNode{
			ID:             p.ParentID,
			Name:           ds.Name,
			Kind:           p.Kind,
			Relation:       p.Relation,
			Depth:          depth,
			DirectParentOf: []string{},
			License:        ds.License,
			ParameterCount: nil,
			DatasetTags:    slices.Clone(ds.Tags),
			ArtifactSHA256: sha,
		}
	}
	pTotal, _, _ := parseParameterEvidence(p.ParentID)
	name := p.ParentID
	if g.public {
		name = sanitizePublicText(name)
	}
	return ZooAncestorNode{
		ID:             p.ParentID,
		Name:           name,
		Kind:           p.Kind,
		Relation:       p.Relation,
		Depth:          depth,
		DirectParentOf: []string{},
		ParameterCount: pTotal,
		DatasetTags:    []string{},
	}
}

// ── Cycle-Safe Downstream Descendant Walk (BFS) ──────────────────────────────

func (g *specimenGraph) walkDescendants(rootID, relationFilter string) ZooDescendantsOut {
	type qItem struct {
		id    string
		depth int
	}

	depths := map[string]int{rootID: 0}
	firstEdgeTo := map[string]ZooLineageEdge{}
	seenEdge := map[string]bool{}
	allEdges := []ZooLineageEdge{}

	queue := []qItem{{id: rootID, depth: 0}}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]

		for _, e := range g.children[cur.id] {
			if g.public && isPrivateRestrictedSpecimenID(e.To) {
				continue
			}
			edgeKey := e.From + "|" + e.To + "|" + e.Relation + "|" + e.Kind
			if !seenEdge[edgeKey] {
				seenEdge[edgeKey] = true
				allEdges = append(allEdges, e)
			}
			if _, seen := depths[e.To]; !seen {
				depths[e.To] = cur.depth + 1
				firstEdgeTo[e.To] = e
				queue = append(queue, qItem{id: e.To, depth: cur.depth + 1})
			}
		}
	}

	outEdges := make([]ZooLineageEdge, 0, len(allEdges))
	matchingEdgeForNode := map[string]ZooLineageEdge{}
	for _, e := range allEdges {
		if e.To == rootID {
			continue
		}
		if relationFilter != "" && e.Relation != relationFilter {
			continue
		}
		outEdges = append(outEdges, e)
		prev, hasPrev := matchingEdgeForNode[e.To]
		if !hasPrev || depths[e.From] < depths[prev.From] || (depths[e.From] == depths[prev.From] && e.From < prev.From) {
			matchingEdgeForNode[e.To] = e
		}
	}
	sortEdges(outEdges)

	descendants := make([]ZooDescendantNode, 0, len(matchingEdgeForNode))
	var counts ZooRelationCounts
	for childID, edge := range matchingEdgeForNode {
		cn, ok := g.nodes[childID]
		if !ok {
			continue
		}
		rel := edge.Relation
		parentID := edge.From
		if relationFilter == "" {
			if fe, ok := firstEdgeTo[childID]; ok {
				rel = fe.Relation
				parentID = fe.From
			}
		}
		switch rel {
		case RelationFinetune:
			counts.Finetune++
		case RelationAdapter:
			counts.Adapter++
		case RelationMerge:
			counts.Merge++
		case RelationQuantized:
			counts.Quantized++
		}
		descendants = append(descendants, ZooDescendantNode{
			ID:             cn.out.ID,
			Name:           cn.out.Name,
			Family:         cn.out.Family,
			Relation:       rel,
			Depth:          depths[childID],
			ParentID:       parentID,
			License:        cn.out.License,
			ParameterCount: cn.out.ParameterCount,
			Weights:        cn.out.Weights,
			DatasetTags:    slices.Clone(cn.out.DatasetTags),
		})
	}

	sort.Slice(descendants, func(i, j int) bool {
		if descendants[i].Depth != descendants[j].Depth {
			return descendants[i].Depth < descendants[j].Depth
		}
		return descendants[i].ID < descendants[j].ID
	})

	return ZooDescendantsOut{
		SpecimenID:       rootID,
		RelationFilter:   relationFilter,
		Visibility:       visibilityLabel(!g.public),
		Descendants:      descendants,
		Edges:            outEdges,
		CountsByRelation: counts,
		Total:            len(descendants),
	}
}

func sortEdges(edges []ZooLineageEdge) {
	sort.Slice(edges, func(i, j int) bool {
		if edges[i].From != edges[j].From {
			return edges[i].From < edges[j].From
		}
		if edges[i].To != edges[j].To {
			return edges[i].To < edges[j].To
		}
		return edges[i].Relation < edges[j].Relation
	})
}

// ── Experiment Meta JSON Helpers ─────────────────────────────────────────────

func metaString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok {
			if s := strings.TrimSpace(v); s != "" {
				return s
			}
		}
	}
	return ""
}

func metaInt64(m map[string]any, keys ...string) (int64, bool) {
	for _, k := range keys {
		raw, ok := m[k]
		if !ok || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case float64:
			if !math.IsNaN(v) && !math.IsInf(v, 0) {
				return int64(math.Round(v)), true
			}
		case int64:
			return v, true
		case int:
			return int64(v), true
		case string:
			if parsed, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
				return parsed, true
			}
		}
	}
	return 0, false
}

func metaStringSlice(m map[string]any, keys ...string) []string {
	out := []string{}
	for _, k := range keys {
		raw, ok := m[k]
		if !ok || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case []any:
			for _, item := range v {
				if s, ok := item.(string); ok {
					if trimmed := strings.TrimSpace(s); trimmed != "" {
						out = append(out, trimmed)
					}
				}
			}
		case []string:
			for _, s := range v {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					out = append(out, trimmed)
				}
			}
		case string:
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				out = append(out, trimmed)
			}
		}
	}
	return out
}
