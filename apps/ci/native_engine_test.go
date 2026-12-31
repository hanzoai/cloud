// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package ci

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	upstream "hanzo.ai/ci"
	"hanzo.ai/cloud/factory"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/zt"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	luxlog "lux.network/log"
	zaplib "lux.network/zap"
)

type recordingDispatcher struct {
	mu    sync.Mutex
	specs []JobSpec
	fail  map[string]error
}

func (d *recordingDispatcher) Dispatch(_ context.Context, spec JobSpec) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.specs = append(d.specs, spec)
	if d.fail != nil {
		if err, ok := d.fail[spec.JobKey]; ok {
			return "", err
		}
	}
	return fmt.Sprintf("ci-vm-%d-%s", spec.JobID, spec.JobKey), nil
}

func (d *recordingDispatcher) dispatchedKeys() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, 0, len(d.specs))
	for _, s := range d.specs {
		out = append(out, s.JobKey)
	}
	return out
}

type fakeK8sCreator struct {
	mu        sync.Mutex
	namespace string
	jobs      []*unstructured.Unstructured
}

func (f *fakeK8sCreator) CreateJob(_ context.Context, namespace string, job *unstructured.Unstructured) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.namespace = namespace
	f.jobs = append(f.jobs, job.DeepCopy())
	return job.GetName(), nil
}

func TestParseWorkflowTriggersAndDAG(t *testing.T) {
	const yml = `
name: Native CI
on:
  push:
    branches: [main, 'release/*']
    tags: ['v*']
    paths: ['apps/ci/**']
  pull_request:
    branches: [main]
  workflow_dispatch:
env:
  CGO_ENABLED: "0"
jobs:
  lint:
    name: Lint
    runs-on: linux-amd64
    image: oci.hanzo.ai/hanzoai/runner:1.0.2
    steps:
      - name: Checkout
        uses: actions/checkout@v4
      - name: Vet
        run: go vet ./apps/ci/...
  test-amd64:
    needs: lint
    runs-on: [linux-amd64, hanzo-vm]
    steps:
      - name: Unit tests
        run: go test ./apps/ci/...
  test-arm64:
    needs: [lint]
    runs-on: [linux-arm64, hanzo-vm]
    steps:
      - name: ARM64 tests
        run: go test ./apps/ci/...
  deploy:
    needs: [test-arm64, test-amd64]
    runs-on: linux-amd64
    env:
      DEPLOY_ENV: canary
    steps:
      - name: Ship
        run: hanzo deploy
`
	wf, err := ParseWorkflow([]byte(yml))
	if err != nil {
		t.Fatalf("ParseWorkflow: %v", err)
	}
	if wf.Name != "Native CI" || len(wf.Jobs) != 4 {
		t.Fatalf("unexpected workflow header: name=%q jobs=%d", wf.Name, len(wf.Jobs))
	}

	order, err := wf.TopologicalOrder()
	if err != nil {
		t.Fatalf("TopologicalOrder: %v", err)
	}
	wantOrder := []string{"lint", "test-amd64", "test-arm64", "deploy"}
	if !reflect.DeepEqual(order, wantOrder) {
		t.Fatalf("TopologicalOrder = %v, want %v", order, wantOrder)
	}

	// ReadyJobs progresses cleanly as upstream needs finish.
	if got := wf.ReadyJobs(map[string]bool{}); !reflect.DeepEqual(got, []string{"lint"}) {
		t.Fatalf("initial ReadyJobs = %v, want [lint]", got)
	}
	if got := wf.ReadyJobs(map[string]bool{"lint": true}); !reflect.DeepEqual(got, []string{"test-amd64", "test-arm64"}) {
		t.Fatalf("after lint ReadyJobs = %v, want [test-amd64 test-arm64]", got)
	}
	if got := wf.ReadyJobs(map[string]bool{"lint": true, "test-amd64": true}); !reflect.DeepEqual(got, []string{"test-arm64"}) {
		t.Fatalf("partial diamond ReadyJobs = %v, want [test-arm64]", got)
	}
	if got := wf.ReadyJobs(map[string]bool{"lint": true, "test-amd64": true, "test-arm64": true}); !reflect.DeepEqual(got, []string{"deploy"}) {
		t.Fatalf("final diamond ReadyJobs = %v, want [deploy]", got)
	}

	// Trigger matching: branches, tags, paths, pull_request, workflow_dispatch.
	if !wf.MatchesPush("refs/heads/main", []string{"apps/ci/workflow.go"}) {
		t.Fatal("expected push to main touching apps/ci/workflow.go to match")
	}
	if !wf.MatchesPush("refs/heads/release/1.2", []string{"apps/ci/native_engine.go"}) {
		t.Fatal("expected push to release/* touching apps/ci/ to match")
	}
	if wf.MatchesPush("refs/heads/main", []string{"docs/readme.md"}) {
		t.Fatal("expected push outside paths filter NOT to match")
	}
	if wf.MatchesPush("refs/heads/feature/x", []string{"apps/ci/workflow.go"}) {
		t.Fatal("expected push to non-matching branch NOT to match")
	}
	if !wf.MatchesPush("refs/tags/v1.802.0", []string{"apps/ci/workflow.go"}) {
		t.Fatal("expected push to v* tag touching apps/ci/ to match")
	}
	if !wf.Matches(TriggerEvent{Event: "pull_request", Ref: "refs/heads/main"}) {
		t.Fatal("expected pull_request against main to match")
	}
	if !wf.Matches(TriggerEvent{Event: "workflow_dispatch"}) {
		t.Fatal("expected workflow_dispatch to match")
	}

	// Root hanzo.yml shorthand (`test:` + `images:`) synthesizes a valid DAG.
	const rootHanzoYML = `
version: 1.801.0
images:
  - name: cloud
    context: .
    dockerfile: Dockerfile
    repo: ghcr.io/hanzoai/cloud
    platforms: [linux/amd64, linux/arm64]
test:
  - name: unit
    run: go test ./apps/ci/...
  - name: vet
    run: go vet ./...
`
	rootWF, err := ParseWorkflow([]byte(rootHanzoYML))
	if err != nil {
		t.Fatalf("ParseWorkflow(hanzo.yml): %v", err)
	}
	rootOrder, err := rootWF.TopologicalOrder()
	if err != nil {
		t.Fatalf("root TopologicalOrder: %v", err)
	}
	wantRootOrder := []string{"unit", "vet", "image-cloud"}
	if !reflect.DeepEqual(rootOrder, wantRootOrder) {
		t.Fatalf("root hanzo.yml order = %v, want %v", rootOrder, wantRootOrder)
	}
	if !rootWF.MatchesPush("refs/heads/main", nil) || !rootWF.MatchesPush("refs/tags/v1.802.0", nil) {
		t.Fatal("expected root hanzo.yml default triggers to match main and v* tags")
	}
}

