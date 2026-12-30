package coord

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// valued is Memory's backend with the values a KV has.
type valued struct {
	*mem
	mu   sync.Mutex
	vals map[string][]byte
}

func (v *valued) Get(_ context.Context, k string) ([]byte, bool, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	b, ok := v.vals[k]
	return b, ok, nil
}

func (v *valued) Set(_ context.Context, k string, b []byte, _ time.Duration) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.vals[k] = b
	return nil
}

func (v *valued) Renew(context.Context, string, []byte, time.Duration) (bool, error) {
	return false, nil
}
func (v *valued) Release(context.Context, string, []byte) error { return nil }
func (v *valued) Delete(_ context.Context, k string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.vals, k)
	return nil
}
func (v *valued) Ping(context.Context) error { return nil }

func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal(what)
		}
	}
}

// Readers who arrive together share one read.
func TestCachedReadsOnceForEveryoneWaiting(t *testing.T) {
	c := Cached[int]{Name: "t", Fresh: time.Minute, Keep: time.Hour}
	var reads atomic.Int32
	gate := make(chan struct{})
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			got, err := c.Get(t.Context(), "k", func(context.Context) (int, error) { reads.Add(1); <-gate; return 7, nil })
			if got != 7 || err != nil {
				t.Errorf("got %d %v", got, err)
			}
		})
	}
	until(t, "no read began", func() bool { return reads.Load() > 0 })
	close(gate)
	wg.Wait()
	if n := reads.Load(); n != 1 {
		t.Fatalf("%d reads, want 1", n)
	}
}

// A reader who finds an answer past Fresh gets it at once, however long the source
// takes, and the next one finds the new answer.
func TestCachedServesTheOldAnswerWhileOneReadReplacesIt(t *testing.T) {
	c := Cached[int]{Name: "t", Fresh: time.Millisecond, Keep: time.Hour}
	if _, err := c.Get(t.Context(), "k", func(context.Context) (int, error) { return 1, nil }); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	gate := make(chan struct{})
	slow := func(context.Context) (int, error) { <-gate; return 2, nil }
	for range 3 {
		if got, err := c.Get(t.Context(), "k", slow); got != 1 || err != nil {
			t.Fatalf("while refreshing: %d %v, want the old answer", got, err)
		}
	}
	close(gate)
	until(t, "the new answer never arrived", func() bool {
		got, _ := c.Get(t.Context(), "k", slow)
		return got == 2
	})
}

// A source that fails leaves the last good answer standing and is not asked again at
// once; with no answer in hand the failure is the reader's.
func TestCachedKeepsTheLastGoodAnswerThroughAFailure(t *testing.T) {
	c := Cached[int]{Name: "t", Fresh: time.Minute, Keep: time.Hour}
	down := errors.New("down")
	var asked atomic.Int32
	fail := func(context.Context) (int, error) { asked.Add(1); return 0, down }
	for range 3 {
		if _, err := c.Get(t.Context(), "none", fail); !errors.Is(err, down) {
			t.Fatalf("err = %v", err)
		}
	}
	if n := asked.Load(); n != 1 {
		t.Fatalf("a source that is down was asked %d times, want 1", n)
	}
	_, _ = c.Get(t.Context(), "k", func(context.Context) (int, error) { return 5, nil })
	c.Expire()
	if got, err := c.Get(t.Context(), "k", fail); got != 5 || err != nil {
		t.Fatalf("got %d %v, want the last good answer", got, err)
	}
}

// Past Keep an answer is no longer served, even when the source is down.
func TestCachedForgetsPastKeep(t *testing.T) {
	c := Cached[int]{Name: "t", Fresh: time.Millisecond, Keep: 2 * time.Millisecond}
	_, _ = c.Get(t.Context(), "k", func(context.Context) (int, error) { return 5, nil })
	time.Sleep(5 * time.Millisecond)
	if got, err := c.Get(t.Context(), "k", func(context.Context) (int, error) { return 0, errors.New("down") }); err == nil {
		t.Fatalf("served %d past Keep", got)
	}
}

// One reader leaving neither ends the shared read nor waits for it.
func TestCachedOutlivesTheReaderWhoAsked(t *testing.T) {
	c := Cached[int]{Name: "t", Fresh: time.Minute, Keep: time.Hour}
	gate := make(chan struct{})
	ctx, leave := context.WithCancel(t.Context())
	leave()
	read := func(ctx context.Context) (int, error) { <-gate; return 3, ctx.Err() }
	if _, err := c.Get(ctx, "k", read); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	close(gate)
	if got, err := c.Get(t.Context(), "k", read); got != 3 || err != nil {
		t.Fatalf("got %d %v", got, err)
	}
}

// A panic in a read is that read's failure and not the process's.
func TestCachedReadThatPanicsIsAFailure(t *testing.T) {
	c := Cached[int]{Name: "t", Fresh: time.Minute, Keep: time.Hour}
	if _, err := c.Get(t.Context(), "k", func(context.Context) (int, error) { panic("boom") }); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v", err)
	}
}

