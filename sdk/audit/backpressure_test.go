package audit

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

type slowMirror struct {
	block  chan struct{}
	active atomic.Int32
	peak   atomic.Int32
}

func (m *slowMirror) Append(ctx context.Context, _ Record) error {
	cur := m.active.Add(1)
	for {
		p := m.peak.Load()
		if cur <= p || m.peak.CompareAndSwap(p, cur) {
			break
		}
	}
	defer m.active.Add(-1)
	select {
	case <-m.block:
	case <-ctx.Done():
	}
	return nil
}

func TestRecorderAppendBackpressureWhenQueueFull(t *testing.T) {
	r := &Recorder{}
	r.queue = make([]*waiter, maxQueue)
	_, err := r.Append(context.Background(), Record{Action: "test"})
	if !errors.Is(err, ErrQueueFull) {
		t.Fatalf("Append when queue full = %v, want ErrQueueFull", err)
	}
}

func TestRecorderMirrorConcurrencyBounded(t *testing.T) {
	m := &slowMirror{block: make(chan struct{})}
	rec, err := Open(t.TempDir(), "audit", m)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer rec.Close()

	for i := 0; i < maxMirrorInFlight*3; i++ {
		if _, err := rec.Append(context.Background(), Record{
			Action:   "test.write",
			Resource: Resource{Type: "doc", ID: "1"},
			Outcome:  Outcome{Result: "ok", Status: 200},
		}); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
	}
	time.Sleep(30 * time.Millisecond)
	close(m.block)
	if peak := int(m.peak.Load()); peak > maxMirrorInFlight {
		t.Fatalf("mirror concurrency peak = %d, want <= %d", peak, maxMirrorInFlight)
	}
}