func TestWorkflowRejectsCyclesAndInvalidNeedsFailClosed(t *testing.T) {
	cases := []struct {
		name    string
		yaml    string
		wantErr error
	}{
		{
			name:    "empty",
			yaml:    "",
			wantErr: ErrWorkflowEmpty,
		},
		{
			name: "self dependency",
			yaml: `
name: self
on: push
jobs:
  a:
    needs: a
    steps: [{run: echo hi}]
`,
			wantErr: ErrWorkflowSelfNeed,
		},
		{
			name: "unknown dependency",
			yaml: `
name: unknown
on: push
jobs:
  a:
    needs: ghost
    steps: [{run: echo hi}]
`,
			wantErr: ErrWorkflowUnknownNeed,
		},
		{
			name: "2-node cycle",
			yaml: `
name: cycle2
on: push
jobs:
  a:
    needs: b
    steps: [{run: echo a}]
  b:
    needs: a
    steps: [{run: echo b}]
`,
			wantErr: ErrWorkflowCycle,
		},
		{
			name: "3-node cycle",
			yaml: `
name: cycle3
on: push
jobs:
  a:
    needs: c
    steps: [{run: echo a}]
  b:
    needs: a
    steps: [{run: echo b}]
  c:
    needs: b
    steps: [{run: echo c}]
`,
			wantErr: ErrWorkflowCycle,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseWorkflow([]byte(tc.yaml))
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ParseWorkflow(%s) err = %v, want %v", tc.name, err, tc.wantErr)
			}
		})
	}
}

