package zoo

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func richSurfaceFixtureResearch() ResearchData {
	d := fixtureResearch()
	// Add replication run, paper artifact, benchmark citation, optimization experiment,
	// AND adversarial private + mistakenly-tagged Zen 8 records with LAN IPs & internal hostnames.
	d.Benchmarks = append(d.Benchmarks, researchBenchmark{
		Project:  "default",
		ID:       "gpqa_diamond",
		Title:    "GPQA Diamond",
		Version:  "1.0",
		Dataset:  "gpqa_diamond_v1",
		License:  "CC-BY-4.0",
		Origin:   "Rein et al.",
		Metric:   "accuracy",
		Metrics:  []string{"accuracy"},
		Citation: "Rein et al., GPQA: A Graduate-Level Google-Proof Q&A Benchmark (2023)",
		Notes:    "Clean benchmark verified on dgx.local 10.0.0.19",
		When:     "2026-12-18T00:00:00Z",
	})
	d.Runs = append(d.Runs,
		researchRun{
			Project:         "default",
			ID:              "gpqa-zen7-replication-1",
			Benchmark:       "gpqa_diamond",
			Split:           "test",
			System:          "zen7-pro",
			Study:           "zen7-frontier-eval",
			DatasetDigest:   "sha256:aaaa1111",
			ReplicatedFrom:  "gpqa-zen7-public",
			Questions:       intPtr(198),
			Answered:        intPtr(198),
			When:            "2026-12-20T12:00:00Z",
			Ended:           "2026-12-20T12:14:00Z",
			By:              "independent-verifier@zoo.ngo",
			EvidenceRefs:    []string{"sha256:rep01"},
			ProvenanceClean: boolPtr(true),
			HoldoutBlind:    boolPtr(true),
			DiscoveryKind:   "confirmed_improvement",
			Completion:      "complete",
			Visibility:      "public",
			Notes:           "Independent replication run",
			Measures:        []ZooMeasure{{Category: "all", Metric: "accuracy", Value: 0.784}},
		},
		researchRun{
			Project:       "default",
			ID:            "zen7-qat-speedup-opt",
			Benchmark:     "decode_bench",
			System:        "zen7-pro",
			Study:         "zen7-frontier-eval",
			Commit:        "deadbeef1234",
			When:          "2026-12-20T13:00:00Z",
			By:            "hanzo-research",
			DiscoveryKind: "confirmed_improvement",
			Completion:    "complete",
			Visibility:    "public",
			Notes:         "Kernel decode optimization",
			Measures:      []ZooMeasure{{Category: "all", Metric: "tok_per_sec", Value: 155.0}},
		},
		researchRun{
			Project:       "zen8",
			ID:            "zen8-sealed-holdout-eval",
			Benchmark:     "sealed_holdout_v1",
			System:        "zen8-adaptive-moe",
			Study:         "zen8-private-study",
			When:          "2026-12-21T01:00:00Z",
			By:            "internal-researcher@hanzo.ai",
			EvidenceRefs:  []string{"sha256:zen8secretref"},
			DiscoveryKind: "confirmed_improvement",
			Completion:    "complete",
			Visibility:    "public", // even if mistagged public, Zen 8 MUST NEVER leak!
			Notes:         "Zen8Loop 99.4% sealed holdout on dgx.local 192.168.1.42",
			Measures:      []ZooMeasure{{Category: "all", Metric: "accuracy", Value: 0.994}},
		},
	)
	d.Studies = append(d.Studies, researchStudy{
		Project:  "zen8",
		ID:       "zen8-private-study",
		Title:    "Zen 8 Sealed Holdout Study",
		Question: "Does Zen8Loop reach 99.4% on dgx.local?",
		Finding:  "Private metric 99.4% on 192.168.1.42",
		When:     "2026-12-21T00:00:00Z",
	})
	d.Artifacts = append(d.Artifacts,
		researchArtifact{
			SHA256:           "sha256:paperpdf0001",
			ContentSHA256:    "sha256:paperpdf0001",
			ArtifactID:       "zen7-tech-report-pdf",
			MediaType:        "application/pdf",
			UncompressedSize: 2048000,
			Kind:             "paper",
			Ref:              "papers/zen7-flagship-report.pdf",
			RunID:            "gpqa-zen7-public",
			Project:          "default",
			Visibility:       "public",
			ReceivedAt:       1798000000,
		},
		researchArtifact{
			SHA256:           "sha256:zen8plebanksecret",
			ContentSHA256:    "sha256:zen8plebanksecret",
			ArtifactID:       "zen8-plebank-ckpt",
			MediaType:        "application/octet-stream",
			UncompressedSize: 999999,
			Kind:             "paper",
			Ref:              "internal/zen8-dgx.local.pdf",
			RunID:            "zen8-sealed-holdout-eval",
			Project:          "zen8",
			Visibility:       "public", // mistagged public: MUST still be filtered!
			ReceivedAt:       1798000100,
		},
	)
	d.Experiments = append(d.Experiments,
		researchExperiment{
			Project:    "default",
			ID:         "exp-zen7-qat-opt",
			Status:     "complete",
			Visibility: "public",
			Kind:       "quantization_optimization",
			Subject:    "zen7-pro",
			Task:       "ptq1_0_kl_recovery",
			Metric:     "kl_divergence",
			Value:      0.012,
			N:          100,
			NTotal:     100,
			Tags:       []string{"qat", "optimization"},
			TS:         1798000200,
		},
		researchExperiment{
			Project:    "zen8",
			ID:         "exp-zen8-secret",
			Status:     "complete",
			Visibility: "public", // mistagged public: MUST still be filtered!
			Kind:       "adaptive_zen8",
			Subject:    "zen8-adaptive-moe",
			Task:       "zen8loop_dgx.local",
			Metric:     "accuracy",
			Value:      0.994,
			TS:         1798000300,
		},
	)
	return d
}

func richSurfaceFixtureChain() ChainSnapshot {
	snap := fixtureChain()
	snap.Anchors = []PoAIAnchor{
		{
			Claim:       "0xabc123poaiclaim",
			ChainID:     hanzoChainID,
			Block:       42,
			Tx:          "0xdeadbeefpoaitx",
			User:        "0x1111111111111111111111111111111111111111",
			Provider:    "0x2222222222222222222222222222222222222222",
			UserWei:     "850000000000000000",
			ProviderWei: "150000000000000000",
			SettledAt:   "2026-12-21T02:00:00Z",
		},
	}
	return snap
}

