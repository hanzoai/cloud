package research

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/internal/sqltest"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

func improvementFixture() (Study, Run, Run) {
	s := Study{Project: proj, ID: "harness", Improvement: &ImprovementPolicy{
		Baseline: "base", Target: "hanzoai/dev", MinQuestions: 10,
		Metrics: []ImprovementMetric{{Category: "all", Metric: "accuracy", Direction: "higher", MinGain: 1}, {Category: "all", Metric: "latency_ms", Direction: "lower", MaxRegression: 5}},
	}}
	a := Run{Project: proj, ID: "base", Study: s.ID, Benchmark: "held-out", Split: "test", System: "dev", Version: "v1", Commit: "base-revision", DatasetDigest: "frozen-data", Questions: new(20), Answered: new(20), Ended: "2026-10-24T01:00:00Z", Measures: []Measure{{Category: "all", Metric: "accuracy", Value: 70}, {Category: "all", Metric: "latency_ms", Value: 100}}}
	b := a
	b.ID = "candidate"
	b.Version = "v2"
	b.Commit = "candidate-revision"
	b.Measures = []Measure{{Category: "all", Metric: "accuracy", Value: 75}, {Category: "all", Metric: "latency_ms", Value: 90}}
	return s, a, b
}

func TestImprovementRequiresCompleteComparableEvidenceAndGuardrails(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		change     func(*Study, *Run)
	}{
		{"gain", "improved", func(_ *Study, _ *Run) {}},
		{"partial metric", "blocked", func(_ *Study, b *Run) { b.Measures[0].N = new(10); b.Measures[0].Of = new(20) }},
		{"partial", "blocked", func(_ *Study, b *Run) { b.Answered = new(10) }},
		{"no dataset", "blocked", func(_ *Study, b *Run) { b.DatasetDigest = "" }},
		{"other dataset", "blocked", func(_ *Study, b *Run) { b.DatasetDigest = "other" }},
		{"other project", "blocked", func(_ *Study, b *Run) { b.Project = "other" }},
		{"other study", "blocked", func(_ *Study, b *Run) { b.Study = "other" }},
		{"missing provenance", "blocked", func(_ *Study, b *Run) { b.Commit = "" }},
		{"missing metric", "blocked", func(_ *Study, b *Run) { b.Measures = b.Measures[:1] }},
		{"different size", "blocked", func(_ *Study, b *Run) { b.Questions = new(21); b.Answered = new(21) }},
		{"guardrail regression", "regressed", func(_ *Study, b *Run) { b.Measures[1].Value = 106 }},
		{"equal", "inconclusive", func(_ *Study, b *Run) { b.Measures[0].Value = 70 }},
		{"below gain", "inconclusive", func(_ *Study, b *Run) { b.Measures[0].Value = 70.5 }},
		{"interval required", "blocked", func(s *Study, _ *Run) { s.Improvement.RequireIntervals = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, a, b := improvementFixture()
			tc.change(&s, &b)
			if got := reviewImprovement(s, a, b); got.Status != tc.want {
				t.Fatalf("%+v, want %s", got, tc.want)
			}
		})
	}
}

func TestImprovementIntervalsCannotTurnNoiseIntoGain(t *testing.T) {
	s, a, b := improvementFixture()
	s.Improvement.RequireIntervals = true
	a.Measures[0].Lo = new(65.0)
	a.Measures[0].Hi = new(78.0)
	b.Measures[0].Lo = new(72.0)
	b.Measures[0].Hi = new(80.0)
	if got := reviewImprovement(s, a, b); got.Status != "inconclusive" {
		t.Fatalf("overlap: %+v", got)
	}
	a.Measures[0].Hi = new(71.0)
	if got := reviewImprovement(s, a, b); got.Status != "improved" {
		t.Fatalf("separated: %+v", got)
	}
	// A malformed interval is missing evidence, never a significance claim.
	b.Measures[0].Lo = new(90.0)
	if got := reviewImprovement(s, a, b); got.Status != "blocked" {
		t.Fatalf("invalid: %+v", got)
	}
}