func TestNativeEngineDiamondDAGLifecycleAndZAPCallbacks(t *testing.T) {
	const yml = `
name: Build & Verify
on:
  push:
    branches: [main]
jobs:
  lint:
    runs-on: linux-amd64
    steps:
      - name: Lint
        run: go vet ./...
  test-a:
    needs: lint
    runs-on: linux-amd64
    steps:
      - name: Test A
        run: go test ./a
  test-b:
    needs: lint
    runs-on: linux-arm64
    steps:
      - name: Test B
        run: go test ./b
  release:
    needs: [test-a, test-b]
    runs-on: linux-amd64
    steps:
      - name: Release
        run: echo release
`
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 18, 0, 0, 0, time.UTC)
	store := NewMemoryRunStore()
	disp := &recordingDispatcher{}
	engine := NewNativeEngine(store, disp,
		WithNativeClock(func() time.Time { return now }),
		WithRunnerNamespace("hanzo-ci"),
		WithCallbackZAPURL("zap+pq://cloud.hanzo.zt:9651"),
	)

	runs, err := engine.TriggerPush(ctx, PushEvent{
		Org:          "hanzoai",
		Repo:         "cloud",
		Ref:          "refs/heads/main",
		CommitSHA:    "abcdef0123456789abcdef0123456789abcdef01",
		Actor:        "alice",
		Title:        "feat(ci): native engine",
		WorkflowPath: ".hanzo/workflows/ci.yml",
		WorkflowYAML: []byte(yml),
	})
	if err != nil {
		t.Fatalf("TriggerPush: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("expected 1 triggered run, got %d", len(runs))
	}
	run := runs[0]
	if run.RunNumber != 1 || run.Status != StatusQueued {
		t.Fatalf("unexpected initial run: %+v", run)
	}

	// Only root job `lint` is dispatched initially.
	if got := disp.dispatchedKeys(); !reflect.DeepEqual(got, []string{"lint"}) {
		t.Fatalf("initially dispatched = %v, want [lint]", got)
	}

	jobs, err := store.ListJobs(ctx, "hanzoai", run.RunID)
	if err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	jobByKey := map[string]*CIJob{}
	for _, j := range jobs {
		jobByKey[j.JobKey] = j
	}
	if jobByKey["lint"].Status != StatusQueued || jobByKey["test-a"].Status != StatusWaiting || jobByKey["release"].Status != StatusWaiting {
		t.Fatalf("unexpected initial job states: lint=%s test-a=%s release=%s",
			jobByKey["lint"].Status, jobByKey["test-a"].Status, jobByKey["release"].Status)
	}

	// Pure-PQ ZAP 0x84 log stream frame roundtrip.
	logFrameRaw := EncodeJobLogStreamFrameZAP("hanzoai/cloud/1/lint", 1, []byte("go vet ok\n"), true)
	logFrame, err := DecodeJobLogStreamFrameZAP(logFrameRaw)
	if err != nil {
		t.Fatalf("DecodeJobLogStreamFrameZAP: %v", err)
	}
	if logFrame.Seq != 1 || string(logFrame.Data) != "go vet ok\n" || (logFrame.Flags&zt.StreamFlagEnd) == 0 {
		t.Fatalf("unexpected 0x84 stream frame: %+v", logFrame)
	}

	// Complete `lint` via Pure-PQ ZAP 0x82 callback -> receives 0x83 OpResponse.
	zapReq, err := EncodeJobUpdateZAP(JobUpdate{
		Org:      "hanzoai",
		Repo:     "cloud",
		RunID:    run.RunID,
		JobID:    jobByKey["lint"].JobID,
		Runner:   "vm-lint-1",
		Status:   StatusCompleted,
		ExitCode: 0,
		LogS3Key: "ci-logs/hanzoai/cloud/1/lint.log",
		LogTail:  "go vet ok\n",
	})
	if err != nil {
		t.Fatalf("EncodeJobUpdateZAP: %v", err)
	}
	zapRespRaw, err := engine.HandleZAPCallback(ctx, zapReq)
	if err != nil {
		t.Fatalf("HandleZAPCallback(lint): %v", err)
	}
	respMsg, err := zaplib.Parse(zapRespRaw)
	if err != nil {
		t.Fatalf("zaplib.Parse(0x83): %v", err)
	}
	opResp, err := zt.ReadOpResponse(respMsg)
	if err != nil || opResp.Status != http.StatusOK {
		t.Fatalf("ReadOpResponse = (%+v, %v), want 200", opResp, err)
	}

	// Both `test-a` and `test-b` must now be dispatched; `release` stays waiting.
	if got := disp.dispatchedKeys(); !reflect.DeepEqual(got, []string{"lint", "test-a", "test-b"}) {
		t.Fatalf("after lint dispatched = %v, want [lint test-a test-b]", got)
	}

	// Complete `test-a`; `release` must NOT dispatch until `test-b` also finishes.
	if _, err := engine.HandleJobCallback(ctx, JobUpdate{
		Org: "hanzoai", RunID: run.RunID, JobID: jobByKey["test-a"].JobID,
		Status: StatusCompleted, ExitCode: 0, LogS3Key: "ci-logs/hanzoai/cloud/1/test-a.log",
	}); err != nil {
		t.Fatalf("HandleJobCallback(test-a): %v", err)
	}
	if got := disp.dispatchedKeys(); !reflect.DeepEqual(got, []string{"lint", "test-a", "test-b"}) {
		t.Fatalf("after test-a dispatched = %v, want release still waiting", got)
	}

	// Complete `test-b` -> `release` unblocks and dispatches.
	if _, err := engine.HandleJobCallback(ctx, JobUpdate{
		Org: "hanzoai", RunID: run.RunID, JobID: jobByKey["test-b"].JobID,
		Status: StatusCompleted, ExitCode: 0, LogS3Key: "ci-logs/hanzoai/cloud/1/test-b.log",
	}); err != nil {
		t.Fatalf("HandleJobCallback(test-b): %v", err)
	}
	if got := disp.dispatchedKeys(); !reflect.DeepEqual(got, []string{"lint", "test-a", "test-b", "release"}) {
		t.Fatalf("after test-b dispatched = %v, want release unblocked", got)
	}

	// Complete `release` -> CIRun finalizes to completed/success.
	finalRun, err := engine.HandleJobCallback(ctx, JobUpdate{
		Org: "hanzoai", RunID: run.RunID, JobID: jobByKey["release"].JobID,
		Status: StatusCompleted, ExitCode: 0, LogS3Key: "ci-logs/hanzoai/cloud/1/release.log",
	})
	if err != nil {
		t.Fatalf("HandleJobCallback(release): %v", err)
	}
	if finalRun.Status != StatusCompleted || finalRun.Conclusion != ConclusionSuccess {
		t.Fatalf("finalRun = (%s, %s), want (completed, success)", finalRun.Status, finalRun.Conclusion)
	}
}

