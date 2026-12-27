package zoo

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func fixtureLineageResearch() ResearchData {
	data := fixtureResearch()
	data.Runs = append(data.Runs,
		researchRun{
			Project:         "default",
			ID:              "eval-zen7-35b-a3b-math",
			Benchmark:       "aime_2026",
			Split:           "all",
			System:          "zen7-35b-a3b-math-sft",
			Study:           "zen7-evolution",
			DatasetDigest:   "sha256:math35b",
			Questions:       intPtr(30),
			Answered:        intPtr(30),
			When:            "2026-12-21T10:00:00Z",
			Ended:           "2026-12-21T10:12:00Z",
			By:              "hanzo-ci",
			EvidenceRefs:    []string{"sha256:ev-math35b"},
			ProvenanceClean: boolPtr(true),
			DiscoveryKind:   "confirmed_improvement",
			Completion:      "complete",
			Visibility:      "public",
			Measures:        []ZooMeasure{{Category: "all", Metric: "accuracy", Value: 0.93}},
		},
	)
	data.Artifacts = append(data.Artifacts,
		researchArtifact{
			SHA256:           "abc123weightsha",
			ContentSHA256:    "def456contentsha",
			ArtifactID:       "weights-zen7-35b-a3b",
			MediaType:        "application/vnd.safetensors",
			UncompressedSize: 70_000_000_000,
			Kind:             "model_weights",
			Ref:              "https://huggingface.co/zenlm/zen7-35b-a3b",
			Visibility:       "public",
		},
		researchArtifact{
			SHA256:     "poai777anchor",
			ArtifactID: "poai-anchor-math-sft",
			Kind:       "poai_anchor",
			Ref:        "sha256:poai777anchor",
			RunID:      "eval-zen7-35b-a3b-math",
			Visibility: "public",
		},
	)
	data.Experiments = append(data.Experiments,
		researchExperiment{
			Project:    "default",
			ID:         "exp-math-sft",
			Status:     "completed",
			Visibility: "public",
			Kind:       "finetune",
			Subject:    "zen7-35b-a3b-math-sft",
			Task:       "sft",
			Tags:       []string{"open-math-verified"},
			Meta: json.RawMessage(`{
				"parent_id": "zen7-35b-a3b",
				"relation": "finetune",
				"license": "Apache-2.0",
				"decontamination_status": "verified_clean",
				"weights": {
					"artifact_sha256": "1111aaaa",
					"format": "safetensors",
					"precision": "bf16",
					"size_bytes": 70000000000
				}
			}`),
		},
		researchExperiment{
			Project:    "default",
			ID:         "exp-code-sft",
			Status:     "completed",
			Visibility: "public",
			Kind:       "finetune",
			Subject:    "zen7-35b-a3b-code-sft",
			Task:       "sft",
			Tags:       []string{"swe-verified-corpus"},
			Meta: json.RawMessage(`{
				"parent_id": "zen7-35b-a3b",
				"relation": "finetune",
				"license": "Apache-2.0",
				"decontamination_status": "verified_clean"
			}`),
		},
		researchExperiment{
			Project:    "default",
			ID:         "exp-science-lora",
			Status:     "completed",
			Visibility: "public",
			Kind:       "adapter",
			Subject:    "zen7-35b-a3b-science-lora",
			Task:       "lora",
			Tags:       []string{"gpqa-open-traces"},
			Meta: json.RawMessage(`{
				"parent_id": "zen7-35b-a3b",
				"relation": "adapter",
				"license": "Apache-2.0",
				"weights": {"artifact_sha256": "2222bbbb", "format": "lora-safetensors", "precision": "bf16", "size_bytes": 268435456}
			}`),
		},
		researchExperiment{
			Project:    "default",
			ID:         "exp-stem-merge",
			Status:     "completed",
			Visibility: "public",
			Kind:       "merge",
			Subject:    "zen7-35b-a3b-stem-merge",
			Task:       "ties-merge",
			Tags:       []string{"stem-combined"},
			Meta: json.RawMessage(`{
				"merged_parents": ["zen7-35b-a3b-math-sft", "zen7-35b-a3b-code-sft"],
				"relation": "merge",
				"license": "Apache-2.0"
			}`),
		},
		researchExperiment{
			Project:    "default",
			ID:         "exp-stem-merge-q4",
			Status:     "completed",
			Visibility: "public",
			Kind:       "quantized",
			Subject:    "zen7-35b-a3b-stem-merge-q4",
			Task:       "gguf-q4",
			Meta: json.RawMessage(`{
				"parent_id": "zen7-35b-a3b-stem-merge",
				"relation": "quantized",
				"license": "Apache-2.0",
				"weights": {"artifact_sha256": "3333cccc", "format": "gguf", "precision": "int4", "size_bytes": 19500000000}
			}`),
		},
		researchExperiment{
			Project:    "default",
			ID:         "exp-cycle-a",
			Status:     "observed",
			Visibility: "public",
			Subject:    "zoo-cycle-a",
			Meta:       json.RawMessage(`{"parent_id": "zoo-cycle-b", "relation": "finetune", "license": "Apache-2.0"}`),
		},
		researchExperiment{
			Project:    "default",
			ID:         "exp-cycle-b",
			Status:     "observed",
			Visibility: "public",
			Subject:    "zoo-cycle-b",
			Meta:       json.RawMessage(`{"parent_id": "zoo-cycle-a", "relation": "finetune", "license": "Apache-2.0"}`),
		},
		researchExperiment{
			Project:    "default",
			ID:         "exp-redacted-parent",
			Status:     "completed",
			Visibility: "public",
			Subject:    "zen7-distill-public",
			Meta: json.RawMessage(`{
				"parents": [
					{"parent_id": "qwen3.5-397b", "kind": "base_model", "relation": "finetune"},
					{"parent_id": "zen7-35b-a3b", "kind": "base_model", "relation": "finetune"}
				],
				"license": "Apache-2.0",
				"weights": {"uri": "https://internal.local/qwen3.5-397b/weights.safetensors"}
			}`),
		},
		researchExperiment{
			Project:    "satori",
			ID:         "exp-private-ckpt",
			Status:     "internal",
			Visibility: "org",
			Subject:    "satori-private-ckpt-v1",
			Meta: json.RawMessage(`{
				"parent_id": "qwen3.5-397b",
				"relation": "adapter",
				"license": "Hanzo Internal"
			}`),
		},
		researchExperiment{
			Project:    "zen8",
			ID:         "exp-zen8-private",
			Status:     "internal",
			Visibility: "org",
			Subject:    "zen8-internal-preview",
			Meta:       json.RawMessage(`{"relation": "root", "license": "Hanzo Internal Research (Private)"}`),
		},
	)
	return data
}