func TestImprovementRecordsOnceRetriesDeliveryAndIsolatesTenants(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountResearch(t)
		original := sendImprovementEvent
		t.Cleanup(func() { sendImprovementEvent = original })
		fail := true
		calls := 0
		keys := []string{}
		sendImprovementEvent = func(ctx context.Context, ev *client.ProductEvent) error {
			calls++
			keys = append(keys, ev.Key)
			if got := zip.CallerOf(ctx).Org; got != "acme" {
				t.Fatalf("wrong org %q", got)
			}
			if ev.Source != "research" || ev.Name != "improvement.reviewed" {
				t.Fatalf("wrong event: %+v", ev)
			}
			if fail {
				return errors.New("engine temporarily unavailable")
			}
			return nil
		}
		s, a, b := improvementFixture()
		if code, out := do(t, app, http.MethodPost, "/v1/research/studies", "acme", proj, studyBatch{Studies: []Study{s}}); code != 200 {
			t.Fatalf("study %d %+v", code, out)
		}
		body := runBatch{Runs: []Run{a, b}}
		if code, _ := do(t, app, http.MethodPost, serverRuns, "acme", proj, body); code != 503 {
			t.Fatalf("delivery failed: %d", code)
		}
		_, out := do(t, app, http.MethodGet, "/v1/research/actions", "acme", proj, nil)
		if out["total"] != float64(1) {
			t.Fatalf("review must survive delivery failure: %+v", out)
		}
		fail = false
		if code, out := do(t, app, http.MethodPost, serverRuns, "acme", proj, body); code != 200 {
			t.Fatalf("retry %d %+v", code, out)
		}
		if code, _ := do(t, app, http.MethodPost, serverRuns, "acme", proj, body); code != 200 {
			t.Fatalf("duplicate %d", code)
		}
		if calls != 2 || keys[0] != keys[1] {
			t.Fatalf("delivery is not stable: %d %v", calls, keys)
		}
		_, out = do(t, app, http.MethodGet, "/v1/research/actions", "globex", proj, nil)
		if out["total"] != float64(0) {
			t.Fatalf("other tenant saw review: %+v", out)
		}
		// New evidence must get a new identity; it cannot inherit the earlier review.
		b.Measures[0].Value = 60
		b.Revision = "corrected"
		if code, out := do(t, app, http.MethodPost, serverRuns, "acme", proj, runBatch{Runs: []Run{b}}); code != 200 {
			t.Fatalf("correction %d %+v", code, out)
		}
		_, out = do(t, app, http.MethodGet, "/v1/research/actions", "acme", proj, nil)
		if out["total"] != float64(2) || calls != 3 || keys[2] == keys[1] {
			t.Fatalf("correction did not retain and supersede evidence: %+v keys=%v", out, keys)
		}

	})
}

func TestImprovementPolicyIsVersionedAndValidated(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		st, ctx := newStore(t)
		s, _, _ := improvementFixture()
		if err := validateImprovement(s.Improvement); err != nil {
			t.Fatal(err)
		}
		_, err := st.putStudies(ctx, proj, []Study{s})
		if err != nil {
			t.Fatal(err)
		}
		got, err := st.studies(ctx, proj, s.ID)
		if err != nil || len(got) != 1 || got[0].Improvement == nil {
			t.Fatalf("policy lost: %+v %v", got, err)
		}
		h := hashStudy(s)
		s.Improvement.Metrics[0].Direction = "lower"
		if h == hashStudy(s) {
			t.Fatal("policy correction must change study identity")
		}
		s.Improvement.Metrics[0].Direction = "unknown"
		if validateImprovement(s.Improvement) == nil {
			t.Fatal("unknown direction accepted")
		}
		s.Improvement.Metrics[0].Direction = "higher"
		s.Improvement.Metrics = append(s.Improvement.Metrics, s.Improvement.Metrics[0])
		if validateImprovement(s.Improvement) == nil {
			t.Fatal("duplicate metric accepted")
		}
		// Wire remains ordinary JSON, suitable for generated SDKs and MCP.
		if _, err := json.Marshal(got); err != nil {
			t.Fatal(err)
		}

	})
}

