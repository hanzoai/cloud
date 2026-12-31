package platform

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/factory"
	"hanzo.ai/cloud/k8s"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/coord"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
	luxlog "lux.network/log"
)

// A pass that finds no room for a runner of the least size makes no Job, and
// says why: each node's reason and each quota's.
func TestAFullClusterSaysWhyItsJobsWait(t *testing.T) {
	t.Setenv(runnerRuntimeEnv, "")
	objs := measuredLAN()
	for _, o := range objs {
		u := o.(*unstructured.Unstructured)
		switch {
		case u.GetName() == "dgx":
			_ = unstructured.SetNestedSlice(u.Object, []any{map[string]any{"type": "Ready", "status": "True"},
				map[string]any{"type": "MemoryPressure", "status": "True"}}, "status", "conditions")
		case u.GetKind() == "ResourceQuota":
			_ = unstructured.SetNestedStringMap(u.Object, map[string]string{"limits.memory": "509Gi"}, "status", "used")
		}
	}
	s := clusterService(t, nil, objs...)
	var buf bytes.Buffer
	s.Log = luxlog.New("test").Output(&buf)
	ctx := context.Background()
	drain(s, ctx)
	want := `"why":"dgx: MemoryPressure; quota hanzo-ci-quota limits.memory: 7Gi asked, 3Gi free"`
	if logs := buf.String(); !strings.Contains(logs, "runner queue: no room for a runner; queued jobs wait") || !strings.Contains(logs, want) {
		t.Fatalf("a full pass logged:\n%s\nwant %s", logs, want)
	}
	if jobs, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").List(ctx, metav1.ListOptions{}); err != nil || len(jobs.Items) != 0 {
		t.Fatalf("a full pass made Jobs: %v, %v", jobs, err)
	}
}

