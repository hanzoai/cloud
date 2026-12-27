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
func (v *valued) Ping(context.Context) error                    { return nil }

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
