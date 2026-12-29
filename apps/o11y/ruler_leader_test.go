// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package o11y

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/coord"
	"hanzo.ai/cloud/sdk/coord/coordtest"
	"hanzo.ai/o11y/pkg/query-service/rules"
)

type fakeRuleTask struct {
	name       string
	evals      atomic.Int64
	paused     atomic.Bool
	copiedFrom atomic.Pointer[fakeRuleTask]
}

func (f *fakeRuleTask) Name() string          { return f.name }
func (f *fakeRuleTask) Key() string           { return f.name + ";test" }
func (f *fakeRuleTask) Type() rules.TaskType  { return rules.TaskTypeProm }
func (f *fakeRuleTask) Rules() []rules.Rule   { return nil }
func (f *fakeRuleTask) Run(context.Context)   {}
func (f *fakeRuleTask) Stop()                 {}
func (f *fakeRuleTask) Pause(b bool)          { f.paused.Store(b) }
func (f *fakeRuleTask) Eval(context.Context, time.Time) {
	f.evals.Add(1)
}
func (f *fakeRuleTask) CopyState(from rules.Task) error {
	if other, ok := from.(*fakeRuleTask); ok {
		f.copiedFrom.Store(other)
	}
	return nil
}

func TestRulerLeaderGatedEnvParsing(t *testing.T) {
	cases := []struct {
		name      string
		leaderEnv string
		stateless string
		want      bool
	}{
		{"both unset defaults false", "", "", false},
		{"explicit CLOUD_O11Y_RULER_LEADER=true", "true", "", true},
		{"explicit CLOUD_O11Y_RULER_LEADER=false overrides stateless", "false", "true", false},
		{"CLOUD_STATELESS=true enables leader gate by default", "", "true", true},
		{"CLOUD_STATELESS=false leaves ungated", "", "false", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(o11yRulerLeaderEnv, tc.leaderEnv)
			t.Setenv("CLOUD_STATELESS", tc.stateless)
			if got := rulerLeaderGated(false); got != tc.want {
				t.Fatalf("single replica = %v, want %v", got, tc.want)
			}
			if !rulerLeaderGated(true) {
				t.Fatal("multiple replicas must never evaluate the same rule independently")
			}
		})
	}
}

func rulerReplicas(t *testing.T) (*coord.Coord, *coord.Coord) {
	t.Helper()
	m, leases := coord.NewMemory(), coord.NewLeases()
	periods := coord.Periods{
		Term:    150 * time.Millisecond,
		Confirm: 30 * time.Millisecond,
		Effect:  10 * time.Millisecond,
		Watch:   20 * time.Millisecond,
	}
	makePod := func(id string) *coord.Coord {
		c := coord.OnBackend(m.Backend(), coord.Config{
			Deployment: "test",
			Self:       coord.Member{ID: id, Addr: id + ":8443"},
			Instance:   id,
			Declared:   2,
			Secret:     coordtest.Secret,
			Periods:    periods,
		})
		c.SetStore(leases)
		t.Cleanup(func() { c.Close(context.Background()) })
		return c
	}
	return makePod("pod-a"), makePod("pod-b")
}

func TestEmbeddedRuntimeStartsOnStandbyAndSurvivesHandover(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	a, b := rulerReplicas(t)
	if err := a.Lead(o11yRulerLeaseKey).Do(ctx, func(context.Context) {}); err != nil {
		t.Fatal(err)
	}
	if err := b.Lead(o11yRulerLeaseKey).Do(ctx, func(context.Context) {}); err != coord.ErrNotHeld {
		t.Fatalf("expected a standby, got %v", err)
	}

	var starts atomic.Int32
	edits := make(chan string, 8)
	boot := func(c *coord.Coord, id string) http.Handler {
		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusCreated)
		})
		return startEmbeddedRuntime(ctx, c, next, func(context.Context) {
			starts.Add(1)
		}, func(context.Context) {
			select {
			case edits <- id:
			case <-ctx.Done():
			}
		})
	}
	await := func(want string) {
		t.Helper()
		select {
		case got := <-edits:
			if got != want {
				t.Fatalf("webhooks reconciled by %s, want %s", got, want)
			}
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v", want, ctx.Err())
		}
	}

	boot(a, "a")
	await("a")
	standby := boot(b, "b")
	if n := starts.Load(); n != 2 {
		t.Fatalf("started %d registries before handover, want both", n)
	}
	w := httptest.NewRecorder()
	standby.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/o11y/channels", nil))
	if w.Code != http.StatusCreated {
		t.Fatal(w.Code)
	}
	await("a")
	a.Close(ctx)
	await("b")
	if n := starts.Load(); n != 2 {
		t.Fatalf("handover restarted a registry: %d starts", n)
	}
}