func TestNativeEngineFailureSkipsDownstreamAndFinalizesFailed(t *testing.T) {
	const yml = `
name: Chain
on: push
jobs:
  lint:
    steps: [{name: Lint, run: exit 1}]
  test:
    needs: lint
    steps: [{name: Test, run: go test ./...}]
  deploy:
    needs: test
    steps: [{name: Deploy, run: hanzo deploy}]
`
	ctx := context.Background()
	store := NewMemoryRunStore()
	disp := &recordingDispatcher{}
	engine := NewNativeEngine(store, disp)

	runs, err := engine.TriggerPush(ctx, PushEvent{
		Org: "hanzoai", Repo: "cloud", Ref: "refs/heads/main",
		CommitSHA: "1111111111111111111111111111111111111111", WorkflowYAML: []byte(yml),
	})
	if err != nil || len(runs) != 1 {
		t.Fatalf("TriggerPush = (%v, %v)", runs, err)
	}
	jobs, _ := store.ListJobs(ctx, "hanzoai", runs[0].RunID)
	var lintID int64
	for _, j := range jobs {
		if j.JobKey == "lint" {
			lintID = j.JobID
		}
	}

	finalRun, err := engine.HandleJobCallback(ctx, JobUpdate{
		Org: "hanzoai", RunID: runs[0].RunID, JobID: lintID,
		Status: StatusCompleted, ExitCode: 1,
		LogTail: "FAIL\thanzo.ai/cloud/apps/ci\n",
	})
	if err != nil {
		t.Fatalf("HandleJobCallback: %v", err)
	}
	if finalRun.Status != StatusCompleted || finalRun.Conclusion != ConclusionFailure {
		t.Fatalf("finalRun = (%s, %s), want (completed, failure)", finalRun.Status, finalRun.Conclusion)
	}
	if got := disp.dispatchedKeys(); !reflect.DeepEqual(got, []string{"lint"}) {
		t.Fatalf("downstream jobs must never dispatch after upstream failure; got %v", got)
	}

	afterJobs, _ := store.ListJobs(ctx, "hanzoai", runs[0].RunID)
	for _, j := range afterJobs {
		if j.JobKey != "lint" && (j.Status != StatusCompleted || j.Conclusion != ConclusionSkipped) {
			t.Fatalf("downstream job %s = (%s, %s), want (completed, skipped)", j.JobKey, j.Status, j.Conclusion)
		}
	}
}

