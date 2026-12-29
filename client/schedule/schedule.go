// Package schedule binds application maintenance callbacks to the durable task
// names used by the scheduler. Registering a callback never runs it or creates
// a schedule. Only the scheduler owns lookup, leadership, and execution.
package schedule

import (
	"context"
	"encoding/json"

	"hanzo.ai/cloud/cron/task"
)

type maintenance string
type configured string

// The task names are deployment contracts. Use the same binding at mount and
// shutdown so a renamed job cannot leave its callback behind.
const (
	CodingSweep            maintenance = "coding-sweep"
	CommerceMigrateRetired maintenance = "commerce-migrate-retired"
	ProjectsReclaim        maintenance = "projects-reclaim"
	X402Reconcile          configured  = "x402-reconcile"
)

// Register installs a maintenance callback that only takes a context.
func (name maintenance) Register(fn func(context.Context) (string, error)) {
	if fn == nil {
		return
	}
	task.Register(string(name), func(ctx context.Context, _ json.RawMessage) (string, error) { return fn(ctx) })
}

// Register passes task parameters to the app verbatim for validation.
func (name configured) Register(fn func(context.Context, json.RawMessage) (string, error)) {
	task.Register(string(name), fn)
}

// Unregister removes the current callback, if any.
func (name maintenance) Unregister() { task.Unregister(string(name)) }

// Unregister removes the current callback, if any.
func (name configured) Unregister() { task.Unregister(string(name)) }