func TestFamiliesEndpointAndGovernanceLinks(t *testing.T) {
	app := mountTestApp(t, Options{
		Research:   stubResearch{data: fixtureLineageResearch()},
		Models:     stubModels{rows: fixtureCatalog()},
		Chain:      stubChain{snap: fixtureChain()},
		MemoryOnly: true,
	})
	defer func() { _ = Shutdown() }()

	// 1. GET /v1/zoo/families exposes all canonical species with lineage & DAO governance fields.
	st, raw := doGET(t, app, "/v1/zoo/families")
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/families status = %d: %s", st, raw)
	}
	var famOut FamiliesOut
	if err := json.Unmarshal(raw, &famOut); err != nil {
		t.Fatalf("unmarshal families: %v", err)
	}
	if famOut.Visibility != "public" || famOut.Total != 10 {
		t.Fatalf("unexpected families envelope: visibility=%q total=%d", famOut.Visibility, famOut.Total)
	}
	byID := map[string]FamilySummary{}
	for _, f := range famOut.Data {
		byID[f.ID] = f
	}

	zen := byID[SpeciesZen]
	if !zen.OpenWeight || zen.DefaultLicense != "Apache-2.0" || zen.RootArchitecture == "" {
		t.Errorf("unexpected zen metadata: %+v", zen)
	}
	if zen.Governance.DAOSafe != zooDAOSafe || zen.Governance.NetworkParams != zooNetworkParamsV1 || zen.Governance.VoteURL != zooVoteURL || zen.Governance.ChainID != zooChainID {
		t.Errorf("unexpected zen governance: %+v", zen.Governance)
	}
	if zen.EvolutionSummary.Finetune < 2 || zen.EvolutionSummary.Adapter < 1 || zen.EvolutionSummary.Merge < 1 || zen.EvolutionSummary.Quantized < 1 || zen.EvolutionSummary.VerifiedRuns < 1 {
		t.Errorf("unexpected zen evolution_summary: %+v", zen.EvolutionSummary)
	}
	foundRoot35B := false
	for _, bm := range zen.BaseModels {
		if bm.ID == "zen7-35b-a3b" && bm.ParameterLabel == "35B-A3B" && bm.ParameterCount != nil && *bm.ParameterCount == 35_000_000_000 {
			foundRoot35B = true
		}
	}
	if !foundRoot35B {
		t.Errorf("zen base_models missing zen7-35b-a3b: %+v", zen.BaseModels)
	}

	satoriFam := byID[SpeciesSatori]
	if satoriFam.Governance.VoteURL != hanzoVoteURL || satoriFam.Governance.ChainID != hanzoChainID || satoriFam.Governance.ZooDAO == nil || satoriFam.Governance.ZooDAO.DAOSafe != zooDAOSafe {
		t.Errorf("unexpected satori family governance: %+v", satoriFam.Governance)
	}

	// 2. GET /v1/zoo/chain and GET /v1/zoo/overview include live governance contracts & lineage endpoints.
	st, rawChain := doGET(t, app, "/v1/zoo/chain")
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/chain status = %d", st)
	}
	var ch ChainOut
	if err := json.Unmarshal(rawChain, &ch); err != nil {
		t.Fatalf("unmarshal chain: %v", err)
	}
	if ch.Governance.ZooDAO == nil || ch.Governance.ZooDAO.DAOSafe != zooDAOSafe || ch.Governance.ZooDAO.NetworkParams != zooNetworkParamsV1 {
		t.Errorf("chain missing Zoo DAO contracts: %+v", ch.Governance)
	}
	if ch.Governance.LuxDAO == nil || ch.Governance.LuxDAO.DAOSafe != luxDAOSafe || ch.Governance.LuxDAO.NetworkParams != luxNetworkParamsV1 {
		t.Errorf("chain missing Lux DAO contracts: %+v", ch.Governance)
	}
	if ch.Governance.HanzoGovernor == nil || ch.Governance.HanzoGovernor.VoteURL != hanzoVoteURL {
		t.Errorf("chain missing Hanzo Governor: %+v", ch.Governance)
	}
	if ch.Governance.FamiliesEndpoint != "/v1/zoo/families" || ch.Governance.SpecimensEndpoint != "/v1/zoo/specimens/{id}" {
		t.Errorf("chain missing lineage endpoints: %+v", ch.Governance)
	}

	st, rawOv := doGET(t, app, "/v1/zoo/overview")
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/overview status = %d", st)
	}
	var ov OverviewOut
	_ = json.Unmarshal(rawOv, &ov)
	if ov.FamiliesEndpoint != "/v1/zoo/families" || ov.SpecimensEndpoint != "/v1/zoo/specimens/{id}" || ov.Governance == nil || ov.Governance.ZooDAO == nil {
		t.Errorf("overview missing governance / lineage links: %+v", ov)
	}
}