func TestCanonicalSurfaceEndpointsAndHonestEmptyState(t *testing.T) {
	app := mountTestApp(t, Options{
		Research:   stubResearch{data: richSurfaceFixtureResearch()},
		Models:     stubModels{rows: fixtureCatalog()},
		Chain:      stubChain{snap: richSurfaceFixtureChain()},
		MemoryOnly: true,
	})
	defer func() { _ = Shutdown() }()

	// 1. Model subresources: /v1/zoo/models/:id/lineage and /v1/zoo/models/:id/artifacts
	st, rawLin := doGET(t, app, "/v1/zoo/models/zen7-35b-a3b/lineage")
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/models/zen7-35b-a3b/lineage = %d: %s", st, rawLin)
	}
	var lin ModelLineageOut
	if err := json.Unmarshal(rawLin, &lin); err != nil || lin.ID != "zen7-35b-a3b" || lin.Provenance == nil {
		t.Fatalf("unexpected model lineage: err=%v out=%+v", err, lin)
	}
	if st, _ := doGET(t, app, "/v1/zoo/models/nonexistent-xyz/lineage"); st != http.StatusNotFound {
		t.Fatalf("missing model lineage = %d, want 404", st)
	}

	st, rawArt := doGET(t, app, "/v1/zoo/models/zen7-35b-a3b/artifacts")
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/models/zen7-35b-a3b/artifacts = %d: %s", st, rawArt)
	}
	var arts ModelArtifactsOut
	if err := json.Unmarshal(rawArt, &arts); err != nil || arts.ID != "zen7-35b-a3b" || arts.Total == 0 {
		t.Fatalf("unexpected model artifacts: err=%v out=%+v", err, arts)
	}
	if st, _ := doGET(t, app, "/v1/zoo/models/nonexistent-xyz/artifacts"); st != http.StatusNotFound {
		t.Fatalf("missing model artifacts = %d, want 404", st)
	}

	// 2. Research endpoints
	st, rawHyp := doGET(t, app, "/v1/zoo/hypotheses")
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/hypotheses = %d: %s", st, rawHyp)
	}
	var hyps HypothesesOut
	if err := json.Unmarshal(rawHyp, &hyps); err != nil || hyps.Total == 0 {
		t.Fatalf("unexpected hypotheses: err=%v out=%+v", err, hyps)
	}

	st, rawExp := doGET(t, app, "/v1/zoo/experiments")
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/experiments = %d: %s", st, rawExp)
	}
	var exps ExperimentsOut
	if err := json.Unmarshal(rawExp, &exps); err != nil || exps.Total == 0 {
		t.Fatalf("unexpected experiments: err=%v out=%+v", err, exps)
	}

	st, rawEval := doGET(t, app, "/v1/zoo/evaluations?benchmark=gpqa_diamond")
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/evaluations = %d: %s", st, rawEval)
	}
	var evals EvaluationsOut
	if err := json.Unmarshal(rawEval, &evals); err != nil || evals.Total == 0 {
		t.Fatalf("unexpected evaluations: err=%v out=%+v", err, evals)
	}

	st, rawBench := doGET(t, app, "/v1/zoo/benchmarks")
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/benchmarks = %d: %s", st, rawBench)
	}
	var benches BenchmarksOut
	if err := json.Unmarshal(rawBench, &benches); err != nil || benches.Total == 0 {
		t.Fatalf("unexpected benchmarks: err=%v out=%+v", err, benches)
	}

	st, rawPap := doGET(t, app, "/v1/zoo/papers")
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/papers = %d: %s", st, rawPap)
	}
	var paps PapersOut
	if err := json.Unmarshal(rawPap, &paps); err != nil || paps.Total < 2 {
		t.Fatalf("unexpected papers: err=%v out=%+v", err, paps)
	}

	st, rawClaims := doGET(t, app, "/v1/zoo/claims")
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/claims = %d: %s", st, rawClaims)
	}
	var claims ZooClaimsOut
	if err := json.Unmarshal(rawClaims, &claims); err != nil || claims.Total == 0 {
		t.Fatalf("unexpected claims: err=%v out=%+v", err, claims)
	}

	st, rawRep := doGET(t, app, "/v1/zoo/replications")
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/replications = %d: %s", st, rawRep)
	}
	var reps ReplicationsOut
	if err := json.Unmarshal(rawRep, &reps); err != nil || reps.Total != 1 || reps.Data[0].ReplicatedFrom != "gpqa-zen7-public" {
		t.Fatalf("unexpected replications: err=%v out=%+v", err, reps)
	}

	// 3. Operations endpoints
	st, rawOpt := doGET(t, app, "/v1/zoo/optimizations")
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/optimizations = %d: %s", st, rawOpt)
	}
	var opts OptimizationsOut
	if err := json.Unmarshal(rawOpt, &opts); err != nil || opts.Total == 0 {
		t.Fatalf("unexpected optimizations: err=%v out=%+v", err, opts)
	}

	st, rawRel := doGET(t, app, "/v1/zoo/releases")
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/releases = %d: %s", st, rawRel)
	}
	var rels ReleasesOut
	if err := json.Unmarshal(rawRel, &rels); err != nil || rels.Total == 0 || rels.Summary.Certified != 0 {
		t.Fatalf("unexpected releases at seed: err=%v summary=%+v total=%d", err, rels.Summary, rels.Total)
	}

	st, rawRcpt := doGET(t, app, "/v1/zoo/receipts")
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/receipts = %d: %s", st, rawRcpt)
	}
	var rcpts ReceiptsOut
	if err := json.Unmarshal(rawRcpt, &rcpts); err != nil || rcpts.Total == 0 {
		t.Fatalf("unexpected receipts: err=%v out=%+v", err, rcpts)
	}

	// 4. Open Network endpoints
	st, rawNet := doGET(t, app, "/v1/zoo/network")
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/network = %d: %s", st, rawNet)
	}
	var netOut NetworkOut
	if err := json.Unmarshal(rawNet, &netOut); err != nil || netOut.Network != ScopeZooNetwork || netOut.ChainID != zooChainID || netOut.Endpoints.Rewards != "/v1/zoo/rewards" {
		t.Fatalf("unexpected network summary: err=%v out=%+v", err, netOut)
	}

	st, rawContrib := doGET(t, app, "/v1/zoo/contributions")
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/contributions = %d: %s", st, rawContrib)
	}
	var contribs ContributionsOut
	if err := json.Unmarshal(rawContrib, &contribs); err != nil || contribs.Total == 0 {
		t.Fatalf("unexpected contributions: err=%v out=%+v", err, contribs)
	}

	st, rawChal := doGET(t, app, "/v1/zoo/challenges")
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/challenges = %d: %s", st, rawChal)
	}
	var chals ChallengesOut
	if err := json.Unmarshal(rawChal, &chals); err != nil || chals.Total == 0 {
		t.Fatalf("unexpected challenges: err=%v out=%+v", err, chals)
	}

	st, rawVer := doGET(t, app, "/v1/zoo/verifications")
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/verifications = %d: %s", st, rawVer)
	}
	var vers VerificationsOut
	if err := json.Unmarshal(rawVer, &vers); err != nil || vers.Total == 0 {
		t.Fatalf("unexpected verifications: err=%v out=%+v", err, vers)
	}

	st, rawRew := doGET(t, app, "/v1/zoo/rewards")
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/rewards = %d: %s", st, rawRew)
	}
	var rews RewardsOut
	if err := json.Unmarshal(rawRew, &rews); err != nil || rews.SettledOnChain != 1 || rews.LedgerRecorded == 0 {
		t.Fatalf("unexpected rewards: err=%v out=%+v", err, rews)
	}

	// 5. Honest empty-state check: zero backend runs/studies/anchors -> zero invented records!
	_ = Shutdown()
	emptyApp := mountTestApp(t, Options{
		Research:   stubResearch{data: ResearchData{Org: "hanzo"}},
		Models:     stubModels{rows: nil},
		Chain:      stubChain{snap: ChainSnapshot{}},
		MemoryOnly: true,
	})
	defer func() { _ = Shutdown() }()

	for _, ep := range []string{
		"/v1/zoo/hypotheses",
		"/v1/zoo/experiments",
		"/v1/zoo/runs",
		"/v1/zoo/evaluations",
		"/v1/zoo/benchmarks",
		"/v1/zoo/datasets",
		"/v1/zoo/papers",
		"/v1/zoo/claims",
		"/v1/zoo/replications",
		"/v1/zoo/optimizations",
		"/v1/zoo/receipts",
		"/v1/zoo/challenges",
		"/v1/zoo/verifications",
		"/v1/zoo/rewards",
	} {
		st, raw := doGET(t, emptyApp, ep)
		if st != http.StatusOK {
			t.Fatalf("empty GET %s = %d: %s", ep, st, raw)
		}
		var env struct {
			Total int `json:"total"`
		}
		if err := json.Unmarshal(raw, &env); err != nil || env.Total != 0 {
			t.Fatalf("empty GET %s fabricated records: total=%d body=%s", ep, env.Total, raw)
		}
	}
}

