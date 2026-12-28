// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package iam

import (
	"testing"
	"time"
)

func TestDirectoryEventsNotifyAndCoalesce(t *testing.T) {
	before := DirectoryRevision()
	ch, unsub := SubscribeDirectoryChanges()
	defer unsub()

	// Multiple rapid writes coalesce into a single wakeup without blocking.
	NotifyDirectoryChange()
	NotifyDirectoryChange()
	NotifyDirectoryChange()

	if got := DirectoryRevision(); got < before+3 {
		t.Fatalf("DirectoryRevision() = %d, want >= %d", got, before+3)
	}

	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for directory change wakeup")
	}

	// Channel drained; no spurious extra wakeup buffered.
	select {
	case <-ch:
		t.Fatal("unexpected second coalesced wakeup")
	default:
	}

	// Unsubscribing prevents subsequent notifications from being delivered.
	unsub()
	NotifyDirectoryChange()
	select {
	case <-ch:
		t.Fatal("received wakeup after unsubscribe")
	default:
	}
}
