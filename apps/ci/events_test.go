package ci

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	luxlog "github.com/luxfi/log"
	upstream "hanzo.ai/ci"
	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/namespace"
	"zap-proto.io/zip"
)

func signBody(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func postJSON(t *testing.T, app *zip.App, path string, body []byte, headers map[string]string) (int, string) {
	t.Helper()
	rq := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	rq.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		rq.Header.Set(k, v)
	}
	resp, err := app.Test(rq, zip.TestConfig{Timeout: 0})
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestDurableRunCompletedWebhookHMACIdempotencyReplayAndConflict(t *testing.T) {
	dir := t.TempDir()
	base := cloud.Base{DataDir: dir, Log: luxlog.New("test")}
	const secret = "test-webhook-hmac-secret"
	now := time.Date(2026, 12, 12, 7, 0, 0, 0, time.UTC)

	var (
		mu      sync.Mutex
		emitted []*client.ProductEvent
		orgs    []string
	)
	st := state{
		stores: cloud.NewOrgStore[*eventStore](base, "ci", openEventStore),
		now:    func() time.Time { return now },
		webhookSecret: func(context.Context) (string, error) {
			return secret, nil
		},
		emitEvent: func(ctx context.Context, ev *client.ProductEvent) (*client.ProductEventDelivered, error) {
			org, _ := cloud.Tenant(ctx)
			mu.Lock()
			emitted = append(emitted, ev)
			orgs = append(orgs, org)
			mu.Unlock()
			return &client.ProductEventDelivered{Matched: 2}, nil
		},
	}
	app := testCIApp(t, st)

	payload, _ := json.Marshal(RunCompletedEventIn{
		RunID:      20579,
		Attempt:    1,
		Repo:       "hanzoai/cloud",
		Ref:        "main",
		SHA:        "abcdef0123456789abcdef0123456789abcdef01",
		Workflow:   "cicd.yml",
		Status:     "completed",
		Conclusion: "success",
		Actor:      "z",
	})

	// 1. Unauthenticated (no HMAC, no principal) -> 401
	code, _ := postJSON(t, app, "/v1/ci/events/run-completed", payload, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated event ingress, got %d", code)
	}

	// 2. Bad HMAC signature -> 401
	code, _ = postJSON(t, app, "/v1/ci/events/run-completed", payload, map[string]string{
		"X-Hub-Signature-256": "sha256=deadbeef",
	})
	if code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bad HMAC signature, got %d", code)
	}

	// 3. Expired replay timestamp -> 401
	code, _ = postJSON(t, app, "/v1/ci/events/run-completed", payload, map[string]string{
		"X-Hub-Signature-256": signBody(secret, payload),
		"X-Hanzo-Timestamp":   strconv.FormatInt(now.Add(-10*time.Minute).Unix(), 10),
	})
	if code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for stale webhook timestamp, got %d", code)
	}

	// 4. Valid HMAC + fresh timestamp -> 200, durably recorded & delivered to Hanzo Auto
	validHeaders := map[string]string{
		"X-Hub-Signature-256": signBody(secret, payload),
		"X-Hanzo-Timestamp":   strconv.FormatInt(now.Unix(), 10),
	}
	code, body := postJSON(t, app, "/v1/ci/events/run-completed", payload, validHeaders)
	if code != http.StatusOK {
		t.Fatalf("valid HMAC webhook = %d: %s", code, body)
	}
	var r1 RunCompletedReceipt
	if err := json.Unmarshal([]byte(body), &r1); err != nil {
		t.Fatalf("decode receipt: %v", err)
	}
	wantKey := "20579:1:abcdef0123456789abcdef0123456789abcdef01"
	if r1.IdempotencyKey != wantKey || r1.Duplicate || r1.DeliveryState != "delivered" || r1.MatchedFlows != 2 || r1.Provenance != "webhook:hmac" || r1.Org != "hanzo" {
		t.Fatalf("unexpected first receipt: %+v", r1)
	}

	// 5. Exact duplicate replay -> 200 duplicate=true and ZERO second emission
	code, body = postJSON(t, app, "/v1/ci/events/run-completed", payload, validHeaders)
	if code != http.StatusOK {
		t.Fatalf("duplicate replay = %d: %s", code, body)
	}
	var r2 RunCompletedReceipt
	if err := json.Unmarshal([]byte(body), &r2); err != nil {
		t.Fatalf("decode duplicate receipt: %v", err)
	}
	if !r2.Duplicate || r2.DeliveryState != "delivered" {
		t.Fatalf("expected duplicate=true delivered, got %+v", r2)
	}
	mu.Lock()
	if len(emitted) != 1 || emitted[0].Source != EventSourceCI || emitted[0].Name != EventNameRunCompleted || emitted[0].Key != wantKey || orgs[0] != "hanzo" {
		t.Fatalf("expected exactly 1 emitted ProductEvent for hanzo, got count=%d ev=%+v orgs=%v", len(emitted), emitted, orgs)
	}
	mu.Unlock()

	// 6. Conflicting conclusion for same run_id:attempt:sha -> 409 Conflict
	tampered, _ := json.Marshal(RunCompletedEventIn{
		RunID:      20579,
		Attempt:    1,
		Repo:       "hanzoai/cloud",
		SHA:        "abcdef0123456789abcdef0123456789abcdef01",
		Conclusion: "failure",
	})
	code, _ = postJSON(t, app, "/v1/ci/events/run-completed", tampered, map[string]string{
		"X-Hub-Signature-256": signBody(secret, tampered),
	})
	if code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict on tampered replay, got %d", code)
	}

	// 7. GET /v1/ci/events returns the persisted event for hanzo, and not for acme
	code, body = get(t, app, "/v1/ci/events", map[string]string{"X-User-Id": "u-1", "X-Org-Id": "hanzo"})
	if code != http.StatusOK {
		t.Fatalf("GET /v1/ci/events = %d: %s", code, body)
	}
	var listOut RunEventsResponse
	if err := json.Unmarshal([]byte(body), &listOut); err != nil {
		t.Fatalf("decode events list: %v", err)
	}
	if listOut.Delivered != 1 || listOut.Pending != 0 || len(listOut.Events) != 1 || listOut.Events[0].IdempotencyKey != wantKey {
		t.Fatalf("unexpected events list: %+v", listOut)
	}
}