func TestNativeEngineStrictMultiTenantOrgIsolation(t *testing.T) {
	const yml = `
name: Tenant CI
on: push
jobs:
  build:
    steps: [{name: Build, run: echo ok}]
`
	ctx := context.Background()
	store := NewMemoryRunStore()
	engine := NewNativeEngine(store, &recordingDispatcher{})

	runs, err := engine.TriggerPush(ctx, PushEvent{
		Org: "hanzoai", Repo: "cloud", Ref: "refs/heads/main",
		CommitSHA: "2222222222222222222222222222222222222222", WorkflowYAML: []byte(yml),
	})
	if err != nil || len(runs) != 1 {
		t.Fatalf("TriggerPush: %v", err)
	}
	runID := runs[0].RunID
	jobs, _ := store.ListJobs(ctx, "hanzoai", runID)

	// Cross-org TriggerPush with mismatched repo owner is refused fail-closed.
	if _, err := engine.TriggerPush(ctx, PushEvent{
		Org: "acme", Repo: "hanzoai/cloud", Ref: "refs/heads/main",
		CommitSHA: "3333333333333333333333333333333333333333", WorkflowYAML: []byte(yml),
	}); !errors.Is(err, ErrCrossOrgAccess) {
		t.Fatalf("cross-org TriggerPush err = %v, want ErrCrossOrgAccess", err)
	}

	// Org "acme" sees ZERO runs for "cloud" and cannot get "hanzoai"'s run.
	acmeRuns, err := engine.ListRunsByRef(ctx, "acme", "cloud", "main")
	if err != nil {
		t.Fatalf("acme ListRunsByRef: %v", err)
	}
	if len(acmeRuns.Executions) != 0 {
		t.Fatalf("cross-org leak: acme saw %+v", acmeRuns.Executions)
	}
	if _, err := engine.GetRunDetail(ctx, "acme", "cloud", runID); !errors.Is(err, ErrRunNotFound) {
		t.Fatalf("acme GetRunDetail err = %v, want ErrRunNotFound", err)
	}
	if _, err := engine.HandleJobCallback(ctx, JobUpdate{
		Org: "acme", RunID: runID, JobID: jobs[0].JobID, Status: StatusCompleted, ExitCode: 0,
	}); !errors.Is(err, ErrRunNotFound) {
		t.Fatalf("cross-org callback err = %v, want ErrRunNotFound", err)
	}

	// Forged Pure-PQ ZAP 0x82 frame with TenantID="acme" and payload Org="hanzoai" is refused.
	payload, _ := json.Marshal(JobUpdate{
		Org: "hanzoai", RunID: runID, JobID: jobs[0].JobID, Status: StatusCompleted, ExitCode: 0,
	})
	forged := zt.BuildOpRequestBytes(zt.OpRequest{
		OpID:     NativeCIStatusCallbackOpID,
		TenantID: "acme",
		Payload:  payload,
	})
	if _, err := engine.HandleZAPCallback(ctx, forged); !errors.Is(err, ErrCrossOrgAccess) {
		t.Fatalf("forged ZAP TenantID callback err = %v, want ErrCrossOrgAccess", err)
	}
}