func TestDerivedCertificationOnlyInvariant(t *testing.T) {
	app := mountTestApp(t, Options{
		Research:   stubResearch{data: fixtureResearch()},
		Models:     stubModels{rows: fixtureCatalog()},
		Chain:      stubChain{snap: fixtureChain()},
		MemoryOnly: true,
	})
	defer func() { _ = Shutdown() }()

	writerHdrs := map[string]string{
		"X-Org-Id":          "hanzo",
		"X-User-Id":         "operator-1",
		"X-User-Owner":      "hanzo",
		"X-User-IsOrgAdmin": "true",
	}
	trueVal := true
	bf16Rev1SHA := "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	mlxRev1SHA := "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	staleSHA := "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	bf16Rev2SHA := "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	zen8BF16SHA := "sha256:e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1"
	zen8MLXSHA := "sha256:e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2e2"
	zen8NVFP4SHA := "sha256:e3e3e3e3e3e3e3e3e3e3e3e3e3e3e3e3e3e3e3e3e3e3e3e3e3e3e3e3e3e3e3e3"

	// 1. Direct certified:true on POST /status MUST fail closed with 422.
	if st, body := doFrontierPOST(t, app, "/v1/zoo/models/zen1-7b/status", writerHdrs, map[string]any{
		"certified": true,
	}); st != http.StatusUnprocessableEntity {
		t.Fatalf("POST /status with certified:true = %d, want 422: %s", st, body)
	}

	// 2. Setting status="certified" directly before passing paired G1-G12 MUST fail with 422.
	if st, body := doFrontierPOST(t, app, "/v1/zoo/models/zen1-7b/status", writerHdrs, map[string]any{
		"status": "certified",
	}); st != http.StatusUnprocessableEntity {
		t.Fatalf("POST /status with status=certified before gates = %d, want 422: %s", st, body)
	}

	// 3. Direct certified:true on POST /gates (top-level or per-gate) MUST fail with 422.
	if st, body := doFrontierPOST(t, app, "/v1/zoo/models/zen1-7b/gates", writerHdrs, ZooGateUpdateIn{
		Format:    "bf16",
		Certified: &trueVal,
		Gates:     []ZooGatePatch{{Gate: "G7", Status: "pass"}},
	}); st != http.StatusUnprocessableEntity {
		t.Fatalf("POST /gates with certified:true = %d, want 422: %s", st, body)
	}
	if st, body := doFrontierPOST(t, app, "/v1/zoo/models/zen1-7b/gates", writerHdrs, ZooGateUpdateIn{
		Format: "bf16",
		Gates:  []ZooGatePatch{{Gate: "G7", Status: "pass", Certified: &trueVal}},
	}); st != http.StatusUnprocessableEntity {
		t.Fatalf("POST /gates with gate.certified:true = %d, want 422: %s", st, body)
	}

	all12 := func(sha, rev string) []ZooGatePatch {
		out := make([]ZooGatePatch, 0, len(CanonicalOneGates))
		for _, gs := range CanonicalOneGates {
			out = append(out, ZooGatePatch{
				Gate:             gs.ID,
				Status:           "pass",
				ReceiptRef:       "sha256:rcpt-" + gs.ID,
				MeasuredSHA256:   sha,
				ArtifactRevision: rev,
			})
		}
		return out
	}

	// 3b. Passing 12/12 with EMPTY checkpoint_sha256 or NON-64-HEX checkpoint_sha256 MUST NOT certify!
	st, rawEmptySHA := doFrontierPOST(t, app, "/v1/zoo/models/zen1-7b/gates", writerHdrs, ZooGateUpdateIn{
		Format: "bf16",
		Gates:  all12("", ""),
	})
	if st != http.StatusOK {
		t.Fatalf("BF16 empty SHA = %d: %s", st, rawEmptySHA)
	}
	var det ModelDetailOut
	_ = json.Unmarshal(rawEmptySHA, &det)
	if det.Model.Certified {
		t.Fatalf("format certified with empty checkpoint_sha256")
	}
	for _, f := range det.Model.Formats {
		if f.Format == "bf16" && f.Certified {
			t.Fatalf("bf16 format falsely certified with empty checkpoint_sha256")
		}
	}
	st, rawShortSHA := doFrontierPOST(t, app, "/v1/zoo/models/zen1-7b/gates", writerHdrs, ZooGateUpdateIn{
		Format:           "bf16",
		CheckpointSHA256: "sha256:not-64-hex",
		Gates:            all12("sha256:not-64-hex", ""),
	})
	if st != http.StatusOK {
		t.Fatalf("BF16 non-64-hex SHA = %d: %s", st, rawShortSHA)
	}
	_ = json.Unmarshal(rawShortSHA, &det)
	if det.Model.Certified || det.Model.GatesSummary.MasterPassed != 0 {
		t.Fatalf("non-64-hex SHA must fail binding (master=0, cert=false), got cert=%v summary=%+v", det.Model.Certified, det.Model.GatesSummary)
	}

	// 3c. Passing 12/12 with valid 64-hex checkpoint_sha256 BUT OMITTING measured_sha256 MUST NOT auto-fill or certify!
	st, rawOmittedSHA := doFrontierPOST(t, app, "/v1/zoo/models/zen1-7b/gates", writerHdrs, ZooGateUpdateIn{
		Format:           "bf16",
		CheckpointSHA256: bf16Rev1SHA,
		ArtifactRevision: "rev-1",
		Gates:            all12("", "rev-1"),
	})
	if st != http.StatusOK {
		t.Fatalf("BF16 omitted measured_sha256 = %d: %s", st, rawOmittedSHA)
	}
	_ = json.Unmarshal(rawOmittedSHA, &det)
	if det.Model.Certified || det.Model.GatesSummary.MasterPassed != 0 {
		t.Fatalf("omitted measured_sha256 must NOT auto-fill or pass (master=0, cert=false), got cert=%v summary=%+v", det.Model.Certified, det.Model.GatesSummary)
	}

	// 3d. Passing 12/12 with valid 64-hex SHA BUT OMITTING artifact_revision when format pins one MUST NOT auto-fill or certify!
	st, rawOmittedRev := doFrontierPOST(t, app, "/v1/zoo/models/zen1-7b/gates", writerHdrs, ZooGateUpdateIn{
		Format:           "bf16",
		CheckpointSHA256: bf16Rev1SHA,
		ArtifactRevision: "rev-1",
		Gates:            all12(bf16Rev1SHA, ""),
	})
	if st != http.StatusOK {
		t.Fatalf("BF16 omitted artifact_revision = %d: %s", st, rawOmittedRev)
	}
	_ = json.Unmarshal(rawOmittedRev, &det)
	if det.Model.Certified || det.Model.GatesSummary.MasterPassed != 0 {
		t.Fatalf("omitted artifact_revision must NOT auto-fill or pass (master=0, cert=false), got cert=%v summary=%+v", det.Model.Certified, det.Model.GatesSummary)
	}

	// 4. Pass all 12/12 on BF16 master ONLY -> certified MUST remain false.
	st, raw := doFrontierPOST(t, app, "/v1/zoo/models/zen1-7b/gates", writerHdrs, ZooGateUpdateIn{
		Format:           "bf16",
		CheckpointSHA256: bf16Rev1SHA,
		ArtifactRevision: "rev-1",
		Gates:            all12(bf16Rev1SHA, "rev-1"),
	})
	if st != http.StatusOK {
		t.Fatalf("BF16 12/12 = %d: %s", st, raw)
	}
	_ = json.Unmarshal(raw, &det)
	if det.Model.Certified {
		t.Fatalf("model certified with only 1 of 2 required paired formats")
	}

	// 5. Pass 12/12 on paired mlx-4bit BUT with mismatched measured_sha256 -> stale -> certified MUST remain false!
	badGates := all12(mlxRev1SHA, "rev-1")
	badGates[10].MeasuredSHA256 = staleSHA
	st, raw = doFrontierPOST(t, app, "/v1/zoo/models/zen1-7b/gates", writerHdrs, ZooGateUpdateIn{
		Format:           "mlx-4bit",
		CheckpointSHA256: mlxRev1SHA,
		ArtifactRevision: "rev-1",
		Gates:            badGates,
	})
	if st != http.StatusOK {
		t.Fatalf("MLX mismatched SHA gates = %d: %s", st, raw)
	}
	_ = json.Unmarshal(raw, &det)
	if det.Model.Certified || det.Model.GatesSummary.QuantPassed != 11 {
		t.Fatalf("expected stale mismatch to block certification (quant=11), got cert=%v summary=%+v", det.Model.Certified, det.Model.GatesSummary)
	}

	// 6. Pass 12/12 on paired mlx-4bit with mismatched artifact_revision -> stale -> certified MUST remain false!
	badRevGates := all12(mlxRev1SHA, "rev-1")
	badRevGates[11].ArtifactRevision = "rev-0-stale"
	st, raw = doFrontierPOST(t, app, "/v1/zoo/models/zen1-7b/gates", writerHdrs, ZooGateUpdateIn{
		Format:           "mlx-4bit",
		CheckpointSHA256: mlxRev1SHA,
		ArtifactRevision: "rev-1",
		Gates:            badRevGates,
	})
	if st != http.StatusOK {
		t.Fatalf("MLX mismatched rev gates = %d: %s", st, raw)
	}
	_ = json.Unmarshal(raw, &det)
	if det.Model.Certified || det.Model.GatesSummary.QuantPassed != 11 {
		t.Fatalf("expected artifact_revision mismatch to block certification, got cert=%v summary=%+v", det.Model.Certified, det.Model.GatesSummary)
	}

	// 7. Pass 12/12 on paired mlx-4bit with matching SHA256 + artifact_revision -> certified derives TRUE!
	st, raw = doFrontierPOST(t, app, "/v1/zoo/models/zen1-7b/gates", writerHdrs, ZooGateUpdateIn{
		Format:           "mlx-4bit",
		CheckpointSHA256: mlxRev1SHA,
		ArtifactRevision: "rev-1",
		Gates:            all12(mlxRev1SHA, "rev-1"),
	})
	if st != http.StatusOK {
		t.Fatalf("MLX matching 12/12 = %d: %s", st, raw)
	}
	_ = json.Unmarshal(raw, &det)
	if !det.Model.Certified || det.Model.Status != "certified" {
		t.Fatalf("expected derived certified=true, got cert=%v status=%q", det.Model.Certified, det.Model.Status)
	}

	// Verify GET /v1/zoo/releases?certified=true includes zen1-7b.
	st, rawRel := doGET(t, app, "/v1/zoo/releases?certified=true")
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/releases?certified=true = %d", st)
	}
	var rels ReleasesOut
	_ = json.Unmarshal(rawRel, &rels)
	if rels.Total != 1 || rels.Data[0].ID != "zen1-7b" || !rels.Data[0].Certified {
		t.Fatalf("expected zen1-7b certified in /v1/zoo/releases, got %+v", rels)
	}

	// 8. Rebuilding BF16 weights to a NEW checkpoint_sha256 invalidates previous revision gates -> certified drops FALSE!
	st, raw = doFrontierPOST(t, app, "/v1/zoo/models/zen1-7b/gates", writerHdrs, ZooGateUpdateIn{
		Format:           "bf16",
		CheckpointSHA256: bf16Rev2SHA,
		ArtifactRevision: "rev-2",
		Gates:            []ZooGatePatch{{Gate: "G1", Status: "pass", MeasuredSHA256: bf16Rev2SHA, ArtifactRevision: "rev-2"}},
	})
	if st != http.StatusOK {
		t.Fatalf("BF16 rev2 partial = %d: %s", st, raw)
	}
	_ = json.Unmarshal(raw, &det)
	if det.Model.Certified || det.Model.GatesSummary.MasterPassed != 1 {
		t.Fatalf("expected revision bump to invalidate old gates (master=1, cert=false), got cert=%v summary=%+v", det.Model.Certified, det.Model.GatesSummary)
	}

	// 9. Re-verify all 12 on BF16 rev2 -> certified=true, then place on status="hold" -> publication policy revokes certified=false!
	st, _ = doFrontierPOST(t, app, "/v1/zoo/models/zen1-7b/gates", writerHdrs, ZooGateUpdateIn{
		Format:           "bf16",
		CheckpointSHA256: bf16Rev2SHA,
		ArtifactRevision: "rev-2",
		Gates:            all12(bf16Rev2SHA, "rev-2"),
	})
	if st != http.StatusOK {
		t.Fatalf("BF16 rev2 full = %d", st)
	}
	st, rawHold := doFrontierPOST(t, app, "/v1/zoo/models/zen1-7b/status", writerHdrs, ZooStatusUpdateIn{
		Status: "hold",
	})
	if st != http.StatusOK {
		t.Fatalf("status=hold = %d: %s", st, rawHold)
	}
	_ = json.Unmarshal(rawHold, &det)
	if det.Model.Certified {
		t.Fatalf("expected publication policy (status=hold) to revoke certified, got certified=true")
	}

	// 10. Private Zen 8 passing all 12/12 across all paired formats MUST still stay certified=false under publication policy!
	zen8SHAs := map[string]string{"bf16": zen8BF16SHA, "mlx-4bit": zen8MLXSHA, "nvfp4": zen8NVFP4SHA}
	for _, fmtName := range []string{"bf16", "mlx-4bit", "nvfp4"} {
		sha := zen8SHAs[fmtName]
		st, body := doFrontierPOST(t, app, "/v1/zoo/models/zen8-adaptive-moe/gates", superAdminHeaders(), ZooGateUpdateIn{
			Format:           fmtName,
			CheckpointSHA256: sha,
			ArtifactRevision: "priv-1",
			Gates:            all12(sha, "priv-1"),
		})
		if st != http.StatusOK {
			t.Fatalf("zen8 %s gates = %d: %s", fmtName, st, body)
		}
		_ = json.Unmarshal(body, &det)
		if det.Model.Certified {
			t.Fatalf("private Zen 8 must NEVER derive public release certified=true")
		}
	}
}

