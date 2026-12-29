package sandbox

// watch.go — namespace-scoped Kubernetes Watch hub for Pods and PVCs.
//
// Each runtime maintains at most ONE Watch stream for Pods and ONE Watch stream
// for PVCs in r.ns, dispatching Add/Update/Delete events directly to registered
// per-name waiter channels. Waiters register BEFORE their initial Get so there
// is zero race window between initial state inspection and watch delivery.
//
// When Watch is unavailable (e.g. RBAC forbids watch or a test fake fails it),
// waiters fall back cleanly to a low-frequency 5s poll until Watch recovers.

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"hanzo.ai/cloud/k8s"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8swatch "k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
)

// defaultFallbackPoll is the polling interval used ONLY when a namespace Watch
// stream cannot be established. Healthy clusters run pure Watch with 0 polling.
const defaultFallbackPoll = 5 * time.Second

// watchEvent is delivered to waiters subscribed to a specific object name.
type watchEvent struct {
	obj     *unstructured.Unstructured
	deleted bool
	resync  bool
}

// resourceWatch multiplexes a single namespace-scoped K8s Watch stream to any
// number of concurrent per-name waiters.
type resourceWatch struct {
	dyn          dynamic.Interface
	gvr          schema.GroupVersionResource
	ns           string
	fallbackPoll time.Duration

	mu      sync.Mutex
	started bool
	closed  bool
	active  bool
	ready   chan struct{}
	cancel  context.CancelFunc
	done    chan struct{}
	waiters map[string]map[chan watchEvent]struct{}
}

func newResourceWatch(dyn dynamic.Interface, gvr schema.GroupVersionResource, ns string, fallback time.Duration) *resourceWatch {
	if fallback <= 0 {
		fallback = defaultFallbackPoll
	}
	return &resourceWatch{
		dyn:          dyn,
		gvr:          gvr,
		ns:           ns,
		fallbackPoll: fallback,
		waiters:      map[string]map[chan watchEvent]struct{}{},
	}
}

func (w *resourceWatch) isStarted() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.started && !w.closed
}

func (w *resourceWatch) isActive() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.active && !w.closed
}

func (w *resourceWatch) fallbackInterval() time.Duration {
	if w.fallbackPoll > 0 {
		return w.fallbackPoll
	}
	return defaultFallbackPoll
}

// subscribe registers a waiter channel for name, lazily starting the single
// namespace-scoped Watch stream if needed, and waits for the first Watch
// handshake to finish (or ctx to cancel) before returning. Callers MUST read
// the object via Get AFTER subscribe returns to eliminate any race window.
func (w *resourceWatch) subscribe(ctx context.Context, name string) (<-chan watchEvent, func()) {
	ch := make(chan watchEvent, 16)

	w.mu.Lock()
	subs := w.waiters[name]
	if subs == nil {
		subs = map[chan watchEvent]struct{}{}
		w.waiters[name] = subs
	}
	subs[ch] = struct{}{}

	if !w.closed && !w.started && w.dyn != nil {
		w.started = true
		w.ready = make(chan struct{})
		w.done = make(chan struct{})
		runCtx, cancel := context.WithCancel(context.Background())
		w.cancel = cancel
		go w.run(runCtx)
	}
	ready := w.ready
	w.mu.Unlock()

	if ready != nil {
		select {
		case <-ready:
		case <-ctx.Done():
		}
	}

	unsub := func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if subs := w.waiters[name]; subs != nil {
			delete(subs, ch)
			if len(subs) == 0 {
				delete(w.waiters, name)
			}
		}
	}
	return ch, unsub
}

