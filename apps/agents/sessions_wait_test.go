package agents

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"hanzo.ai/cloud/harness/sqltest"
	"hanzo.ai/cloud/sdk/infer"
)

func TestWaitSessionWakesInstantlyOnBusEvent(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		if waitSessionBusFallbackInterval < 30*time.Second {
			t.Fatalf("waitSessionBusFallbackInterval = %v, want >= 30s", waitSessionBusFallbackInterval)
		}
		app := mountApp(t, &scriptAI{replies: []infer.ChatResponse{{Content: "ok"}}})

		sessID, err := OpenSessionOn(context.Background(), "acme", BillingActor("acme", "u-acme"), "watchdog", "bus wake test", "", "")
		if err != nil {
			t.Fatalf("OpenSessionOn: %v", err)
		}

		type res struct {
			code int
			body []byte
		}
		done := make(chan res, 1)
		go func() {
			code, body := do(t, app, http.MethodPost, "/v1/agent/sessions/"+sessID+"/wait", "acme", map[string]any{"timeoutSeconds": 20})
			done <- res{code, body}
		}()

		// Give the wait handler time to subscribe to s.State.bus and park on the 30s fallback ticker.
		time.Sleep(40 * time.Millisecond)

		start := time.Now()
		_ = LogSessionEvent(context.Background(), "acme", sessID, KindMessage, BillingActor("acme", "u-acme"), []byte(`{"role":"assistant","text":"bus wakeup delivered"}`))
		if err := CloseSession(context.Background(), "acme", sessID, StatusDone, ""); err != nil {
			t.Fatalf("CloseSession: %v", err)
		}

		select {
		case r := <-done:
			if r.code != http.StatusOK {
				t.Fatalf("wait status = %d: %s", r.code, r.body)
			}
			var out sessionWaitOut
			if err := json.Unmarshal(r.body, &out); err != nil {
				t.Fatalf("decode wait response: %v (%s)", err, r.body)
			}
			if !out.Terminal || out.TimedOut || out.Status != StatusDone || out.Message != "bus wakeup delivered" {
				t.Fatalf("unexpected wait response: %+v", out)
			}
			if elapsed := time.Since(start); elapsed > time.Second {
				t.Fatalf("wait took %v after bus event, want immediate wake (fallback is %v)", elapsed, waitSessionBusFallbackInterval)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("wait did not wake immediately on bus event (fallback is %v)", waitSessionBusFallbackInterval)
		}
	})
}