func assertStrictZen8RedactedObject(t *testing.T, label string, obj map[string]any, wantID, wantName string) {
	t.Helper()
	if len(obj) != 4 {
		t.Fatalf("%s: expected strictly 4 keys {id,name,status,availability}, got %d keys: %+v", label, len(obj), obj)
	}
	if obj["id"] != wantID || obj["name"] != wantName || obj["status"] != "private_research" || obj["availability"] != Zen8PublicAvailability {
		t.Fatalf("%s: unexpected redacted payload: %+v", label, obj)
	}
	if strings.Contains(strings.ToLower(obj["availability"].(string)), "weights private") {
		t.Fatalf("%s: availability must not contain contradictory 'weights private': %+v", label, obj)
	}
}

func assertStrictZen8RedactedModel(t *testing.T, label string, obj map[string]any, wantID, wantName string) {
	t.Helper()
	if len(obj) != 6 {
		t.Fatalf("%s: expected strictly 6 keys {id,name,status,availability,license,hf_repos}, got %d keys: %+v", label, len(obj), obj)
	}
	if obj["id"] != wantID || obj["name"] != wantName || obj["status"] != "private_research" ||
		obj["availability"] != Zen8PublicAvailability || obj["license"] != Zen8PublicLicense {
		t.Fatalf("%s: unexpected redacted model payload: %+v", label, obj)
	}
	repos, ok := obj["hf_repos"].([]any)
	if !ok || len(repos) != 2 || repos[0] != "zenlm/zen8" || repos[1] != "zenlm/zen8-mlx-4bit" {
		t.Fatalf("%s: hf_repos must be strictly allowlisted public Genesis repos [zenlm/zen8, zenlm/zen8-mlx-4bit], got: %+v", label, obj["hf_repos"])
	}
}