func TestQueueRetriesOnlyUnclaimedFailure(t *testing.T) {
	ctx := t.Context()
	s := oneSlotCluster(t)
	s.Coord = queueReplicas(t, newValuedMem(), 1)("cloud-0")
	s.State.queueWake = make(chan struct{}, 1)
	ev := cloud.JobEvent{Org: "hanzo", Provider: "factory", Repo: "hanzoai/vm", ID: 57, Labels: []string{"linux-amd64"}}
	name, err := launchLocal(s, ctx, ev)
	if err != nil {
		t.Fatal(err)
	}
	prev, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	prev.SetUID("first")
	cur := prev.DeepCopy()
	if err := unstructured.SetNestedSlice(cur.Object, []any{map[string]any{"type": "Failed", "status": "True"}}, "status", "conditions"); err != nil {
		t.Fatal(err)
	}
	retry, ok := failedRunner(prev, cur)
	if !ok || retry.Org != ev.Org || retry.ID != ev.ID || retry.Repo != ev.Repo || retry.Provider != ev.Provider || retry.Try != 1 {
		t.Fatalf("unexpected retry %+v", retry)
	}
	attemptOne := prev.DeepCopy()
	attemptOne.SetName(cloud.RunnerName(ev.Provider, ev.Repo, ev.ID, 1))
	attemptOneCur := cur.DeepCopy()
	attemptOneCur.SetName(cloud.RunnerName(ev.Provider, ev.Repo, ev.ID, 1))
	if retry2, ok := failedRunner(attemptOne, attemptOneCur); !ok || retry2.Try != 2 {
		t.Fatalf("expected try 1 to retry as try 2, got ok=%v %+v", ok, retry2)
	}
	for _, pair := range [][2]*unstructured.Unstructured{{nil, cur}, {prev, nil}, {prev, prev}, {cur, cur}} {
		if _, ok := failedRunner(pair[0], pair[1]); ok {
			t.Fatal("startup, deletion and repeated events must not create a retry")
		}
	}
	for what, change := range map[string]func(*unstructured.Unstructured){
		"replacement": func(j *unstructured.Unstructured) { j.SetUID("second") },
		"exhausted": func(j *unstructured.Unstructured) {
			j.SetName(cloud.RunnerName(ev.Provider, ev.Repo, ev.ID, maxRunnerRetry))
		},
		"deletion":  func(j *unstructured.Unstructured) { now := metav1.Now(); j.SetDeletionTimestamp(&now) },
		"unmanaged": func(j *unstructured.Unstructured) { j.SetLabels(nil) },
		"org": func(j *unstructured.Unstructured) {
			a := j.GetAnnotations()
			a["hanzo.ai/billed-org"] = "other"
			j.SetAnnotations(a)
		},
		"success": func(j *unstructured.Unstructured) {
			_ = unstructured.SetNestedSlice(j.Object, []any{map[string]any{"type": "Complete", "status": "True"}}, "status", "conditions")
		},
	} {
		other := cur.DeepCopy()
		change(other)
		if _, ok := failedRunner(prev, other); ok {
			t.Errorf("accepted %s", what)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != factory.API+"/repos/hanzoai/vm/actions/jobs/57" {
			t.Errorf("unexpected lookup %s", r.URL)
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"id":57,"run_id":8,"url":"/v1/repos/hanzoai/vm/actions/jobs/57","labels":["linux-amd64"],"status":"queued","started_at":"1970-01-01T00:00:00Z"}`))
	}))
	defer srv.Close()
	dial := func(context.Context, factory.Secrets) (*factory.Client, error) {
		return factory.New(srv.URL, "test")
	}
	q := &s.State.pending
	if err := retryUnclaimed(ctx, s, retry, func(context.Context, factory.Secrets) (*factory.Client, error) {
		return nil, coord.ErrUnavailable
	}); err == nil {
		t.Fatal("failed lookup was accepted")
	}
	if _, ok := q.next(s, ctx, nil); ok {
		t.Fatal("queued an unverified job")
	}
	for range 2 {
		if err := retryUnclaimed(ctx, s, retry, dial); err != nil {
			t.Fatal(err)
		}
	}
	entry, ok := q.next(s, ctx, nil)
	if !ok || entry.key != pendingForgeKey(retry) || len(q.items) != 1 || len(entry.job.Event.Labels) != 1 || entry.job.Event.Labels[0] != "linux-amd64" {
		t.Fatalf("expected one pending AMD64 retry, got %+v", entry)
	}
	s.Coord.Mark(ctx, cloud.ForgeJobDoneMarks, forgeDoneKey(ev.Repo, ev.ID), pendingForgeTTL)
	if _, ok := q.next(s, ctx, nil); ok {
		t.Fatal("claimed retry was admitted")
	}
	if err := retryUnclaimed(ctx, s, retry, func(context.Context, factory.Secrets) (*factory.Client, error) {
		t.Fatal("looked up an already claimed job")
		return nil, coord.ErrUnavailable
	}); err != nil {
		t.Fatal(err)
	}
}

func TestQueueRecoversOrphanedFactoryJobsOnLeader(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	s := oneSlotCluster(t)
	s.Coord = queueReplicas(t, newValuedMem(), 1)("cloud-0")
	s.State.queueWake = make(chan struct{}, 4)

	activeName, err := launchLocal(s, ctx, cloud.JobEvent{Org: "hanzo", Provider: "factory", Repo: "hanzo-inc/app", ID: 103, Labels: []string{"linux-amd64"}})
	if err != nil {
		t.Fatal(err)
	}
	failedJob := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "batch/v1", "kind": "Job",
		"metadata": map[string]any{
			"name": cloud.RunnerName("factory", "hanzo-inc/app", 104, 0), "namespace": "hanzo",
			"labels":      map[string]any{"hanzo.ai/managed-by": "platform", "hanzo.ai/runner": "factory", "hanzo.ai/org": "hanzo"},
			"annotations": map[string]any{"hanzo.ai/job": "factory/hanzo-inc/app/104", "hanzo.ai/billed-org": "hanzo"},
		},
		"status": map[string]any{"failed": int64(1), "conditions": []any{map[string]any{"type": "Failed", "status": "True"}}},
	}}
	if _, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Create(ctx, failedJob, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	_ = activeName

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"jobs":[` +
			`{"id":101,"url":"https://git.hanzo.ai/v1/repos/hanzo-inc/app/actions/jobs/101","labels":["linux-amd64"],"status":"queued"},` +
			`{"id":102,"url":"https://git.hanzo.ai/v1/repos/hanzo-inc/app/actions/jobs/102","labels":["macos-14"],"status":"queued"},` +
			`{"id":103,"url":"https://git.hanzo.ai/v1/repos/hanzo-inc/app/actions/jobs/103","labels":["linux-amd64"],"status":"queued"},` +
			`{"id":104,"url":"https://git.hanzo.ai/v1/repos/hanzo-inc/app/actions/jobs/104","labels":["linux-amd64"],"status":"queued"}` +
			`],"total_count":4}`))
	}))
	defer srv.Close()

	calls := 0
	dial := func(context.Context, factory.Secrets) (*factory.Client, error) {
		calls++
		if calls == 1 {
			return nil, coord.ErrUnavailable
		}
		return factory.New(srv.URL, "tok")
	}
	if err := s.Coord.Lead(queueLease).Do(ctx, func(ctx context.Context) {
		if recoverFactoryQueueOnce(ctx, s, "hanzo", dial) {
			t.Fatal("first dial error reported recovery complete")
		}
		if !recoverFactoryQueueOnce(ctx, s, "hanzo", dial) {
			t.Fatal("second dial failed recovery")
		}
	}); err != nil {
		t.Fatal(err)
	}
	q := &s.State.pending
	if q.len() != 2 {
		t.Fatalf("got %d recovered jobs, want 2 (101 try 0 and 104 try 1)", q.len())
	}
	if _, ok := q.items[pendingForgeKey(cloud.JobEvent{Provider: "factory", Repo: "hanzo-inc/app", ID: 101, Try: 0})]; !ok {
		t.Fatal("missing recovered job 101 try 0")
	}
	if _, ok := q.items[pendingForgeKey(cloud.JobEvent{Provider: "factory", Repo: "hanzo-inc/app", ID: 104, Try: 1})]; !ok {
		t.Fatal("missing recovered job 104 try 1")
	}
}

