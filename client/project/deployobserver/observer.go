// Package deployobserver connects project publication to session provenance
// without making consumers link the site renderer or edge credentials.
package deployobserver

import (
	"context"
	"sync"
)

type Observer interface {
	OnDeploy(ctx context.Context, org, slug, url, deploymentID string)
}

var (
	mu      sync.RWMutex
	current Observer
)

// Set replaces the process-wide observer. Passing nil clears it.
func Set(o Observer) {
	mu.Lock()
	current = o
	mu.Unlock()
}

// Notify invokes one observer outside the lock so callbacks may replace it.
func Notify(ctx context.Context, org, slug, url, deploymentID string) {
	mu.RLock()
	o := current
	mu.RUnlock()
	if o != nil {
		o.OnDeploy(ctx, org, slug, url, deploymentID)
	}
}
