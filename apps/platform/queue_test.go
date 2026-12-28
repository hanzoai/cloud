package platform

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/k8s"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/coord"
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
		if got != cloud.RunnerName(ev.Provider, "ci", ev.ID, 0) {
			t.Fatalf("unexpected runner %q", got)
		}
	case <-ctx.Done():
		t.Fatal("deletion did not release the waiting job")
	}
}