func TestHanzoVMJobDispatcherManifestAndFailClosedGuardrails(t *testing.T) {
	t.Setenv(EnvPlatformRunnerNamespace, "hanzo-ci")
	creator := &fakeK8sCreator{}
	disp := NewHanzoVMJobDispatcher(creator, "", "zap+pq://cloud.hanzo.zt:9651")

	name, err := disp.Dispatch(context.Background(), JobSpec{
		Org:        "hanzoai",
		Repo:       "cloud",
		RunID:      42,
		RunNumber:  7,
		JobID:      101,
		JobKey:     "test_arm64",
		JobName:    "Test ARM64",
		Workflow:   "hanzo.yml",
		Ref:        "refs/heads/main",
		CommitSHA:  "abcdef0123456789abcdef0123456789abcdef01",
		RunsOn:     []string{"linux-arm64", "hanzo-vm"},
		Env:        map[string]string{"GOFLAGS": "-mod=readonly", "HANZO_CI_MODE": "spoofed"},
		Steps:      []WorkflowStep{{Name: "Test", Run: "go test ./..."}},
		TrustPlane: TrustPlaneCorpPrivate,
		Sandbox:    SandboxHanzoVM,
	})
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if name == "" || creator.namespace != "hanzo-ci" || len(creator.jobs) != 1 {
		t.Fatalf("unexpected dispatch result: name=%q ns=%q count=%d", name, creator.namespace, len(creator.jobs))
	}

	job := creator.jobs[0]
	rc, _, _ := unstructured.NestedString(job.Object, "spec", "template", "spec", "runtimeClassName")
	if rc != NativeVMRuntimeClass {
		t.Fatalf("runtimeClassName = %q, want %q", rc, NativeVMRuntimeClass)
	}
	kvmSel, _, _ := unstructured.NestedString(job.Object, "spec", "template", "spec", "nodeSelector", NativeVMNodeLabel)
	archSel, _, _ := unstructured.NestedString(job.Object, "spec", "template", "spec", "nodeSelector", "kubernetes.io/arch")
	if kvmSel != "true" || archSel != "arm64" {
		t.Fatalf("nodeSelector kvm=%q arch=%q, want (true, arm64)", kvmSel, archSel)
	}
	saToken, _, _ := unstructured.NestedBool(job.Object, "spec", "template", "spec", "automountServiceAccountToken")
	if saToken {
		t.Fatal("automountServiceAccountToken must be false")
	}

	// Verify Pure-PQ ZAP callback env and zero legacy runner RPC env.
	containers, _, _ := unstructured.NestedSlice(job.Object, "spec", "template", "spec", "containers")
	envList, _, _ := unstructured.NestedSlice(containers[0].(map[string]any), "env")
	envMap := map[string]string{}
	for _, raw := range envList {
		m := raw.(map[string]any)
		envMap[m["name"].(string)] = m["value"].(string)
	}
	if envMap["HANZO_CI_MODE"] != "native" {
		t.Fatalf("HANZO_CI_MODE = %q, want native (reserved prefix must not be spoofable)", envMap["HANZO_CI_MODE"])
	}
	if envMap["HANZO_CI_ZAP_CALLBACK"] != "zap+pq://cloud.hanzo.zt:9651" {
		t.Fatalf("HANZO_CI_ZAP_CALLBACK = %q", envMap["HANZO_CI_ZAP_CALLBACK"])
	}
	if envMap["GOFLAGS"] != "-mod=readonly" {
		t.Fatalf("user env GOFLAGS = %q", envMap["GOFLAGS"])
	}
	for _, forbidden := range []string{"RUNNER_INSTANCE_URL", "RUNNER_JITCONFIG", "FORGEJO_TOKEN"} {
		if _, exists := envMap[forbidden]; exists {
			t.Fatalf("native hanzo-vm Job must never carry legacy runner RPC env %q", forbidden)
		}
	}

	// Fail-closed: retired runtime classes and legacy ZAP-HTTP callback URLs are rejected.
	for _, badRC := range []string{"visor", "runsc", "kata-clh", "runc"} {
		_, err := BuildHanzoVMJobManifest(JobSpec{
			Org: "hanzoai", Repo: "cloud", RunID: 1, JobID: 1, JobKey: "a",
			CommitSHA: "aaaa", RuntimeClass: badRC,
		})
		if !errors.Is(err, ErrInvalidNativeRuntime) {
			t.Fatalf("runtime %q err = %v, want ErrInvalidNativeRuntime", badRC, err)
		}
	}
	for _, badURL := range []string{"zap-http://cloud.hanzo.zt:9651", "zap+http://cloud.hanzo.zt:9651", "http://cloud.hanzo.zt:8080"} {
		_, err := BuildHanzoVMJobManifest(JobSpec{
			Org: "hanzoai", Repo: "cloud", RunID: 1, JobID: 1, JobKey: "a",
			CommitSHA: "aaaa", CallbackZAPURL: badURL,
		})
		if !errors.Is(err, ErrInvalidZAPCallback) {
			t.Fatalf("callback URL %q err = %v, want ErrInvalidZAPCallback", badURL, err)
		}
	}
}