func TestStrictZen8PublicRedactionAcrossAllEndpointsAndSSE(t *testing.T) {
	app := mountTestApp(t, Options{
		Research:   stubResearch{data: richSurfaceFixtureResearch()},
		Models:     stubModels{rows: fixtureCatalog()},
		Chain:      stubChain{snap: richSurfaceFixtureChain()},
		MemoryOnly: true,
	})
	defer func() { _ = Shutdown() }()

	// Seed a private Zen 8 weight audit and private update via SuperAdmin so we verify
	// private internals never leak on public receipts, releases, lineage, artifacts, or updates.
	st, _, rawAud := doRequest(t, app, http.MethodPost, "/v1/zoo/families/zen/generations/zen8/audits", map[string]any{
		"artifact_key":  "bf16:zenlm/zen8-secret-dgx",
		"format":        "bf16",
		"hf_repo":       "zenlm/zen8-secret-dgx",
		"weight_sha256": "deadbeef0008",
		"visibility":    "private",
	}, superAdminHeaders())
	if st != http.StatusOK {
		t.Fatalf("seed zen8 audit = %d: %s", st, rawAud)
	}
	st, _, rawUpd := doRequest(t, app, http.MethodPost, "/v1/zoo/families/zen/generations/zen8/updates", map[string]any{
		"kind":       "training",
		"title":      "Zen 8 private wave on dgx.local 192.168.1.42",
		"body":       "Zen8Loop reached 99.4% sealed holdout",
		"visibility": "private",
	}, superAdminHeaders())
	if st != http.StatusOK {
		t.Fatalf("seed zen8 update = %d: %s", st, rawUpd)
	}

	// Also attach an internal-only HF repo via gate update AND publish legacy
	// "weights remain private" text via POST /publish to prove public reads NEVER
	// leak internal HF repos or private evals, and legacy phrasing is normalized!
	st, rawGate := doFrontierPOST(t, app, "/v1/zoo/models/zen8-adaptive-moe/gates", superAdminHeaders(), ZooGateUpdateIn{
		Format: "nvfp4",
		HFRepo: "zenlm/zen8-secret-dgx",
		Gates:  []ZooGatePatch{{Gate: "G1", Status: "pass", Detail: "internal dgx.local 192.168.1.42"}},
	})
	if st != http.StatusOK {
		t.Fatalf("seed zen8 private gate = %d: %s", st, rawGate)
	}
	legacySummary := "Zen 8 Genesis (Apache-2.0) is LIVE PUBLIC on Hugging Face: zenlm/zen8 and zenlm/zen8-mlx-4bit. Weights remain private on dgx.local 192.168.1.42."
	st, rawLegacyPub := doFrontierPOST(t, app, "/v1/zoo/models/zen8-adaptive-moe/publish", superAdminHeaders(), ZooPublishUpdateIn{
		PublishedSummary: &legacySummary,
		PublishedClaims: []ZooPublishClaimIn{{
			ID:          "zen8-release-gate",
			Label:       "Release Qualification Standard",
			Value:       "Dual-format 12/12 one-gate required",
			Track:       "safety",
			Methodology: "Weights remain private until independent BF16 + quantized 12/12 clearance",
		}},
	})
	if st != http.StatusOK {
		t.Fatalf("seed zen8 legacy publish = %d: %s", st, rawLegacyPub)
	}

	// 1. Direct Zen 8 endpoints reflect public Apache-2.0 Zen 8 Genesis availability
	//    while strictly redacting all private R&D, internal evals, claims, formats,
	//    internal HF repos, hostnames, and LAN IPs.
	{
		st, raw := doGET(t, app, "/v1/zoo")
		if st != http.StatusOK {
			t.Fatalf("GET /v1/zoo = %d", st)
		}
		var homeMap struct {
			Generations []map[string]any `json:"generations"`
		}
		_ = json.Unmarshal(raw, &homeMap)
		found := false
		for _, g := range homeMap.Generations {
			if g["id"] == "zen8" {
				found = true
				assertStrictZen8RedactedObject(t, "GET /v1/zoo generations[zen8]", g, "zen8", FamilyZen8)
			}
		}
		if !found {
			t.Fatalf("GET /v1/zoo missing redacted zen8 generation")
		}
	}
	{
		st, raw := doGET(t, app, "/v1/zoo/generations")
		if st != http.StatusOK {
			t.Fatalf("GET /v1/zoo/generations = %d", st)
		}
		var gensMap struct {
			Core []map[string]any `json:"core"`
		}
		_ = json.Unmarshal(raw, &gensMap)
		for _, g := range gensMap.Core {
			if g["id"] == "zen8" {
				assertStrictZen8RedactedObject(t, "GET /v1/zoo/generations core[zen8]", g, "zen8", FamilyZen8)
			}
		}
	}
	{
		st, raw := doGET(t, app, "/v1/zoo/generations/zen8")
		if st != http.StatusOK {
			t.Fatalf("GET /v1/zoo/generations/zen8 = %d", st)
		}
		var gdMap struct {
			Generation map[string]any   `json:"generation"`
			Models     []map[string]any `json:"models"`
			Updates    []any            `json:"updates"`
		}
		_ = json.Unmarshal(raw, &gdMap)
		assertStrictZen8RedactedObject(t, "GET /v1/zoo/generations/zen8 generation", gdMap.Generation, "zen8", FamilyZen8)
		if len(gdMap.Models) != 1 || len(gdMap.Updates) != 0 {
			t.Fatalf("GET /v1/zoo/generations/zen8 models=%d updates=%d", len(gdMap.Models), len(gdMap.Updates))
		}
		assertStrictZen8RedactedModel(t, "GET /v1/zoo/generations/zen8 models[0]", gdMap.Models[0], "zen8-adaptive-moe", "Zen 8 Adaptive MoE")
	}
	{
		st, raw := doGET(t, app, "/v1/zoo/models/zen8-adaptive-moe")
		if st != http.StatusOK {
			t.Fatalf("GET /v1/zoo/models/zen8-adaptive-moe = %d", st)
		}
		var mMap struct {
			Model map[string]any `json:"model"`
		}
		_ = json.Unmarshal(raw, &mMap)
		assertStrictZen8RedactedModel(t, "GET /v1/zoo/models/zen8-adaptive-moe", mMap.Model, "zen8-adaptive-moe", "Zen 8 Adaptive MoE")
		if strings.Contains(strings.ToLower(string(raw)), "zen8-secret-dgx") || strings.Contains(strings.ToLower(string(raw)), "weights private") || strings.Contains(strings.ToLower(string(raw)), "weights remain private") {
			t.Fatalf("public GET /v1/zoo/models/zen8-adaptive-moe leaked secret repo or legacy contradiction: %s", raw)
		}
	}
	{
		// Authenticated internal read ALSO normalizes legacy "weights remain private" contradiction.
		st, rawPriv := doGETHeaders(t, app, "/v1/zoo/models/zen8-adaptive-moe?include_private=true", superAdminHeaders())
		if st != http.StatusOK {
			t.Fatalf("SuperAdmin GET /v1/zoo/models/zen8-adaptive-moe = %d", st)
		}
		lowPriv := strings.ToLower(string(rawPriv))
		if strings.Contains(lowPriv, "weights private") || strings.Contains(lowPriv, "weights remain private") {
			t.Fatalf("SuperAdmin GET /v1/zoo/models/zen8-adaptive-moe kept legacy 'weights private' contradiction: %s", rawPriv)
		}
	}
	for _, sub := range []string{"lineage", "artifacts"} {
		st, raw := doGET(t, app, "/v1/zoo/models/zen8-adaptive-moe/"+sub)
		if st != http.StatusOK {
			t.Fatalf("GET /v1/zoo/models/zen8-adaptive-moe/%s = %d: %s", sub, st, raw)
		}
		var obj map[string]any
		_ = json.Unmarshal(raw, &obj)
		assertStrictZen8RedactedObject(t, "GET /v1/zoo/models/zen8-adaptive-moe/"+sub, obj, "zen8-adaptive-moe", "Zen 8 Adaptive MoE")
	}

	// 2. Sweep ALL remaining public read endpoints: ZERO private Zen 8 secrets, ZERO internal hostnames, ZERO LAN IPs, ZERO private metrics!
	forbiddenTokens := []string{
		"zen8-secret-dgx", "zen8loop", "zen8-plebank-ckpt", "sealed holdout", "99.4%",
		"dgx.local", "internal.local", "10.0.0.19", "192.168.1.42",
		"deadbeef0008", "zen8secretref", "zen8plebanksecret",
	}
	publicEndpoints := []string{
		"/v1/zoo/families",
		"/v1/zoo/models",
		"/v1/zoo/hypotheses",
		"/v1/zoo/experiments",
		"/v1/zoo/runs",
		"/v1/zoo/evaluations",
		"/v1/zoo/benchmarks",
		"/v1/zoo/datasets",
		"/v1/zoo/memory-banks",
		"/v1/zoo/papers",
		"/v1/zoo/claims",
		"/v1/zoo/replications",
		"/v1/zoo/optimizations",
		"/v1/zoo/releases",
		"/v1/zoo/release-index",
		"/v1/zoo/receipts",
		"/v1/zoo/updates",
		"/v1/zoo/network",
		"/v1/zoo/commons",
		"/v1/zoo/federated",
		"/v1/zoo/contributions",
		"/v1/zoo/challenges",
		"/v1/zoo/verifications",
		"/v1/zoo/rewards",
		"/v1/zoo/chain",
		"/v1/zoo/health",
	}
	for _, ep := range publicEndpoints {
		st, raw := doGET(t, app, ep)
		if st != http.StatusOK {
			t.Fatalf("public GET %s = %d: %s", ep, st, raw)
		}
		low := strings.ToLower(string(raw))
		for _, bad := range forbiddenTokens {
			if strings.Contains(low, bad) {
				t.Errorf("SECURITY VIOLATION: public GET %s leaked %q in body: %s", ep, bad, raw)
			}
		}
	}

	// 3. Live TCP SSE /v1/zoo/stream test: verify public redaction + private auth gate!
	st, _ = doGET(t, app, "/v1/zoo/stream?include_private=true")
	if st != http.StatusForbidden {
		t.Fatalf("anonymous GET /v1/zoo/stream?include_private=true = %d, want 403", st)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	if err := app.Build(); err != nil {
		t.Fatalf("app.Build: %v", err)
	}
	addr := ln.Addr().String()
	go func() { _ = app.Fiber().Listener(ln) }()
	defer func() {
		_ = Shutdown()
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer shutCancel()
		_ = app.ShutdownWithContext(shutCtx)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	openSSE := func(path string, hdrs map[string]string) (<-chan string, func()) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+path, nil)
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
			_ = resp.Body.Close()
			t.Fatalf("GET %s status=%d ct=%q", path, resp.StatusCode, resp.Header.Get("Content-Type"))
		}
		ch := make(chan string, 32)
		go func() {
			defer close(ch)
			defer resp.Body.Close()
			sc := bufio.NewScanner(resp.Body)
			var frame strings.Builder
			for sc.Scan() {
				line := sc.Text()
				if line == "" {
					if frame.Len() > 0 {
						select {
						case ch <- frame.String():
						case <-ctx.Done():
							return
						}
						frame.Reset()
					}
					continue
				}
				frame.WriteString(line)
				frame.WriteByte('\n')
			}
		}()
		// Wait for initial "event: connected" frame so subscription is active before publishing.
		select {
		case first := <-ch:
			if !strings.Contains(first, "event: connected") {
				t.Fatalf("SSE %s first frame = %q, want event: connected", path, first)
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for SSE connected frame on %s", path)
		}
		return ch, func() { _ = resp.Body.Close() }
	}

	pubSSE, closePub := openSSE("/v1/zoo/stream", nil)
	defer closePub()
	privSSE, closePriv := openSSE("/v1/zoo/stream?include_private=true", superAdminHeaders())
	defer closePriv()

	// Emit private Zen 8 update + private Zen 8 publish FIRST, then a public Zen 6 update!
	st, _, rawZ8 := doRequest(t, app, http.MethodPost, "/v1/zoo/families/zen/generations/zen8/updates", map[string]any{
		"kind": "training", "title": "Zen 8 SSE secret dgx.local 192.168.1.42", "visibility": "private",
	}, superAdminHeaders())
	if st != http.StatusOK {
		t.Fatalf("POST zen8 SSE update = %d: %s", st, rawZ8)
	}
	st, rawPub8 := doFrontierPOST(t, app, "/v1/zoo/models/zen8-adaptive-moe/publish", superAdminHeaders(), ZooPublishUpdateIn{
		PublishedClaims: []ZooPublishClaimIn{{ID: "z8-sse-test", Label: "Test", Value: "99.4% dgx.local", Track: "adaptive_zen8"}},
	})
	if st != http.StatusOK {
		t.Fatalf("POST zen8 publish = %d: %s", st, rawPub8)
	}
	st, _, rawZ6 := doRequest(t, app, http.MethodPost, "/v1/zoo/families/zen/generations/zen6/updates", map[string]any{
		"kind": "release", "title": "Zen 6 SSE release verified on 10.0.0.19 dgx.local", "visibility": "public",
	}, hanzoMemberHeaders())
	if st != http.StatusOK {
		t.Fatalf("POST zen6 SSE update = %d: %s", st, rawZ6)
	}

	// Public SSE MUST receive ONLY the sanitized Zen 6 update and NEVER Zen 8 / dgx.local / 10.0.0.19!
	select {
	case frame := <-pubSSE:
		low := strings.ToLower(frame)
		if !strings.Contains(frame, "Zen 6 SSE release verified") {
			t.Fatalf("public SSE expected Zen 6 update first (skipping Zen 8), got: %s", frame)
		}
		for _, bad := range []string{"zen8", "zen 8", "dgx.local", "10.0.0.19", "192.168.1.42", "99.4%"} {
			if strings.Contains(low, bad) {
				t.Fatalf("SECURITY VIOLATION: public SSE leaked %q in frame: %s", bad, frame)
			}
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for public SSE event")
	}

	// Private SuperAdmin SSE MUST receive the private Zen 8 update!
	gotPrivZ8 := false
	for i := 0; i < 4 && !gotPrivZ8; i++ {
		select {
		case frame := <-privSSE:
			if strings.Contains(frame, "Zen 8 SSE secret") {
				gotPrivZ8 = true
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for private SSE Zen 8 event")
		}
	}
	if !gotPrivZ8 {
		t.Fatal("SuperAdmin private SSE did not receive private Zen 8 update")
	}
}

func TestRedTeamCrossTenantFrontierWriteBlocked(t *testing.T) {
	app := mountTestApp(t, Options{
		Research:   stubResearch{data: richSurfaceFixtureResearch()},
		Models:     stubModels{rows: fixtureCatalog()},
		Chain:      stubChain{snap: richSurfaceFixtureChain()},
		MemoryOnly: true,
	})
	defer func() { _ = Shutdown() }()

	acmeOrgAdmin := map[string]string{
		"X-Org-Id":          "acme",
		"X-User-Id":         "acme-admin-1",
		"X-User-Owner":      "acme",
		"X-User-IsOrgAdmin": "true",
	}
	hanzoOrgAdmin := map[string]string{
		"X-Org-Id":          "hanzo",
		"X-User-Id":         "hanzo-admin-1",
		"X-User-Owner":      "hanzo",
		"X-User-IsOrgAdmin": "true",
	}

	unauthorizedCallers := []struct {
		name string
		hdrs map[string]string
	}{
		{"acme plain member", acmeMemberHeaders()},
		{"acme org admin (cross-tenant)", acmeOrgAdmin},
		{"hanzo plain non-admin member", hanzoMemberHeaders()},
	}

	for _, caller := range unauthorizedCallers {
		// 1. No-op {} POST /status against zen8-adaptive-moe MUST fail 403 and NEVER exfiltrate private Zen 8 fields!
		st, body := doFrontierPOST(t, app, "/v1/zoo/models/zen8-adaptive-moe/status", caller.hdrs, map[string]any{})
		if st != http.StatusForbidden {
			t.Fatalf("%s POST zen8 /status = %d, want 403: %s", caller.name, st, body)
		}
		if strings.Contains(string(body), "Zen8Loop") || strings.Contains(string(body), "private_included") || strings.Contains(string(body), ".plebank") {
			t.Fatalf("SECURITY VIOLATION: %s exfiltrated Zen 8 internals: %s", caller.name, body)
		}

		// 2. POST /gates, POST /publish, DELETE /publish/:claim_id, and POST /updates MUST all return 403!
		if st, body := doFrontierPOST(t, app, "/v1/zoo/models/zen8-adaptive-moe/gates", caller.hdrs, ZooGateUpdateIn{
			Format: "bf16", Gates: []ZooGatePatch{{Gate: "G1", Status: "pass"}},
		}); st != http.StatusForbidden {
			t.Fatalf("%s POST zen8 /gates = %d, want 403: %s", caller.name, st, body)
		}
		if st, body := doFrontierPOST(t, app, "/v1/zoo/models/zen8-adaptive-moe/publish", caller.hdrs, ZooPublishUpdateIn{
			PublishedClaims: []ZooPublishClaimIn{{Label: "X", Value: "Y", Track: "architecture"}},
		}); st != http.StatusForbidden {
			t.Fatalf("%s POST zen8 /publish = %d, want 403: %s", caller.name, st, body)
		}
		if st, body := doFrontierMethod(t, app, http.MethodDelete, "/v1/zoo/models/zen8-adaptive-moe/publish/zen8-release-gate", caller.hdrs, nil); st != http.StatusForbidden {
			t.Fatalf("%s DELETE zen8 /publish/:id = %d, want 403: %s", caller.name, st, body)
		}
		if st, body := doFrontierPOST(t, app, "/v1/zoo/updates", caller.hdrs, ZooUpdatePostIn{
			Title: "cross-tenant spoof", Message: "should be blocked",
		}); st != http.StatusForbidden {
			t.Fatalf("%s POST /v1/zoo/updates = %d, want 403: %s", caller.name, st, body)
		}
	}

	// Validated hanzo org admin and SuperAdmin ARE admitted.
	if st, body := doFrontierPOST(t, app, "/v1/zoo/updates", hanzoOrgAdmin, ZooUpdatePostIn{
		Kind: "announcement", Title: "Authorized hanzo admin update", Message: "OK",
	}); st != http.StatusCreated {
		t.Fatalf("hanzo org admin POST /v1/zoo/updates = %d, want 201: %s", st, body)
	}
	if st, body := doFrontierPOST(t, app, "/v1/zoo/models/zen8-adaptive-moe/status", superAdminHeaders(), map[string]any{}); st != http.StatusOK {
		t.Fatalf("SuperAdmin POST zen8 /status = %d, want 200: %s", st, body)
	}
}

func TestRedTeamPrivacySanitizationAndSSEDisconnect(t *testing.T) {
	d := richSurfaceFixtureResearch()
	d.Studies = append(d.Studies, researchStudy{
		Project:  "default",
		ID:       "study-net-hygiene",
		Title:    "Hygiene check via git.hanzo.zt and localhost:8080",
		Question: "Does 100.64.12.34:2236 or node1.hanzo.zt leak?",
		Finding:  "Verified against 100.127.255.1 and localhost:9630",
		When:     "2026-12-22T00:00:00Z",
	})
	d.Runs = append(d.Runs, researchRun{
		Project:       "default",
		ID:            "run-net-hygiene",
		Benchmark:     "bench-net-hygiene",
		System:        "zen7-pro",
		Study:         "study-net-hygiene",
		When:          "2026-12-22T01:00:00Z",
		By:            "hanzo-research",
		DiscoveryKind: "confirmed_improvement",
		Completion:    "complete",
		Visibility:    "public",
		Notes:         "Dialed ssh.hanzo.zt over 100.100.42.9 and localhost:2224",
		Measures:      []ZooMeasure{{Category: "all", Metric: "accuracy", Value: 0.81}},
	})
	d.Benchmarks = append(d.Benchmarks, researchBenchmark{
		Project:  "default",
		ID:       "bench-net-hygiene",
		Title:    "Bench on api.hanzo.zt",
		Citation: "Internal citation from 100.64.0.5 and localhost:5432",
		Notes:    "Private runner 100.111.22.33 via git.hanzo.zt",
		When:     "2026-12-22T00:30:00Z",
	})

	app := mountTestApp(t, Options{
		Research:   stubResearch{data: d},
		Models:     stubModels{rows: fixtureCatalog()},
		Chain:      stubChain{snap: richSurfaceFixtureChain()},
		MemoryOnly: true,
	})
	defer func() { _ = Shutdown() }()

	// 1. Verify *.hanzo.zt, 100.64.0.0/10 CGNAT/ZT IPs, and localhost are redacted across Finding/Question/Notes/Citation.
	forbiddenNet := []string{
		"hanzo.zt", "localhost",
		"100.64.12.34", "100.127.255.1", "100.100.42.9", "100.64.0.5", "100.111.22.33",
	}
	for _, ep := range []string{"/v1/zoo/hypotheses", "/v1/zoo/benchmarks", "/v1/zoo/papers", "/v1/zoo/runs", "/v1/zoo/challenges"} {
		st, raw := doGET(t, app, ep)
		if st != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", ep, st, raw)
		}
		low := strings.ToLower(string(raw))
		for _, bad := range forbiddenNet {
			if strings.Contains(low, bad) {
				t.Errorf("SECURITY VIOLATION: public GET %s leaked %q in %s", ep, bad, raw)
			}
		}
	}

	// 2. Verify GET /v1/zoo/dashboard accurately exposes Zen 8 Genesis HF repos and strips hardcoded private Zen 8 internals.
	st, dashRaw := doGET(t, app, "/v1/zoo/dashboard")
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/dashboard = %d", st)
	}
	dash := string(dashRaw)
	for _, want := range []string{"zenlm/zen8", "zenlm/zen8-mlx-4bit"} {
		if !strings.Contains(dash, want) {
			t.Errorf("dashboard missing public Zen 8 Genesis HF repo %q", want)
		}
	}
	for _, bad := range []string{"Zen8Loop", ".plebank", "BitDelta", "0.0 GiB VRAM", "Weights Private", "weights private", "Weights remain private"} {
		if strings.Contains(dash, bad) {
			t.Errorf("dashboard leaked hardcoded private Zen 8 internal or contradictory phrasing %q", bad)
		}
	}

	// 3. Verify SSE /v1/zoo/stream cleanly exits when client disconnects (releasing sdk/bus subscription).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	if err := app.Build(); err != nil {
		t.Fatalf("app.Build: %v", err)
	}
	addr := ln.Addr().String()
	go func() { _ = app.Fiber().Listener(ln) }()
	defer func() {
		_ = Shutdown()
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer shutCancel()
		_ = app.ShutdownWithContext(shutCtx)
	}()

	reqCtx, reqCancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://"+addr+"/v1/zoo/stream", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("SSE connect: %v", err)
	}
	sc := bufio.NewScanner(resp.Body)
	if !sc.Scan() || !strings.Contains(sc.Text(), "event: connected") {
		_ = resp.Body.Close()
		reqCancel()
		t.Fatalf("expected connected frame, got %q", sc.Text())
	}
	// Disconnect client and cancel request context; subsequent publish + clean shutdown must not block or race.
	reqCancel()
	_ = resp.Body.Close()
	time.Sleep(50 * time.Millisecond)
	_, _, _ = doRequest(t, app, http.MethodPost, "/v1/zoo/families/zen/generations/zen6/updates", map[string]any{
		"kind": "release", "title": "Post-disconnect event", "visibility": "public",
	}, hanzoMemberHeaders())
}