func TestSpecimenDetailWeightsGovernanceAndNotFound(t *testing.T) {
	app := mountTestApp(t, Options{
		Research:   stubResearch{data: fixtureLineageResearch()},
		Models:     stubModels{rows: fixtureCatalog()},
		Chain:      stubChain{snap: fixtureChain()},
		MemoryOnly: true,
	})
	defer func() { _ = Shutdown() }()

	// Case-insensitive lookup on zen7-35b-a3b
	st, raw := doGET(t, app, "/v1/zoo/specimens/ZEN7-35B-A3B")
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/specimens/ZEN7-35B-A3B status = %d: %s", st, raw)
	}
	var sp ZooSpecimenOut
	if err := json.Unmarshal(raw, &sp); err != nil {
		t.Fatalf("unmarshal specimen: %v", err)
	}
	if sp.ID != "zen7-35b-a3b" || sp.Family != FamilyZen7 || sp.FamilyID != "zen-7" {
		t.Errorf("unexpected specimen identity: %+v", sp)
	}
	if sp.ParameterCount == nil || *sp.ParameterCount != 35_000_000_000 || sp.ActiveParameterCount == nil || *sp.ActiveParameterCount != 3_000_000_000 || sp.ParameterLabel != "35B-A3B" {
		t.Errorf("unexpected parameter counts: total=%v active=%v label=%q", sp.ParameterCount, sp.ActiveParameterCount, sp.ParameterLabel)
	}
	if sp.Weights.ArtifactSHA256 != "abc123weightsha" || sp.Weights.ContentSHA256 != "def456contentsha" || sp.Weights.Format != "safetensors" || sp.Weights.SizeBytes == nil || *sp.Weights.SizeBytes != 70_000_000_000 {
		t.Errorf("unexpected observed weights: %+v", sp.Weights)
	}
	if sp.DerivationRelation != RelationRoot || !sp.LineagePolicy.DerivationAllowed || !sp.LineagePolicy.LicenseCompatible {
		t.Errorf("unexpected derivation/policy: rel=%q policy=%+v", sp.DerivationRelation, sp.LineagePolicy)
	}
	if sp.Governance.DAOSafe != zooDAOSafe || sp.Governance.NetworkParams != zooNetworkParamsV1 || sp.Governance.VoteURL != zooVoteURL || sp.Governance.ChainID != zooChainID {
		t.Errorf("unexpected specimen governance: %+v", sp.Governance)
	}

	// Specimen with PoAI anchor + benchmarks + verified_clean decontamination
	st, rawMath := doGET(t, app, "/v1/zoo/specimens/zen7-35b-a3b-math-sft")
	if st != http.StatusOK {
		t.Fatalf("GET math-sft status = %d: %s", st, rawMath)
	}
	var mathSp ZooSpecimenOut
	_ = json.Unmarshal(rawMath, &mathSp)
	if mathSp.DerivationRelation != RelationFinetune || mathSp.Governance.PoAIAnchor != "poai777anchor" || mathSp.LineagePolicy.DecontaminationStatus != "verified_clean" {
		t.Errorf("unexpected math-sft specimen: rel=%q anchor=%q policy=%+v", mathSp.DerivationRelation, mathSp.Governance.PoAIAnchor, mathSp.LineagePolicy)
	}
	if len(mathSp.Benchmarks) == 0 || len(mathSp.DatasetTags) == 0 {
		t.Errorf("expected benchmarks & dataset_tags on math-sft: %+v", mathSp)
	}

	// Unknown parameter count MUST serialize as explicit JSON null (NEVER fabricated!)
	st, rawPro := doGET(t, app, "/v1/zoo/specimens/zen7-pro")
	if st != http.StatusOK {
		t.Fatalf("GET zen7-pro status = %d: %s", st, rawPro)
	}
	if !strings.Contains(string(rawPro), `"parameter_count":null`) || !strings.Contains(string(rawPro), `"active_parameter_count":null`) {
		t.Errorf("expected explicit null parameter counts for zen7-pro, got: %s", rawPro)
	}

	// 404 on unknown, redacted, and private/zen8 IDs
	for _, missing := range []string{
		"/v1/zoo/specimens/does-not-exist",
		"/v1/zoo/specimens/qwen3.5-397b",
		"/v1/zoo/specimens/satori-private-ckpt-v1",
		"/v1/zoo/specimens/zen8-internal-preview",
	} {
		st, _ := doGET(t, app, missing)
		if st != http.StatusNotFound {
			t.Errorf("GET %s status = %d, want 404", missing, st)
		}
	}
}

