// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package iam

import (
	"sync"
	"sync/atomic"
)

// directoryEventHub coalesces in-process IAM directory change notifications so
// an embedded projector (apps/admin) wakes immediately when an org, user, or
// membership changes in this process without polling on a tight timer.
//
// Notifications are pure wakeups: the durable change log in IAM's store remains
// the authoritative source of truth across restarts and sibling replicas.
var (
	dirHubMu    sync.RWMutex
	dirHubSubs  = map[uint64]chan struct{}{}
	dirHubNext  atomic.Uint64
	dirHubEpoch atomic.Uint64
)

// DirectoryRevision returns a monotonically increasing in-process revision
// bumped on every local IAM directory mutation (org, user, or membership).
func DirectoryRevision() uint64 {
	return dirHubEpoch.Load()
}

// NotifyDirectoryChange signals all in-process directory subscribers that at
// least one organization, user, or membership changed. Never blocks.
func NotifyDirectoryChange() {
	dirHubEpoch.Add(1)
	dirHubMu.RLock()
	for _, ch := range dirHubSubs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	dirHubMu.RUnlock()
}

// SubscribeDirectoryChanges returns a buffered wakeup channel (size 1, coalesced)
// and an unsubscribe cleanup function. Callers MUST invoke unsubscribe when done.
func SubscribeDirectoryChanges() (<-chan struct{}, func()) {
	id := dirHubNext.Add(1)
	ch := make(chan struct{}, 1)
	dirHubMu.Lock()
	dirHubSubs[id] = ch
	dirHubMu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			dirHubMu.Lock()
			delete(dirHubSubs, id)
			dirHubMu.Unlock()
		})
	}
}