func TestNativeEngineORMRunStoreBackedByHanzoORM(t *testing.T) {
	ctx := context.Background()
	orgStores := cloud.NewOrgStore[*ORMRunStore](
		cloud.Base{DataDir: t.TempDir(), Log: luxlog.New("test")},
		"ci-native",
		NewORMRunStoreFromSQL,
	)
	t.Cleanup(func() { _ = orgStores.CloseAll() })

	ns, err := principal.OrgNamespace("hanzoai", "")
	if err != nil {
		t.Fatalf("OrgNamespace: %v", err)
	}
	ormStore, err := orgStores.For(ns)
	if err != nil {
		t.Fatalf("orgStores.For: %v", err)
	}

	disp := &recordingDispatcher{}
	engine := NewNativeEngine(ormStore, disp)
	const yml = `
name: ORM CI
on:
  push:
    branches: [main]
jobs:
  build:
    steps: [{name: Build, run: go build ./...}]
  verify:
    needs: build
    steps: [{name: Verify, run: go test ./...}]
`
	runs1, err := engine.TriggerPush(ctx, PushEvent{
		Org: "hanzoai", Repo: "cloud", Ref: "refs/heads/main",
		CommitSHA: "aaaa0000aaaa0000aaaa0000aaaa0000aaaa0000", WorkflowYAML: []byte(yml),
	})
	if err != nil || len(runs1) != 1 || runs1[0].RunNumber != 1 {
		t.Fatalf("first TriggerPush = (%+v, %v), want runNumber=1", runs1, err)
	}
	runs2, err := engine.TriggerPush(ctx, PushEvent{
		Org: "hanzoai", Repo: "cloud", Ref: "refs/heads/main",
		CommitSHA: "bbbb0000bbbb0000bbbb0000bbbb0000bbbb0000", WorkflowYAML: []byte(yml),
	})
	if err != nil || len(runs2) != 1 || runs2[0].RunNumber != 2 {
		t.Fatalf("second TriggerPush = (%+v, %v), want runNumber=2", runs2, err)
	}

	jobs, err := ormStore.ListJobs(ctx, "hanzoai", runs1[0].RunID)
	if err != nil || len(jobs) != 2 {
		t.Fatalf("ListJobs = (%d, %v), want 2", len(jobs), err)
	}
	if _, err := engine.HandleJobCallback(ctx, JobUpdate{
		Org: "hanzoai", RunID: runs1[0].RunID, JobID: jobs[0].JobID,
		Status: StatusCompleted, ExitCode: 0, LogS3Key: "ci-logs/1/build.log",
	}); err != nil {
		t.Fatalf("HandleJobCallback(build): %v", err)
	}
	finalRun, err := engine.HandleJobCallback(ctx, JobUpdate{
		Org: "hanzoai", RunID: runs1[0].RunID, JobID: jobs[1].JobID,
		Status: StatusCompleted, ExitCode: 0, LogS3Key: "ci-logs/1/verify.log",
	})
	if err != nil || finalRun.Status != StatusCompleted || finalRun.Conclusion != ConclusionSuccess {
		t.Fatalf("finalRun = (%+v, %v), want completed/success", finalRun, err)
	}

	list, err := engine.ListRunsByRef(ctx, "hanzoai", "cloud", "main")
	if err != nil || len(list.Executions) != 2 {
		t.Fatalf("ORM ListRunsByRef = (%+v, %v), want 2 runs", list, err)
	}
	if list.Executions[0].Number != 2 || list.Executions[1].Number != 1 {
		t.Fatalf("expected newest-first order [2, 1], got [%d, %d]", list.Executions[0].Number, list.Executions[1].Number)
	}
	// Cross-org isolation on ORMRunStore.
	otherList, err := engine.ListRunsByRef(ctx, "other-org", "cloud", "main")
	if err != nil || len(otherList.Executions) != 0 {
		t.Fatalf("ORM cross-org isolation violated: %+v, err=%v", otherList, err)
	}
}