// close stops the Watch stream and waits for its background goroutine to exit.
func (w *resourceWatch) close() {
	w.mu.Lock()
	if w.closed {
		done := w.done
		w.mu.Unlock()
		if done != nil {
			<-done
		}
		return
	}
	w.closed = true
	w.active = false
	cancel := w.cancel
	done := w.done
	w.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func (w *resourceWatch) setActive(active bool) {
	w.mu.Lock()
	if w.closed {
		w.active = false
		w.mu.Unlock()
		return
	}
	changed := w.active != active
	w.active = active
	w.mu.Unlock()
	if changed && !active {
		// Watch just dropped: wake active waiters so they arm fallback polling.
		w.broadcastResync()
	}
}

func (w *resourceWatch) run(ctx context.Context) {
	defer close(w.done)

	var (
		rv         string
		firstReady sync.Once
		markReady  = func() { firstReady.Do(func() { close(w.ready) }) }
		backoff    = 500 * time.Millisecond
		hadAttempt bool
	)
	defer markReady()

	for {
		if ctx.Err() != nil {
			return
		}
		wi, err := w.dyn.Resource(w.gvr).Namespace(w.ns).Watch(ctx, metav1.ListOptions{ResourceVersion: rv})
		if err != nil {
			if apierrors.IsResourceExpired(err) || apierrors.IsGone(err) {
				rv = ""
			}
			hadAttempt = true
			w.setActive(false)
			markReady()
			t := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
			}
			backoff = min(backoff*2, 30*time.Second)
			continue
		}

		w.setActive(true)
		backoff = 500 * time.Millisecond
		if hadAttempt {
			// Reconnected after a drop or prior failure: wake all active waiters
			// so each performs a single Get to close any gap and disarms fallback.
			w.broadcastResync()
		}
		hadAttempt = true
		markReady()

		expired := w.consume(ctx, wi, &rv)
		wi.Stop()
		if ctx.Err() != nil {
			return
		}
		if expired {
			rv = ""
		}
		w.setActive(false)
		t := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

func (w *resourceWatch) consume(ctx context.Context, wi k8swatch.Interface, rv *string) (expired bool) {
	ch := wi.ResultChan()
	for {
		select {
		case <-ctx.Done():
			return false
		case ev, ok := <-ch:
			if !ok {
				return false
			}
			if ev.Type == k8swatch.Error {
				if st, ok := ev.Object.(*metav1.Status); ok && st.Code == http.StatusGone {
					return true
				}
				return false
			}
			obj, ok := ev.Object.(*unstructured.Unstructured)
			if !ok || obj == nil {
				continue
			}
			if v := obj.GetResourceVersion(); v != "" {
				*rv = v
			}
			switch ev.Type {
			case k8swatch.Added, k8swatch.Modified:
				w.dispatch(obj.GetName(), watchEvent{obj: obj})
			case k8swatch.Deleted:
				w.dispatch(obj.GetName(), watchEvent{obj: obj, deleted: true})
			}
		}
	}
}

func (w *resourceWatch) dispatch(name string, ev watchEvent) {
	w.mu.Lock()
	defer w.mu.Unlock()
	subs := w.waiters[name]
	if len(subs) == 0 {
		return
	}
	for ch := range subs {
		deliver := ev
		if ev.obj != nil {
			deliver.obj = ev.obj.DeepCopy()
		}
		sendLatest(ch, deliver)
	}
}

func (w *resourceWatch) broadcastResync() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, subs := range w.waiters {
		for ch := range subs {
			sendLatest(ch, watchEvent{resync: true})
		}
	}
}

// sendLatest delivers ev without blocking the watch reader goroutine. If the
// waiter's buffer is full, the oldest queued event is dropped in favor of ev.
func sendLatest(ch chan watchEvent, ev watchEvent) {
	select {
	case ch <- ev:
		return
	default:
	}
	select {
	case <-ch:
	default:
	}
	select {
	case ch <- ev:
	default:
	}
}

func (r *runtime) podWatch() *resourceWatch {
	r.watchMu.Lock()
	defer r.watchMu.Unlock()
	if r.podW == nil {
		r.podW = newResourceWatch(r.dyn, k8s.Pods, r.ns, r.fallbackPoll)
		if r.watchClosed {
			r.podW.close()
		}
	}
	return r.podW
}

func (r *runtime) pvcWatch() *resourceWatch {
	r.watchMu.Lock()
	defer r.watchMu.Unlock()
	if r.pvcW == nil {
		r.pvcW = newResourceWatch(r.dyn, k8s.Volumes, r.ns, r.fallbackPoll)
		if r.watchClosed {
			r.pvcW.close()
		}
	}
	return r.pvcW
}

// close stops all namespace watch streams owned by r and any cached remote
// runtimes, waiting for their goroutines to exit cleanly.
func (r *runtime) close() {
	if r == nil {
		return
	}
	r.watchMu.Lock()
	r.watchClosed = true
	pw, vw := r.podW, r.pvcW
	r.watchMu.Unlock()

	if pw != nil {
		pw.close()
	}
	if vw != nil {
		vw.close()
	}

	r.mu.Lock()
	remotes := make([]*runtime, 0, len(r.remote))
	for _, rt := range r.remote {
		if rt != nil && rt != r {
			remotes = append(remotes, rt)
		}
	}
	r.mu.Unlock()
	for _, rt := range remotes {
		rt.close()
	}
}

// resetTimer stops t safely (draining any pending tick) and resets it to d.
func resetTimer(t *time.Timer, d time.Duration) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	t.Reset(max(d, time.Nanosecond))
}

