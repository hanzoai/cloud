package research

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/harness/sqltest"
	"zap-proto.io/zip"
)

func doWithHeaders(t *testing.T, app *zip.App, method, path, org, proj string, body any, headers map[string]string) (int, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if org != "" {
		req.Header.Set("X-Org-Id", org)
		req.Header.Set("X-User-Id", "u-"+org)
	}
	if proj != "" {
		req.Header.Set("X-Project-Id", proj)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestRunsDefaultNewestFirstAndSortOrders(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountResearch(t)

		runs := []Run{
			{ID: "a-oldest", Benchmark: "gpqa", System: "s1", When: "2026-12-01T10:00:00Z"},
			{ID: "z-mid-b", Benchmark: "gpqa", System: "s1", When: "2026-12-10T10:00:00Z"},
			{ID: "b-mid-a", Benchmark: "gpqa", System: "s1", When: "2026-12-10T10:00:00Z"},
			{ID: "m-newer", Benchmark: "gpqa", System: "s1", When: "2026-12-20T10:00:00Z"},
			{ID: "c-ended-only", Benchmark: "gpqa", System: "s1", Ended: "2026-12-25T10:00:00Z"},
			{ID: "d-no-ts", Benchmark: "gpqa", System: "s1"},
		}
		if code, m := do(t, app, http.MethodPost, serverRuns, "hanzo", "science", runBatch{Runs: runs}); code != http.StatusOK {
			t.Fatalf("seed runs: %d %v", code, m)
		}

		// Default GET /v1/research/runs is newest-first with deterministic (project, id) tie-break
		// and runs without timestamps ordered after timestamped runs.
		wantNewest := []string{"c-ended-only", "m-newer", "b-mid-a", "z-mid-b", "a-oldest", "d-no-ts"}
		for _, q := range []string{"", "sort=newest", "sort=when_desc", "sort=created_at_desc"} {
			url := "/v1/research/runs"
			if q != "" {
				url += "?" + q
			}
			code, m := do(t, app, http.MethodGet, url, "hanzo", "science", nil)
			if code != http.StatusOK || !slices.Equal(ids(m), wantNewest) {
				t.Fatalf("GET %s = %d %v, want %v", url, code, ids(m), wantNewest)
			}
		}

		// Explicit sort=oldest (when_asc).
		wantOldest := []string{"a-oldest", "b-mid-a", "z-mid-b", "m-newer", "c-ended-only", "d-no-ts"}
		code, m := do(t, app, http.MethodGet, "/v1/research/runs?sort=oldest", "hanzo", "science", nil)
		if code != http.StatusOK || !slices.Equal(ids(m), wantOldest) {
			t.Fatalf("sort=oldest = %d %v, want %v", code, ids(m), wantOldest)
		}

		// Explicit sort=id (legacy alphabetical order) and sort=id_desc.
		wantIDAsc := []string{"a-oldest", "b-mid-a", "c-ended-only", "d-no-ts", "m-newer", "z-mid-b"}
		code, m = do(t, app, http.MethodGet, "/v1/research/runs?sort=id", "hanzo", "science", nil)
		if code != http.StatusOK || !slices.Equal(ids(m), wantIDAsc) {
			t.Fatalf("sort=id = %d %v, want %v", code, ids(m), wantIDAsc)
		}
		wantIDDesc := []string{"z-mid-b", "m-newer", "d-no-ts", "c-ended-only", "b-mid-a", "a-oldest"}
		code, m = do(t, app, http.MethodGet, "/v1/research/runs?sort=id_desc", "hanzo", "science", nil)
		if code != http.StatusOK || !slices.Equal(ids(m), wantIDDesc) {
			t.Fatalf("sort=id_desc = %d %v, want %v", code, ids(m), wantIDDesc)
		}

		// Invalid sort returns 422.
		if code, _ := do(t, app, http.MethodGet, "/v1/research/runs?sort=random", "hanzo", "science", nil); code != http.StatusUnprocessableEntity {
			t.Fatalf("invalid sort status=%d, want 422", code)
		}

		// Cursor pagination walks every page deterministically in newest-first and oldest-first order.
		gotNewest, _, pages := walk(t, app, "limit=2", "hanzo")
		if !slices.Equal(gotNewest, wantNewest) || pages != 3 {
			t.Fatalf("newest cursor walk = %v in %d pages, want %v in 3", gotNewest, pages, wantNewest)
		}
		gotOldest, _, pages := walk(t, app, "limit=2&sort=oldest", "hanzo")
		if !slices.Equal(gotOldest, wantOldest) || pages != 3 {
			t.Fatalf("oldest cursor walk = %v in %d pages, want %v in 3", gotOldest, pages, wantOldest)
		}

		// A cursor minted under newest-first is refused when passed to sort=id.
		_, p1 := do(t, app, http.MethodGet, "/v1/research/runs?limit=2", "hanzo", "science", nil)
		nextCur := p1["next"].(string)
		if code, _ := do(t, app, http.MethodGet, "/v1/research/runs?limit=2&sort=id&cursor="+nextCur, "hanzo", "science", nil); code != http.StatusUnprocessableEntity {
			t.Fatalf("cross-sort cursor status=%d, want 422", code)
		}
	})
}

