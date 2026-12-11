// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package o11y

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
)

func TestIncidentAggregationDeduplicatesAndRoutesInbox(t *testing.T) {
	a := alertsApp(t)
	var sent atomic.Int32
	swapEgress(t, egress{name: "test", send: func(context.Context, string) error {
		sent.Add(1)
		return nil
	}})

	var inboxMu sync.Mutex
	var inboxCalls []client.InboxTodoSyncIn
	inboxSyncFn = func(_ context.Context, in *client.InboxTodoSyncIn) (*client.InboxTodoSyncOut, error) {
		inboxMu.Lock()
		inboxCalls = append(inboxCalls, *in)
		inboxMu.Unlock()
		st := "needs_you"
		if in.Resolved {
			st = "answered"
		}
		return &client.InboxTodoSyncOut{CardID: "card-sql-1", Status: st, Created: !in.Resolved}, nil
	}

	now := time.Date(2026, 12, 11, 20, 0, 0, 0, time.UTC)
	prevNow := incidentNow
	incidentNow = func() time.Time { return now }
	t.Cleanup(func() { incidentNow = prevNow })

	warnPayload := `{"receiver":"hanzo-warning","status":"firing","alerts":[{"status":"firing","labels":{"alertname":"CronScheduleFailing","severity":"warning","entry":"cron-sql-backup","service.instance.id":"dgx"},"annotations":{"summary":"cron-sql-backup failed 7 times"}}]}`
	warnPeer2Payload := `{"receiver":"hanzo-warning","status":"firing","alerts":[{"status":"firing","labels":{"alertname":"CronScheduleFailing","severity":"warning","entry":"cron-sql-backup","service.instance.id":"van"},"annotations":{"summary":"cron-sql-backup failed 7 times"}}]}`

	// 1. First firing opens incident, delivers once, and creates Inbox card assigned to o11y/sql.
	if code, _ := post(t, a, "/v1/o11y/alerts/hanzo-slack", warnPayload); code != http.StatusOK {
		t.Fatalf("first fire: %d", code)
	}
	if sent.Load() != 1 {
		t.Fatalf("sent=%d want 1", sent.Load())
	}

	// 2. Duplicate firing from another peer (different service.instance.id) must NOT re-notify.
	now = now.Add(5 * time.Minute)
	if code, _ := post(t, a, "/v1/o11y/alerts/hanzo-slack", warnPeer2Payload); code != http.StatusOK {
		t.Fatalf("dup fire: %d", code)
	}
	if sent.Load() != 1 {
		t.Fatalf("duplicate fired external egress: sent=%d want 1", sent.Load())
	}

	// 3. Warning does NOT spam reminders even after 5 hours.
	now = now.Add(5 * time.Hour)
	if code, _ := post(t, a, "/v1/o11y/alerts/hanzo-slack", warnPayload); code != http.StatusOK {
		t.Fatalf("warn repeat: %d", code)
	}
	if sent.Load() != 1 {
		t.Fatalf("warning reminder spammed: sent=%d want 1", sent.Load())
	}

	// 4. Meaningful severity escalation (warning -> critical) MUST notify immediately.
	critPayload := `{"receiver":"hanzo-critical","status":"firing","alerts":[{"status":"firing","labels":{"alertname":"CronScheduleFailing","severity":"critical","entry":"cron-sql-backup"},"annotations":{"summary":"cron-sql-backup critical"}}]}`
	now = now.Add(1 * time.Minute)
	if code, _ := post(t, a, "/v1/o11y/alerts/hanzo-slack", critPayload); code != http.StatusOK {
		t.Fatalf("escalate: %d", code)
	}
	if sent.Load() != 2 {
		t.Fatalf("escalation did not notify: sent=%d want 2", sent.Load())
	}

	// 5. Critical duplicate within 4h cooldown does NOT re-notify, but past 4h reminds once.
	now = now.Add(1 * time.Hour)
	post(t, a, "/v1/o11y/alerts/hanzo-slack", critPayload)
	if sent.Load() != 2 {
		t.Fatalf("critical within reminder cooldown spammed: sent=%d want 2", sent.Load())
	}
	now = now.Add(3*time.Hour + time.Minute)
	post(t, a, "/v1/o11y/alerts/hanzo-slack", critPayload)
	if sent.Load() != 3 {
		t.Fatalf("critical reminder after 4h missed: sent=%d want 3", sent.Load())
	}

	// 6. Correlated distinct alert on same dependency (BackupFailed on cron-sql-backup) is NEVER suppressed
	//    and links to the same dependency group & responsible agent.
	backupPayload := `{"receiver":"hanzo-critical","status":"firing","alerts":[{"status":"firing","labels":{"alertname":"BackupFailed","severity":"critical","entry":"cron-sql-backup"},"annotations":{"summary":"backup failed"}}]}`
	post(t, a, "/v1/o11y/alerts/hanzo-slack", backupPayload)
	if sent.Load() != 4 {
		t.Fatalf("distinct correlated alert suppressed: sent=%d want 4", sent.Load())
	}

	// 7. Verified resolution notifies once, closes incident, and auto-resolves Inbox card;
	//    duplicate resolved does not re-page.
	resolvedPayload := `{"receiver":"hanzo-critical","status":"resolved","alerts":[{"status":"resolved","labels":{"alertname":"CronScheduleFailing","severity":"critical","entry":"cron-sql-backup"},"annotations":{"summary":"cron-sql-backup recovered"}}]}`
	now = now.Add(2 * time.Minute)
	post(t, a, "/v1/o11y/alerts/hanzo-slack", resolvedPayload)
	post(t, a, "/v1/o11y/alerts/hanzo-slack", resolvedPayload)
	if sent.Load() != 5 {
		t.Fatalf("resolved notification count=%d want 5", sent.Load())
	}

	// 8. Reopening after verified resolution notifies as a new failure.
	now = now.Add(10 * time.Minute)
	post(t, a, "/v1/o11y/alerts/hanzo-slack", warnPayload)
	if sent.Load() != 6 {
		t.Fatalf("reopen after resolution did not notify: sent=%d want 6", sent.Load())
	}

	// 9. GET /v1/o11y/incidents surfaces occurrence counts, history, correlation, and Inbox link.
	code, body := get(t, a, "/v1/o11y/incidents")
	if code != http.StatusOK {
		t.Fatalf("GET /v1/o11y/incidents: %d %s", code, body)
	}
	var out IncidentsOut
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("decode incidents: %v", err)
	}
	if out.Total != 2 || out.Active != 2 {
		t.Fatalf("incidents total=%d active=%d want 2/2", out.Total, out.Active)
	}
	for _, inc := range out.Incidents {
		if inc.Dependency != "cron-sql-backup" || inc.Agent != "o11y/sql" {
			t.Fatalf("unexpected correlation: %+v", inc)
		}
		if inc.InboxCardID != "card-sql-1" {
			t.Fatalf("missing inbox card id on incident: %+v", inc)
		}
	}

	inboxMu.Lock()
	defer inboxMu.Unlock()
	var sawOpen, sawResolved bool
	for _, call := range inboxCalls {
		if call.Agent != "o11y/sql" || !strings.HasPrefix(call.DedupeKey, "o11y-incident:") {
			t.Fatalf("bad inbox sync call: %+v", call)
		}
		if call.Resolved {
			sawResolved = true
		} else {
			sawOpen = true
		}
	}
	if !sawOpen || !sawResolved {
		t.Fatalf("expected both open and resolved inbox syncs, got %+v", inboxCalls)
	}
}

