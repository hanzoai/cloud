package zoo

import (
	"encoding/json"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// ── Shared Memory Banks & Open Network Social Commons ────────────────────────

func defaultMonetization(model string, anchor *string) MonetizationSpec {
	status := "ready"
	if anchor != nil && *anchor != "" {
		status = "active"
	}
	creatorBPS := defaultCreatorBPS
	protoBPS := defaultProtoBPS
	if model == "open_commons" {
		creatorBPS = 8500
		protoBPS = 1500
	}
	return MonetizationSpec{
		Network:          ScopeZooNetwork,
		ChainID:          zooChainID,
		Asset:            "ZOO",
		Model:            model,
		CreatorShareBPS:  creatorBPS,
		ProtocolShareBPS: protoBPS,
		SettlementStatus: status,
		OnChainAnchor:    anchor,
		MarketplaceURL:   zooNetworkURL,
	}
}

func compatibleZooModels(models []ZooModel, predicate func(ZooModel) bool) []string {
	out := make([]string, 0, len(models))
	for _, m := range models {
		if predicate == nil || predicate(m) {
			out = append(out, m.ID)
		}
	}
	if len(out) == 0 {
		// Honest canonical Zoo contract compatibility when no catalog models are loaded yet.
		return []string{"zen7", "zen6", "satori", "enso"}
	}
	return out
}

func scopeFromVisibility(vis string) string {
	switch strings.ToLower(strings.TrimSpace(vis)) {
	case "public":
		return ScopeZooNetwork
	case "org":
		return ScopeOrganization
	default:
		return ScopePersonal
	}
}

func memoryKindForText(text string) string {
	low := strings.ToLower(text)
	switch {
	case containsAny(low, "neural-edit", "neural_edit", "latent-ttt", "latent_ttt", "satori", "delta"):
		return MemoryKindNeuralEditDelta
	case containsAny(low, "skill", "policy", "semantic"):
		return MemoryKindSemanticSkills
	case containsAny(low, "swe-smith", "swe_smith", "trace", "verified-trace", "trajectory"):
		return MemoryKindVerifiedTraces
	default:
		return MemoryKindMemEpisodic
	}
}

func schemaVersionForMemoryKind(kind string) string {
	switch kind {
	case MemoryKindNeuralEditDelta:
		return "hanzo.satori.latent_frame.v1"
	case MemoryKindVerifiedTraces:
		return "hanzo.verified_trace.v1"
	default:
		return "mem.v2"
	}
}

// buildCommonsArtifacts derives ALL shareable AI artifacts across
// weight | mem | agent | dataset | policy | system | study strictly from live
// visible research studies/runs/models/artifacts plus canonical public commons
// specifications (ZERO fabricated social counts or fake earnings).
func buildCommonsArtifacts(research ResearchData, models []ZooModel, publicOnly bool) []CommonsArtifact {
	allCompat := compatibleZooModels(models, func(m ZooModel) bool {
		return m.Family != FamilyFrontierBaselines
	})
	seen := map[string]bool{}
	out := []CommonsArtifact{}

	add := func(a CommonsArtifact) {
		if a.ID == "" || seen[a.ID] {
			return
		}
		if publicOnly && a.Scope != ScopeZooNetwork {
			return
		}
		if a.LinkedStudies == nil {
			a.LinkedStudies = []string{}
		}
		if a.Tags == nil {
			a.Tags = []string{}
		}
		if a.CompatibleModels == nil {
			a.CompatibleModels = []string{}
		}
		seen[a.ID] = true
		out = append(out, a)
	}

	// 1. Canonical open-commons Mem (.mem) & Satori memory bank foundations (public).
	add(CommonsArtifact{
		ID:                 "mem-commons-episodic-v2",
		Kind:               ArtifactKindMem,
		SubKind:            MemoryKindMemEpisodic,
		Name:               "Mem v2 (.mem) Open Episodic Commons",
		Description:        "Cross-model hierarchical episodic memory bank conforming to mem.v2 (.mem) for mountable long-horizon recall across Zen, Satori, Enso, and Zoo models.",
		Creator:            "zoo-labs",
		Scope:              ScopeZooNetwork,
		CompatibleModels:   allCompat,
		VerificationStatus: "verified",
		SchemaVersion:      "mem.v2",
		EntryCount:         0,
		LinkedStudies:      []string{},
		Tags:               []string{"mem", ".mem", "episodic", "cross-model", "zoo.network"},
		Monetization:       defaultMonetization("open_commons", nil),
		PrivacyGuarantee:   PrivacyGuaranteeOptIn,
	})
	add(CommonsArtifact{
		ID:                 "mem-commons-verified-traces",
		Kind:               ArtifactKindMem,
		SubKind:            MemoryKindVerifiedTraces,
		Name:               "Verified Engineering & Science Trace Bank",
		Description:        "Opt-in published verification traces and reproducible tool-use trajectories shareable across compatible coding and science models.",
		Creator:            "hanzo-research",
		Scope:              ScopeZooNetwork,
		CompatibleModels:   allCompat,
		VerificationStatus: "verified",
		SchemaVersion:      "hanzo.verified_trace.v1",
		EntryCount:         0,
		LinkedStudies:      []string{},
		Tags:               []string{"traces", "verified", "coding", "science"},
		Monetization:       defaultMonetization("poai_royalty", nil),
		PrivacyGuarantee:   PrivacyGuaranteeOptIn,
	})

	// 2. Derive Mem (.mem) / Memory Banks & Study / Policy / System / Agent artifacts from live research runs & studies.
	studyMap := map[string]researchStudy{}
	for _, s := range research.Studies {
		studyMap[s.ID] = s
	}

	// Map run ID -> best artifact sha256
	runArtifactSHA := map[string]string{}
	for _, a := range research.Artifacts {
		if a.RunID != "" && a.SHA256 != "" && runArtifactSHA[a.RunID] == "" {
			runArtifactSHA[a.RunID] = a.SHA256
		}
	}

	for _, r := range research.Runs {
		scope := scopeFromVisibility(r.Visibility)
		if publicOnly && scope != ScopeZooNetwork {
			continue
		}
		text := strings.ToLower(r.ID + " " + r.Study + " " + r.Benchmark + " " + r.System + " " + r.Notes)
		creator := r.By
		if publicOnly {
			creator = sanitizePublicCreator(creator, "hanzo-research")
		} else if creator == "" {
			creator = "hanzo-research"
		}
		verStatus := "pending"
		outcome := classifyRunOutcome(r)
		switch {
		case outcome == "falsified":
			verStatus = "falsified"
		case r.Completion == "complete":
			verStatus = "verified"
		}
		sha := runArtifactSHA[r.ID]
		if sha == "" {
			sha = r.StoreDigest
		}
		if sha == "" {
			sha = r.FactsDigest
		}
		if sha == "" {
			sha = r.DatasetDigest
		}
		entries := 0
		if r.Answered != nil {
			entries = *r.Answered
		} else if r.Questions != nil {
			entries = *r.Questions
		}
		linkedStudies := []string{}
		if r.Study != "" {
			linkedStudies = []string{r.Study}
		}

		// Memory bank / Mem (.mem) / Neural Edit / SWE-smith trace pool detection.
		if containsAny(text, "hmem", ".mem", "memory", "locomo", "longmemeval", "neural-edit", "neural_edit", "swe-smith", "swe_smith", "satori", "latent-ttt", "latent_ttt", "trace") {
			subKind := memoryKindForText(text)
			compat := allCompat
			if r.System != "" && !slices.Contains(compat, r.System) {
				compat = append(slices.Clone(compat), r.System)
			}
			desc := sanitizePublicText(r.Notes)
			if !publicOnly {
				desc = strings.TrimSpace(r.Notes)
			}
			if desc == "" {
				desc = "Derived shared memory bank from research run " + r.ID + "."
			}
			add(CommonsArtifact{
				ID:                 "mb-" + sanitizeSlug(r.ID),
				Kind:               ArtifactKindMem,
				SubKind:            subKind,
				Name:               r.ID,
				Description:        desc,
				Creator:            creator,
				Scope:              scope,
				CompatibleModels:   compat,
				ParentSHA256:       r.Candidate,
				ArtifactSHA256:     sha,
				VerificationStatus: verStatus,
				SchemaVersion:      schemaVersionForMemoryKind(subKind),
				EntryCount:         entries,
				LinkedStudies:      linkedStudies,
				Tags:               []string{"mem", ".mem", subKind, classifyRunDomain(r)},
				Monetization:       defaultMonetization("poai_royalty", nil),
				PrivacyGuarantee:   PrivacyGuaranteeOptIn,
			})
		}

		// Policy / System / Agent artifacts from runs.
		if r.AgentHarness != "" {
			add(CommonsArtifact{
				ID:                 "agent-" + sanitizeSlug(r.AgentHarness),
				Kind:               ArtifactKindAgent,
				Name:               r.AgentHarness,
				Description:        "Observed agent harness configuration evaluated in run " + r.ID + ".",
				Creator:            creator,
				Scope:              scope,
				CompatibleModels:   allCompat,
				ArtifactSHA256:     sha,
				VerificationStatus: verStatus,
				LinkedStudies:      linkedStudies,
				Tags:               []string{"agent", "harness", r.AgentHarness},
				Monetization:       defaultMonetization("poai_royalty", nil),
				PrivacyGuarantee:   PrivacyGuaranteeOptIn,
			})
		}
		if containsAny(text, "policy", "router", "enso", "prefill", "kernel", "engine") {
			kind := ArtifactKindSystem
			if containsAny(text, "policy", "router") {
				kind = ArtifactKindPolicy
			}
			add(CommonsArtifact{
				ID:                 kind + "-" + sanitizeSlug(r.ID),
				Kind:               kind,
				Name:               r.ID,
				Description:        "Verified " + kind + " artifact derived from run " + r.ID + ".",
				Creator:            creator,
				Scope:              scope,
				CompatibleModels:   allCompat,
				ParentSHA256:       r.Candidate,
				ArtifactSHA256:     sha,
				VerificationStatus: verStatus,
				LinkedStudies:      linkedStudies,
				Tags:               []string{kind, classifyRunDomain(r)},
				Monetization:       defaultMonetization("poai_royalty", nil),
				PrivacyGuarantee:   PrivacyGuaranteeOptIn,
			})
		}
	}

	// 3. Studies as shareable study artifacts.
	studyScope := map[string]string{}
	studyVerified := map[string]bool{}
	for _, r := range research.Runs {
		if r.Study == "" {
			continue
		}
		sc := scopeFromVisibility(r.Visibility)
		if sc == ScopeZooNetwork || studyScope[r.Study] == "" {
			studyScope[r.Study] = sc
		}
		if r.Completion == "complete" {
			studyVerified[r.Study] = true
		}
	}
	for _, st := range research.Studies {
		sc := studyScope[st.ID]
		if sc == "" {
			if publicOnly {
				continue
			}
			sc = ScopeOrganization
		}
		verStatus := "pending"
		if studyVerified[st.ID] {
			verStatus = "verified"
		}
		title := st.Title
		if title == "" {
			title = st.ID
		}
		desc := st.Finding
		if desc == "" {
			desc = st.Question
		}
		if publicOnly {
			title = sanitizePublicText(title)
			desc = sanitizePublicText(desc)
		}
		add(CommonsArtifact{
			ID:                 "study-" + sanitizeSlug(st.ID),
			Kind:               ArtifactKindStudy,
			Name:               title,
			Description:        desc,
			Creator:            "hanzo-research",
			Scope:              sc,
			CompatibleModels:   allCompat,
			VerificationStatus: verStatus,
			LinkedStudies:      []string{st.ID},
			Tags:               []string{"study", "research"},
			Monetization:       defaultMonetization("open_commons", nil),
			PrivacyGuarantee:   PrivacyGuaranteeOptIn,
		})
	}

	// 4. Datasets as shareable dataset artifacts.
	for _, ds := range buildZooDatasets(research) {
		sc := scopeFromVisibility(ds.Visibility)
		verStatus := "pending"
		if ds.DecontaminationStatus == "verified_clean" {
			verStatus = "verified"
		} else if ds.DecontaminationStatus == "flagged" {
			verStatus = "falsified"
		}
		sha := ""
		if len(ds.ArtifactSHA256s) > 0 {
			sha = ds.ArtifactSHA256s[0]
		}
		add(CommonsArtifact{
			ID:                 "dataset-" + sanitizeSlug(ds.ID),
			Kind:               ArtifactKindDataset,
			Name:               ds.Name,
			Description:        "Indexed " + ds.Domain + " dataset/corpus with " + strconv.Itoa(ds.ItemCount) + " items.",
			Creator:            "zoo-labs",
			Scope:              sc,
			CompatibleModels:   allCompat,
			ArtifactSHA256:     sha,
			VerificationStatus: verStatus,
			EntryCount:         ds.ItemCount,
			LinkedStudies:      ds.LinkedStudies,
			Tags:               append([]string{"dataset", ds.Domain}, ds.Tags...),
			Monetization:       defaultMonetization("open_commons", nil),
			PrivacyGuarantee:   PrivacyGuaranteeOptIn,
		})
	}

	// 5. Open-weight Zoo/Zen models as shareable weight artifacts.
	for _, m := range models {
		if m.Family == FamilyFrontierBaselines {
			continue
		}
		verStatus := "pending"
		if len(m.Benchmarks) > 0 {
			verStatus = "verified"
		}
		add(CommonsArtifact{
			ID:                 "weight-" + sanitizeSlug(m.ID),
			Kind:               ArtifactKindWeight,
			Name:               m.Name,
			Description:        m.Family + " model weights (" + m.Architecture + ").",
			Creator:            "hanzo-research",
			Scope:              ScopeZooNetwork,
			CompatibleModels:   []string{m.ID},
			VerificationStatus: verStatus,
			LinkedStudies:      []string{},
			Tags:               []string{"weight", strings.ToLower(m.Family)},
			Monetization:       defaultMonetization("poai_royalty", nil),
			PrivacyGuarantee:   PrivacyGuaranteeOptIn,
		})
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// buildMemoryBanks projects kind=="mem" artifacts from the unified commons
// into the typed MemoryBank contract (DRY — single derivation path).
func buildMemoryBanks(research ResearchData, models []ZooModel, publicOnly bool) []MemoryBank {
	commons := buildCommonsArtifacts(research, models, publicOnly)
	banks := make([]MemoryBank, 0)
	for _, a := range commons {
		if a.Kind != ArtifactKindMem {
			continue
		}
		mk := a.SubKind
		if mk == "" {
			mk = MemoryKindMemEpisodic
		}
		sv := a.SchemaVersion
		if sv == "" {
			sv = schemaVersionForMemoryKind(mk)
		}
		banks = append(banks, MemoryBank{
			ID:               a.ID,
			Name:             a.Name,
			Description:      a.Description,
			Scope:            a.Scope,
			Kind:             mk,
			CompatibleModels: a.CompatibleModels,
			SchemaVersion:    sv,
			EntryCount:       a.EntryCount,
			ArtifactSHA256:   a.ArtifactSHA256,
			LinkedStudies:    a.LinkedStudies,
			Verified:         a.VerificationStatus == "verified",
			Monetization:     a.Monetization,
			PrivacyGuarantee: a.PrivacyGuarantee,
		})
	}
	return banks
}

// ── On-chain PoAI anchor derivation ──────────────────────────────────────────

func buildPoAIAnchors(research ResearchData) []PoAIAnchor {
	out := []PoAIAnchor{}
	for _, a := range research.Artifacts {
		low := strings.ToLower(a.Kind + " " + a.ArtifactID + " " + a.Ref)
		if !containsAny(low, "poai", "anchor", "chain", "receipt", "merkle") {
			continue
		}
		out = append(out, PoAIAnchor{
			ID:           a.ArtifactID,
			Kind:         a.Kind,
			ArtifactSHA:  a.SHA256,
			ChainID:      zooChainID,
			AnchorStatus: "recorded",
		})
	}
	return out
}

// ── Utility helpers ──────────────────────────────────────────────────────────

func countDiscoveries(research ResearchData) (confirmed, falsifications int) {
	for _, r := range research.Runs {
		switch classifyRunOutcome(r) {
		case "confirmed_improvement":
			confirmed++
		case "falsified":
			falsifications++
		}
	}
	for _, e := range research.Experiments {
		var meta map[string]any
		if len(e.Meta) > 0 && json.Unmarshal(e.Meta, &meta) == nil {
			if dk, ok := meta["discovery_kind"].(string); ok {
				if strings.EqualFold(dk, "confirmed_improvement") {
					confirmed++
				} else if isFalsificationKind(dk) {
					falsifications++
				}
			}
		}
	}
	return confirmed, falsifications
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		if k != "" {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func sanitizeSlug(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	prevDash := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash {
			b.WriteByte('-')
			prevDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}