func TestDurableRunCompletedSurvivesRestartAndRecoversPendingDelivery(t *testing.T) {
	dir := t.TempDir()
	base := cloud.Base{DataDir: dir, Log: luxlog.New("test")}

	// Phase 1: Auto peer is temporarily unavailable during ingress.
	st1 := state{
		stores: cloud.NewOrgStore[*eventStore](base, "ci", openEventStore),
		now:    time.Now,
		emitEvent: func(context.Context, *client.ProductEvent) (*client.ProductEventDelivered, error) {
			return nil, errors.New("auto peer restarting")
		},
	}
	app1 := testCIApp(t, st1)
	payload, _ := json.Marshal(RunCompletedEventIn{
		RunID:      30001,
		Attempt:    1,
		Repo:       "hanzo-inc/cloud",
		Ref:        "main",
		SHA:        "1234567890abcdef1234567890abcdef12345678",
		Workflow:   "release.yml",
		Status:     "completed",
		Conclusion: "success",
	})
	code, body := postJSON(t, app1, "/v1/ci/events/run-completed", payload, map[string]string{
		"X-User-Id": "u-builder",
		"X-Org-Id":  "hanzo",
	})
	if code != http.StatusOK {
		t.Fatalf("principal ingress = %d: %s", code, body)
	}
	var rec RunCompletedReceipt
	if err := json.Unmarshal([]byte(body), &rec); err != nil {
		t.Fatalf("decode receipt: %v", err)
	}
	if rec.DeliveryState != "pending" || rec.LastError == "" {
		t.Fatalf("expected pending state on transient peer error, got %+v", rec)
	}

	// Cross-tenant principal spoofing must be refused 403.
	code, _ = postJSON(t, app1, "/v1/ci/events/run-completed", payload, map[string]string{
		"X-User-Id": "u-attacker",
		"X-Org-Id":  "acme",
	})
	if code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-tenant principal ingress, got %d", code)
	}

	// Close first process's store cleanly to simulate process restart, then open
	// a fresh OrgStore against the exact same DataDir.
	if st, err := st1.storeFor("hanzo"); err == nil {
		_ = st.Close()
	}
	var delivered atomic.Int32
	st2 := state{
		stores: cloud.NewOrgStore[*eventStore](base, "ci", openEventStore),
		now:    time.Now,
		emitEvent: func(_ context.Context, ev *client.ProductEvent) (*client.ProductEventDelivered, error) {
			if ev.Key != "30001:1:1234567890abcdef1234567890abcdef12345678" {
				t.Errorf("unexpected key on recovery: %s", ev.Key)
			}
			delivered.Add(1)
			return &client.ProductEventDelivered{Matched: 1}, nil
		},
	}
	if stCheck, err := st2.storeFor("hanzo"); err != nil {
		t.Fatalf("st2.storeFor(hanzo): %v", err)
	} else if rows, err := stCheck.listPending(t.Context(), 10); err != nil {
		t.Fatalf("st2.listPending: %v", err)
	} else if len(rows) != 1 {
		t.Fatalf("expected 1 persisted pending row across restart, got %d", len(rows))
	}
	n := st2.recoverPending(t.Context(), "hanzo")
	if n != 1 || delivered.Load() != 1 {
		t.Fatalf("expected 1 recovered pending event after restart, got n=%d delivered=%d", n, delivered.Load())
	}
	// Second recovery pass must be a no-op (zero duplicate emissions).
	if n2 := st2.recoverPending(t.Context(), "hanzo"); n2 != 0 || delivered.Load() != 1 {
		t.Fatalf("expected 0 on second recovery pass, got n2=%d delivered=%d", n2, delivered.Load())
	}
}

