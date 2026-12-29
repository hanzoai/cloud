// Package task registers application callbacks without linking the cluster
// scheduler, backup executors, or Kubernetes job client into every plugin.
package task

import (
	"context"
	"encoding/json"

	"hanzo.ai/cloud/cron/internal/taskreg"
)

// Register installs or replaces a callback. Blank names and nil handlers are ignored.
func Register(name string, fn func(context.Context, json.RawMessage) (string, error)) {
	taskreg.RegisterTask(name, fn)
}

// Unregister removes the application callback.
func Unregister(name string) { taskreg.UnregisterTask(name) }