// A pod that has read nothing answers from what another pod read.
func TestCachedIsSharedAcrossPods(t *testing.T) {
	was := Default()
	t.Cleanup(func() { SetDefault(was) })
	co := NewMemory().Pod("a")
	t.Cleanup(func() { co.Close(context.Background()) })
	co.b = &valued{mem: newMem(), vals: map[string][]byte{}}
	SetDefault(co)

	one := Cached[string]{Name: "t", Fresh: time.Minute, Keep: time.Hour}
	two := Cached[string]{Name: "t", Fresh: time.Minute, Keep: time.Hour}
	other := Cached[string]{Name: "u", Fresh: time.Minute, Keep: time.Hour}
	_, _ = one.Get(t.Context(), "k", func(context.Context) (string, error) { return "first", nil })
	if got, err := two.Get(t.Context(), "k", func(context.Context) (string, error) { return "second", nil }); got != "first" || err != nil {
		t.Fatalf("got %q %v, want the other pod's answer", got, err)
	}
	if got, _ := other.Get(t.Context(), "k", func(context.Context) (string, error) { return "own", nil }); got != "own" {
		t.Fatalf("one name read another's answer: %q", got)
	}
}

// Invalidate removes the KV entry immediately and pushes invalidation over coord.Bus
// so peer pods stop serving their local RAM copy without polling.
func TestCachedInvalidateDeletesKVAndNotifiesPeersViaBus(t *testing.T) {
	sharedMem := NewMemory()
	vals := map[string][]byte{}

	podA := sharedMem.Pod("a")
	podB := sharedMem.Pod("b")
	t.Cleanup(func() {
		podA.Close(context.Background())
		podB.Close(context.Background())
	})
	vBack := &valued{mem: sharedMem.b, vals: vals}
	podA.b = vBack
	podB.b = vBack

	cA := &Cached[string]{Name: "crm.analytics", Fresh: time.Minute, Keep: time.Hour, Coord: podA}
	cB := &Cached[string]{Name: "crm.analytics", Fresh: time.Minute, Keep: time.Hour, Coord: podB}
	t.Cleanup(func() {
		cA.Reset()
		cB.Reset()
	})

	if got, err := cA.Get(t.Context(), "org1", func(context.Context) (string, error) { return "v1", nil }); err != nil || got != "v1" {
		t.Fatalf("podA initial get = %q, %v; want v1", got, err)
	}
	// Pod B reads "v1" straight from shared KV without invoking its own reader.
	var readsB atomic.Int32
	if got, err := cB.Get(t.Context(), "org1", func(context.Context) (string, error) {
		readsB.Add(1)
		return "should_not_run", nil
	}); err != nil || got != "v1" {
		t.Fatalf("podB cached get = %q, %v; want v1", got, err)
	}
	if readsB.Load() != 0 {
		t.Fatalf("podB read source %d times; want 0 (served from KV)", readsB.Load())
	}

	// Pod A mutates state and calls Invalidate; KV entry is deleted and Pod B receives
	// event-driven push invalidation on cB without any polling.
	cA.Invalidate(t.Context(), "org1")
	vBack.mu.Lock()
	_, stillInKV := vBack.vals[podA.Key("val:cached:crm.analytics", "org1")]
	vBack.mu.Unlock()
	if stillInKV {
		t.Fatal("KV still retained invalidated key after Invalidate")
	}

	until(t, "podB did not receive push invalidation", func() bool {
		cB.mu.Lock()
		defer cB.mu.Unlock()
		return cB.keys["org1"] != nil && cB.keys["org1"].due
	})

	if got, err := cB.Get(t.Context(), "org1", func(context.Context) (string, error) { return "v2", nil }); err != nil || got != "v2" {
		t.Fatalf("podB post-invalidate get = %q, %v; want v2", got, err)
	}
}

// A write invalidation arriving while a slow read is in flight prevents the stale
// read result from poisoning either KV or the next caller.
func TestCachedInvalidateDuringInflightReadDoesNotCacheStale(t *testing.T) {
	sharedMem := NewMemory()
	podA := sharedMem.Pod("a")
	t.Cleanup(func() { podA.Close(context.Background()) })
	vBack := &valued{mem: sharedMem.b, vals: map[string][]byte{}}
	podA.b = vBack

	c := &Cached[string]{Name: "crm.channels", Fresh: time.Minute, Keep: time.Hour, Coord: podA}
	t.Cleanup(c.Reset)

	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan string, 1)
	go func() {
		v, _ := c.Get(t.Context(), "org1", func(context.Context) (string, error) {
			close(started)
			<-release
			return "stale_v1", nil
		})
		done <- v
	}()

	<-started
	c.Invalidate(t.Context(), "org1")
	close(release)
	<-done

	vBack.mu.Lock()
	_, stillInKV := vBack.vals[podA.Key("val:cached:crm.channels", "org1")]
	vBack.mu.Unlock()
	if stillInKV {
		t.Fatal("inflight stale read wrote poisoned value to KV after invalidation")
	}

	if got, err := c.Get(t.Context(), "org1", func(context.Context) (string, error) { return "fresh_v2", nil }); err != nil || got != "fresh_v2" {
		t.Fatalf("subsequent get = %q, %v; want fresh_v2", got, err)
	}
}
