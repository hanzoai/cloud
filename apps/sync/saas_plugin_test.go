package sync

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	gosync "sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/harness/sqltest"
	"hanzo.ai/cloud/sdk"
)

type mockSaaSWrite struct {
	syncID         string
	kind           string
	dstProvider    string
	idempotencyKey string
	recID          string
	title          string
}

type mockSaaSClient struct {
	mu      gosync.Mutex
	delta   map[string][]SaaSRecord // cursor -> records
	nextCur map[string]string       // cursor -> next cursor
	writes  []mockSaaSWrite
	pulls   atomic.Int32
}

func newMockSaaSClient() *mockSaaSClient {
	return &mockSaaSClient{
		delta:   map[string][]SaaSRecord{},
		nextCur: map[string]string{},
	}
}

func (m *mockSaaSClient) PullDelta(_ context.Context, sy Sync, cursor string, ev Event) ([]SaaSRecord, string, error) {
	m.pulls.Add(1)
	if len(ev.Payload) > 0 {
		return (payloadSaaSClient{}).PullDelta(context.Background(), sy, cursor, ev)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	recs := append([]SaaSRecord(nil), m.delta[cursor]...)
	next := m.nextCur[cursor]
	if next == "" {
		next = ev.After
	}
	return recs, next, nil
}

func (m *mockSaaSClient) UpsertRecord(_ context.Context, sy Sync, dst Endpoint, idempotencyKey string, rec SaaSRecord) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.writes = append(m.writes, mockSaaSWrite{
		syncID:         sy.ID,
		kind:           sy.Kind,
		dstProvider:    dst.Provider,
		idempotencyKey: idempotencyKey,
		recID:          rec.ID,
		title:          rec.Title,
	})
	return fmt.Sprintf("%s:%s:%s", dst.Provider, sy.Kind, rec.ID), nil
}

func (m *mockSaaSClient) writeCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.writes)
}

