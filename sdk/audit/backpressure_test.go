package audit

import (
	"context"
	"errors"
	"testing"
)

func TestRecorderAppendBackpressureWhenQueueFull(t *testing.T) {
	r := &Recorder{}
	r.queue = make([]*waiter, maxQueue)
	_, err := r.Append(context.Background(), Record{Action: "test"})
	if !errors.Is(err, ErrQueueFull) {
		t.Fatalf("Append when queue full = %v, want ErrQueueFull", err)
	}
}
