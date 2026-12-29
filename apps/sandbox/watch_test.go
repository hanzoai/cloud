package sandbox

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/k8s"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8swatch "k8s.io/apimachinery/pkg/watch"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

func pendingPod(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":      name,
			"namespace": "hanzo-sandboxes",
			"labels":    map[string]any{labSandbox: "m_" + name},
		},
		"spec":   map[string]any{"runtimeClassName": shared},
		"status": map[string]any{"phase": "Pending"},
	}}
}

func testPVC(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "PersistentVolumeClaim",
		"metadata": map[string]any{
			"name":      name,
			"namespace": "hanzo-sandboxes",
		},
	}}
}

func countGets(r *runtime, resource string) *atomic.Int32 {
	var n atomic.Int32
	r.dyn.(*dynamicfake.FakeDynamicClient).PrependReactor("get", resource,
		func(k8stesting.Action) (bool, k8sruntime.Object, error) {
			n.Add(1)
			return false, nil, nil
		})
	return &n
}

func countWatches(r *runtime, resource string) *atomic.Int32 {
	var n atomic.Int32
	r.dyn.(*dynamicfake.FakeDynamicClient).PrependWatchReactor(resource,
		func(k8stesting.Action) (bool, k8swatch.Interface, error) {
			n.Add(1)
			return false, nil, nil
		})
	return &n
}