// TestSaaSSyncPluginsRegistrationAnd3LayerIdempotency proves across ALL four
// canonical SaaS SyncPlugin kinds (drive, mail, crm, cms):
//  1. POST /v1/sync creates each kind with canonical default native target and
//     rejects trigger="poll" (zero polling).
//  2. Webhook ingest (POST /v1/sync/webhook) writes target items once and
//     advances sync.cursor monotonically.
//  3. Replaying duplicate webhooks/events (identical source_event_id, identical
//     idempotency_key, identical cursor, AND a 16-goroutine concurrent -race
//     burst) produces 0 duplicate writes.
//  4. A newer event with unchanged content produces 0 duplicate writes via
//     Layer-3 saas_item_link content_hash, while updated content updates in
//     place and advances cursor.
//  5. Echo events from Sync.Actor are skipped by the loop guard with 0 writes.
//  6. Manual POST /v1/sync/:id/run and on-demand GET /v1/sync?refresh=true
//     coalesce cleanly via singleflight without duplicate writes.
//  7. Deleting a sync cascades sync_event_dedupe and saas_item_link rows.
func TestSaaSSyncPluginsRegistrationAnd3LayerIdempotency(t *testing.T) {
	kinds := []struct {
		kind          string
		provider      string
		locator       string
		wantNativeTgt string
		partition     string
	}{
		{kindDrive, "google-drive", "folders/engineering-specs", "hanzo-drive", "drive:changes"},
		{kindMail, "gmail", "labels/INBOX", "hanzo-mail", "mail:history"},
		{kindCRM, "hubspot", "pipelines/enterprise", "hanzo-crm", "crm:contacts"},
		{kindCMS, "notion", "spaces/product-docs", "hanzo-cms", "cms:pages"},
	}

	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountSync(t)
		st := testStore(t)

		clients := map[string]*mockSaaSClient{}
		for _, tc := range kinds {
			clients[tc.kind] = newMockSaaSClient()
		}
		setSaaSClientFactory(func(_ context.Context, _ string, sy Sync, _ Event) (SaaSClient, error) {
			c, ok := clients[sy.Kind]
			if !ok {
				return nil, fmt.Errorf("unexpected saas kind %s", sy.Kind)
			}
			return c, nil
		})
		t.Cleanup(func() { setSaaSClientFactory(nil) })

		prevCooldown := refreshCooldown
		refreshCooldown = 150 * time.Millisecond
		t.Cleanup(func() { refreshCooldown = prevCooldown })

		for _, tc := range kinds {
			t.Run(tc.kind, func(t *testing.T) {
				// trigger="poll" is permanently rejected.
				if code, body := do(t, app, http.MethodPost, "/v1/sync", "acme", map[string]any{
					"kind":    tc.kind,
					"source":  map[string]any{"provider": tc.provider, "locator": tc.locator},
					"trigger": "poll",
				}); code != http.StatusBadRequest {
					t.Fatalf("poll trigger want 400, got %d (%s)", code, body)
				}

				// Create sync via POST /v1/sync with default native target.
				code, body := do(t, app, http.MethodPost, "/v1/sync", "acme", map[string]any{
					"kind":      tc.kind,
					"source":    map[string]any{"provider": tc.provider, "locator": tc.locator},
					"direction": "both",
					"trigger":   "webhook",
					"actor":     "hanzo-sync",
				})
				if code != http.StatusOK {
					t.Fatalf("create %s want 200, got %d (%s)", tc.kind, code, body)
				}
				var created syncView
				if err := json.Unmarshal(body, &created); err != nil {
					t.Fatalf("decode syncView: %v", err)
				}
				if created.Kind != tc.kind || created.Target.Provider != tc.wantNativeTgt {
					t.Fatalf("unexpected created view: %+v", created)
				}

				mc := clients[tc.kind]
				webhookPayload := map[string]any{
					"kind":           tc.kind,
					"provider":       tc.provider,
					"locator":        tc.locator,
					"ref":            tc.partition,
					"after":          "cur_001",
					"actor":          "human-editor",
					"sourceEventId":  "evt_" + tc.kind + "_1",
					"idempotencyKey": "idem_" + tc.kind + "_1",
					"payload": map[string]any{
						"id":    "item_1",
						"title": "Initial " + tc.kind + " record",
					},
				}

				// First webhook lands -> 1 write, cursor advances to cur_001.
				code, body = do(t, app, http.MethodPost, "/v1/sync/webhook", "acme", webhookPayload)
				if code != http.StatusOK {
					t.Fatalf("webhook 1 want 200, got %d (%s)", code, body)
				}
				var wout syncWebhookOut
				_ = json.Unmarshal(body, &wout)
				if wout.Ran != 1 || mc.writeCount() != 1 {
					t.Fatalf("first webhook want ran=1 writes=1, got out=%+v writes=%d", wout, mc.writeCount())
				}
				syRow, err := st.Get(context.Background(), "acme", created.ID)
				if err != nil {
					t.Fatalf("get sync row: %v", err)
				}
				if gotCur := parseCursor(syRow.Cursor)[tc.partition]; gotCur != "cur_001" {
					t.Fatalf("cursor want cur_001, got %q (raw=%s)", gotCur, syRow.Cursor)
				}

				// Concurrent 16-goroutine replay burst with same source_event_id / idempotency_key -> 0 additional writes.
				var wg gosync.WaitGroup
				for range 16 {
					wg.Add(1)
					go func() {
						defer wg.Done()
						_, _ = cloud.Sync(context.Background(), cloud.SyncEvent{
							Kind:           tc.kind,
							Provider:       tc.provider,
							Org:            "acme",
							Locator:        tc.locator,
							Ref:            tc.partition,
							After:          "cur_001",
							Actor:          "human-editor",
							SourceEventID:  "evt_" + tc.kind + "_1",
							IdempotencyKey: "idem_" + tc.kind + "_1",
							Payload: map[string]any{
								"id":    "item_1",
								"title": "Initial " + tc.kind + " record",
							},
						})
					}()
				}
				wg.Wait()
				if mc.writeCount() != 1 {
					t.Fatalf("concurrent duplicate burst caused duplicate writes: got %d, want 1", mc.writeCount())
				}

				// Replay with same source_event_id even under a NEW cursor -> Layer-2 blocks with 0 writes.
				dupEvt := map[string]any{
					"kind":          tc.kind,
					"provider":      tc.provider,
					"locator":       tc.locator,
					"ref":           tc.partition,
					"after":         "cur_002_stale_dup",
					"actor":         "human-editor",
					"sourceEventId": "evt_" + tc.kind + "_1",
					"payload": map[string]any{
						"id":    "item_1",
						"title": "Should not write because sourceEventId already applied",
					},
				}
				code, body = do(t, app, http.MethodPost, "/v1/sync/webhook", "acme", dupEvt)
				if code != http.StatusOK || mc.writeCount() != 1 {
					t.Fatalf("source_event_id replay wrote: code=%d writes=%d (%s)", code, mc.writeCount(), body)
				}

				// Replay with same idempotency_key under a different source_event_id -> Layer-2 blocks with 0 writes.
				dupIdem := map[string]any{
					"kind":           tc.kind,
					"provider":       tc.provider,
					"locator":        tc.locator,
					"ref":            tc.partition,
					"after":          "cur_002_idem_dup",
					"actor":          "human-editor",
					"sourceEventId":  "evt_" + tc.kind + "_other",
					"idempotencyKey": "idem_" + tc.kind + "_1",
					"payload": map[string]any{
						"id":    "item_1",
						"title": "Should not write because idempotencyKey already applied",
					},
				}
				code, body = do(t, app, http.MethodPost, "/v1/sync/webhook", "acme", dupIdem)
				if code != http.StatusOK || mc.writeCount() != 1 {
					t.Fatalf("idempotency_key replay wrote: code=%d writes=%d (%s)", code, mc.writeCount(), body)
				}

				// Echo from Sync.Actor -> loop guard skips with 0 writes.
				echo := map[string]any{
					"kind":          tc.kind,
					"provider":      tc.provider,
					"locator":       tc.locator,
					"ref":           tc.partition,
					"after":         "cur_echo",
					"actor":         "hanzo-sync",
					"sourceEventId": "evt_" + tc.kind + "_echo",
					"payload": map[string]any{
						"id":    "item_echo",
						"title": "Bot echo",
					},
				}
				_, _ = do(t, app, http.MethodPost, "/v1/sync/webhook", "acme", echo)
				if mc.writeCount() != 1 {
					t.Fatalf("actor echo wrote: got %d, want 1", mc.writeCount())
				}

				// New event with UNCHANGED content -> cursor advances to cur_002, Layer-3 skips write (still 1 write).
				unchanged := map[string]any{
					"kind":          tc.kind,
					"provider":      tc.provider,
					"locator":       tc.locator,
					"ref":           tc.partition,
					"after":         "cur_002",
					"actor":         "human-editor",
					"sourceEventId": "evt_" + tc.kind + "_2",
					"payload": map[string]any{
						"id":    "item_1",
						"title": "Initial " + tc.kind + " record",
					},
				}
				_, _ = do(t, app, http.MethodPost, "/v1/sync/webhook", "acme", unchanged)
				if mc.writeCount() != 1 {
					t.Fatalf("unchanged content caused write: got %d, want 1", mc.writeCount())
				}
				syRow, _ = st.Get(context.Background(), "acme", created.ID)
				if gotCur := parseCursor(syRow.Cursor)[tc.partition]; gotCur != "cur_002" {
					t.Fatalf("cursor want cur_002 after unchanged delta, got %q", gotCur)
				}

				// New event with UPDATED content -> 1 in-place upsert (total writes = 2), cursor advances to cur_003.
				updated := map[string]any{
					"kind":           tc.kind,
					"provider":       tc.provider,
					"locator":        tc.locator,
					"ref":            tc.partition,
					"after":          "cur_003",
					"actor":          "human-editor",
					"sourceEventId":  "evt_" + tc.kind + "_3",
					"idempotencyKey": "idem_" + tc.kind + "_3",
					"payload": map[string]any{
						"id":    "item_1",
						"title": "Updated " + tc.kind + " record v2",
					},
				}
				code, body = do(t, app, http.MethodPost, "/v1/sync/webhook", "acme", updated)
				if code != http.StatusOK || mc.writeCount() != 2 {
					t.Fatalf("updated event want 200 and 2 total writes, got %d writes=%d (%s)", code, mc.writeCount(), body)
				}
				syRow, _ = st.Get(context.Background(), "acme", created.ID)
				if gotCur := parseCursor(syRow.Cursor)[tc.partition]; gotCur != "cur_003" {
					t.Fatalf("cursor want cur_003, got %q", gotCur)
				}

				// Manual POST /v1/sync/:id/run with no new delta -> 0 extra writes.
				code, body = do(t, app, http.MethodPost, "/v1/sync/"+created.ID+"/run", "acme", nil)
				if code != http.StatusAccepted {
					t.Fatalf("manual run want 202, got %d (%s)", code, body)
				}
				mounted.Load().State.refreshWG.Wait()
				if mc.writeCount() != 2 {
					t.Fatalf("idempotent manual /run wrote extra records: got %d, want 2", mc.writeCount())
				}

				// Concurrent GET /v1/sync/:id?refresh=true coalesces via singleflight.
				pullsBefore := mc.pulls.Load()
				var rwg gosync.WaitGroup
				for range 5 {
					rwg.Add(1)
					go func() {
						defer rwg.Done()
						c, b := do(t, app, http.MethodGet, "/v1/sync/"+created.ID+"?refresh=true", "acme", nil)
						if c != http.StatusOK {
							t.Errorf("refresh get want 200, got %d (%s)", c, b)
						}
					}()
				}
				rwg.Wait()
				mounted.Load().State.refreshWG.Wait()
				if gotDeltaPulls := mc.pulls.Load() - pullsBefore; gotDeltaPulls != 1 {
					t.Fatalf("refresh=true coalesce want 1 pull, got %d", gotDeltaPulls)
				}

				// Delete cascades sync_event_dedupe and saas_item_link rows.
				code, _ = do(t, app, http.MethodDelete, "/v1/sync/"+created.ID, "acme", nil)
				if code != http.StatusNoContent {
					t.Fatalf("delete want 204, got %d", code)
				}
				links, err := st.ListSaaSItemLinks(context.Background(), created.ID, tc.kind)
				if err != nil || len(links) != 0 {
					t.Fatalf("saas_item_link not cascaded on delete: len=%d err=%v", len(links), err)
				}
				hasRec, err := st.HasEventReceipt(context.Background(), created.ID, "evt_"+tc.kind+"_1", "")
				if err != nil || hasRec {
					t.Fatalf("sync_event_dedupe not cascaded on delete: has=%v err=%v", hasRec, err)
				}
			})
		}
	})
}

// TestZeroPollingTickersInSyncPackage enforces the HIP-1505 zero-polling
// invariant across every non-test Go file in apps/sync.
func TestZeroPollingTickersInSyncPackage(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		src, err := os.ReadFile(filepath.Join(".", e.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		for _, forbidden := range []string{"NewTicker", "time.Tick("} {
			if strings.Contains(string(src), forbidden) {
				t.Errorf("%s contains forbidden polling ticker %q", e.Name(), forbidden)
			}
		}
	}
}
