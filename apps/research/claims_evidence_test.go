package research

import (
	"fmt"
	"net/http"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
)

// claimsList reads GET /v1/research/claims and returns the claim rows.
func claimsList(t *testing.T, do func(method, path string, body any) (int, map[string]any), query string) []map[string]any {
	t.Helper()
	code, m := do(http.MethodGet, "/v1/research/claims"+query, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/research/claims%s status=%d body=%v", query, code, m)
	}
	rows, _ := m["data"].([]any)
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.(map[string]any))
	}
	if total, ok := m["total"].(float64); !ok || int(total) != len(out) {
		t.Fatalf("GET /v1/research/claims%s total=%v, want %d", query, m["total"], len(out))
	}
	return out
}

func strs(v any) []string {
	xs, _ := v.([]any)
	out := make([]string, 0, len(xs))
	for _, x := range xs {
		out = append(out, fmt.Sprint(x))
	}
	return out
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestClaimsEvidenceIDs covers issue #131: POST /v1/research/claims ties a claim
// to ledger evidence ids that exist in /v1/research/evidence, rejects unknown
// ids, and GET /v1/research/claims returns the linked ids and filters by
// evidence id and by status.
func TestClaimsEvidenceIDs(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountResearch(t)
		do := func(method, path string, body any) (int, map[string]any) {
			return doAs(t, app, method, path, "acme", "alice", "claims-lab", body)
		}

		// Two ledger evidence versions.
		var evIDs []string
		for i, uri := range []string{"doc://claims/ledger-a", "doc://claims/ledger-b"} {
			code, ev := do(http.MethodPost, "/v1/research/evidence", map[string]any{
				"uri": uri, "kind": "document", "content": map[string]any{"n": i},
			})
			if code != http.StatusOK {
				t.Fatalf("POST evidence %s status=%d body=%v", uri, code, ev)
			}
			id, _ := ev["id"].(string)
			if len(id) < 4 || id[:3] != "ev_" {
				t.Fatalf("evidence id %q is not ev_...", id)
			}
			evIDs = append(evIDs, id)
		}

		nTotal := 10
		code, m := do(http.MethodPost, serverRuns, runBatch{Runs: []Run{
			{ID: "claims-run-1", Benchmark: "swe-bench-verified", Split: "test", System: "gen-a",
				Questions: &nTotal, Answered: &nTotal, Ended: "2026-11-22T01:00:00Z",
				Measures: []Measure{{Category: "all", Metric: "pass@1", Value: 0.7}}},
			{ID: "claims-run-2", Benchmark: "swe-bench-verified", Split: "test", System: "gen-b",
				Questions: &nTotal, Answered: &nTotal, Ended: "2026-11-22T02:00:00Z",
				Measures: []Measure{{Category: "all", Metric: "pass@1", Value: 0.6}}},
			{ID: "claims-run-3", Benchmark: "swe-bench-verified", Split: "test", System: "gen-c",
				Questions: &nTotal, Answered: &nTotal, Ended: "2026-11-22T03:00:00Z",
				Measures: []Measure{{Category: "all", Metric: "pass@1", Value: 0.5}}},
		}})
		if code != http.StatusOK {
			t.Fatalf("POST runs status=%d body=%v", code, m)
		}

		// Create: evidence_ids naming filed evidence are accepted and linked.
		code, c1 := do(http.MethodPost, "/v1/research/claims", map[string]any{
			"run_id": "claims-run-1", "mode": "exploratory", "metric": "pass@1", "effect_size": 0.02,
			"evidence_ids": []string{evIDs[0], evIDs[1]},
		})
		if code != http.StatusOK {
			t.Fatalf("POST claim with evidence_ids status=%d body=%v", code, c1)
		}
		if got := strs(c1["evidence_refs"]); !sameStrings(got, evIDs) {
			t.Fatalf("created claim evidence_refs=%v, want %v", got, evIDs)
		}
		if c1["status"] != "unreplicated" || c1["claim_id"] == "" {
			t.Fatalf("created claim id/status: %v", c1)
		}
		id1 := c1["claim_id"].(string)

		// Create: an ev_... id in evidence_refs is linked the same way, and an
		// artifact digest beside it is kept.
		artifact := "sha256:" + "ab12"
		code, c2 := do(http.MethodPost, "/v1/research/claims", map[string]any{
			"run_id": "claims-run-2", "mode": "exploratory", "metric": "pass@1", "effect_size": 0.01,
			"evidence_refs": []string{artifact, evIDs[1]},
		})
		if code != http.StatusOK {
			t.Fatalf("POST claim with evidence_refs status=%d body=%v", code, c2)
		}
		if got := strs(c2["evidence_refs"]); !sameStrings(got, []string{artifact, evIDs[1]}) {
			t.Fatalf("claim 2 evidence_refs=%v", got)
		}
		id2 := c2["claim_id"].(string)

		// Create: a claim naming no evidence still files, as before.
		code, c3 := do(http.MethodPost, "/v1/research/claims", map[string]any{
			"run_id": "claims-run-3", "mode": "exploratory", "metric": "pass@1", "effect_size": 0.03,
		})
		if code != http.StatusOK {
			t.Fatalf("POST claim without evidence status=%d body=%v", code, c3)
		}
		if got := strs(c3["evidence_refs"]); len(got) != 0 {
			t.Fatalf("claim 3 evidence_refs=%v, want none", got)
		}

		// Validation: unknown evidence ids are refused and nothing is written.
		unknown := "ev_00000000000000000000000000000000"
		for name, body := range map[string]map[string]any{
			"unknown evidence_ids": {"evidence_ids": []string{evIDs[0], unknown}},
			"unknown ev_ ref":      {"evidence_refs": []string{unknown}},
			"malformed id":         {"evidence_ids": []string{"sha256:not-an-evidence-id"}},
		} {
			body["run_id"], body["mode"], body["metric"] = "claims-run-3", "exploratory", "cost_usd"
			code, m := do(http.MethodPost, "/v1/research/claims", body)
			if code != http.StatusUnprocessableEntity {
				t.Fatalf("%s: status=%d body=%v, want 422", name, code, m)
			}
		}
		if rows := claimsList(t, do, ""); len(rows) != 3 {
			t.Fatalf("after refused writes listing has %d claims, want 3", len(rows))
		}

		// Evidence filed in another org is not visible here.
		code, other := doAs(t, app, http.MethodPost, "/v1/research/evidence", "other", "mallory", "claims-lab", map[string]any{
			"uri": "doc://claims/other-org", "kind": "document", "content": map[string]any{"n": 9},
		})
		if code != http.StatusOK {
			t.Fatalf("POST other-org evidence status=%d body=%v", code, other)
		}
		code, m = do(http.MethodPost, "/v1/research/claims", map[string]any{
			"run_id": "claims-run-3", "mode": "exploratory", "metric": "cost_usd",
			"evidence_ids": []string{other["id"].(string)},
		})
		if code != http.StatusUnprocessableEntity {
			t.Fatalf("other-org evidence id: status=%d body=%v, want 422", code, m)
		}

		// List: every claim carries its linked ev ids among evidence_refs.
		rows := claimsList(t, do, "")
		if len(rows) != 3 {
			t.Fatalf("listing has %d claims, want 3", len(rows))
		}
		linked := map[string][]string{}
		for _, r := range rows {
			linked[r["claim_id"].(string)] = strs(r["evidence_refs"])
		}
		if !sameStrings(linked[id1], evIDs) {
			t.Fatalf("listed claim %s evidence_refs=%v, want %v", id1, linked[id1], evIDs)
		}

		// Filter by evidence id.
		rows = claimsList(t, do, "?evidence_id="+evIDs[0])
		if len(rows) != 1 || rows[0]["claim_id"] != id1 {
			t.Fatalf("filter evidence_id=%s returned %v, want only %s", evIDs[0], rows, id1)
		}
		rows = claimsList(t, do, "?evidence_id="+evIDs[1])
		got := map[string]bool{}
		for _, r := range rows {
			got[r["claim_id"].(string)] = true
		}
		if len(rows) != 2 || !got[id1] || !got[id2] {
			t.Fatalf("filter evidence_id=%s returned %v, want %s and %s", evIDs[1], rows, id1, id2)
		}
		if rows = claimsList(t, do, "?evidence_id="+unknown); len(rows) != 0 {
			t.Fatalf("filter unknown evidence id returned %d claims, want 0", len(rows))
		}

		// Filter by status, alone and combined with evidence id.
		if rows = claimsList(t, do, "?status=unreplicated"); len(rows) != 3 {
			t.Fatalf("filter status=unreplicated returned %d, want 3", len(rows))
		}
		if rows = claimsList(t, do, "?status=replicated"); len(rows) != 0 {
			t.Fatalf("filter status=replicated returned %d, want 0", len(rows))
		}
		rows = claimsList(t, do, "?status=unreplicated&evidence_id="+evIDs[0])
		if len(rows) != 1 || rows[0]["claim_id"] != id1 {
			t.Fatalf("combined filter returned %v, want only %s", rows, id1)
		}
		if rows = claimsList(t, do, "?status=replicated&evidence_id="+evIDs[0]); len(rows) != 0 {
			t.Fatalf("combined filter with status=replicated returned %d, want 0", len(rows))
		}
	})
}