func TestCapacityEvents(t *testing.T) {
	p := usagePod("p", "Running", "", time.Now())
	done := usagePod("p", "Succeeded", "", time.Now())
	if capacityChanged(k8s.Pods, nil, p) || capacityChanged(k8s.Pods, p, p) || capacityChanged(k8s.Pods, done, nil) {
		t.Fatal("startup, heartbeats and repeated releases must not wake the queue")
	}
	if !capacityChanged(k8s.Pods, p, done) || !capacityChanged(k8s.Pods, p, nil) {
		t.Fatal("completion or deletion of a live pod must release capacity")
	}
	n := testNode("dgx", "arm64", "10", "32Gi", nil)
	heartbeat := n.DeepCopy()
	heartbeat.SetResourceVersion("2")
	if capacityChanged(k8s.Nodes, n, heartbeat) {
		t.Fatal("node heartbeat woke the queue")
	}
	_ = unstructured.SetNestedField(heartbeat.Object, true, "spec", "unschedulable")
	if !capacityChanged(k8s.Nodes, heartbeat, n) {
		t.Fatal("uncordoning a node must wake pending work")
	}
}

// A queued job resumes on the actual release, even without a second webhook.
func TestQueueResumesOnDeletion(t *testing.T) {
	s := oneSlotCluster(t)
	kv := newValuedMem()
	s.Coord = queueReplicas(t, kv, 1)("cloud-0")
	s.State.queueWake = make(chan struct{}, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	ev := cloud.JobEvent{Org: "hanzo", Provider: "factory", Repo: "hanzoai/ci", ID: 100, Labels: []string{"linux-amd64"}}
	first, err := launchLocal(s, ctx, ev)
	if err != nil {
		t.Fatal(err)
	}
	ev.ID++
	if err := s.State.pending.enqueue(s, ctx, ev); err != nil {
		t.Fatal(err)
	}
	// Simulate a restart while the accepted job is durable but unreadable.
	s.State.pending = forgeQueue{}
	kv.readFailed = make(chan struct{}, 1)
	kv.getErr = coord.ErrUnavailable
	dyn := s.State.k8s.dyn.(*dynamicfake.FakeDynamicClient)
	attached := make(chan struct{})
	var once sync.Once
	dyn.PrependWatchReactor("jobs", func(a clienttesting.Action) (bool, watch.Interface, error) {
		w, err := dyn.Tracker().Watch(a.GetResource(), a.GetNamespace())
		once.Do(func() { close(attached) })
		return true, w, err
	})
	created := make(chan string, 1)
	dyn.PrependReactor("create", "jobs", func(a clienttesting.Action) (bool, runtime.Object, error) {
		created <- a.(clienttesting.CreateAction).GetObject().(*unstructured.Unstructured).GetName()
		return false, nil, nil
	})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		runQueue(s, ctx)
	}()
	defer func() {
		cancel()
		<-stopped
	}()
	select {
	case <-attached:
	case <-ctx.Done():
		t.Fatal("no job watch")
	}
	select {
	case <-kv.readFailed:
	case <-ctx.Done():
		t.Fatal("startup never tried to recover the accepted job")
	}
	kv.mu.Lock()
	kv.getErr = nil
	kv.mu.Unlock()
	if err := deleteJob(ctx, s.State.k8s, "hanzo", first, ""); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-created:
		if got != cloud.RunnerName(ev.Provider, ev.Repo, ev.ID, 0) {
			t.Fatalf("unexpected runner %q", got)
		}
	case <-ctx.Done():
		t.Fatal("deletion did not release the waiting job")
	}
}

