package cloud

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/audit"
	"hanzo.ai/cloud/sdk/kit"
	tasksclient "hanzo.ai/tasks/pkg/sdk/client"
	tasksengine "hanzo.ai/tasks/pkg/tasks"
	"zap-proto.io/zip"
)

// holder is a trail holder that can be taken down: the chain a Remote recorder asks.
type holder struct {
	down atomic.Bool
	mu   sync.Mutex
	rows []audit.Record
}

func (h *holder) Append(_ context.Context, rec audit.Record) (audit.Record, error) {
	if h.down.Load() {
		return audit.Record{}, errors.New("holder unreachable")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	rec.Seq = uint64(len(h.rows))
	h.rows = append(h.rows, rec)
	return rec, nil
}

func (h *holder) Query(_ context.Context, f audit.Filter) ([]audit.Record, int, error) {
	if h.down.Load() {
		return nil, 0, errors.New("holder unreachable")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []audit.Record
	for _, r := range h.rows {
		if (!f.Since.IsZero() && r.Time.Before(f.Since)) || (!f.Until.IsZero() && r.Time.After(f.Until)) {
			continue
		}
		out = append(out, r)
	}
	return out, len(out), nil
}

func (h *holder) count(requestID, result string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, r := range h.rows {
		if r.RequestID == requestID && r.Outcome.Result == result {
			n++
		}
	}
	return n
}

func spoolApp(t *testing.T, h *holder, engine bool) (*zip.App, *atomic.Int32) {
	t.Helper()
	if engine {
		emb, err := tasksengine.Embed(context.Background(), durableConfig(filepath.Join(kit.Sockets(t), "t.sock"), t.TempDir(), nil, "audit-test", nil))
		if err != nil {
			t.Fatalf("tasks.Embed: %v", err)
		}
		t.Cleanup(func() { _ = emb.Stop(context.Background()) })
		spoolEngine = func() *tasksengine.Embedded { return emb }
	} else {
		spoolEngine = func() *tasksengine.Embedded { return nil }
	}
	t.Cleanup(func() {
		spoolEngine = EmbeddedTasks
		spoolRecorder.Store(nil)
		auditSpool.close()
	})
	auditSpool.close()

	app := zip.New(zip.Config{ReadBufferSize: 16 << 10})
	app.Use(AuditTrail(audit.Remote("holder", h)))
	ran := &atomic.Int32{}
	app.Raw(http.MethodPost, "/v1/chat/completions", func(c *zip.Ctx) error {
		ran.Add(1)
		return c.JSON(http.StatusOK, map[string]string{"ok": "true"})
	})
	return app, ran
}

func post(t *testing.T, app *zip.App, id string) *http.Response {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
	req.Header.Set("X-Request-Id", id)
	req.Header.Set("X-User-Id", "u1")
	req.Header.Set("X-Org-Id", "o1")
	resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	return resp
}

// The trail's holder is down: the request is accepted, its records are queued, and
// once the holder is back each lands in the chain exactly once.
func TestAuditSpool_HolderDownRequestSucceedsAndDrains(t *testing.T) {
	h := &holder{}
	app, ran := spoolApp(t, h, true)
	h.down.Store(true)

	resp := post(t, app, "req-spool-1")
	if resp.StatusCode != http.StatusOK || ran.Load() != 1 {
		t.Fatalf("status=%d ran=%d, want 200 and the handler run", resp.StatusCode, ran.Load())
	}
	if n := len(h.rows); n != 0 {
		t.Fatalf("holder has %d rows while down", n)
	}

	h.down.Store(false)
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if h.count("req-spool-1", "begun") == 1 && h.count("req-spool-1", "success") == 1 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if b, s := h.count("req-spool-1", "begun"), h.count("req-spool-1", "success"); b != 1 || s != 1 {
		t.Fatalf("after drain begun=%d success=%d, want one each", b, s)
	}
	// A second drain pass must find the record and add nothing.
	time.Sleep(1500 * time.Millisecond)
	if b := h.count("req-spool-1", "begun"); b != 1 {
		t.Fatalf("begun appended %d times", b)
	}
}

// The activity run again after the chain already holds the record appends nothing.
func TestAuditSpool_DrainIsIdempotent(t *testing.T) {
	h := &holder{}
	rec := audit.Remote("holder", h)
	spoolRecorder.Store(rec)
	r := audit.Record{Time: time.Now().UTC(), Action: "POST /v1/x", RequestID: "req-idem", Outcome: audit.Outcome{Result: "begun"}}
	for i := 0; i < 3; i++ {
		if err := AuditAppendActivity(context.Background(), r); err != nil {
			t.Fatal(err)
		}
	}
	if n := h.count("req-idem", "begun"); n != 1 {
		t.Fatalf("appended %d times, want 1", n)
	}
}

// Neither the holder nor the engine can take the record: AU-5 refuses the request
// and the handler never runs.
func TestAuditSpool_NothingDurableFailsClosed(t *testing.T) {
	h := &holder{}
	app, ran := spoolApp(t, h, false)
	h.down.Store(true)

	resp := post(t, app, "req-closed-1")
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status=%d, want 503", resp.StatusCode)
	}
	if ran.Load() != 0 {
		t.Fatalf("handler ran %d times with no durable record", ran.Load())
	}
}

// Surviving AuditAppendWorkflow runs queued before a restart must drain eagerly
// once both the embedded tasks engine and the audit recorder are installed —
// without waiting for a new primary audit write failure to lazily dial the queue.
func TestAuditSpool_EagerWorkerDrainsSurvivingWorkflowsOnBoot(t *testing.T) {
	t.Cleanup(func() {
		spoolEngine = EmbeddedTasks
		spoolRecorder.Store(nil)
		auditSpool.close()
	})

	// Guard: calling startAuditSpool without engine or recorder must be a fast no-op.
	spoolEngine = func() *tasksengine.Embedded { return nil }
	spoolRecorder.Store(nil)
	auditSpool.close()
	startAuditSpool()

	emb, err := tasksengine.Embed(context.Background(), durableConfig(filepath.Join(kit.Sockets(t), "eager.sock"), t.TempDir(), nil, "audit-eager-test", nil))
	if err != nil {
		t.Fatalf("tasks.Embed: %v", err)
	}
	t.Cleanup(func() {
		auditSpool.close()
		_ = emb.Stop(context.Background())
	})

	// Enqueue two surviving runs directly onto the engine (no audit-append worker running yet).
	producer, err := tasksclient.Dial(tasksclient.Options{Address: emb.Address(), Namespace: "default"})
	if err != nil {
		t.Fatalf("dial producer: %v", err)
	}
	defer producer.Close()

	rec1 := audit.Record{
		Time:      time.Now().UTC(),
		Action:    "POST /v1/chat/completions",
		RequestID: "req-surviving-1",
		Outcome:   audit.Outcome{Result: "begun"},
	}
	if _, err := producer.ExecuteWorkflow(context.Background(), tasksclient.StartWorkflowOptions{
		ID:        "audit.append:" + spoolKey(rec1),
		TaskQueue: auditQueue,
	}, AuditAppendWorkflow, rec1); err != nil {
		t.Fatalf("enqueue surviving run 1: %v", err)
	}

	h := &holder{}
	rec := audit.Remote("holder", h)

	// Order A: recorder installed first (engine nil), then engine becomes ready -> startAuditSpool().
	RegisterAuditSpoolRecorder(rec)
	if h.count("req-surviving-1", "begun") != 0 {
		t.Fatal("drained before engine was wired")
	}
	spoolEngine = func() *tasksengine.Embedded { return emb }
	startAuditSpool()

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if h.count("req-surviving-1", "begun") == 1 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if got := h.count("req-surviving-1", "begun"); got != 1 {
		t.Fatalf("order A: surviving run 1 count=%d, want 1", got)
	}

	// Order B: engine already ready before RegisterAuditSpoolRecorder runs (simulating fresh process).
	auditSpool.close()
	spoolRecorder.Store(nil)
	rec2 := audit.Record{
		Time:      time.Now().UTC(),
		Action:    "POST /v1/chat/completions",
		RequestID: "req-surviving-2",
		Outcome:   audit.Outcome{Result: "success"},
	}
	if _, err := producer.ExecuteWorkflow(context.Background(), tasksclient.StartWorkflowOptions{
		ID:        "audit.append:" + spoolKey(rec2),
		TaskQueue: auditQueue,
	}, AuditAppendWorkflow, rec2); err != nil {
		t.Fatalf("enqueue surviving run 2: %v", err)
	}

	RegisterAuditSpoolRecorder(rec)
	deadline = time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if h.count("req-surviving-2", "success") == 1 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if got := h.count("req-surviving-2", "success"); got != 1 {
		t.Fatalf("order B: surviving run 2 count=%d, want 1", got)
	}
}

type blockingHolder struct{}

func (blockingHolder) Append(ctx context.Context, _ audit.Record) (audit.Record, error) {
	<-ctx.Done()
	return audit.Record{}, ctx.Err()
}

func (blockingHolder) Query(context.Context, audit.Filter) ([]audit.Record, int, error) {
	return nil, 0, nil
}

func TestAppendRecordBoundsPrimaryWriteOnUnboundedContext(t *testing.T) {
	origTimeout := auditWriteTimeout
	auditWriteTimeout = 60 * time.Millisecond
	spoolEngine = func() *tasksengine.Embedded { return nil }
	t.Cleanup(func() {
		auditWriteTimeout = origTimeout
		spoolEngine = EmbeddedTasks
		auditSpool.close()
	})
	auditSpool.close()

	rec := audit.Remote("blocking-holder", blockingHolder{})
	start := time.Now()
	err := appendRecord(context.Background(), rec, audit.Record{
		Action:    "POST /v1/iam/oauth/token",
		RequestID: "req-bound-1",
		Outcome:   audit.Outcome{Result: "begun"},
	}, true)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("appendRecord err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > time.Second {
		t.Fatalf("appendRecord blocked %s on unbounded context instead of capping at auditWriteTimeout", elapsed)
	}
}