func TestLeaderGatedTaskSingleLeaderAndFailover(t *testing.T) {
	cA, cB := rulerReplicas(t)

	leadA := cA.Lead(o11yRulerLeaseKey)
	leadB := cB.Lead(o11yRulerLeaseKey)

	innerA := &fakeRuleTask{name: "rule-1"}
	innerB := &fakeRuleTask{name: "rule-1"}

	taskA := newLeaderGatedTask(innerA, 15*time.Millisecond, leadA)
	taskB := newLeaderGatedTask(innerB, 15*time.Millisecond, leadB)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go taskA.Run(ctx)
	go taskB.Run(ctx)

	// Wait until one replica has evaluated at least 3 ticks.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if innerA.evals.Load() >= 3 || innerB.evals.Load() >= 3 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	gotA, gotB := innerA.evals.Load(), innerB.evals.Load()
	if (gotA == 0 && gotB == 0) || (gotA > 0 && gotB > 0) {
		t.Fatalf("expected strictly one leader to evaluate: pod-a=%d pod-b=%d", gotA, gotB)
	}

	// Step down the active leader and confirm the standby takes over.
	var followerInner *fakeRuleTask
	if gotA > 0 {
		taskA.Stop()
		cA.Close(context.Background())
		followerInner = innerB
	} else {
		taskB.Stop()
		cB.Close(context.Background())
		followerInner = innerA
	}

	failoverDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(failoverDeadline) {
		if followerInner.evals.Load() >= 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if followerInner.evals.Load() < 2 {
		t.Fatalf("follower did not take over ruler evaluation after leader close (evals=%d)", followerInner.evals.Load())
	}

	taskA.Stop()
	taskB.Stop()
}

func TestLeaderGatedTaskPauseCopyStateAndIdempotentStop(t *testing.T) {
	inner1 := &fakeRuleTask{name: "rule-a"}
	inner2 := &fakeRuleTask{name: "rule-b"}
	t1 := newLeaderGatedTask(inner1, 10*time.Millisecond, nil)
	t2 := newLeaderGatedTask(inner2, 10*time.Millisecond, nil)

	if err := t2.CopyState(t1); err != nil {
		t.Fatalf("CopyState: %v", err)
	}
	if inner2.copiedFrom.Load() != inner1 {
		t.Fatal("CopyState did not unwrap inner *fakeRuleTask")
	}

	// Stop before Run must not block, and subsequent Run must exit immediately.
	t1.Stop()
	t1.Stop()
	t1.Run(context.Background())

	// Pause stops ticks cleanly under -race.
	t2.Pause(true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go t2.Run(ctx)
	time.Sleep(40 * time.Millisecond)
	if n := inner2.evals.Load(); n != 0 {
		t.Fatalf("paused task evaluated %d times, want 0", n)
	}
	t2.Stop()
	t2.Stop()
}

func TestApplyEmbedEnvDefaultsStatelessDisablesDiskTracker(t *testing.T) {
	t.Setenv("CLOUD_STATELESS", "true")
	t.Setenv("O11Y_PROMETHEUS_ACTIVE__QUERY__TRACKER_ENABLED", "")
	t.Setenv("O11Y_PROMETHEUS_ACTIVE__QUERY__TRACKER_PATH", "")
	t.Setenv("O11Y_SQLSTORE_SQLITE_PATH", "")
	t.Setenv("O11Y_INSTRUMENTATION_METRICS_ENABLED", "")
	t.Setenv("O11Y_AUTHZ_PROVIDER", "")

	roDir := t.TempDir()
	if err := os.Chmod(roDir, 0o500); err != nil {
		t.Fatalf("chmod 0500: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(roDir, 0o700) })

	applyEmbedEnvDefaults(roDir)

	if got := os.Getenv("O11Y_PROMETHEUS_ACTIVE__QUERY__TRACKER_ENABLED"); got != "false" {
		t.Fatalf("O11Y_PROMETHEUS_ACTIVE__QUERY__TRACKER_ENABLED = %q, want \"false\"", got)
	}
	if got := os.Getenv("O11Y_SQLSTORE_SQLITE_PATH"); got != "" {
		t.Fatalf("O11Y_SQLSTORE_SQLITE_PATH = %q, want empty in stateless mode", got)
	}
	if got := os.Getenv("O11Y_PROMETHEUS_ACTIVE__QUERY__TRACKER_PATH"); got != "" {
		t.Fatalf("O11Y_PROMETHEUS_ACTIVE__QUERY__TRACKER_PATH = %q, want empty in stateless mode", got)
	}
}

func TestBuildEmbeddedHandlerStatelessRequiresSQLAndSkipsReadOnlyDir(t *testing.T) {
	roDir := t.TempDir()
	if err := os.Chmod(roDir, 0o500); err != nil {
		t.Fatalf("chmod 0500: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(roDir, 0o700) })

	t.Setenv("CLOUD_STATELESS", "true")
	t.Setenv("CLOUD_DATA_DIR", roDir)
	t.Setenv("CLOUD_SQL_DSN", "")
	t.Setenv("O11Y_DATASTORE_DSN", "tcp://127.0.0.1:9000")

	_, err := buildEmbeddedHandler(cloud.Deps{})
	if err == nil {
		t.Fatal("expected error when CLOUD_STATELESS=true without CLOUD_SQL_DSN")
	}
	if _, statErr := os.Stat(roDir + "/o11y"); !os.IsNotExist(statErr) {
		t.Fatalf("stateless buildEmbeddedHandler touched read-only data dir: statErr=%v", statErr)
	}
}