// Startup sees an unreadable snapshot. KV then recovers, but the first
// capacity read fails too. No capacity watch event or redelivery follows.
func TestQueueRetriesOnlyUntilDeferredJobDispatched(t *testing.T) {
	s := oneSlotCluster(t)
	kv := newValuedMem()
	s.Coord = queueReplicas(t, kv, 1)("cloud-0")
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	ev := cloud.JobEvent{Org: "hanzo", Provider: "factory", Repo: "hanzoai/ci", ID: 201, Labels: []string{"linux-amd64"}}
	if err := s.Coord.Lead(queueLease).Do(ctx, func(ctx context.Context) {
		if err := s.State.pending.enqueue(s, ctx, ev); err != nil {
			t.Fatal(err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	s.State.pending = forgeQueue{}
	kv.getErr = coord.ErrUnavailable
	dyn := s.State.k8s.dyn.(*dynamicfake.FakeDynamicClient)
	failed := false
	dyn.PrependReactor("list", "nodes", func(a clienttesting.Action) (bool, runtime.Object, error) {
		// Scope the failure injection to core/v1 nodes rather than metrics.k8s.io/v1beta1 nodes.
		if a.GetResource().Group != "" {
			return false, nil, nil
		}
		if !failed {
			failed = true
			return true, nil, coord.ErrUnavailable
		}
		return false, nil, nil
	})
	created := make(chan string, 2)
	dyn.PrependReactor("create", "jobs", func(a clienttesting.Action) (bool, runtime.Object, error) {
		created <- a.(clienttesting.CreateAction).GetObject().(*unstructured.Unstructured).GetName()
		return false, nil, nil
	})
	s.State.queueWake = make(chan struct{})
	delays := make(chan time.Duration, 4)
	fire := make(chan time.Time, 1)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		runPendingQueue(s, ctx, func(delay time.Duration) <-chan time.Time {
			delays <- delay
			return fire
		})
	}()
	defer func() { cancel(); <-stopped }()
	wake := func() {
		t.Helper()
		select {
		case s.State.queueWake <- struct{}{}:
		case <-ctx.Done():
			t.Fatal("queue did not accept wake")
		}
	}
	wake()
	for _, want := range []time.Duration{5 * time.Second, 10 * time.Second} {
		select {
		case got := <-delays:
			if got != want {
				t.Fatalf("retry in %s, want %s", got, want)
			}
		case <-ctx.Done():
			t.Fatal("accepted work stranded without a retry")
		}
		kv.mu.Lock()
		kv.getErr = nil
		kv.mu.Unlock()
		fire <- time.Now()
	}
	select {
	case got := <-created:
		if got != cloud.RunnerName(ev.Provider, ev.Repo, ev.ID, 0) {
			t.Fatalf("unexpected runner %s", got)
		}
	case <-ctx.Done():
		t.Fatal("no runner after capacity recovered")
	}
	// Synchronize with the end of the dispatch, then an idle capacity
	// notification. Neither should schedule another retry.
	wake()
	before := len(dyn.Actions())
	wake()
	if !failed || s.State.pending.len() != 0 || len(created) != 0 || len(delays) != 0 || len(dyn.Actions()) != before {
		t.Fatal("idle queue scheduled a retry, reread capacity or created extra runners")
	}
}

func TestQueueExpiresBeforeCapacityRead(t *testing.T) {
	s := oneSlotCluster(t)
	ctx := context.Background()
	ev := cloud.JobEvent{Org: "hanzo", Provider: "factory", Repo: "hanzoai/ci", ID: 202, Labels: []string{"linux-amd64"}}
	q := &s.State.pending
	if err := q.enqueueAt(s, ctx, ev, time.Now().Add(-pendingForgeTTL-time.Second)); err != nil {
		t.Fatal(err)
	}
	if ready, err := q.readyToDrain(s, ctx); err != nil || ready || q.len() != 0 {
		t.Fatalf("expired entry still drives retries: ready=%t, err=%v", ready, err)
	}
}

func TestQueueNamespaceWaitsForSettingsRecovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	wake := make(chan struct{}, 1)
	coord.Wake(wake)
	calls := 0
	ns, err := queueNamespace(ctx, wake, func() (string, error) {
		calls++
		if calls == 1 {
			return "", coord.ErrUnavailable
		}
		return "ci", nil
	})
	if err != nil || ns != "ci" || calls != 2 {
		t.Fatalf("namespace %q after %d reads: %v", ns, calls, err)
	}
	_, err = queueNamespace(ctx, wake, func() (string, error) { return "", errRunnerLocalMode })
	if err != errRunnerLocalMode {
		t.Fatalf("local mode should stay stopped: %v", err)
	}
	cancel()
	_, err = queueNamespace(ctx, wake, func() (string, error) { return "", coord.ErrUnavailable })
	if err != context.Canceled {
		t.Fatalf("retry outlived the lease: %v", err)
	}
}

func TestTerminalRunnerSecretTransitions(t *testing.T) {
	makeRunnerJob := func(name, secret string, conds []any) *unstructured.Unstructured {
		obj := map[string]any{
			"apiVersion": "batch/v1",
			"kind":       "Job",
			"metadata": map[string]any{
				"name":      name,
				"namespace": "hanzo-ci",
				"labels": map[string]any{
					"hanzo.ai/managed-by": "platform",
					"hanzo.ai/runner":     "factory",
				},
			},
			"spec": map[string]any{
				"template": map[string]any{
					"spec": map[string]any{
						"volumes": []any{
							map[string]any{
								"name":   "iam-credential",
								"secret": map[string]any{"secretName": secret},
							},
						},
					},
				},
			},
		}
		if conds != nil {
			obj["status"] = map[string]any{"conditions": conds}
		}
		return &unstructured.Unstructured{Object: obj}
	}

	active := makeRunnerJob("ci-worker-cloud-1", "ci-worker-cloud-1-abc", nil)
	complete := makeRunnerJob("ci-worker-cloud-1", "ci-worker-cloud-1-abc", []any{
		map[string]any{"type": "Complete", "status": "True"},
	})
	failed := makeRunnerJob("ci-worker-cloud-1", "ci-worker-cloud-1-abc", []any{
		map[string]any{"type": "Failed", "status": "True", "reason": "DeadlineExceeded"},
	})
	foreign := complete.DeepCopy()
	foreign.SetLabels(map[string]string{"app": "other"})

	if _, ok := terminalRunnerSecret(nil, active); ok {
		t.Fatal("active job add must not delete secret")
	}
	if _, ok := terminalRunnerSecret(active, active); ok {
		t.Fatal("active job update must not delete secret")
	}
	if _, ok := terminalRunnerSecret(complete, complete); ok {
		t.Fatal("already-finished job re-update must not re-trigger secret delete")
	}
	if _, ok := terminalRunnerSecret(nil, foreign); ok {
		t.Fatal("non-platform job must never trigger secret delete")
	}

	for name, pair := range map[string][2]*unstructured.Unstructured{
		"active to complete":       {active, complete},
		"active to failed/timeout": {active, failed},
		"startup already complete": {nil, complete},
		"startup already failed":   {nil, failed},
		"job deleted while active": {active, nil},
		"job deleted after finish": {complete, nil},
	} {
		got, ok := terminalRunnerSecret(pair[0], pair[1])
		if !ok || got.job != "ci-worker-cloud-1" || got.secret != "ci-worker-cloud-1-abc" {
			t.Errorf("%s: got (%+v, %v), want (ci-worker-cloud-1/ci-worker-cloud-1-abc, true)", name, got, ok)
		}
	}
}

// Even when RBAC forbids secrets/patch (so ownerReferences cannot be bound at
// launch), the queue leader's Job informer deletes every runner's registration
// Secret when the Job completes, fails/times out, is deleted, or is already
// finished at startup — while leaving active runners' Secrets untouched.
func TestQueueDeletesRunnerSecretOnJobCompletionFailureAndDeletion(t *testing.T) {
	s := jobService(t)
	s.Coord = queueReplicas(t, newValuedMem(), 1)("cloud-0")
	s.State.queueWake = make(chan struct{}, 8)
	// New launches must NEVER create K8s Secrets (zero-broker direct Native Hanzo IAM),
	// and secrets/patch is forbidden.
	forbid(s, "create", "secrets")
	forbid(s, "patch", "secrets")

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	jobs := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo")
	secrets := s.State.k8s.dyn.Resource(secretsGVR).Namespace("hanzo")
	fake := s.State.k8s.dyn.(*dynamicfake.FakeDynamicClient)

	// launchOne verifies a fresh direct-IAM launch creates zero Secrets, then
	// attaches a legacy iam-credential volume + Secret via Tracker to prove
	// runSecretCleanupLoop still sweeps leftover pre-upgrade Secrets cleanly.
	launchOne := func(id int64) (string, string) {
		t.Helper()
		name, err := launchLocal(s, ctx, cloud.JobEvent{
			Org: "hanzo", Provider: "factory", Repo: "hanzo-inc/cloud",
			ID: id, Labels: []string{"linux-amd64"},
		})
		if err != nil {
			t.Fatalf("launch %d: %v", id, err)
		}
		sec := name + "-legacy-reg"
		if err := fake.Tracker().Create(secretsGVR, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "Secret",
			"metadata": map[string]any{"name": sec, "namespace": "hanzo"},
			"type":     "Opaque",
		}}, "hanzo"); err != nil {
			t.Fatalf("seed legacy secret %s: %v", sec, err)
		}
		j, err := jobs.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get job %s: %v", name, err)
		}
		if err := unstructured.SetNestedSlice(j.Object, []any{map[string]any{
			"name":   "iam-credential",
			"secret": map[string]any{"secretName": sec},
		}}, "spec", "template", "spec", "volumes"); err != nil {
			t.Fatalf("attach legacy volume %s: %v", name, err)
		}
		if _, err := jobs.Update(ctx, j, metav1.UpdateOptions{}); err != nil {
			t.Fatalf("update job %s: %v", name, err)
		}
		return name, sec
	}

	// Pre-existing finished Job before leader starts (e.g. across pod restart).
	preFinishedJob, preFinishedSecret := launchOne(900)
	markStatus := func(name, condType, reason string) {
		t.Helper()
		j, err := jobs.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get job %s: %v", name, err)
		}
		cond := map[string]any{"type": condType, "status": "True"}
		if reason != "" {
			cond["reason"] = reason
		}
		if err := unstructured.SetNestedSlice(j.Object, []any{cond}, "status", "conditions"); err != nil {
			t.Fatal(err)
		}
		if _, err := jobs.Update(ctx, j, metav1.UpdateOptions{}); err != nil {
			t.Fatalf("update job %s: %v", name, err)
		}
	}
	markStatus(preFinishedJob, "Complete", "")

	// Three live Jobs: one stays running, one completes, one times out/fails, plus one deleted directly.
	runningJob, runningSecret := launchOne(901)
	completeJob, completeSecret := launchOne(902)
	failedJob, failedSecret := launchOne(903)
	deletedJob, deletedSecret := launchOne(904)
	_ = runningJob

	dyn := s.State.k8s.dyn.(*dynamicfake.FakeDynamicClient)
	attached := make(chan struct{})
	var once sync.Once
	dyn.PrependWatchReactor("jobs", func(a clienttesting.Action) (bool, watch.Interface, error) {
		w, err := dyn.Tracker().Watch(a.GetResource(), a.GetNamespace())
		once.Do(func() { close(attached) })
		return true, w, err
	})

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		runQueue(s, ctx)
	}()
	defer func() {
		cancel()
		<-stopped
	}()

	select {
	case <-attached:
	case <-ctx.Done():
		t.Fatal("job watch never attached")
	}

	markStatus(completeJob, "Complete", "")
	markStatus(failedJob, "Failed", "DeadlineExceeded")
	if err := deleteJob(ctx, s.State.k8s, "hanzo", deletedJob, ""); err != nil {
		t.Fatalf("delete job %s: %v", deletedJob, err)
	}

	waitGone := func(sec string) {
		t.Helper()
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := secrets.Get(ctx, sec, metav1.GetOptions{}); apierrors.IsNotFound(err) {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("registration secret %q was not deleted after terminal Job transition", sec)
	}

	waitGone(preFinishedSecret)
	waitGone(completeSecret)
	waitGone(failedSecret)
	waitGone(deletedSecret)

	// The still-running runner's Secret must remain untouched.
	if _, err := secrets.Get(ctx, runningSecret, metav1.GetOptions{}); err != nil {
		t.Fatalf("active runner secret %q was unexpectedly removed: %v", runningSecret, err)
	}
}
