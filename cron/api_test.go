// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package cron

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/kit"
	tasksclient "hanzo.ai/tasks/pkg/sdk/client"
	tasksengine "hanzo.ai/tasks/pkg/tasks"
	"zap-proto.io/zip"
)

func setupCronAPITest(t *testing.T) (*zip.App, *tasksengine.Embedded) {
	t.Helper()
	dir := kit.Sockets(t)
	eng, err := tasksengine.Embed(context.Background(), tasksengine.EmbedConfig{
		Address: filepath.Join(dir, "tasks.sock"),
		DataDir: dir,
		NodeID:  "cron-api-test",
	})
	if err != nil {
		t.Fatalf("tasks.Embed: %v", err)
	}
	t.Cleanup(func() { _ = eng.Stop(context.Background()) })

	// Ensure default namespace exists for worker subscription.
	_ = eng.View(tasksengine.Org("hanzo")).RegisterNamespace(tasksengine.Namespace{
		NamespaceInfo: tasksengine.NamespaceInfo{Name: namespace},
	})
	cli, err := tasksclient.Dial(tasksclient.Options{Address: eng.Address(), Namespace: namespace})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(cli.Close)
	w := newCronWorker(cli)
	if err := w.Start(); err != nil {
		t.Fatalf("worker: %v", err)
	}
	t.Cleanup(w.Stop)

	prevEng := cronTasksEngine
	cronTasksEngine = func() *tasksengine.Embedded { return eng }
	t.Cleanup(func() { cronTasksEngine = prevEng })

	prevLoop := cronAllowLoopback
	cronAllowLoopback = true
	t.Cleanup(func() { cronAllowLoopback = prevLoop })

	app := zip.New(zip.Config{DisableStartupMessage: true})
	MountHTTP(app)
	return app, eng
}

func cronReq(t *testing.T, app *zip.App, method, path, org string, body any) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if org != "" {
		req.Header.Set("X-User-Id", "u-"+org)
		req.Header.Set("X-Org-Id", org)
	}
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

