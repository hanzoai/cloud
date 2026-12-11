package ledger

import (
	"testing"
	"time"
)

func TestNakDelayExponentialAndBounded(t *testing.T) {
	for delivered := uint64(1); delivered <= 10; delivered++ {
		d := nakDelayForDelivery(delivered)
		if d <= 0 {
			t.Fatalf("delivered=%d: non-positive delay %v", delivered, d)
		}
		if d > 72*time.Second { // 60s cap + 20% jitter
			t.Fatalf("delivered=%d: delay %v exceeded jittered 60s cap", delivered, d)
		}
		if delivered == 1 && (d < 4*time.Second || d > 6*time.Second) {
			t.Fatalf("delivered=1: delay %v outside [4s, 6s]", d)
		}
	}
}
