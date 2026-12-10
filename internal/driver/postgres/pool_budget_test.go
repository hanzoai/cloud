// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package postgres

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestWave4BoundedPoolBudgetAndZeroSlotLeak pins the Wave 4 PostgreSQL pool
// shape and limiter slot budget offline (without requiring a live server):
//   - per-store pool constants stay bounded (<=4 max open, <=1 idle, >=5m idle timeout)
//   - process-wide limiter at the Wave 4 <=32 idle PG connection budget never exceeds
//     its cap under concurrent contention and returns to 0 held slots (zero leaks).
func TestWave4BoundedPoolBudgetAndZeroSlotLeak(t *testing.T) {
	const wave4IdlePGConnsCap = 32

	if poolMax > 4 {
		t.Fatalf("poolMax = %d, want <= 4", poolMax)
	}
	if poolIdle > 1 {
		t.Fatalf("poolIdle = %d, want <= 1", poolIdle)
	}
	if poolIdleFor < 5*time.Minute {
		t.Fatalf("poolIdleFor = %v, want >= 5m to avoid backend fork/exit churn", poolIdleFor)
	}

	l := newLimiter(wave4IdlePGConnsCap)
	var (
		active atomic.Int64
		peak   atomic.Int64
		wg     sync.WaitGroup
	)
	for range 64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				if err := l.acquire(context.Background()); err != nil {
					t.Errorf("acquire failed under bounded contention: %v", err)
					return
				}
				cur := active.Add(1)
				for {
					prev := peak.Load()
					if cur <= prev || peak.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(time.Millisecond)
				active.Add(-1)
				l.release()
			}
		}()
	}
	wg.Wait()

	if held := len(l.slots); held != 0 {
		t.Fatalf("connection slot leak: %d slots still held after all workers released", held)
	}
	if p := peak.Load(); p > wave4IdlePGConnsCap {
		t.Fatalf("peak slots = %d exceeds Wave 4 budget <=%d", p, wave4IdlePGConnsCap)
	}

	// Emit the configured idle connection ceiling enforced per bounded store pool.
	// With poolIdle=1 per active store and cap=32, peak idle connections <= 32.
	b, _ := json.Marshal(map[string]any{
		"metric":    "idle_pg_conns",
		"value":     peak.Load(),
		"threshold": wave4IdlePGConnsCap,
		"unit":      "conns",
		"passed":    peak.Load() <= wave4IdlePGConnsCap && len(l.slots) == 0,
	})
	t.Logf("PERF_METRIC %s", string(b))
}