func TestScientistNormalizationWriteAndCorrelate(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountResearch(t)

		// 1. POST /v1/research/runs with headers only -> populates both agent_* and scientist.*
		code, m := doWithHeaders(t, app, http.MethodPost, "/v1/research/runs", "hanzo", "science",
			runBatch{Runs: []Run{{ID: "hdr-run", Benchmark: "gpqa", System: "zen7"}}},
			map[string]string{
				"X-Agent-Harness":        "google-antigravity",
				"X-Agent-Model":          "neon-high",
				"X-Agent-Model-Revision": "gemini-neon-high-202612",
				"X-Scientist-Host":       "DGX",
				"X-MCP-Client":           "hanzo-mcp@1.2.0",
			})
		if code != http.StatusOK || m["recorded"].(float64) != 1 {
			t.Fatalf("header run post: %d %v", code, m)
		}
		code, got := do(t, app, http.MethodGet, "/v1/research/runs?id=hdr-run", "hanzo", "science", nil)
		if code != http.StatusOK || len(got["data"].([]any)) != 1 {
			t.Fatalf("header run get: %d %v", code, got)
		}
		row := got["data"].([]any)[0].(map[string]any)
		if row["agent_model"] != "gemini-neon-high" || row["agent_harness"] != "antigravity" || row["mcp_client"] != "hanzo-mcp@1.2.0" {
			t.Fatalf("header normalization failed: %v", row)
		}
		sci, ok := row["scientist"].(map[string]any)
		if !ok || sci["harness"] != "antigravity" || sci["model"] != "gemini-neon-high" || sci["model_revision"] != "gemini-neon-high-202612" || sci["host"] != "dgx" {
			t.Fatalf("scientist block mismatch: %v", row["scientist"])
		}

		// 2. POST /v1/research/runs with scientist block only -> syncs into agent_model/agent_harness.
		code, m = do(t, app, http.MethodPost, "/v1/research/runs", "hanzo", "science",
			runBatch{Runs: []Run{{
				ID: "sci-only-run", Benchmark: "gpqa", System: "zen7",
				Scientist: &Scientist{Harness: "claude_code", Model: "claude-opus-5.5", Host: "ra"},
			}}})
		if code != http.StatusOK {
			t.Fatalf("sci-only run post: %d %v", code, m)
		}
		_, got = do(t, app, http.MethodGet, "/v1/research/runs?id=sci-only-run", "hanzo", "science", nil)
		row = got["data"].([]any)[0].(map[string]any)
		if row["agent_model"] != "claude-opus-5-5" || row["agent_harness"] != "claude-code" {
			t.Fatalf("scientist->agent sync failed: %v", row)
		}

		// 3. Long raw CLI command string in agent_harness is bucketed to "cli" and preserved in Notes.
		rawCLI := "/usr/bin/python3 scripts/run_eval.py --model zen7 --split test --workers 8"
		code, m = do(t, app, http.MethodPost, "/v1/research/runs", "hanzo", "science",
			runBatch{Runs: []Run{{
				ID: "cli-run", Benchmark: "gpqa", System: "zen7",
				AgentModel: "family:gpt-6", AgentHarness: rawCLI,
			}}})
		if code != http.StatusOK {
			t.Fatalf("cli run post: %d %v", code, m)
		}
		_, got = do(t, app, http.MethodGet, "/v1/research/runs?id=cli-run", "hanzo", "science", nil)
		row = got["data"].([]any)[0].(map[string]any)
		if row["agent_model"] != "gpt-6" || row["agent_harness"] != "cli" {
			t.Fatalf("cli bucketing failed: model=%v harness=%v", row["agent_model"], row["agent_harness"])
		}
		if !strings.Contains(row["notes"].(string), rawCLI) {
			t.Fatalf("raw CLI harness not preserved in notes: %q", row["notes"])
		}

		// 4. Seed scored runs with aliases, bogus antigravity/antigravity, and raw CLI harness
		// and verify GET /v1/research/correlate collapses them cleanly.
		now := time.Now().UTC().Format(time.RFC3339)
		corrRuns := []Run{
			{ID: "c-neon-1", Benchmark: "norm_bench", Study: "norm-study", System: "s", AgentModel: "neon-high", AgentHarness: "google-antigravity", Questions: new(10), Answered: new(10), When: now, Ended: now, Measures: []Measure{{Category: "all", Metric: "acc", Value: 0.80}}},
			{ID: "c-neon-2", Benchmark: "norm_bench", Study: "norm-study", System: "s", AgentModel: "gemini-4-neon-high", AgentHarness: "antigravity", Questions: new(10), Answered: new(10), When: now, Ended: now, Measures: []Measure{{Category: "all", Metric: "acc", Value: 0.90}}},
			{ID: "c-neon-3", Benchmark: "norm_bench", Study: "norm-study", System: "s", AgentModel: "gemini-neon-high", AgentHarness: "agy", Questions: new(10), Answered: new(10), When: now, Ended: now, Measures: []Measure{{Category: "all", Metric: "acc", Value: 1.00}}},
			{ID: "c-gpt-1", Benchmark: "norm_bench", Study: "norm-study", System: "s", AgentModel: "family:gpt-6", AgentHarness: "codex-cli", Questions: new(10), Answered: new(10), When: now, Ended: now, Measures: []Measure{{Category: "all", Metric: "acc", Value: 0.70}}},
			{ID: "c-gpt-2", Benchmark: "norm_bench", Study: "norm-study", System: "s", AgentModel: "gpt-6", AgentHarness: "codex", Questions: new(10), Answered: new(10), When: now, Ended: now, Measures: []Measure{{Category: "all", Metric: "acc", Value: 0.80}}},
			{ID: "c-claude-1", Benchmark: "norm_bench", Study: "norm-study", System: "s", AgentModel: "claude-opus-5.5", AgentHarness: "claude_code", Questions: new(10), Answered: new(10), When: now, Ended: now, Measures: []Measure{{Category: "all", Metric: "acc", Value: 0.85}}},
			{ID: "c-claude-2", Benchmark: "norm_bench", Study: "norm-study", System: "s", AgentModel: "claude-opus-5-5", AgentHarness: "claude-code", Questions: new(10), Answered: new(10), When: now, Ended: now, Measures: []Measure{{Category: "all", Metric: "acc", Value: 0.85}}},
			{ID: "c-bogus-ag", Benchmark: "norm_bench", Study: "norm-study", System: "s", AgentModel: "antigravity", AgentHarness: "antigravity", Questions: new(10), Answered: new(10), When: now, Ended: now, Measures: []Measure{{Category: "all", Metric: "acc", Value: 0.60}}},
			{ID: "c-raw-cli", Benchmark: "norm_bench", Study: "norm-study", System: "s", AgentModel: "zen7", AgentHarness: "python3 eval.py --flags --super-long-command-line-exceeding-limit", Questions: new(10), Answered: new(10), When: now, Ended: now, Measures: []Measure{{Category: "all", Metric: "acc", Value: 0.50}}},
		}
		if code, m := do(t, app, http.MethodPost, serverRuns, "hanzo", "science", runBatch{Runs: corrRuns}); code != http.StatusOK {
			t.Fatalf("seed correlate runs: %d %v", code, m)
		}

		// Also insert a legacy unnormalized runRecord directly in SQLite (simulating pre-fix rows)
		// to verify correlate normalizes historical records on read too.
		st, err := storeFor(mountedStores, "hanzo")
		if err != nil {
			t.Fatalf("storeFor: %v", err)
		}
		legacy := Run{
			ID: "c-legacy-raw", Benchmark: "norm_bench", Study: "norm-study", System: "s",
			AgentModel: "google-antigravity", AgentHarness: "google-antigravity",
			Questions: new(10), Answered: new(10), When: now, Ended: now,
			Measures: []Measure{{Category: "all", Metric: "acc", Value: 0.60}},
		}
		if _, err := st.putRuns(context.Background(), "science", []Run{legacy}); err != nil {
			t.Fatalf("putRuns legacy: %v", err)
		}

		code, corr := do(t, app, http.MethodGet, "/v1/research/correlate?study=norm-study", "hanzo", "science", nil)
		if code != http.StatusOK {
			t.Fatalf("correlate: %d %v", code, corr)
		}
		if int(corr["total_runs"].(float64)) != 10 || int(corr["total_groups"].(float64)) != 5 {
			t.Fatalf("expected 10 runs in 5 canonical groups, got runs=%v groups=%v (%v)", corr["total_runs"], corr["total_groups"], corr["groups"])
		}
		groups := corr["groups"].([]any)
		want := []struct {
			model   string
			harness string
			count   int
		}{
			{"gemini-neon-high", "antigravity", 3},
			{"claude-opus-5-5", "claude-code", 2},
			{"gpt-6", "codex", 2},
			{"unattributed", "antigravity", 2}, // both c-bogus-ag and c-legacy-raw demoted cleanly!
			{"zen7", "cli", 1},                 // raw CLI command bucketed cleanly!
		}
		for i, w := range want {
			g := groups[i].(map[string]any)
			if g["agent_model"] != w.model || g["agent_harness"] != w.harness || int(g["run_count"].(float64)) != w.count {
				t.Fatalf("group %d: got (%v, %v, count=%v), want (%s, %s, count=%d)", i, g["agent_model"], g["agent_harness"], g["run_count"], w.model, w.harness, w.count)
			}
		}

		// Alias filtering on GET /v1/research/correlate & GET /v1/research/runs matches canonical group.
		code, filtered := do(t, app, http.MethodGet, "/v1/research/correlate?study=norm-study&agent_model=neon-high&agent_harness=google-antigravity", "hanzo", "science", nil)
		if code != http.StatusOK || int(filtered["total_runs"].(float64)) != 3 {
			t.Fatalf("alias-filtered correlate: %d %v", code, filtered)
		}
		code, rlist := do(t, app, http.MethodGet, "/v1/research/runs?study=norm-study&agent_model=family:gpt-6&agent_harness=codex-cli", "hanzo", "science", nil)
		if code != http.StatusOK || int(rlist["total"].(float64)) != 2 {
			t.Fatalf("alias-filtered runs: %d %v", code, rlist)
		}

		// Experiment ingest also buckets raw CLI harness and preserves raw in meta.
		code, expOut := do(t, app, http.MethodPost, "/v1/research/experiments", "hanzo", "science", IngestRequest{
			Experiments: []Experiment{{
				ID: "exp:cli:1", Kind: "benchmark", Subject: "zen7", Task: "gpqa", Metric: "acc", Value: 0.77,
				AgentModel: "claude-opus-5.5", AgentHarness: rawCLI,
			}},
		})
		if code != http.StatusOK || int(expOut["experiments_ingested"].(float64)) != 1 {
			t.Fatalf("exp ingest: %d %v", code, expOut)
		}
		_, exps := do(t, app, http.MethodGet, "/v1/research/experiments?agent_model=claude-opus-5-5&agent_harness=cli", "hanzo", "science", nil)
		if int(exps["total"].(float64)) != 1 {
			t.Fatalf("exp list: %v", exps)
		}
		erow := exps["data"].([]any)[0].(map[string]any)
		emeta := erow["meta"].(map[string]any)
		if emeta["raw_agent_harness"] != rawCLI {
			t.Fatalf("expected raw_agent_harness in experiment meta, got %v", emeta)
		}
	})
}