func TestCrossPeerDedupPreventsDuplicateExternalPages(t *testing.T) {
	a := alertsApp(t)
	var sent atomic.Int32
	swapEgress(t, egress{name: "test", send: func(context.Context, string) error {
		sent.Add(1)
		return nil
	}})

	prevOnce := crossPeerOnceFn
	var seen sync.Map
	crossPeerOnceFn = func(_ context.Context, key string, _ time.Duration) (bool, error) {
		_, loaded := seen.LoadOrStore(key, true)
		return !loaded, nil
	}
	t.Cleanup(func() { crossPeerOnceFn = prevOnce })

	payload := `{"receiver":"hanzo-critical","status":"firing","alerts":[{"status":"firing","labels":{"alertname":"EventIngestServerErrors","severity":"critical","product":"event"},"annotations":{"summary":"5xx spike"}}]}`
	// Simulate peer A receiving alert, then peer B with empty local store receiving same alert.
	post(t, a, "/v1/o11y/alerts/hanzo-slack", payload)
	resetIncidents()
	post(t, a, "/v1/o11y/alerts/hanzo-slack", payload)
	if sent.Load() != 1 {
		t.Fatalf("cross-peer dedup failed: sent=%d want 1", sent.Load())
	}
}

func TestIncidentAggregationConcurrentRace(t *testing.T) {
	a := alertsApp(t)
	var wg sync.WaitGroup
	for g := range 16 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 5 {
				body := fmt.Sprintf(`{"receiver":"hanzo-warning","status":"firing","alerts":[{"status":"firing","labels":{"alertname":"Alert%d","severity":"warning","entry":"dep-%d"}}]}`, i%3, id%4)
				post(t, a, "/v1/o11y/alerts/hanzo-slack", body)
			}
		}(g)
	}
	wg.Wait()
	code, _ := get(t, a, "/v1/o11y/incidents")
	if code != http.StatusOK {
		t.Fatalf("GET /v1/o11y/incidents after concurrent load: %d", code)
	}
}