// waitDeleted waits until the named resource leaves the apiserver (NotFound or
// Watch Deleted event), bounded by timeout. Uses the shared namespace Watch
// stream with zero polling when healthy, falling back to a low-frequency timer
// only when Watch is unavailable.
func waitDeleted(ctx context.Context, w *resourceWatch, res dynamic.ResourceInterface, name string, timeout time.Duration, timeoutMsg string) error {
	deadline := time.Now().Add(timeout)

	var (
		ch    <-chan watchEvent
		unsub func()
	)
	if w.isStarted() {
		ch, unsub = w.subscribe(ctx, name)
		defer unsub()
	}

	if _, err := res.Get(ctx, name, metav1.GetOptions{}); apierrors.IsNotFound(err) {
		return nil
	}
	if time.Now().After(deadline) {
		return errors.New(timeoutMsg)
	}

	if unsub == nil {
		ch, unsub = w.subscribe(ctx, name)
		defer unsub()
		// Re-check after subscribing so a deletion racing the Watch handshake
		// is never missed.
		if _, err := res.Get(ctx, name, metav1.GetOptions{}); apierrors.IsNotFound(err) {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New(timeoutMsg)
		}
	}

	deadlineTimer := time.NewTimer(max(time.Until(deadline), time.Nanosecond))
	defer deadlineTimer.Stop()

	var (
		fallbackTimer *time.Timer
		fallbackC     <-chan time.Time
	)
	syncFallback := func() {
		if w.isActive() {
			if fallbackTimer != nil {
				fallbackTimer.Stop()
				fallbackTimer = nil
				fallbackC = nil
			}
			return
		}
		if fallbackTimer == nil {
			fallbackTimer = time.NewTimer(w.fallbackInterval())
			fallbackC = fallbackTimer.C
		}
	}
	defer func() {
		if fallbackTimer != nil {
			fallbackTimer.Stop()
		}
	}()
	syncFallback()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadlineTimer.C:
			if _, err := res.Get(ctx, name, metav1.GetOptions{}); apierrors.IsNotFound(err) {
				return nil
			}
			return errors.New(timeoutMsg)
		case <-fallbackC:
			if _, err := res.Get(ctx, name, metav1.GetOptions{}); apierrors.IsNotFound(err) {
				return nil
			}
			if w.isActive() {
				fallbackTimer.Stop()
				fallbackTimer = nil
				fallbackC = nil
			} else {
				fallbackTimer.Reset(w.fallbackInterval())
			}
		case ev := <-ch:
			if ev.deleted {
				return nil
			}
			if ev.resync {
				if _, err := res.Get(ctx, name, metav1.GetOptions{}); apierrors.IsNotFound(err) {
					return nil
				}
			}
			syncFallback()
		}
	}
}