func TestNativeEngineServesHTTPRunsWithoutDialingFactoryAndFallsBackDuringMigration(t *testing.T) {
	const yml = `
name: Native HTTP CI
on:
  push:
    branches: [main]
jobs:
  test:
    runs-on: [linux-amd64, hanzo-vm]
    steps:
      - name: Run tests
        run: go test ./apps/ci/...
`
	ctx := context.Background()
	store := NewMemoryRunStore()
	engine := NewNativeEngine(store, &recordingDispatcher{})

	runs, err := engine.TriggerPush(ctx, PushEvent{
		Org: "hanzoai", Repo: "cloud", Ref: "refs/heads/main",
		CommitSHA:    "deadbeef00deadbeef00deadbeef00deadbeef00",
		Actor:        "alice",
		Title:        "native ci run",
		WorkflowYAML: []byte(yml),
	})
	if err != nil || len(runs) != 1 {
		t.Fatalf("TriggerPush: %v", err)
	}
	jobs, _ := store.ListJobs(ctx, "hanzoai", runs[0].RunID)
	if _, err := engine.HandleJobCallback(ctx, JobUpdate{
		Org: "hanzoai", RunID: runs[0].RunID, JobID: jobs[0].JobID,
		Runner: "ci-vm-test", Status: StatusCompleted, ExitCode: 1,
		LogS3Key: "ci-logs/hanzoai/cloud/1/test.log",
		LogTail:  "--- FAIL: TestNative (0.01s)\nFAIL\thanzo.ai/cloud/apps/ci\n",
	}); err != nil {
		t.Fatalf("HandleJobCallback: %v", err)
	}

	// dialFactory fails loudly if anything tries to contact external Factory for a native run.
	factoryCalls := 0
	fc := newMockFactoryAPI(t, func(w http.ResponseWriter, r *http.Request) {
		factoryCalls++
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/repos/hanzoai/legacy/actions/runs" {
			_, _ = io.WriteString(w, `{"total_count":1,"workflow_runs":[{"id":777,"run_number":3,"path":"legacy.yml@refs/heads/main","event":"push","head_branch":"main","head_sha":"9999999999999999999999999999999999999999","status":"completed","conclusion":"success"}]}`)
			return
		}
		http.NotFound(w, r)
	})

	headers := map[string]string{"X-User-Id": "u-alice", "X-Org-Id": "hanzo"}
	app := testCIApp(t, state{
		now:    time.Now,
		native: engine,
		dialFactory: func(context.Context) (*factory.Client, error) {
			return fc, nil
		},
	})

	// 1. Native repo served directly without dialing Factory.
	code, body := get(t, app, "/v1/ci/runs?org=hanzoai&repo=cloud&ref=main", headers)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/ci/runs native = %d: %s", code, body)
	}
	var out upstream.Executions
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("decode runs: %v", err)
	}
	if len(out.Executions) != 1 || out.Executions[0].ID != runs[0].RunID || out.Executions[0].Conclusion != ConclusionFailure {
		t.Fatalf("unexpected native runs response: %+v", out.Executions)
	}
	if factoryCalls != 0 {
		t.Fatalf("expected 0 external Factory calls for native repo, got %d", factoryCalls)
	}

	// 2. GET /v1/ci/runs/:id, /jobs, and /logs served directly from NativeEngine.
	runIDStr := fmt.Sprintf("%d", runs[0].RunID)
	code, body = get(t, app, "/v1/ci/runs/"+runIDStr, headers)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/ci/runs/:id native = %d: %s", code, body)
	}
	var detail RunDetail
	if err := json.Unmarshal([]byte(body), &detail); err != nil || detail.ID != runs[0].RunID || detail.JobsCount != 1 {
		t.Fatalf("unexpected native RunDetail: %+v err=%v", detail, err)
	}

	code, body = get(t, app, "/v1/ci/runs/"+runIDStr+"/jobs?repo=hanzoai/cloud", headers)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/ci/runs/:id/jobs native = %d: %s", code, body)
	}
	var jobsOut RunJobs
	if err := json.Unmarshal([]byte(body), &jobsOut); err != nil || jobsOut.Total != 1 {
		t.Fatalf("unexpected native RunJobs: %+v err=%v", jobsOut, err)
	}

	code, body = get(t, app, "/v1/ci/runs/"+runIDStr+"/logs?repo=hanzoai/cloud", headers)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/ci/runs/:id/logs native = %d: %s", code, body)
	}
	var logsOut RunLogs
	if err := json.Unmarshal([]byte(body), &logsOut); err != nil || len(logsOut.Jobs) != 1 || !strings.Contains(logsOut.Jobs[0].Log, "TestNative") {
		t.Fatalf("unexpected native RunLogs: %+v err=%v", logsOut, err)
	}
	if factoryCalls != 0 {
		t.Fatalf("expected 0 Factory calls across all native detail/jobs/logs reads, got %d", factoryCalls)
	}

	// 3. Cross-tenant caller is refused 403.
	code, _ = get(t, app, "/v1/ci/runs?org=hanzoai&repo=cloud&ref=main", map[string]string{"X-User-Id": "u-eve", "X-Org-Id": "acme"})
	if code != http.StatusForbidden {
		t.Fatalf("cross-tenant GET /v1/ci/runs = %d, want 403", code)
	}

	// 4. Migration fallback: repo with no native records falls back cleanly to Factory.
	code, body = get(t, app, "/v1/ci/runs?org=hanzoai&repo=legacy&ref=main", headers)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/ci/runs legacy fallback = %d: %s", code, body)
	}
	var legacyOut upstream.Executions
	if err := json.Unmarshal([]byte(body), &legacyOut); err != nil || len(legacyOut.Executions) != 1 || legacyOut.Executions[0].ID != 777 {
		t.Fatalf("unexpected legacy fallback response: %+v err=%v", legacyOut, err)
	}
	if factoryCalls == 0 {
		t.Fatal("expected migration fallback to query Factory when NativeEngine had no records for legacy repo")
	}
}
