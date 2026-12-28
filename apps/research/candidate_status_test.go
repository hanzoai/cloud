package research

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/harness/sqltest"
)

func b64JSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal artifact: %v", err)
	}
	return base64.StdEncoding.EncodeToString(b)
}

// TestCandidatesStatusReleaseMatrix verifies GET /v1/research/candidates/status
// end-to-end:
//  1. Canonical DAG lineage (BF16 Master -> Coder -> Cyber (+Align) -> NVFP4)
//     with derived family, variant, format, quant, parent_sha256, and 12/12 fresh
//     gates passes cleanly to readiness="qualified".
//  2. Legacy Dec 23 receipts and checkpoint_sha256 mismatches are NEVER green:
//     they downgrade strictly to status="stale" with explicit stale_reason and
//     put rerun_stale_gates on path_to_qualified.
//  3. Missing family provenance flags missing_provenance=true, fails G12, and
//     prepends fix_provenance on path_to_qualified.
//  4. Live gpu-jobs (from /v1/workflow) and dispatch jobs join cleanly onto
//     matching candidates and top-level counters.
//  5. PTQ1_0 G11 failure produces a BF16-teacher QAT recovery step.
func TestCandidatesStatusReleaseMatrix(t *testing.T) {
	origClock := candidateStatusClock
	origFetcher := liveFleetFetcher
	t.Cleanup(func() {
		candidateStatusClock = origClock
		liveFleetFetcher = origFetcher
	})

	fixedNow := time.Date(2026, 12, 28, 6, 0, 0, 0, time.UTC)
	freshTS := fixedNow.Add(-5 * time.Minute).Format(time.RFC3339)
	candidateStatusClock = func() time.Time { return fixedNow }

	pct := 62.5
	liveFleetFetcher = func(_ context.Context, _ string, _ time.Time) ([]LiveFleetWorker, []LiveQueueJob) {
		return []LiveFleetWorker{{ID: "dgx-1", Hostname: "dgx", Status: "online", GPUs: []string{"NVIDIA GB10"}}},
			[]LiveQueueJob{
				{
					ID:          "gpu-job-zen7-coder-gate",
					Source:      "gpu-jobs",
					Type:        "research.bench",
					Status:      "running",
					Worker:      "dgx",
					ZooFamily:   "zen7",
					Model:       "zen7-35b-a3b-coder-nvfp4",
					Label:       "hanzo-gate 12/12 zen7 coder",
					Phase:       "gate",
					ProgressPct: &pct,
					Message:     "running G7 tool_use + G10 long_context",
					StartedAt:   "2026-12-28T05:45:00Z",
				},
			}
	}

	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountResearch(t)

		masterDigest := "sha256:" + strings.Repeat("a", 64)
		coderDigest := "sha256:" + strings.Repeat("b", 64)
		miniDigest := "sha256:" + strings.Repeat("c", 64)
		orphanDigest := "sha256:" + strings.Repeat("d", 64)
		wrongDigest := "sha256:" + strings.Repeat("9", 64)

		// 1. Propose Zen 7 BF16 Master candidate ("root" parent).
		code, masterCand := doAs(t, app, http.MethodPost, "/v1/research/candidates", "hanzo", "alice", "zen7-release", EvolutionCandidate{
			ParentIDs:       []string{"root"},
			MutationSurface: "model.adapter",
			ArtifactDigest:  masterDigest,
			DiffRef:         "sha256:" + strings.Repeat("1", 64),
			GateRef:         "zen7-35b-a3b-bf16-hanzo-gate@1.0.0",
		})
		if code != http.StatusOK {
			t.Fatalf("propose master status=%d body=%v", code, masterCand)
		}
		masterID := masterCand["candidate_id"].(string)

		// Upload a fresh 12/12 PASS gate receipt matching masterDigest & post-Dec-24 timestamp.
		freshGates := make([]map[string]any, 0, 12)
		for _, g := range canonicalCandidateGates {
			freshGates = append(freshGates, map[string]any{
				"gate":   g.Gate,
				"name":   g.Name,
				"status": "pass",
				"score":  1.0,
				"detail": "fresh hanzo-gate pass",
			})
		}
		code, freshArt := doAs(t, app, http.MethodPost, "/v1/research/artifacts", "hanzo", "bob", "zen7-release", ResearchArtifact{
			Kind:       "report",
			ArtifactID: "hanzo-gate-zen7-bf16",
			MediaType:  "application/json",
			Content: b64JSON(t, map[string]any{
				"family":            "zen7",
				"variant":           "flagship",
				"format":            "bf16",
				"quant":             "bf16",
				"checkpoint_sha256": masterDigest,
				"measured_at":       freshTS,
				"gates":             freshGates,
			}),
		})
		if code != http.StatusOK {
			t.Fatalf("upload fresh receipt status=%d body=%v", code, freshArt)
		}
		freshRef := freshArt["ref"].(string)

		// Independently qualify master candidate with bob.
		code, qualResp := doAs(t, app, http.MethodPost, "/v1/research/candidates/"+masterID+"/qualify", "hanzo", "bob", "zen7-release", map[string]any{
			"evidence_refs": []string{freshRef},
			"product_fitness": map[string]any{
				"verified_success":     0.95,
				"robustness":           0.92,
				"safety":               1.0,
				"cost_per_success_usd": 0.02,
				"latency_p50_ms":       120,
			},
		})
		if code != http.StatusOK {
			t.Fatalf("qualify master status=%d body=%v", code, qualResp)
		}

		// 2. Propose Zen 7 Coder NVFP4 candidate derived from masterID, with:
		//    - G1..G3 fresh pass
		//    - G4 stale (Dec 23 legacy receipt!)
		//    - G5 stale (SHA-256 mismatch against coderDigest!)
		//    - G6..G12 missing
		code, staleArt := doAs(t, app, http.MethodPost, "/v1/research/artifacts", "hanzo", "bob", "zen7-release", ResearchArtifact{
			Kind:       "report",
			ArtifactID: "hanzo-gate-zen7-coder-mixed",
			MediaType:  "application/json",
			Content: b64JSON(t, map[string]any{
				"family":            "zen7",
				"variant":           "coder",
				"format":            "nvfp4",
				"quant":             "nvfp4",
				"checkpoint_sha256": coderDigest,
				"measured_at":       freshTS,
				"gates": []map[string]any{
					{"gate": "G1", "status": "pass", "detail": "identity clean"},
					{"gate": "G2", "status": "pass", "detail": "privacy clean"},
					{"gate": "G3", "status": "pass", "detail": "leadership clean"},
					{"gate": "G4", "status": "pass", "measured_at": "2026-12-23T18:00:00Z", "detail": "old Dec 23 propaganda receipt"},
					{"gate": "G5", "status": "pass", "measured_sha256": wrongDigest, "detail": "copied from prior build"},
				},
			}),
		})
		if code != http.StatusOK {
			t.Fatalf("upload stale receipt status=%d body=%v", code, staleArt)
		}
		staleRef := staleArt["ref"].(string)

		code, coderCand := doAs(t, app, http.MethodPost, "/v1/research/candidates", "hanzo", "alice", "zen7-release", EvolutionCandidate{
			ParentIDs:       []string{masterID},
			MutationSurface: "model.adapter",
			ArtifactDigest:  coderDigest,
			DiffRef:         "sha256:" + strings.Repeat("2", 64),
			GateRef:         "zen7-35b-a3b-coder-nvfp4-hanzo-gate@1.0.0",
			EvidenceRefs:    []string{staleRef},
		})
		if code != http.StatusOK {
			t.Fatalf("propose coder status=%d body=%v", code, coderCand)
		}
		coderID := coderCand["candidate_id"].(string)

		// 3. Propose Zen 6 Mini PTQ1_0 candidate with failing G11 quant_parity.
		code, miniArt := doAs(t, app, http.MethodPost, "/v1/research/artifacts", "hanzo", "bob", "zen6-release", ResearchArtifact{
			Kind:       "report",
			ArtifactID: "hanzo-gate-zen6-mini-ptq1",
			MediaType:  "application/json",
			Content: b64JSON(t, map[string]any{
				"family":            "zen6",
				"variant":           "mini",
				"format":            "gguf-ptq1_0",
				"quant":             "ptq1_0",
				"checkpoint_sha256": miniDigest,
				"measured_at":       freshTS,
				"gates": []map[string]any{
					{"gate": "G1", "status": "pass"},
					{"gate": "G11", "status": "fail", "score": 0.42, "detail": "zero-shot PTQ1_0 logit drift without QAT"},
				},
			}),
		})
		if code != http.StatusOK {
			t.Fatalf("upload mini receipt status=%d body=%v", code, miniArt)
		}
		code, miniCand := doAs(t, app, http.MethodPost, "/v1/research/candidates", "hanzo", "alice", "zen6-release", EvolutionCandidate{
			ParentIDs:       []string{"root"},
			MutationSurface: "model.adapter",
			ArtifactDigest:  miniDigest,
			DiffRef:         "sha256:" + strings.Repeat("3", 64),
			GateRef:         "zen6-mini-9b-ptq1_0-hanzo-gate@1.0.0",
			EvidenceRefs:    []string{miniArt["ref"].(string)},
		})
		if code != http.StatusOK {
			t.Fatalf("propose mini status=%d body=%v", code, miniCand)
		}
		miniID := miniCand["candidate_id"].(string)

		// 4. Propose a candidate with NO model family metadata anywhere -> must flag missing_provenance!
		code, orphanCand := doAs(t, app, http.MethodPost, "/v1/research/candidates", "hanzo", "alice", "scratch-lab", EvolutionCandidate{
			ParentIDs:       []string{"root"},
			MutationSurface: "model.adapter",
			ArtifactDigest:  orphanDigest,
			DiffRef:         "sha256:" + strings.Repeat("4", 64),
			GateRef:         "unnamed-experiment-gate@1.0.0",
		})
		if code != http.StatusOK {
			t.Fatalf("propose orphan status=%d body=%v", code, orphanCand)
		}
		orphanID := orphanCand["candidate_id"].(string)

		// Query GET /v1/research/candidates/status across the org!
		code, body := doAs(t, app, http.MethodGet, "/v1/research/candidates/status", "hanzo", "alice", "", nil)
		if code != http.StatusOK {
			t.Fatalf("GET /v1/research/candidates/status status=%d body=%v", code, body)
		}
		if int(body["total"].(float64)) != 4 {
			t.Fatalf("want total=4 candidates, got %v", body["total"])
		}
		sum := body["summary"].(map[string]any)
		if int(sum["qualified"].(float64)) != 1 {
			t.Fatalf("want summary.qualified=1, got %v", sum)
		}
		if int(sum["blocked"].(float64)) != 3 {
			t.Fatalf("want summary.blocked=3 (coder stale, mini G11 fail, orphan missing provenance), got %v", sum)
		}
		if int(sum["active_gpu_jobs"].(float64)) != 1 {
			t.Fatalf("want summary.active_gpu_jobs=1, got %v", sum)
		}
		if int(sum["stale_candidates"].(float64)) != 1 {
			t.Fatalf("want summary.stale_candidates=1, got %v", sum)
		}
		if int(sum["missing_provenance_candidates"].(float64)) != 1 {
			t.Fatalf("want summary.missing_provenance_candidates=1, got %v", sum)
		}

		rows := body["data"].([]any)
		byID := map[string]map[string]any{}
		for _, r := range rows {
			m := r.(map[string]any)
			byID[m["candidate_id"].(string)] = m
		}

		// Verify Master: 12/12 pass, qualified, parent_sha256="root".
		mMaster := byID[masterID]
		if mMaster["family"] != "zen7" || mMaster["format"] != "bf16" || mMaster["parent_sha256"] != "root" {
			t.Fatalf("unexpected master provenance: %v", mMaster)
		}
		if int(mMaster["gates_passed"].(float64)) != 12 || int(mMaster["gates_total"].(float64)) != 12 {
			t.Fatalf("want master 12/12 pass, got %v/%v", mMaster["gates_passed"], mMaster["gates_total"])
		}
		if mMaster["readiness"] != "qualified" {
			t.Fatalf("want master readiness=qualified, got %v", mMaster["readiness"])
		}

		// Verify Coder: parent_sha256 resolves to masterDigest, G4 & G5 downgraded to STALE, active GPU job joined!
		mCoder := byID[coderID]
		if mCoder["family"] != "zen7" || mCoder["variant"] != "coder" || mCoder["format"] != "nvfp4" || mCoder["parent_sha256"] != masterDigest {
			t.Fatalf("unexpected coder provenance: family=%v variant=%v format=%v parent_sha256=%v",
				mCoder["family"], mCoder["variant"], mCoder["format"], mCoder["parent_sha256"])
		}
		if int(mCoder["gates_passed"].(float64)) != 3 || int(mCoder["gates_stale"].(float64)) != 2 || int(mCoder["gates_missing"].(float64)) != 7 {
			t.Fatalf("unexpected coder gate counts: pass=%v stale=%v missing=%v",
				mCoder["gates_passed"], mCoder["gates_stale"], mCoder["gates_missing"])
		}
		if mCoder["readiness"] != "blocked" {
			t.Fatalf("coder with stale receipts must be blocked, got %v", mCoder["readiness"])
		}
		coderMatrix := mCoder["gate_matrix"].([]any)
		if len(coderMatrix) != 12 {
			t.Fatalf("want 12 slots in gate_matrix, got %d", len(coderMatrix))
		}
		g4 := coderMatrix[3].(map[string]any)
		g5 := coderMatrix[4].(map[string]any)
		if g4["status"] != "stale" || !strings.Contains(g4["stale_reason"].(string), "2026-12-24") {
			t.Fatalf("G4 Dec 23 receipt must be downgraded to stale with cutoff reason, got %v", g4)
		}
		if g5["status"] != "stale" || !strings.Contains(g5["stale_reason"].(string), "checkpoint_sha256 mismatch") {
			t.Fatalf("G5 SHA-mismatched receipt must be downgraded to stale, got %v", g5)
		}
		coderJobs := mCoder["active_jobs"].([]any)
		if len(coderJobs) != 1 || coderJobs[0].(map[string]any)["id"] != "gpu-job-zen7-coder-gate" {
			t.Fatalf("expected active gpu-job joined on coder candidate, got %v", coderJobs)
		}
		coderPath := mCoder["path_to_qualified"].([]any)
		foundRerunStale := false
		for _, step := range coderPath {
			if step.(map[string]any)["code"] == "rerun_stale_gates" {
				foundRerunStale = true
			}
		}
		if !foundRerunStale {
			t.Fatalf("expected rerun_stale_gates step in coder path_to_qualified, got %v", coderPath)
		}

		// Verify Zen 6 Mini PTQ1_0: G11 fail -> BF16-teacher KL/STE QAT recovery action.
		mMini := byID[miniID]
		if mMini["family"] != "zen6" || mMini["format"] != "gguf-ptq1_0" || mMini["quant"] != "ptq1_0" {
			t.Fatalf("unexpected mini provenance: %v", mMini)
		}
		if int(mMini["gates_failed"].(float64)) != 1 {
			t.Fatalf("want mini gates_failed=1, got %v", mMini["gates_failed"])
		}
		miniPath := mMini["path_to_qualified"].([]any)
		if len(miniPath) == 0 || !strings.Contains(miniPath[0].(map[string]any)["action"].(string), "QAT") {
			t.Fatalf("expected PTQ1_0 QAT recovery hint on step 1, got %v", miniPath)
		}

		// Verify Orphan: missing family -> missing_provenance=true, G12 fail, step 1 fix_provenance.
		mOrphan := byID[orphanID]
		if mOrphan["family"] != "unknown" || mOrphan["missing_provenance"] != true {
			t.Fatalf("expected orphan missing_provenance=true & family=unknown, got %v", mOrphan)
		}
		orphanMatrix := mOrphan["gate_matrix"].([]any)
		if orphanMatrix[11].(map[string]any)["status"] != "fail" {
			t.Fatalf("expected G12 packaging fail when provenance missing, got %v", orphanMatrix[11])
		}
		orphanPath := mOrphan["path_to_qualified"].([]any)
		if len(orphanPath) == 0 || orphanPath[0].(map[string]any)["code"] != "fix_provenance" {
			t.Fatalf("expected fix_provenance as step 1 for orphan, got %v", orphanPath)
		}

		// Verify family filter (?family=zen7) narrows to master + coder only.
		code, famFiltered := doAs(t, app, http.MethodGet, "/v1/research/candidates/status?family=zen7", "hanzo", "alice", "", nil)
		if code != http.StatusOK || int(famFiltered["total"].(float64)) != 2 {
			t.Fatalf("GET ?family=zen7 status=%d total=%v", code, famFiltered["total"])
		}

		// Verify invalid max_receipt_age_hours returns 422.
		code, _ = doAs(t, app, http.MethodGet, "/v1/research/candidates/status?max_receipt_age_hours=-5", "hanzo", "alice", "", nil)
		if code != http.StatusUnprocessableEntity {
			t.Fatalf("want 422 for negative max_receipt_age_hours, got %d", code)
		}
	})
}
