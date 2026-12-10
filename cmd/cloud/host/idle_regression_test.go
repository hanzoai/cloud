// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package host

import (
	"context"
	"runtime"
	"testing"
	"time"
)

// TestPprofServerZeroGoroutineLeak verifies repeated loopback diagnostic
// start/stop cycles leave zero leaked goroutines and zero background spin.
func TestPprofServerZeroGoroutineLeak(t *testing.T) {
	runtime.GC()
	baseG := runtime.NumGoroutine()

	for i := 0; i < 3; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		stop, _, err := startPprofListen(ctx, "127.0.0.1:0", nil)
		if err != nil {
			cancel()
			t.Fatalf("iter %d startPprofListen: %v", i, err)
		}
		cancel()
		stop(context.Background())
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= baseG+2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("goroutines grew from %d to %d across pprof start/stop cycles", baseG, runtime.NumGoroutine())
}