func TestSpecimenAncestorsDiamondDAGAndCycleSafety(t *testing.T) {
	app := mountTestApp(t, Options{
		Research:   stubResearch{data: fixtureLineageResearch()},
		Models:     stubModels{rows: fixtureCatalog()},
		Chain:      stubChain{snap: fixtureChain()},
		MemoryOnly: true,
	})
	defer func() { _ = Shutdown() }()

	// Walk diamond DAG upstream from zen7-35b-a3b-stem-merge-q4
	st, raw := doGET(t, app, "/v1/zoo/specimens/zen7-35b-a3b-stem-merge-q4/ancestors")
	if st != http.StatusOK {
		t.Fatalf("GET ancestors status = %d: %s", st, raw)
	}
	var anc ZooAncestorsOut
	if err := json.Unmarshal(raw, &anc); err != nil {
		t.Fatalf("unmarshal ancestors: %v", err)
	}
	if anc.SpecimenID != "zen7-35b-a3b-stem-merge-q4" || anc.Visibility != "public" {
		t.Fatalf("unexpected ancestors envelope: %+v", anc)
	}
	if anc.MaxDepth != 4 {
		t.Errorf("max_depth = %d, want 4", anc.MaxDepth)
	}
	if len(anc.RootBaseModels) != 1 || anc.RootBaseModels[0] != "zen7-35b-a3b" {
		t.Errorf("root_base_models = %v, want [zen7-35b-a3b]", anc.RootBaseModels)
	}
	if len(anc.PretrainingCorpora) != 1 || anc.PretrainingCorpora[0] != "corpus:zen7-open-pretrain" {
		t.Errorf("pretraining_corpora = %v, want [corpus:zen7-open-pretrain]", anc.PretrainingCorpora)
	}
	if len(anc.MergedParents) != 2 || anc.MergedParents[0] != "zen7-35b-a3b-code-sft" || anc.MergedParents[1] != "zen7-35b-a3b-math-sft" {
		t.Errorf("merged_parents = %v, want [zen7-35b-a3b-code-sft zen7-35b-a3b-math-sft]", anc.MergedParents)
	}
	if anc.LineageSummary.CycleDetected || !anc.LineageSummary.LicenseCompatible || anc.LineageSummary.DecontaminationStatus != "verified_clean" {
		t.Errorf("unexpected lineage_summary: %+v", anc.LineageSummary)
	}

	ancByID := map[string]ZooAncestorNode{}
	for _, a := range anc.Ancestors {
		ancByID[a.ID] = a
	}
	rootNode, ok := ancByID["zen7-35b-a3b"]
	if !ok || rootNode.Depth != 3 || len(rootNode.DirectParentOf) != 2 {
		t.Errorf("unexpected diamond root ancestor: %+v", rootNode)
	}

	// Cycle safety test (zoo-cycle-a <-> zoo-cycle-b)
	st, rawCycle := doGET(t, app, "/v1/zoo/specimens/zoo-cycle-a/ancestors")
	if st != http.StatusOK {
		t.Fatalf("GET cycle ancestors status = %d: %s", st, rawCycle)
	}
	var cyc ZooAncestorsOut
	if err := json.Unmarshal(rawCycle, &cyc); err != nil {
		t.Fatalf("unmarshal cycle ancestors: %v", err)
	}
	if !cyc.LineageSummary.CycleDetected || len(cyc.Ancestors) != 1 || cyc.Ancestors[0].ID != "zoo-cycle-b" {
		t.Errorf("unexpected cycle ancestors: %+v", cyc)
	}

	// 404 on unknown and redacted
	for _, missing := range []string{"/v1/zoo/specimens/missing-id/ancestors", "/v1/zoo/specimens/qwen3.5-397b/ancestors"} {
		st, _ := doGET(t, app, missing)
		if st != http.StatusNotFound {
			t.Errorf("GET %s status = %d, want 404", missing, st)
		}
	}
}

