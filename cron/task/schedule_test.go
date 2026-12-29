package task_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"hanzo.ai/cloud/client/schedule"
	"hanzo.ai/cloud/cron/internal/taskreg"
	"hanzo.ai/cloud/cron/task"
)

func TestAppMaintenanceBindings(t *testing.T) {
	before := taskreg.RegisteredTasks()
	for _, tc := range []struct {
		name       string
		register   func(func(context.Context) (string, error))
		unregister func()
	}{
		{"coding-sweep", schedule.CodingSweep.Register, schedule.CodingSweep.Unregister},
		{"commerce-migrate-retired", schedule.CommerceMigrateRetired.Register, schedule.CommerceMigrateRetired.Unregister},
		{"projects-reclaim", schedule.ProjectsReclaim.Register, schedule.ProjectsReclaim.Unregister},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(tc.unregister)
			ctx := t.Context()
			failed := errors.New("app failure")
			calls := 0
			task.Register(tc.name, func(context.Context, json.RawMessage) (string, error) { t.Fatal("old handler called"); return "", nil })
			tc.register(func(got context.Context) (string, error) {
				calls++
				if got != ctx {
					t.Fatal("context changed")
				}
				return "receipt", failed
			})
			tc.register(nil)
			fn, ok := taskreg.Lookup(tc.name)
			if !ok || calls != 0 {
				t.Fatal("expected one pending callback")
			}
			if receipt, err := fn(ctx, json.RawMessage("ignored")); receipt != "receipt" || err != failed || calls != 1 {
				t.Fatalf("receipt %q error %v calls %d", receipt, err, calls)
			}
			tc.unregister()
			tc.unregister()
			if _, ok := taskreg.Lookup(tc.name); ok {
				t.Fatal("callback survived shutdown")
			}
		})
	}
	if !slices.Equal(before, taskreg.RegisteredTasks()) {
		t.Fatal("unrelated tasks changed")
	}
}

func TestX402BindingPreservesInput(t *testing.T) {
	const name = "x402-reconcile"
	t.Cleanup(schedule.X402Reconcile.Unregister)
	ctx := t.Context()
	const params = `{"olderThan":"2m"}`
	schedule.X402Reconcile.Register(func(got context.Context, raw json.RawMessage) (string, error) {
		if got != ctx || string(raw) != params {
			t.Fatalf("task configuration changed: %q", raw)
		}
		return "checked", nil
	})
	fn, ok := taskreg.Lookup(name)
	if !ok {
		t.Fatal("missing reconcile callback")
	}
	if got, err := fn(ctx, json.RawMessage(params)); err != nil || got != "checked" {
		t.Fatalf("receipt %q error %v", got, err)
	}
	schedule.X402Reconcile.Unregister()
	if _, ok := taskreg.Lookup(name); ok {
		t.Fatal("callback survived shutdown")
	}
}