func TestLiveScientistsHeartbeatTTLFleetAndJobs(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountResearch(t)

		baseTime := time.Date(2026, 12, 27, 23, 0, 0, 0, time.UTC)
		curTime := baseTime
		origClock := scientistClock
		scientistClock = func() time.Time { return curTime }
		t.Cleanup(func() { scientistClock = origClock })

		origFetcher := liveFleetFetcher
		liveFleetFetcher = func(_ context.Context, org string, _ time.Time) ([]LiveFleetWorker, []LiveQueueJob) {
			if org != "hanzo" {
				return nil, nil
			}
			return []LiveFleetWorker{
					{ID: "dgx", Hostname: "dgx", Status: "online", Busy: true, BusyReason: "gpu_job_running", GPUs: []string{"NVIDIA GB10"}, LastHeartbeat: curTime.Format(time.RFC3339)},
					{ID: "isis", Hostname: "isis", Status: "offline", GPUs: []string{"AMD Radeon 8060S"}},
				}, []LiveQueueJob{
					{ID: "gpu-job-42", Source: "gpu-jobs", Type: "research.bench", Status: "running", Worker: "dgx", StudyID: "zen7-qual", StartedAt: baseTime.Format(time.RFC3339)},
					{ID: "gpu-job-43", Source: "gpu-jobs", Type: "research.bench", Status: "queued", StudyID: "cloud-tracking", StartedAt: baseTime.Format(time.RFC3339)},
				}
		}
		t.Cleanup(func() { liveFleetFetcher = origFetcher })

		// Seed recent runs so GET /scientists/live returns the full combined view.
		if code, m := do(t, app, http.MethodPost, serverRuns, "hanzo", "science", runBatch{Runs: []Run{
			{ID: "recent-run-1", Benchmark: "gpqa", Study: "zen7-qual", System: "zen7", AgentModel: "neon-high", AgentHarness: "google-antigravity", When: baseTime.Add(-2 * time.Minute).Format(time.RFC3339)},
			{ID: "recent-run-2", Benchmark: "gpqa", Study: "zen7-qual", System: "zen7", AgentModel: "family:gpt-6", AgentHarness: "codex", When: baseTime.Add(-1 * time.Minute).Format(time.RFC3339)},
		}}); code != http.StatusOK {
			t.Fatalf("seed runs: %d %v", code, m)
		}
		// 1. Register scientist 1 on dgx (with aliases to verify canonical normalization).
		code, hb1 := do(t, app, http.MethodPost, "/v1/research/scientists/heartbeat", "hanzo", "science", ScientistHeartbeatIn{
			Host:          "DGX",
			AgentID:       "ag-dgx-1",
			Harness:       "google-antigravity",
			Model:         "neon-high",
			ModelRevision: "gemini-neon-high-202612",
			CWD:           "/data/zen7",
			Repo:          "hanzoai/zen",
			StudyID:       "zen7-qual",
			ActiveJobID:   "gpu-job-42",
			TaskSummary:   "evaluating zen7 holdout",
			Status:        "running",
		})
		if code != http.StatusOK {
			t.Fatalf("heartbeat 1: %d %v", code, hb1)
		}
		if hb1["host"] != "dgx" || hb1["harness"] != "antigravity" || hb1["model"] != "gemini-neon-high" || hb1["status"] != "running" || int(hb1["ttl_seconds"].(float64)) != 300 {
			t.Fatalf("unexpected hb1 response: %v", hb1)
		}

		// 2. Advance 60s and register scientist 2 on ra (codex / family:gpt-6).
		curTime = baseTime.Add(60 * time.Second)
		code, hb2 := do(t, app, http.MethodPost, "/v1/research/scientists/heartbeat", "hanzo", "science", ScientistHeartbeatIn{
			Host:        "ra",
			AgentID:     "codex-ra-1",
			Harness:     "codex-cli",
			Model:       "family:gpt-6",
			CWD:         "/Users/z/work/hanzo/cloud",
			Repo:        "hanzoai/cloud",
			StudyID:     "cloud-tracking",
			TaskSummary: "fixing /v1/research attribution",
		})
		if code != http.StatusOK || hb2["harness"] != "codex" || hb2["model"] != "gpt-6" || hb2["status"] != "active" {
			t.Fatalf("heartbeat 2: %d %v", code, hb2)
		}

		// 3. GET /v1/research/scientists/live returns both scientists (newest last_seen first),
		// fleet workers, active jobs (gpu-jobs), and recent runs (newest first).
		code, live := do(t, app, http.MethodGet, "/v1/research/scientists/live", "hanzo", "science", nil)
		if code != http.StatusOK {
			t.Fatalf("live get: %d %v", code, live)
		}
		if int(live["total_scientists"].(float64)) != 2 || int(live["online_workers"].(float64)) != 1 || int(live["total_active_jobs"].(float64)) != 2 {
			t.Fatalf("unexpected live counts: scientists=%v online_workers=%v active_jobs=%v",
				live["total_scientists"], live["online_workers"], live["total_active_jobs"])
		}
		scis := live["scientists"].([]any)
		if scis[0].(map[string]any)["agent_id"] != "codex-ra-1" || scis[1].(map[string]any)["agent_id"] != "ag-dgx-1" {
			t.Fatalf("scientists not sorted newest last_seen first: %v", scis)
		}
		recentRuns := live["recent_runs"].([]any)
		if len(recentRuns) != 2 || recentRuns[0].(map[string]any)["id"] != "recent-run-2" || recentRuns[1].(map[string]any)["id"] != "recent-run-1" {
			t.Fatalf("recent_runs not newest first: %v", recentRuns)
		}

		// 4. Filter by ?study_id=zen7-qual narrows scientists, active_jobs, and recent_runs.
		code, filtered := do(t, app, http.MethodGet, "/v1/research/scientists/live?study_id=zen7-qual", "hanzo", "science", nil)
		if code != http.StatusOK || int(filtered["total_scientists"].(float64)) != 1 || int(filtered["total_active_jobs"].(float64)) != 1 {
			t.Fatalf("study-filtered live: %d %v", code, filtered)
		}
		jobs := filtered["active_jobs"].([]any)
		if len(jobs) != 1 || jobs[0].(map[string]any)["id"] != "gpu-job-42" {
			t.Fatalf("study filter returned the wrong jobs: %v", jobs)
		}

		// 5. Org isolation: other org sees zero hanzo scientists.
		code, otherLive := do(t, app, http.MethodGet, "/v1/research/scientists/live", "other-org", "science", nil)
		if code != http.StatusOK || int(otherLive["total_scientists"].(float64)) != 0 {
			t.Fatalf("org isolation failed: %d %v", code, otherLive)
		}

		// 6. TTL expiry: advance clock to baseTime + 305s.
		// Scientist 1 (last_seen=baseTime, TTL=300s) is expired; scientist 2 (last_seen=baseTime+60s) is still live!
		curTime = baseTime.Add(305 * time.Second)
		code, live = do(t, app, http.MethodGet, "/v1/research/scientists/live", "hanzo", "science", nil)
		if code != http.StatusOK || int(live["total_scientists"].(float64)) != 1 {
			t.Fatalf("after 305s expected 1 live scientist, got %d %v", code, live)
		}
		if live["scientists"].([]any)[0].(map[string]any)["agent_id"] != "codex-ra-1" {
			t.Fatalf("wrong surviving scientist: %v", live["scientists"])
		}

		// include_stale=true surfaces both.
		code, stale := do(t, app, http.MethodGet, "/v1/research/scientists/live?include_stale=true", "hanzo", "science", nil)
		if code != http.StatusOK || int(stale["total_scientists"].(float64)) != 2 {
			t.Fatalf("include_stale=true expected 2 scientists, got %d %v", code, stale)
		}

		// Marking scientist 2 offline removes it from default live listing immediately.
		code, _ = do(t, app, http.MethodPost, "/v1/research/scientists/heartbeat", "hanzo", "science", ScientistHeartbeatIn{
			Host: "ra", AgentID: "codex-ra-1", Status: "offline",
		})
		if code != http.StatusOK {
			t.Fatalf("offline heartbeat: %d", code)
		}
		code, live = do(t, app, http.MethodGet, "/v1/research/scientists/live", "hanzo", "science", nil)
		if code != http.StatusOK || int(live["total_scientists"].(float64)) != 0 {
			t.Fatalf("after offline heartbeat expected 0 live scientists, got %d %v", code, live)
		}

		// 7. Validation errors return 422.
		for _, bad := range []ScientistHeartbeatIn{
			{AgentID: "no-host"},
			{Host: "dgx"},
			{Host: "dgx", AgentID: "a1", Status: "bogus"},
			{Host: "dgx", AgentID: "a1", TTLSeconds: 3},
		} {
			if code, _ := do(t, app, http.MethodPost, "/v1/research/scientists/heartbeat", "hanzo", "science", bad); code != http.StatusUnprocessableEntity {
				t.Fatalf("bad heartbeat %+v got %d, want 422", bad, code)
			}
		}
	})
}