func TestSpecimenDescendantsRelationFiltersAnd422(t *testing.T) {
	app := mountTestApp(t, Options{
		Research:   stubResearch{data: fixtureLineageResearch()},
		Models:     stubModels{rows: fixtureCatalog()},
		Chain:      stubChain{snap: fixtureChain()},
		MemoryOnly: true,
	})
	defer func() { _ = Shutdown() }()

	st, rawAll := doGET(t, app, "/v1/zoo/specimens/zen7-35b-a3b/descendants")
	if st != http.StatusOK {
		t.Fatalf("GET descendants status = %d: %s", st, rawAll)
	}
	var all ZooDescendantsOut
	if err := json.Unmarshal(rawAll, &all); err != nil {
		t.Fatalf("unmarshal descendants: %v", err)
	}
	if all.Total != 6 || all.CountsByRelation.Finetune != 3 || all.CountsByRelation.Adapter != 1 || all.CountsByRelation.Merge != 1 || all.CountsByRelation.Quantized != 1 {
		t.Fatalf("unexpected unfiltered descendants: total=%d counts=%+v data=%+v", all.Total, all.CountsByRelation, all.Descendants)
	}

	cases := []struct {
		rel      string
		wantIDs  []string
		wantMinD int
	}{
		{RelationFinetune, []string{"zen7-35b-a3b-code-sft", "zen7-35b-a3b-math-sft", "zen7-distill-public"}, 1},
		{RelationAdapter, []string{"zen7-35b-a3b-science-lora"}, 1},
		{RelationMerge, []string{"zen7-35b-a3b-stem-merge"}, 2},
		{RelationQuantized, []string{"zen7-35b-a3b-stem-merge-q4"}, 3},
	}
	for _, tc := range cases {
		st, body := doGET(t, app, "/v1/zoo/specimens/zen7-35b-a3b/descendants?relation="+tc.rel)
		if st != http.StatusOK {
			t.Fatalf("GET descendants?relation=%s status = %d: %s", tc.rel, st, body)
		}
		var out ZooDescendantsOut
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("unmarshal relation=%s: %v", tc.rel, err)
		}
		if out.RelationFilter != tc.rel || out.Total != len(tc.wantIDs) {
			t.Errorf("relation=%s: got filter=%q total=%d want %d (%+v)", tc.rel, out.RelationFilter, out.Total, len(tc.wantIDs), out.Descendants)
			continue
		}
		for i, wantID := range tc.wantIDs {
			if out.Descendants[i].ID != wantID || out.Descendants[i].Relation != tc.rel || out.Descendants[i].Depth < tc.wantMinD {
				t.Errorf("relation=%s idx=%d got %+v want id=%q depth>=%d", tc.rel, i, out.Descendants[i], wantID, tc.wantMinD)
			}
		}
		for _, e := range out.Edges {
			if e.Relation != tc.rel {
				t.Errorf("relation=%s leaked non-matching edge %+v", tc.rel, e)
			}
		}
	}

	// Invalid relation -> 422
	st, _ = doGET(t, app, "/v1/zoo/specimens/zen7-35b-a3b/descendants?relation=invalid_rel")
	if st != http.StatusUnprocessableEntity {
		t.Fatalf("invalid relation status = %d, want 422", st)
	}

	// Cycle-safe downstream walk terminates without self-listing root
	st, rawCyc := doGET(t, app, "/v1/zoo/specimens/zoo-cycle-a/descendants")
	if st != http.StatusOK {
		t.Fatalf("cycle descendants status = %d: %s", st, rawCyc)
	}
	var cycOut ZooDescendantsOut
	_ = json.Unmarshal(rawCyc, &cycOut)
	if cycOut.Total != 1 || cycOut.Descendants[0].ID != "zoo-cycle-b" {
		t.Errorf("unexpected cycle descendants: %+v", cycOut)
	}

	// 404 on unknown and redacted
	for _, missing := range []string{"/v1/zoo/specimens/missing-id/descendants", "/v1/zoo/specimens/qwen3.5-397b/descendants"} {
		st, _ := doGET(t, app, missing)
		if st != http.StatusNotFound {
			t.Errorf("GET %s status = %d, want 404", missing, st)
		}
	}
}