// waitForWaiter blocks until w has at least one registered waiter for name and
// an active watch stream, eliminating flaky sleeps in deterministic tests.
func waitForWaiter(t *testing.T, w *resourceWatch, name string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		w.mu.Lock()
		n := len(w.waiters[name])
		active := w.active
		w.mu.Unlock()
		if n > 0 && active {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for active watch subscription on %q", name)
}

func TestWaitRunningEventDrivenZeroPolling(t *testing.T) {
	pod := "m-watch-run"
	r := fakeRuntime(pendingPod(pod))
	defer r.close()
	r.startTimeout = 10 * time.Second
	r.pullTimeout = 10 * time.Second

	gets := countGets(r, "pods")
	watches := countWatches(r, "pods")

	done := make(chan error, 1)
	go func() {
		done <- r.waitRunning(context.Background(), Sandbox{ID: "m_watch", Pod: pod, Runtime: shared})
	}()

	waitForWaiter(t, r.podWatch(), pod)
	getsBefore := gets.Load()

	// Wait 120ms while Pending: under the old 50ms poller this did 2-3 GETs;
	// under Watch it MUST do 0 additional GETs.
	time.Sleep(120 * time.Millisecond)
	if after := gets.Load(); after != getsBefore {
		t.Fatalf("waitRunning polled %d extra times while Pending (before=%d after=%d)", after-getsBefore, getsBefore, after)
	}

	sentAt := time.Now()
	if _, err := r.pods().Update(context.Background(), runningPod(pod), metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update pod: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("waitRunning: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waitRunning did not wake on Watch Modified event")
	}
	if lat := time.Since(sentAt); lat > 100*time.Millisecond {
		t.Fatalf("waitRunning wake latency %v too high for Watch event", lat)
	}
	if w := watches.Load(); w != 1 {
		t.Fatalf("opened %d pod watches, want exactly 1", w)
	}

	// Second sandbox on the same runtime reuses the existing Watch stream and
	// performs only 1 initial Get before waiting.
	pod2 := "m-watch-run-2"
	if _, err := r.pods().Create(context.Background(), pendingPod(pod2), metav1.CreateOptions{}); err != nil {
		t.Fatalf("create pod2: %v", err)
	}
	gets.Store(0)
	done2 := make(chan error, 1)
	go func() {
		done2 <- r.waitRunning(context.Background(), Sandbox{ID: "m_watch2", Pod: pod2, Runtime: shared})
	}()
	waitForWaiter(t, r.podWatch(), pod2)
	time.Sleep(80 * time.Millisecond)
	if g := gets.Load(); g != 1 {
		t.Fatalf("steady-state waitRunning issued %d GETs while Pending, want exactly 1", g)
	}
	if _, err := r.pods().Update(context.Background(), runningPod(pod2), metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update pod2: %v", err)
	}
	if err := <-done2; err != nil {
		t.Fatalf("waitRunning pod2: %v", err)
	}
	if w := watches.Load(); w != 1 {
		t.Fatalf("second sandbox opened another pod watch (%d total), want 1", w)
	}
}

func TestPodGoneEventDrivenZeroPolling(t *testing.T) {
	pod := "m-watch-gone"
	r := fakeRuntime(pendingPod(pod))
	defer r.close()

	gets := countGets(r, "pods")
	watches := countWatches(r, "pods")

	done := make(chan error, 1)
	go func() {
		done <- r.podGone(context.Background(), pod)
	}()

	waitForWaiter(t, r.podWatch(), pod)
	getsBefore := gets.Load()

	// Intermediate Modified event (e.g. deletionTimestamp set while finalizer
	// runs) must NOT trigger a GET poll or early return.
	mod := pendingPod(pod)
	mod.SetAnnotations(map[string]string{"phase": "terminating"})
	if _, err := r.pods().Update(context.Background(), mod, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update pod: %v", err)
	}
	time.Sleep(80 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("podGone returned early before delete: %v", err)
	default:
	}
	if after := gets.Load(); after != getsBefore {
		t.Fatalf("podGone polled %d extra GETs while waiting", after-getsBefore)
	}

	sentAt := time.Now()
	if err := r.pods().Delete(context.Background(), pod, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete pod: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("podGone: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("podGone did not wake on Watch Deleted event")
	}
	if lat := time.Since(sentAt); lat > 100*time.Millisecond {
		t.Fatalf("podGone wake latency %v too high for Watch event", lat)
	}
	if w := watches.Load(); w != 1 {
		t.Fatalf("opened %d pod watches, want 1", w)
	}
}

func TestPVCGoneEventDrivenZeroPolling(t *testing.T) {
	pvc := "m-acme-proj-abc"
	r := fakeRuntime(testPVC(pvc))
	defer r.close()

	gets := countGets(r, "persistentvolumeclaims")
	watches := countWatches(r, "persistentvolumeclaims")

	done := make(chan error, 1)
	go func() {
		done <- r.gone(context.Background(), pvc)
	}()

	waitForWaiter(t, r.pvcWatch(), pvc)
	getsBefore := gets.Load()
	time.Sleep(80 * time.Millisecond)
	if after := gets.Load(); after != getsBefore {
		t.Fatalf("gone polled %d extra PVC GETs while waiting", after-getsBefore)
	}

	sentAt := time.Now()
	if err := r.dyn.Resource(k8s.Volumes).Namespace(r.ns).Delete(context.Background(), pvc, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete pvc: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("gone: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("gone did not wake on PVC Watch Deleted event")
	}
	if lat := time.Since(sentAt); lat > 100*time.Millisecond {
		t.Fatalf("gone wake latency %v too high for Watch event", lat)
	}
	if w := watches.Load(); w != 1 {
		t.Fatalf("opened %d PVC watches, want 1", w)
	}
}

func TestSettledEventDrivenZeroPolling(t *testing.T) {
	pod := "m-watch-settle"
	r := fakeRuntime(runningPod(pod))
	defer r.close()
	r.settle = 5 * time.Second

	gets := countGets(r, "pods")
	watches := countWatches(r, "pods")

	type res struct {
		why  string
		gone bool
	}
	done := make(chan res, 1)
	go func() {
		why, gone := r.settled(context.Background(), Sandbox{ID: "m_settle", Pod: pod, Runtime: shared})
		done <- res{why, gone}
	}()

	waitForWaiter(t, r.podWatch(), pod)
	getsBefore := gets.Load()
	time.Sleep(80 * time.Millisecond)
	if after := gets.Load(); after != getsBefore {
		t.Fatalf("settled polled %d extra GETs while waiting", after-getsBefore)
	}

	evictedPod := runningPod(pod)
	_ = unstructured.SetNestedField(evictedPod.Object, "Failed", "status", "phase")
	_ = unstructured.SetNestedField(evictedPod.Object, "Evicted", "status", "reason")
	_ = unstructured.SetNestedField(evictedPod.Object, "DiskPressure", "status", "message")

	sentAt := time.Now()
	if _, err := r.pods().Update(context.Background(), evictedPod, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update pod: %v", err)
	}
	select {
	case got := <-done:
		if !got.gone || !strings.Contains(got.why, "Evicted") {
			t.Fatalf("settled = (%q, %v), want Evicted/true", got.why, got.gone)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("settled did not wake on Watch Modified eviction event")
	}
	if lat := time.Since(sentAt); lat > 100*time.Millisecond {
		t.Fatalf("settled wake latency %v too high for Watch event", lat)
	}
	if w := watches.Load(); w != 1 {
		t.Fatalf("opened %d pod watches, want 1", w)
	}
}

func TestWatchFallbackWhenWatchUnsupported(t *testing.T) {
	denyWatch := func(r *runtime) {
		r.fallbackPoll = 25 * time.Millisecond
		r.dyn.(*dynamicfake.FakeDynamicClient).PrependWatchReactor("*",
			func(a k8stesting.Action) (bool, k8swatch.Interface, error) {
				return true, nil, apierrors.NewForbidden(
					schema.GroupResource{Resource: a.GetResource().Resource}, "", nil)
			})
	}

	t.Run("waitRunning", func(t *testing.T) {
		pod := "m-fb-run"
		r := fakeRuntime(pendingPod(pod))
		defer r.close()
		r.startTimeout = 2 * time.Second
		denyWatch(r)

		go func() {
			time.Sleep(60 * time.Millisecond)
			_, _ = r.pods().Update(context.Background(), runningPod(pod), metav1.UpdateOptions{})
		}()
		if err := r.waitRunning(context.Background(), Sandbox{ID: "m_fb", Pod: pod, Runtime: shared}); err != nil {
			t.Fatalf("waitRunning fallback: %v", err)
		}
	})

	t.Run("podGone", func(t *testing.T) {
		pod := "m-fb-gone"
		r := fakeRuntime(pendingPod(pod))
		defer r.close()
		denyWatch(r)

		go func() {
			time.Sleep(60 * time.Millisecond)
			_ = r.pods().Delete(context.Background(), pod, metav1.DeleteOptions{})
		}()
		if err := r.podGone(context.Background(), pod); err != nil {
			t.Fatalf("podGone fallback: %v", err)
		}
	})

	t.Run("gone PVC", func(t *testing.T) {
		pvc := "m-fb-pvc"
		r := fakeRuntime(testPVC(pvc))
		defer r.close()
		denyWatch(r)

		go func() {
			time.Sleep(60 * time.Millisecond)
			_ = r.dyn.Resource(k8s.Volumes).Namespace(r.ns).Delete(context.Background(), pvc, metav1.DeleteOptions{})
		}()
		if err := r.gone(context.Background(), pvc); err != nil {
			t.Fatalf("gone fallback: %v", err)
		}
	})

	t.Run("settled", func(t *testing.T) {
		pod := "m-fb-settle"
		r := fakeRuntime(runningPod(pod))
		defer r.close()
		r.settle = 2 * time.Second
		denyWatch(r)

		go func() {
			time.Sleep(60 * time.Millisecond)
			_ = r.pods().Delete(context.Background(), pod, metav1.DeleteOptions{})
		}()
		why, gone := r.settled(context.Background(), Sandbox{ID: "m_fb_s", Pod: pod, Runtime: shared})
		if !gone || why != "deleted" {
			t.Fatalf("settled fallback = (%q, %v), want (deleted, true)", why, gone)
		}
	})
}

func TestWatchReconnectResyncsWaiters(t *testing.T) {
	pod := "m-watch-reconnect"
	r := fakeRuntime(pendingPod(pod))
	defer r.close()
	r.startTimeout = 5 * time.Second

	firstW := k8swatch.NewFake()
	secondW := k8swatch.NewFake()
	reconnected := make(chan string, 1)
	var watchCalls atomic.Int32
	r.dyn.(*dynamicfake.FakeDynamicClient).PrependWatchReactor("pods",
		func(a k8stesting.Action) (bool, k8swatch.Interface, error) {
			n := watchCalls.Add(1)
			if n == 1 {
				return true, firstW, nil
			}
			rv := ""
			if wa, ok := a.(k8stesting.WatchActionImpl); ok {
				rv = wa.WatchRestrictions.ResourceVersion
			}
			select {
			case reconnected <- rv:
			default:
			}
			return true, secondW, nil
		})

	done := make(chan error, 1)
	go func() {
		done <- r.waitRunning(context.Background(), Sandbox{ID: "m_rc", Pod: pod, Runtime: shared})
	}()

	waitForWaiter(t, r.podWatch(), pod)

	// Send an object with an RV on stream 1, then expire stream 1 with 410 Gone.
	rvPod := pendingPod(pod)
	rvPod.SetResourceVersion("42")
	firstW.Modify(rvPod)
	firstW.Error(&metav1.Status{Status: metav1.StatusFailure, Code: http.StatusGone, Reason: metav1.StatusReasonExpired})
	firstW.Stop()

	// Wait for stream 2 to reconnect and confirm RV was cleared after 410 Gone.
	select {
	case rv := <-reconnected:
		if rv != "" {
			t.Fatalf("reconnect after 410 Gone kept stale resourceVersion %q, want empty", rv)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("resourceWatch did not reconnect after 410 Gone")
	}

	// Deliver Running on stream 2 and verify waitRunning wakes immediately.
	secondW.Modify(runningPod(pod))
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("waitRunning after 410 reconnect: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waitRunning hung after Watch 410 Gone reconnect")
	}
	if calls := watchCalls.Load(); calls < 2 {
		t.Fatalf("expected reconnect Watch call, got %d", calls)
	}
}

func TestWatchSharedAcrossConcurrentSandboxesAndCleanClose(t *testing.T) {
	const count = 16
	var objs []k8sruntime.Object
	for i := range count {
		name := podName("conc_" + string(rune('a'+i)))
		objs = append(objs, pendingPod(name), testPVC("pvc-"+name))
	}
	r := fakeRuntime(objs...)
	r.startTimeout = 5 * time.Second

	podWatches := countWatches(r, "pods")
	pvcWatches := countWatches(r, "persistentvolumeclaims")

	var wg sync.WaitGroup
	errs := make(chan error, count*2)
	for i := range count {
		name := podName("conc_" + string(rune('a'+i)))
		pvc := "pvc-" + name
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := r.waitRunning(context.Background(), Sandbox{ID: name, Pod: name, Runtime: shared}); err != nil {
				errs <- err
			}
		}()
		go func() {
			defer wg.Done()
			if err := r.gone(context.Background(), pvc); err != nil {
				errs <- err
			}
		}()
	}

	// Wait for the shared watchers to be active, then transition all pods & PVCs.
	waitForWaiter(t, r.podWatch(), podName("conc_a"))
	waitForWaiter(t, r.pvcWatch(), "pvc-"+podName("conc_a"))

	for i := range count {
		name := podName("conc_" + string(rune('a'+i)))
		pvc := "pvc-" + name
		if _, err := r.pods().Update(context.Background(), runningPod(name), metav1.UpdateOptions{}); err != nil {
			t.Fatalf("update %s: %v", name, err)
		}
		if err := r.dyn.Resource(k8s.Volumes).Namespace(r.ns).Delete(context.Background(), pvc, metav1.DeleteOptions{}); err != nil {
			t.Fatalf("delete %s: %v", pvc, err)
		}
	}

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent waiter failed: %v", err)
	}

	if w := podWatches.Load(); w != 1 {
		t.Fatalf("concurrent pod waiters opened %d watches, want 1", w)
	}
	if w := pvcWatches.Load(); w != 1 {
		t.Fatalf("concurrent PVC waiters opened %d watches, want 1", w)
	}

	// Close must stop both watch goroutines cleanly and be idempotent.
	r.close()
	r.close()
	select {
	case <-r.podW.done:
	default:
		t.Fatal("pod watch goroutine still running after close()")
	}
	select {
	case <-r.pvcW.done:
	default:
		t.Fatal("pvc watch goroutine still running after close()")
	}
}