func TestReviewImprovementsSkipsRunsWhenNoPolicyAndBatchesActions(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		st, ctx := newStore(t)
		o := ops{}

		// Seed studies without improvement policies plus runs; reviewImprovements
		// must return nil without scanning runs or creating actions.
		if _, err := st.putStudies(ctx, proj, []Study{{Project: proj, ID: "plain-study", Question: "no policy"}}); err != nil {
			t.Fatal(err)
		}
		s, base, cand := improvementFixture()
		if _, err := st.putRuns(ctx, proj, []Run{base, cand}); err != nil {
			t.Fatal(err)
		}
		if err := o.reviewImprovements(ctx, st, "acme", proj); err != nil {
			t.Fatalf("no-policy reviewImprovements: %v", err)
		}
		actions, err := latest[actionRecord](ctx, st, kindAction)
		if err != nil || len(actions) != 0 {
			t.Fatalf("expected 0 actions without policy, got %d (err=%v)", len(actions), err)
		}

		// Now add an improvement study and multiple candidate runs; all candidate
		// reviews must be recorded in one batched putAll call and remain idempotent.
		cand2 := cand
		cand2.ID = "candidate-2"
		cand2.Commit = "candidate-2-rev"
		cand2.Measures = []Measure{{Category: "all", Metric: "accuracy", Value: 78}, {Category: "all", Metric: "latency_ms", Value: 88}}
		if _, err := st.putStudies(ctx, proj, []Study{s}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.putRuns(ctx, proj, []Run{cand2}); err != nil {
			t.Fatal(err)
		}
		if err := o.reviewImprovements(ctx, st, "acme", proj); err != nil {
			t.Fatalf("batched reviewImprovements: %v", err)
		}
		actions, err = latest[actionRecord](ctx, st, kindAction)
		if err != nil || len(actions) != 2 {
			t.Fatalf("expected 2 batched improvement actions, got %d (err=%v)", len(actions), err)
		}
		// Second call is idempotent (no duplicates).
		if err := o.reviewImprovements(ctx, st, "acme", proj); err != nil {
			t.Fatalf("idempotent reviewImprovements: %v", err)
		}
		actions, err = latest[actionRecord](ctx, st, kindAction)
		if err != nil || len(actions) != 2 {
			t.Fatalf("expected still 2 actions on retry, got %d (err=%v)", len(actions), err)
		}
	})
}

func BenchmarkReviewImprovementsNoPolicy(b *testing.B) {
	stores := cloud.NewOrgStore(cloud.Base{DataDir: b.TempDir()}, "research", openStore)
	st, err := stores.For(principal.MustOrgNamespace("acme", ""))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = stores.CloseAll() })
	ctx := context.Background()

	if _, err := st.putStudies(ctx, proj, []Study{{Project: proj, ID: "plain", Question: "bench"}}); err != nil {
		b.Fatal(err)
	}
	_, base, _ := improvementFixture()
	runs := make([]Run, 0, 100)
	for i := range 100 {
		r := base
		r.ID = fmt.Sprintf("run-%03d", i)
		r.Commit = fmt.Sprintf("commit-%03d", i)
		runs = append(runs, r)
	}
	if _, err := st.putRuns(ctx, proj, runs); err != nil {
		b.Fatal(err)
	}
	o := ops{}

	b.Run("fast_path_skip_runs", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if err := o.reviewImprovements(ctx, st, "acme", proj); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("unconditional_runs_scan_baseline", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := st.studies(ctx, proj, ""); err != nil {
				b.Fatal(err)
			}
			if _, err := st.runs(ctx, runFilter{Project: proj}); err != nil {
				b.Fatal(err)
			}
		}
	})
}