func TestPollerObservationEmitsCompletedRunsOnceAndDeduplicates(t *testing.T) {
	dir := t.TempDir()
	base := cloud.Base{DataDir: dir, Log: luxlog.New("test")}
	snapHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(upstream.Executions{
			Executions: []upstream.Execution{
				{
					ID: 40001, Org: "hanzoai", Repo: "cloud", Workflow: "cicd.yml",
					Status: "completed", Conclusion: "success", Branch: "main",
					SHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				},
				{
					ID: 40002, Org: "hanzoai", Repo: "cloud", Workflow: "cicd.yml",
					Status: "in_progress", Conclusion: "", Branch: "main",
					SHA: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
				},
			},
			FetchedAt: time.Now().UTC(),
		})
	})

	var count atomic.Int32
	st := state{
		h:      snapHandler,
		stores: cloud.NewOrgStore[*eventStore](base, "ci", openEventStore),
		now:    time.Now,
		emitEvent: func(_ context.Context, ev *client.ProductEvent) (*client.ProductEventDelivered, error) {
			count.Add(1)
			return &client.ProductEventDelivered{Matched: 1}, nil
		},
	}
	if n := st.observeCompletedRuns(t.Context()); n != 1 || count.Load() != 1 {
		t.Fatalf("first observeCompletedRuns: n=%d count=%d, want 1/1", n, count.Load())
	}
	if n := st.observeCompletedRuns(t.Context()); n != 0 || count.Load() != 1 {
		t.Fatalf("second observeCompletedRuns should deduplicate: n=%d count=%d, want 0/1", n, count.Load())
	}
}

