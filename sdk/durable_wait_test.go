// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package cloud

import (
	"context"
	"testing"
	"time"

	tasksengine "hanzo.ai/tasks/pkg/tasks"
)

func TestWaitEmbeddedTasksEventDriven(t *testing.T) {
	// Ensure clean baseline even if an earlier test installed an engine.
	prev := embeddedTasks.Swap(nil)
	resetEmbeddedTasksReady()
	t.Cleanup(func() {
		embeddedTasks.Store(prev)
		if prev != nil {
			signalEmbeddedTasksReady()
		} else {
			resetEmbeddedTasksReady()
		}
	})

	// 1. Canceled context returns nil promptly with zero polling.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if got := WaitEmbeddedTasks(ctx); got != nil {
		t.Fatalf("WaitEmbeddedTasks(nil engine) = %v, want nil", got)
	}

	// 2. Concurrent waiter wakes immediately when the engine is published.
	sentinel := &tasksengine.Embedded{}
	gotCh := make(chan *tasksengine.Embedded, 1)
	go func() {
		gotCh <- WaitEmbeddedTasks(context.Background())
	}()
	time.Sleep(10 * time.Millisecond)
	embeddedTasks.Store(sentinel)
	signalEmbeddedTasksReady()

	select {
	case got := <-gotCh:
		if got != sentinel {
			t.Fatalf("WaitEmbeddedTasks woke with %p, want %p", got, sentinel)
		}
	case <-time.After(time.Second):
		t.Fatal("WaitEmbeddedTasks did not wake after signalEmbeddedTasksReady")
	}

	// 3. Reset returns to waiting state cleanly.
	embeddedTasks.Store(nil)
	resetEmbeddedTasksReady()
	ctx2, cancel2 := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel2()
	if got := WaitEmbeddedTasks(ctx2); got != nil {
		t.Fatalf("WaitEmbeddedTasks after reset = %v, want nil", got)
	}
}
