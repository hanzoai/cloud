package workflow

import (
	"bytes"
	"context"
	"encoding/binary"
	"path/filepath"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/kit"
	"hanzo.ai/cloud/sdk/zapstream"
	tasks "hanzo.ai/tasks/pkg/tasks"
)

// Same u16 string/list format as hanzod's encode_wf_{attach,ready}_bin.
func wakeFrame(label string, idle byte, names ...string) []byte {
	b := []byte{1, idle}
	add := func(s string) { b = binary.LittleEndian.AppendUint16(b, uint16(len(s))); b = append(b, s...) }
	if label != "" {
		add(label)
	}
	b = binary.LittleEndian.AppendUint16(b, uint16(len(names)))
	for _, s := range names {
		add(s)
	}
	return b
}

func TestWorkerWakesAuthorize(t *testing.T) {
	ctx := t.Context()
	reg := install(t, machine{org: "acme", host: "dgx", owner: "alice"}, machine{org: "acme", host: "dgx2", owner: "alice"})
	h := newWorkerWakes()
	owner := zapstream.Viewer{Org: "acme", User: "alice"}
	id, id2 := machineID("dgx"), machineID("dgx2")
	q, q2 := "queue:"+id+".p1", "gpu:"+id2
	valid := wakeFrame("worker-queue", 1, q, "queue:any.p2")
	for i := range valid {
		if _, code := h.attach(ctx, owner, valid[:i]); code == 200 {
			t.Fatalf("accepted truncated packet at %d", i)
		}
	}
	for _, bad := range [][]byte{
		append(bytes.Clone(valid), 0), wakeFrame("dgx", 1), wakeFrame("dgx", 2, q), wakeFrame("dgx", 1, q, q),
		wakeFrame(id, 1, q2), wakeFrame("dgx", 1, q, q2), wakeFrame("dgx", 1, "gpu:dgx"), wakeFrame("dgx", 1, "arbitrary"),
	} {
		if _, code := h.attach(ctx, owner, bad); code == 200 {
			t.Errorf("accepted %x", bad)
		}
	}
	for _, v := range []zapstream.Viewer{
		{Org: "acme", User: "bob", Super: true}, {Org: "acme", User: "alice", App: true},
		{Org: "other", User: "alice"}, {Org: "acme"}, {User: "alice"},
	} {
		if _, code := h.attach(ctx, v, valid); code != 403 {
			t.Errorf("viewer %+v got %d", v, code)
		}
	}
	w, code := h.attach(ctx, owner, valid)
	if code != 200 {
		t.Fatalf("owner attach got %d", code)
	}
	clear(valid)
	if _, code := w.Call(ctx, workflowReady, wakeFrame("", 1, q2)); code != 403 {
		t.Errorf("switching devices got %d", code)
	}
	if b, code := w.Call(ctx, workflowReady, wakeFrame("", 1, q)); code != 200 || !bytes.Equal(b, []byte{1, 1}) {
		t.Errorf("ready got %d %x", code, b)
	}
	reg.fail(true)
	if _, code := w.Call(ctx, workflowReady, wakeFrame("", 1, q)); code != 503 {
		t.Errorf("registry down got %d", code)
	}
}

func nextWake(t *testing.T, c <-chan []byte) {
	t.Helper()
	select {
	case body := <-c:
		if !bytes.Equal(body, []byte{2, 3, 0, 0, 1, 1, 0, 0, 0, 0, 0, 0}) {
			t.Fatalf("unexpected wake: %x", body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no wake")
	}
}

func startWakeTest(t *testing.T, h *workerWakes) (*registry, zapstream.Worker, <-chan []byte, <-chan struct{}) {
	t.Helper()
	reg := install(t, machine{org: "acme", host: "dgx", owner: "alice"})
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	v := zapstream.Viewer{Org: "acme", User: "alice"}
	w, code := h.attach(ctx, v, wakeFrame("worker", 1, "queue:any.p1"))
	if code != 200 {
		t.Fatalf("attach got %d", code)
	}
	pushed := make(chan []byte, 8)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = w.Run(ctx, func(b []byte) error {
			select {
			case pushed <- b:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		if len(h.byOrg) != 0 {
			t.Error("subscription leaked")
		}
	})
	nextWake(t, pushed)
	return reg, w, pushed, done
}

func TestWorkerWakesFilterAndRevoke(t *testing.T) {
	h := newWorkerWakes()
	reg, w, pushed, done := startWakeTest(t, h)
	e := tasks.Event{Kind: "activity.scheduled", Namespace: "gpu", OrgID: "acme", WorkflowID: "private", Data: map[string]any{"taskQueue": "queue:any.p1"}}
	// A second subscription lets us check filtering without sleeps.
	h.mu.Lock()
	shadow := &workflowWorker{pending: make(chan struct{}, 1), grant: w.(*workflowWorker).grant}
	h.byOrg["acme"][shadow] = struct{}{}
	h.mu.Unlock()
	for _, change := range []func(*tasks.Event){
		func(e *tasks.Event) { e.OrgID = "other" }, func(e *tasks.Event) { e.Namespace = "other" },
		func(e *tasks.Event) { e.Kind = "activity.failed" }, func(e *tasks.Event) { e.Data = nil },
		func(e *tasks.Event) { e.Data = &tasks.StandaloneActivity{TaskQueue: "queue:any.p2"} },
	} {
		other := e
		change(&other)
		h.notify(other)
	}
	if len(shadow.pending) != 0 {
		t.Error("unrelated event woke worker")
	}
	h.notify(e)
	nextWake(t, pushed)
	h.mu.Lock()
	delete(h.byOrg["acme"], shadow)
	h.mu.Unlock()
	if _, code := w.Call(t.Context(), workflowReady, wakeFrame("", 0, "queue:any.p1")); code != 200 {
		t.Fatal(code)
	}
	h.notify(e)
	if _, code := w.Call(t.Context(), workflowReady, wakeFrame("", 1, "queue:any.p1")); code != 200 {
		t.Fatal(code)
	}
	nextWake(t, pushed)
	reg.mu.Lock()
	reg.machines = nil
	reg.mu.Unlock()
	h.notify(e)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("unlinked worker still subscribed")
	}
	if len(pushed) != 0 {
		t.Error("wake after unlink")
	}
}

func TestWorkerWakesDurableEnqueue(t *testing.T) {
	h := newWorkerWakes()
	_, _, pushed, _ := startWakeTest(t, h)
	dir := kit.Sockets(t)
	srv, err := tasks.Embed(t.Context(), tasks.EmbedConfig{
		Address: filepath.Join(dir, "tasks.sock"), DataDir: dir, Relay: h.notify,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Stop(t.Context()) })
	v := srv.View(tasks.Org("acme"))
	if err := v.RegisterNamespace(tasks.Namespace{NamespaceInfo: tasks.NamespaceInfo{Name: laneNS}}); err != nil {
		t.Fatal(err)
	}
	_, err = v.StartActivity(laneNS, "private", "private", tasks.TypeRef{Name: "echo"}, "queue:any.p1", nil, &tasks.RetryPolicy{MaximumAttempts: 1}, "", "1h", "1h", "1h", "alice", "private")
	if err != nil {
		t.Fatal(err)
	}
	nextWake(t, pushed)
}