func TestLineagePrivacyAndRedactionIsolation(t *testing.T) {
	app := mountTestApp(t, Options{
		Research:   stubResearch{data: fixtureLineageResearch()},
		Models:     stubModels{rows: fixtureCatalog()},
		Chain:      stubChain{snap: fixtureChain()},
		MemoryOnly: true,
	})
	defer func() { _ = Shutdown() }()

	// 1. Anonymous ?include_private=true MUST fail closed with 403 on all 4 lineage endpoints
	for _, path := range []string{
		"/v1/zoo/families?include_private=true",
		"/v1/zoo/specimens/zen7-35b-a3b?include_private=true",
		"/v1/zoo/specimens/zen7-35b-a3b/ancestors?include_private=true",
		"/v1/zoo/specimens/zen7-35b-a3b/descendants?include_private=true",
	} {
		st, body := doGET(t, app, path)
		if st != http.StatusForbidden {
			t.Errorf("anonymous %s status = %d, want 403 (%s)", path, st, body)
		}
	}

	// Cross-org private request -> 403
	acmeHeaders := map[string]string{"X-Org-Id": "acme", "X-User-Id": "u1", "X-User-Owner": "acme"}
	st, _ := doGETHeaders(t, app, "/v1/zoo/specimens/satori-private-ckpt-v1?org=hanzo&include_private=true", acmeHeaders)
	if st != http.StatusForbidden {
		t.Fatalf("cross-org specimen include_private status = %d, want 403", st)
	}

	// 2. Public reads MUST strip redacted qwen3.5-397b parent, internal URI, and private checkpoints
	for _, ep := range []string{
		"/v1/zoo/families",
		"/v1/zoo/specimens/zen7-distill-public",
		"/v1/zoo/specimens/zen7-distill-public/ancestors",
		"/v1/zoo/specimens/zen7-35b-a3b/descendants",
	} {
		st, body := doGET(t, app, ep)
		if st != http.StatusOK {
			t.Fatalf("public %s status = %d: %s", ep, st, body)
		}
		low := strings.ToLower(string(body))
		if strings.Contains(low, "qwen") || strings.Contains(low, "internal.local") || strings.Contains(low, "satori-private-ckpt-v1") || strings.Contains(low, "zen8-internal-preview") {
			t.Errorf("public %s leaked redacted/private data: %s", ep, body)
		}
	}

	// 3. SuperAdmin with ?include_private=true CAN inspect private checkpoint & its internal base-model ancestor
	superHeaders := superAdminHeaders()
	st, rawPriv := doGETHeaders(t, app, "/v1/zoo/specimens/satori-private-ckpt-v1?include_private=true", superHeaders)
	if st != http.StatusOK {
		t.Fatalf("superadmin private specimen status = %d: %s", st, rawPriv)
	}
	var privSp ZooSpecimenOut
	if err := json.Unmarshal(rawPriv, &privSp); err != nil {
		t.Fatalf("unmarshal private specimen: %v", err)
	}
	if privSp.Visibility != "private_included" || len(privSp.Parents) != 1 || privSp.Parents[0].ParentID != "qwen3.5-397b" {
		t.Errorf("unexpected superadmin private specimen: %+v", privSp)
	}

	st, rawPrivAnc := doGETHeaders(t, app, "/v1/zoo/specimens/satori-private-ckpt-v1/ancestors?include_private=true", superHeaders)
	if st != http.StatusOK {
		t.Fatalf("superadmin private ancestors status = %d: %s", st, rawPrivAnc)
	}
	if !strings.Contains(string(rawPrivAnc), "qwen3.5-397b") {
		t.Errorf("superadmin private ancestors missing qwen3.5-397b: %s", rawPrivAnc)
	}
}