// TestRed2CrossTenantZen8ExfiltrationBlocked proves that authenticated
// cross-tenant callers (both acme plain members AND acme org admins) as well
// as non-admin hanzo members calling ?include_private=true across EVERY Zoo
// endpoint NEVER receive unredacted global private Zen 8 data, and that
// PUT /v1/zoo/families/zen/generations/zen8 with {} fails closed with 403.
func TestRed2CrossTenantZen8ExfiltrationBlocked(t *testing.T) {
	app := mountTestApp(t, Options{
		Research:   stubResearch{data: richSurfaceFixtureResearch()},
		Models:     stubModels{rows: fixtureCatalog()},
		Chain:      stubChain{snap: richSurfaceFixtureChain()},
		MemoryOnly: true,
	})
	defer func() { _ = Shutdown() }()

	// Seed rich private Zen 8 records across tracker, audits, updates, claims, and gates as SuperAdmin.
	shaZ8 := "8888888888888888888888888888888888888888888888888888888888888888"
	if st, _, raw := doRequest(t, app, http.MethodPost, "/v1/zoo/families/zen/generations/zen8/audits", map[string]any{
		"artifact_key":  "bf16:zenlm/zen8-red2-secret",
		"format":        "BF16",
		"hf_repo":       "zenlm/zen8-red2-secret",
		"weight_sha256": shaZ8,
		"visibility":    "private",
	}, superAdminHeaders()); st != http.StatusOK {
		t.Fatalf("seed zen8 audit = %d: %s", st, raw)
	}
	if st, _, raw := doRequest(t, app, http.MethodPost, "/v1/zoo/families/zen/generations/zen8/updates", map[string]any{
		"kind": "training", "title": "Zen8Loop red2 secret update .plebank BitDelta HMEM", "visibility": "private",
	}, superAdminHeaders()); st != http.StatusOK {
		t.Fatalf("seed zen8 update = %d: %s", st, raw)
	}
	if st, raw := doFrontierPOST(t, app, "/v1/zoo/models/zen8-adaptive-moe/status", superAdminHeaders(), map[string]any{
		"owner":         "red2-internal-owner",
		"eta":           "2027-Q1-secret",
		"active_job_id": "job-zen8-red2-secret",
		"blockers":      []string{"red2-zen8-blocker"},
		"notes":         "Zen8Loop .plebank BitDelta HMEM red2 internal note",
	}); st != http.StatusOK {
		t.Fatalf("seed zen8 status = %d: %s", st, raw)
	}
	if st, raw := doFrontierPOST(t, app, "/v1/zoo/models/zen8-adaptive-moe/gates", superAdminHeaders(), ZooGateUpdateIn{
		Format: "bf16", CheckpointSHA256: shaZ8, ArtifactRevision: "rev-zen8-red2",
		Gates: []ZooGatePatch{{Gate: "G1", Status: "pass", MeasuredSHA256: shaZ8, ArtifactRevision: "rev-zen8-red2", ReceiptRef: "science://zen8-red2-gate-receipt"}},
	}); st != http.StatusOK {
		t.Fatalf("seed zen8 gate = %d: %s", st, raw)
	}
	if st, raw := doFrontierPOST(t, app, "/v1/zoo/models/zen8-adaptive-moe/publish", superAdminHeaders(), ZooPublishUpdateIn{
		PublishedClaims: []ZooPublishClaimIn{{
			ID: "zen8-red2-secret-claim", Label: "Zen8Loop internal", Value: "99.9% .plebank BitDelta HMEM", Track: "adaptive_zen8",
		}},
	}); st != http.StatusOK {
		t.Fatalf("seed zen8 publish = %d: %s", st, raw)
	}

	acmeOrgAdmin := map[string]string{
		"X-Org-Id":          "acme",
		"X-User-Id":         "acme-admin-1",
		"X-User-Owner":      "acme",
		"X-User-IsOrgAdmin": "true",
	}
	hanzoOrgAdmin := map[string]string{
		"X-Org-Id":          "hanzo",
		"X-User-Id":         "hanzo-admin-1",
		"X-User-Owner":      "hanzo",
		"X-User-IsOrgAdmin": "true",
	}

	forbiddenZen8Markers := []string{
		"Zen8Loop",
		"job-zen8-red2-secret",
		"red2-internal-owner",
		"2027-Q1-secret",
		"red2-zen8-blocker",
		"zen8-red2-secret",
		"zen8-red2-gate-receipt",
		"zen8-red2-secret-claim",
		"rev-zen8-red2",
	}
	forbiddenStrictZen8OnlyMarkers := []string{
		".plebank",
		"BitDelta",
		"HMEM",
	}

	blockedCallers := []struct {
		name        string
		hdrs        map[string]string
		crossTenant bool
	}{
		{"acme plain member", acmeMemberHeaders(), true},
		{"acme org admin", acmeOrgAdmin, true},
		{"hanzo plain non-admin member", hanzoMemberHeaders(), false},
	}

	endpoints200 := []struct {
		path              string
		strictNoSatoriRef bool
	}{
		{"/v1/zoo?include_private=true", true},
		{"/v1/zoo/models?include_private=true", false},
		{"/v1/zoo/models/zen8-adaptive-moe?include_private=true", true},
		{"/v1/zoo/generations?include_private=true", true},
		{"/v1/zoo/generations/zen8?include_private=true", true},
		{"/v1/zoo/families?include_private=true", false},
		{"/v1/zoo/families/zen?include_private=true", true},
		{"/v1/zoo/models/zen8-adaptive-moe/lineage?include_private=true", true},
		{"/v1/zoo/models/zen8-adaptive-moe/artifacts?include_private=true", true},
		{"/v1/zoo/claims?include_private=true", true},
		{"/v1/zoo/releases?include_private=true", true},
		{"/v1/zoo/receipts?include_private=true", true},
		{"/v1/zoo/updates?include_private=true", true},
		{"/v1/zoo/release-index?include_private=true", false},
	}

	for _, caller := range blockedCallers {
		for _, ep := range endpoints200 {
			st, raw := doGETHeaders(t, app, ep.path, caller.hdrs)
			if st != http.StatusOK {
				t.Fatalf("%s GET %s = %d, want 200: %s", caller.name, ep.path, st, raw)
			}
			body := string(raw)
			for _, bad := range forbiddenZen8Markers {
				if strings.Contains(body, bad) {
					t.Fatalf("RED-2 SECURITY VIOLATION: %s GET %s leaked %q: %s", caller.name, ep.path, bad, body)
				}
			}
			if ep.strictNoSatoriRef {
				for _, bad := range forbiddenStrictZen8OnlyMarkers {
					if strings.Contains(body, bad) {
						t.Fatalf("RED-2 SECURITY VIOLATION: %s GET %s leaked %q: %s", caller.name, ep.path, bad, body)
					}
				}
			}
			if caller.crossTenant && strings.Contains(body, `"private_included"`) &&
				!strings.HasPrefix(ep.path, "/v1/zoo/claims") &&
				!strings.HasPrefix(ep.path, "/v1/zoo/receipts") &&
				!strings.HasPrefix(ep.path, "/v1/zoo/updates") {
				t.Fatalf("RED-2 SECURITY VIOLATION: %s GET %s returned global visibility=private_included: %s", caller.name, ep.path, body)
			}
		}

		// /v1/zoo/models?include_private=true exposes ONLY public live_research Zen 8 metadata, NEVER private secrets/runs!
		st, rawModels := doGETHeaders(t, app, "/v1/zoo/models?include_private=true", caller.hdrs)
		if st != http.StatusOK {
			t.Fatalf("%s GET /v1/zoo/models?include_private=true = %d", caller.name, st)
		}
		for _, bad := range forbiddenZen8Markers {
			if strings.Contains(string(rawModels), bad) {
				t.Fatalf("%s GET /v1/zoo/models?include_private=true leaked %q", caller.name, bad)
			}
		}

		// Private lab track /v1/zoo/families/satori/generations/ttt?include_private=true MUST return 404!
		if st, rawTTT := doGETHeaders(t, app, "/v1/zoo/families/satori/generations/ttt?include_private=true", caller.hdrs); st != http.StatusNotFound {
			t.Fatalf("%s GET /v1/zoo/families/satori/generations/ttt?include_private=true = %d, want 404: %s", caller.name, st, rawTTT)
		}

		// Strict shape checks on direct Zen 8 endpoints:
		st, rawM8 := doGETHeaders(t, app, "/v1/zoo/models/zen8-adaptive-moe?include_private=true", caller.hdrs)
		if st != http.StatusOK {
			t.Fatalf("%s GET zen8-adaptive-moe = %d", caller.name, st)
		}
		var m8 map[string]any
		_ = json.Unmarshal(rawM8, &m8)
		if m8["visibility"] != "public" {
			t.Fatalf("%s zen8-adaptive-moe visibility = %v, want public", caller.name, m8["visibility"])
		}
		if m8["provenance"] != nil || m8["updates"] != nil {
			t.Fatalf("%s zen8-adaptive-moe leaked provenance/updates: %s", caller.name, rawM8)
		}

		for _, subEp := range []string{
			"/v1/zoo/models/zen8-adaptive-moe/lineage?include_private=true",
			"/v1/zoo/models/zen8-adaptive-moe/artifacts?include_private=true",
		} {
			st, rawSub := doGETHeaders(t, app, subEp, caller.hdrs)
			if st != http.StatusOK {
				t.Fatalf("%s GET %s = %d", caller.name, subEp, st)
			}
			var obj map[string]any
			_ = json.Unmarshal(rawSub, &obj)
			if len(obj) != 4 || obj["status"] != "private_research" {
				t.Fatalf("%s GET %s must emit only 4 redacted fields, got: %s", caller.name, subEp, rawSub)
			}
		}

		// /v1/zoo/families/zen/generations/zen8?include_private=true returns ONLY public live_research (NEVER private_included, private audits, or private updates)!
		st, rawFamZ8 := doGETHeaders(t, app, "/v1/zoo/families/zen/generations/zen8?include_private=true", caller.hdrs)
		if st != http.StatusOK {
			t.Fatalf("%s GET /v1/zoo/families/zen/generations/zen8?include_private=true = %d, want 200: %s", caller.name, st, rawFamZ8)
		}
		var famZ8Out GenerationDetailOut
		_ = json.Unmarshal(rawFamZ8, &famZ8Out)
		if famZ8Out.Visibility != "public" || famZ8Out.Generation.Stage != "live_research" || famZ8Out.Generation.Gate.Certified {
			t.Fatalf("%s GET zen8 must be public live_research uncertified, got vis=%q stage=%q cert=%v", caller.name, famZ8Out.Visibility, famZ8Out.Generation.Stage, famZ8Out.Generation.Gate.Certified)
		}
		if len(famZ8Out.Audits) != 0 || len(famZ8Out.RecentUpdates) != 0 {
			t.Fatalf("%s GET zen8 leaked private audits (%d) or updates (%d)", caller.name, len(famZ8Out.Audits), len(famZ8Out.RecentUpdates))
		}
		for _, bad := range append(append([]string{}, forbiddenZen8Markers...), forbiddenStrictZen8OnlyMarkers...) {
			if strings.Contains(string(rawFamZ8), bad) {
				t.Fatalf("RED-2 SECURITY VIOLATION: %s GET zen8 leaked %q: %s", caller.name, bad, rawFamZ8)
			}
		}

		// /v1/zoo/families/zen?include_private=true exposes zen8 as public live_research and NEVER private generations!
		st, rawFamZen := doGETHeaders(t, app, "/v1/zoo/families/zen?include_private=true", caller.hdrs)
		if st != http.StatusOK {
			t.Fatalf("%s GET /v1/zoo/families/zen?include_private=true = %d", caller.name, st)
		}
		var famZen FamilyDetailOut
		_ = json.Unmarshal(rawFamZen, &famZen)
		for _, g := range famZen.Family.Generations {
			if isPrivateVisibility(g.Visibility) {
				t.Fatalf("%s GET /v1/zoo/families/zen?include_private=true leaked private generation %q", caller.name, g.ID)
			}
		}

		// No-op {} PUT /v1/zoo/families/zen/generations/zen8 MUST return 403 Forbidden and ZERO Zen 8 internals!
		st, _, rawPut := doRequest(t, app, http.MethodPut, "/v1/zoo/families/zen/generations/zen8", map[string]any{}, caller.hdrs)
		if st != http.StatusForbidden {
			t.Fatalf("%s PUT /v1/zoo/families/zen/generations/zen8 {} = %d, want 403: %s", caller.name, st, rawPut)
		}
		for _, bad := range forbiddenZen8Markers {
			if strings.Contains(string(rawPut), bad) {
				t.Fatalf("RED-2 SECURITY VIOLATION: %s PUT zen8 leaked %q: %s", caller.name, bad, rawPut)
			}
		}
		if st, _, raw := doRequest(t, app, http.MethodPost, "/v1/zoo/families/zen/generations/zen8/updates", map[string]any{"kind": "note", "title": "x"}, caller.hdrs); st != http.StatusForbidden {
			t.Fatalf("%s POST zen8/updates = %d, want 403: %s", caller.name, st, raw)
		}
		if st, _, raw := doRequest(t, app, http.MethodPost, "/v1/zoo/families/zen/generations/zen8/audits", map[string]any{"format": "BF16", "hf_repo": "x/y", "weight_sha256": shaZ8}, caller.hdrs); st != http.StatusForbidden {
			t.Fatalf("%s POST zen8/audits = %d, want 403: %s", caller.name, st, raw)
		}
		if st, _, raw := doRequest(t, app, http.MethodPost, "/v1/zoo/families/zen/generations/zen8/claim", map[string]any{"holder": "attacker"}, caller.hdrs); st != http.StatusForbidden {
			t.Fatalf("%s POST zen8/claim = %d, want 403: %s", caller.name, st, raw)
		}
		if caller.crossTenant {
			if st, _, raw := doRequest(t, app, http.MethodPut, "/v1/zoo/families/zen/generations/zen7", map[string]any{}, caller.hdrs); st != http.StatusForbidden {
				t.Fatalf("%s PUT zen7 {} = %d, want 403: %s", caller.name, st, raw)
			}
		}
	}

	// Authorized callers (hanzoOrgAdmin and SuperAdmin) STILL receive full private Zen 8 data and can PUT zen8.
	for _, okCaller := range []struct {
		name string
		hdrs map[string]string
	}{
		{"hanzo org admin", hanzoOrgAdmin},
		{"superadmin", superAdminHeaders()},
	} {
		st, raw := doGETHeaders(t, app, "/v1/zoo/models/zen8-adaptive-moe?include_private=true", okCaller.hdrs)
		if st != http.StatusOK || !strings.Contains(string(raw), "job-zen8-red2-secret") {
			t.Fatalf("%s GET zen8-adaptive-moe?include_private=true = %d (missing private data): %s", okCaller.name, st, raw)
		}
		st, rawFam := doGETHeaders(t, app, "/v1/zoo/families/zen/generations/zen8?include_private=true", okCaller.hdrs)
		if st != http.StatusOK || !strings.Contains(string(rawFam), `"private_included"`) {
			t.Fatalf("%s GET families/zen/generations/zen8?include_private=true = %d: %s", okCaller.name, st, rawFam)
		}
		st, _, rawPut := doRequest(t, app, http.MethodPut, "/v1/zoo/families/zen/generations/zen8", map[string]any{}, okCaller.hdrs)
		if st != http.StatusOK {
			t.Fatalf("%s PUT families/zen/generations/zen8 {} = %d, want 200: %s", okCaller.name, st, rawPut)
		}
	}
}