func TestCronAPIRecurringLifecycleAndIsolation(t *testing.T) {
	app, _ := setupCronAPITest(t)

	var hits atomic.Int32
	var lastHeaderOrg string
	var lastBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastHeaderOrg = r.Header.Get("X-Hanzo-Org-Id")
		b, _ := io.ReadAll(r.Body)
		lastBody = string(b)
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// 1. Unauthenticated / org-less refused fail-closed.
	if st, _ := cronReq(t, app, http.MethodGet, "/v1/cron/jobs", "", nil); st != http.StatusUnauthorized && st != http.StatusForbidden {
		t.Fatalf("unauthenticated GET status = %d, want 401/403", st)
	}
	orglessReq := httptest.NewRequest(http.MethodGet, "/v1/cron/jobs", nil)
	orglessReq.Header.Set("X-User-Id", "usr-only")
	if resp, err := app.Test(orglessReq); err != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("org-less GET status = %v (err=%v), want 403", resp, err)
	}

	// 2. Create recurring cron job in org "acme".
	st, body := cronReq(t, app, http.MethodPost, "/v1/cron/jobs", "acme", map[string]any{
		"name":     "daily-report",
		"cron":     "0 9 * * *",
		"timezone": "America/New_York",
		"handler":  srv.URL + "/hook",
		"payload":  map[string]any{"hello": "world"},
	})
	if st != http.StatusCreated {
		t.Fatalf("POST /v1/cron/jobs = %d: %s", st, body)
	}
	var created CronJob
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatalf("unmarshal created: %v", err)
	}
	if created.ID != "daily-report" || created.Timezone != "America/New_York" || created.TaskQueue != taskQueue || created.Status != "active" {
		t.Fatalf("unexpected created job: %+v", created)
	}

	// 3. List scoped to org: acme sees it, globex does NOT.
	st, body = cronReq(t, app, http.MethodGet, "/v1/cron/jobs", "acme", nil)
	if st != http.StatusOK || !bytes.Contains(body, []byte("daily-report")) {
		t.Fatalf("GET /v1/cron/jobs acme = %d: %s", st, body)
	}
	st, body = cronReq(t, app, http.MethodGet, "/v1/cron/jobs", "globex", nil)
	if st != http.StatusOK || bytes.Contains(body, []byte("daily-report")) {
		t.Fatalf("tenant isolation breach: globex got %s", body)
	}
	if st, _ = cronReq(t, app, http.MethodGet, "/v1/cron/jobs/daily-report", "globex", nil); st != http.StatusNotFound {
		t.Fatalf("globex get acme job = %d, want 404", st)
	}

	// 4. Patch timezone / cron / payload -> preserves schedule via hanzoai/tasks.
	st, body = cronReq(t, app, http.MethodPatch, "/v1/cron/jobs/daily-report", "acme", map[string]any{
		"cron":     "15 10 * * *",
		"timezone": "UTC",
		"payload":  map[string]any{"updated": true},
	})
	if st != http.StatusOK {
		t.Fatalf("PATCH /v1/cron/jobs/daily-report = %d: %s", st, body)
	}

	// 5. Pause + resume.
	st, body = cronReq(t, app, http.MethodPost, "/v1/cron/jobs/daily-report/pause", "acme", map[string]any{"note": "maint"})
	if st != http.StatusOK || !bytes.Contains(body, []byte(`"paused":true`)) {
		t.Fatalf("pause = %d: %s", st, body)
	}
	st, body = cronReq(t, app, http.MethodPost, "/v1/cron/jobs/daily-report/resume", "acme", nil)
	if st != http.StatusOK || !bytes.Contains(body, []byte(`"paused":false`)) {
		t.Fatalf("resume = %d: %s", st, body)
	}

	// 6. Trigger immediately -> executes CronHTTPWorkflow on cloud-cron queue -> hits callback.
	st, body = cronReq(t, app, http.MethodPost, "/v1/cron/jobs/daily-report/trigger", "acme", nil)
	if st != http.StatusOK {
		t.Fatalf("trigger = %d: %s", st, body)
	}
	deadline := time.Now().Add(15 * time.Second)
	for hits.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
	}
	if hits.Load() != 1 || lastHeaderOrg != "acme" || !bytes.Contains([]byte(lastBody), []byte(`"updated":true`)) {
		t.Fatalf("callback not invoked properly: hits=%d org=%q body=%q", hits.Load(), lastHeaderOrg, lastBody)
	}

	// 7. Runs endpoint reads durable execution history from hanzoai/tasks.
	deadline = time.Now().Add(15 * time.Second)
	var runs CronRunList
	for time.Now().Before(deadline) {
		st, body = cronReq(t, app, http.MethodGet, "/v1/cron/jobs/daily-report/runs", "acme", nil)
		if st == http.StatusOK && json.Unmarshal(body, &runs) == nil && len(runs.Runs) > 0 && runs.Runs[0].Status == "WORKFLOW_EXECUTION_STATUS_COMPLETED" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if len(runs.Runs) == 0 || runs.Runs[0].Status != "WORKFLOW_EXECUTION_STATUS_COMPLETED" {
		t.Fatalf("expected completed run in hanzoai/tasks, got %+v", runs)
	}

	// 8. Delete removes schedule cleanly.
	if st, _ = cronReq(t, app, http.MethodDelete, "/v1/cron/jobs/daily-report", "acme", nil); st != http.StatusOK {
		t.Fatalf("DELETE = %d", st)
	}
	if st, _ = cronReq(t, app, http.MethodGet, "/v1/cron/jobs/daily-report", "acme", nil); st != http.StatusNotFound {
		t.Fatalf("after DELETE GET = %d, want 404", st)
	}
}

func TestCronAPIOneShotAndValidation(t *testing.T) {
	app, _ := setupCronAPITest(t)

	var onceHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		onceHits.Add(1)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	// Invalid cron and SSRF private IPs must be rejected fail-closed.
	if st, _ := cronReq(t, app, http.MethodPost, "/v1/cron/jobs", "acme", map[string]any{
		"name": "bad", "cron": "not a cron", "handler": srv.URL,
	}); st != http.StatusBadRequest {
		t.Fatalf("invalid cron = %d, want 400", st)
	}
	cronAllowLoopback = false
	if st, _ := cronReq(t, app, http.MethodPost, "/v1/cron/jobs", "acme", map[string]any{
		"name": "ssrf", "cron": "0 * * * *", "handler": "http://169.254.169.254/latest/meta-data",
	}); st != http.StatusBadRequest {
		t.Fatalf("SSRF IP = %d, want 400", st)
	}
	cronAllowLoopback = true

	// One-shot job due immediately executes via durable CronOnceWorkflow.
	st, body := cronReq(t, app, http.MethodPost, "/v1/cron/jobs", "acme", map[string]any{
		"name":    "welcome-email",
		"run_at":  time.Now().UTC().Format(time.RFC3339),
		"handler": srv.URL + "/welcome",
	})
	if st != http.StatusCreated {
		t.Fatalf("one-shot create = %d: %s", st, body)
	}
	deadline := time.Now().Add(15 * time.Second)
	for onceHits.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
	}
	if onceHits.Load() != 1 {
		t.Fatalf("one-shot callback hits = %d, want 1", onceHits.Load())
	}
	st, body = cronReq(t, app, http.MethodGet, "/v1/cron/jobs/welcome-email", "acme", nil)
	if st != http.StatusOK || !bytes.Contains(body, []byte(`"kind":"once"`)) {
		t.Fatalf("GET one-shot = %d: %s", st, body)
	}
}