// A cancelled run the poller sees is read from the Forge once, before its event
// is first recorded, and the event carries what superseded it, so Auto and the
// release qualification tell a superseded run from a plain cancel. A run already
// recorded is not read again; a run that is not cancelled is never read.
func TestPollerCarriesWhatSupersededACancelledRun(t *testing.T) {
	base := cloud.Base{DataDir: t.TempDir(), Log: luxlog.New("test")}
	var reads atomic.Int32
	fc := newMockForgeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != forge.API+"/repos/hanzoai/cloud/actions/runs/40003" {
			http.NotFound(w, r)
			return
		}
		reads.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 40003, "event": "push", "status": "completed", "conclusion": "cancelled", "superseded_by": 40009})
	})
	snap := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(upstream.Executions{
			Executions: []upstream.Execution{
				{ID: 40001, Org: "hanzoai", Repo: "cloud", Workflow: "cicd.yml", Status: "completed", Conclusion: "success", Branch: "main", SHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
				{ID: 40003, Org: "hanzoai", Repo: "cloud", Workflow: "cicd.yml", Status: "completed", Conclusion: "cancelled", Branch: "main", SHA: "cccccccccccccccccccccccccccccccccccccccc"},
			},
			FetchedAt: time.Now().UTC(),
		})
	})
	var (
		mu       sync.Mutex
		payloads = map[int64]map[string]any{}
	)
	st := state{
		h:         snap,
		stores:    cloud.NewOrgStore[*eventStore](base, "ci", openEventStore),
		now:       time.Now,
		dialForge: func(context.Context) (*forge.Client, error) { return fc, nil },
		emitEvent: func(_ context.Context, ev *client.ProductEvent) (*client.ProductEventDelivered, error) {
			var p map[string]any
			if err := json.Unmarshal(ev.Payload, &p); err != nil {
				return nil, err
			}
			mu.Lock()
			payloads[int64(p["runId"].(float64))] = p
			mu.Unlock()
			return &client.ProductEventDelivered{Matched: 1}, nil
		},
	}
	if n := st.observeCompletedRuns(t.Context()); n != 2 {
		t.Fatalf("observeCompletedRuns = %d, want 2", n)
	}
	if n := st.observeCompletedRuns(t.Context()); n != 0 || reads.Load() != 1 {
		t.Fatalf("second pass: emitted %d, forge read %d times; want 0 and 1", n, reads.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if by := payloads[40003]["supersededBy"]; by != float64(40009) {
		t.Fatalf("the superseded run's event carries supersededBy %v, want 40009", by)
	}
	if by := payloads[40001]["supersededBy"]; by != float64(0) {
		t.Fatalf("the green run's event carries supersededBy %v, want 0", by)
	}
	es, err := st.storeFor("hanzo")
	if err != nil {
		t.Fatal(err)
	}
	recs, err := es.runsOnCommit(t.Context(), "hanzoai/cloud", "cccccccccccccccccccccccccccccccccccccccc")
	if err != nil || len(recs) != 1 || recs[0].SupersededBy != 40009 {
		t.Fatalf("recorded = %+v, %v; want run 40003 superseded by 40009", recs, err)
	}
}

// A store recorded before superseded_by existed gains the column on open, every
// run it holds superseded by nothing, and records it from then on.
func TestAnEventStoreFromBeforeGainsSupersededBy(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, open sqltest.Open) {
		db := open(namespace.System(), "ci")
		if _, err := db.ExecContext(t.Context(), `
CREATE TABLE ci_run_events (
	idempotency_key TEXT PRIMARY KEY,
	org             TEXT NOT NULL,
	repo            TEXT NOT NULL,
	run_id          INTEGER NOT NULL,
	attempt         INTEGER NOT NULL,
	sha             TEXT NOT NULL,
	ref             TEXT NOT NULL DEFAULT '',
	workflow        TEXT NOT NULL DEFAULT '',
	status          TEXT NOT NULL DEFAULT 'completed',
	conclusion      TEXT NOT NULL,
	provenance      TEXT NOT NULL,
	payload_json    TEXT NOT NULL,
	delivery_state  TEXT NOT NULL DEFAULT 'pending',
	matched_flows   INTEGER NOT NULL DEFAULT 0,
	attempts        INTEGER NOT NULL DEFAULT 0,
	last_error      TEXT NOT NULL DEFAULT '',
	created_at      INTEGER NOT NULL,
	delivered_at    INTEGER NOT NULL DEFAULT 0
)`); err != nil {
			t.Fatalf("old schema: %v", err)
		}
		const sha = "dddddddddddddddddddddddddddddddddddddddd"
		if _, err := db.ExecContext(t.Context(), `INSERT INTO ci_run_events
			(idempotency_key, org, repo, run_id, attempt, sha, conclusion, provenance, payload_json, created_at)
			VALUES ('7:1:`+sha+`', 'hanzo', 'hanzoai/cloud', 7, 1, '`+sha+`', 'cancelled', 'poller:forge', '{}', 1)`); err != nil {
			t.Fatalf("old row: %v", err)
		}
		es, err := openEventStore(db)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		if _, err := openEventStore(db); err != nil {
			t.Fatalf("open again: %v", err)
		}
		if _, _, err := es.record(t.Context(), RunEventRecord{IdempotencyKey: "8:1:" + sha, Org: "hanzo", Repo: "hanzoai/cloud",
			RunID: 8, Attempt: 1, SHA: sha, Conclusion: "cancelled", SupersededBy: 9, Provenance: "poller:forge", CreatedAt: time.Unix(2, 0)}, "{}"); err != nil {
			t.Fatalf("record: %v", err)
		}
		recs, err := es.runsOnCommit(t.Context(), "hanzoai/cloud", sha)
		if err != nil || len(recs) != 2 || recs[0].RunID != 8 || recs[0].SupersededBy != 9 || recs[1].SupersededBy != 0 {
			t.Fatalf("runs = %+v, %v; want run 8 superseded by 9 and run 7 by nothing", recs, err)
		}
	})
}
