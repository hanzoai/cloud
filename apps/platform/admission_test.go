package platform

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/coord/coordtest"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

// slowJobs makes every Job create take a while, as an API server under load
// does, so launches that read the cluster at once all read it before any of
// their Jobs exists.
type slowJobs struct{ dynamic.Interface }

func (d slowJobs) Resource(r schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	if r != jobsGVR {
		return d.Interface.Resource(r)
	}
	return slowJobsIn{d.Interface.Resource(r)}
}

type slowJobsIn struct {
	dynamic.NamespaceableResourceInterface
}

func (d slowJobsIn) Namespace(ns string) dynamic.ResourceInterface {
	return slowJob{d.NamespaceableResourceInterface.Namespace(ns)}
}

type slowJob struct{ dynamic.ResourceInterface }

func (d slowJob) Create(ctx context.Context, obj *unstructured.Unstructured, opts metav1.CreateOptions, sub ...string) (*unstructured.Unstructured, error) {
	time.Sleep(100 * time.Millisecond)
	return d.ResourceInterface.Create(ctx, obj, opts, sub...)
}

// Launches are admitted one at a time: each reads the cluster, places its
// runner and makes its Job before the next reads. evo holds three 24Gi
// microVMs; four deliveries at once used to read it empty and pin all four.
func TestLaunchesAreAdmittedOneAtATime(t *testing.T) {
	s := liveService(t)
	s.State.k8s.dyn = slowJobs{s.State.k8s.dyn}
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = launch(s, context.Background(), cloud.JobEvent{Provider: "github", Org: []string{"hanzo", "acme"}[i%2],
				Repo: "hanzoai/gui", ID: int64(500 + i), Token: "jit", Labels: []string{"linux-amd64"}})
		}()
	}
	wg.Wait()
	jobs, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	onEvo, refused := 0, 0
	for i := range jobs.Items {
		if readRunner(&jobs.Items[i]).node == "evo" {
			onEvo++
		}
	}
	for _, err := range errs {
		if errors.Is(err, errTooManyRunners) && strings.Contains(err.Error(), "evo: no room for memory limits") {
			refused++
		}
	}
	if onEvo != 3 || refused != 1 {
		t.Fatalf("four launches at once: %d runners on evo, %d refused for its room (%v); want three and one", onEvo, refused, errs)
	}
}

// Of a deployment's replicas, only the one holding the queue's lease admits a
// runner; another's launch is refused as capacity, so the job stays queued for
// the queue loop, which runs on the holder. Two replicas admitting at once each
// read the cluster before the other's Job existed.
func TestOnlyTheQueueLeaseHolderAdmits(t *testing.T) {
	one := liveService(t)
	pods := coordtest.Replicas(t, 2)
	two := &cloud.Service[state]{Log: one.Log, Brand: one.Brand, State: state{k8s: one.State.k8s, store: one.State.store}}
	one.Coord, two.Coord = pods("cloud-0"), pods("cloud-1")
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, s := range []*cloud.Service[state]{one, two} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = launch(s, context.Background(), cloud.JobEvent{Provider: "github", Org: "hanzo",
				Repo: "hanzoai/gui", ID: int64(600 + i), Token: "jit", Labels: []string{"linux-amd64"}})
		}()
	}
	wg.Wait()
	admitted, deferred := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			admitted++
		case errors.Is(err, errTooManyRunners) && strings.Contains(err.Error(), "the replica that holds "+queueLease):
			deferred++
		}
	}
	if admitted != 1 || deferred != 1 {
		t.Fatalf("two replicas' launches: %v; want one admitted and one deferred to the lease's holder", errs)
	}
}

// Every microVM on a node boots at its limit, a build's as much as a runner's:
// two builds (4Gi asked, 16Gi limit) and two 24Gi runners are 80Gi, past evo's
// 78.4Gi of room for microVMs.
func TestBuildMicroVMsHoldTheirLimits(t *testing.T) {
	build := func(name string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "Pod",
			"metadata": map[string]any{"name": name, "namespace": "hanzo-build"},
			"spec": map[string]any{
				"nodeName": "evo", "runtimeClassName": microVMRuntime,
				"overhead": map[string]any{"cpu": "1", "memory": "32Mi"},
				"containers": []any{map[string]any{"name": "buildkitd", "resources": map[string]any{
					"requests": map[string]any{"cpu": "2", "memory": "4Gi"},
					"limits":   map[string]any{"cpu": "8", "memory": "16Gi"},
				}}},
			},
			"status": map[string]any{"phase": "Running"},
		}}
	}
	t.Setenv(runnerRuntimeEnv, "")
	s := clusterService(t, nil, append(lanNodes(), liveQuota(), liveLimits(), kataClass(), build("b1"), build("b2"))...)
	ctx := context.Background()
	ev := cloud.JobEvent{Provider: "github", Org: "hanzo", Repo: "hanzoai/gui", Token: "jit", Labels: []string{"linux-amd64"}, ID: 1}
	if _, err := launch(s, ctx, ev); err != nil {
		t.Fatalf("a runner beside two builds: %v", err)
	}
	ev.ID, ev.Org = 2, "acme"
	if _, err := launch(s, ctx, ev); !errors.Is(err, errTooManyRunners) || !strings.Contains(err.Error(), "evo: no room for memory limits") {
		t.Fatalf("a second runner beside two builds on evo: %v, want evo's refusal for limits", err)
	}
}

// One org holds at most half of the memory the nodes have for microVMs. An org
// whose history has one heavy peak asks 56Gi limits; two such runners would
// take evo whole and most of dgx, leaving every other org one runner.
func TestAnOrgHoldsHalfTheMicroVMRoom(t *testing.T) {
	s := liveService(t)
	ctx := context.Background()
	for _, c := range []struct{ arch, label string }{{"amd64", "linux-amd64"}, {"arm64", "linux-arm64"}} {
		work := workload("github", "hog/big", []string{c.label})
		for i := range 20 {
			mem := int64(gi)
			if i == 0 {
				mem = 50 * gi
			}
			if err := s.State.store.recordRun(ctx, record{org: "hog", workload: work, arch: c.arch, pod: fmt.Sprint(work, i),
				cpu: 1000, cpuPeak: 2000, mem: mem, samples: 40}, time.Unix(int64(1000+i), 0)); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Past half of the quota's 224Gi of limits, and of the nodes' 172Gi.
	v, err := s.State.k8s.readCluster(ctx, "hanzo")
	if err != nil {
		t.Fatal(err)
	}
	held := charge{pods: 1, req: amount{1000, gi, 0}, lim: amount{1000, 56 * gi, 0}}
	if r := v.share("hog", "github", runnerPriorityClass, held, runnerPolicy(ctx)); r != "" {
		t.Fatalf("one 56Gi runner: %s", r)
	}
	v.runners = append(v.runners, runner{org: "hog", provider: "github", priority: runnerPriorityClass, shape: shape{lim: amount{0, 56 * gi, 0}}})
	v.quotas = nil
	if r := v.share("hog", "github", runnerPriorityClass, held, runnerPolicy(ctx)); !strings.Contains(r, "org hog would hold more than half of the") {
		t.Fatalf("a second 56Gi runner of one org: %q, want the microVM half's refusal", r)
	}
	ev := cloud.JobEvent{Provider: "github", Org: "hog", Repo: "hog/big", Token: "jit", Labels: []string{"linux-amd64"}, ID: 1}
	if _, err := launch(s, ctx, ev); err != nil {
		t.Fatalf("hog's first runner: %v", err)
	}
	ev.ID, ev.Labels = 2, []string{"linux-arm64"}
	if _, err := launch(s, ctx, ev); !errors.Is(err, errTooManyRunners) || !strings.Contains(err.Error(), "org hog would hold more than half") {
		t.Fatalf("hog's second 56Gi runner: %v, want its share's refusal", err)
	}
	for i := range 2 {
		if _, err := launch(s, ctx, cloud.JobEvent{Provider: "github", Org: "acme", Repo: "acme/web", Token: "jit", Labels: []string{"linux-arm64"}, ID: int64(10 + i)}); err != nil {
			t.Fatalf("acme's arm64 runner %d of 2 beside hog's: %v", i+1, err)
		}
	}
}

// A deploy runner is the platform's, not its org's: admin's CI runners holding
// admin's half do not hold its deploy back.
func TestADeployRunnerHoldsNoOrgsShare(t *testing.T) {
	s := liveService(t)
	ctx := context.Background()
	for i := range 3 {
		if _, err := launch(s, ctx, cloud.JobEvent{Provider: "github", Org: "admin", Repo: "hanzoai/ci", Token: "jit", Labels: []string{"linux-arm64"}, ID: int64(100 + i)}); err != nil {
			t.Fatalf("admin CI runner %d of 3: %v", i+1, err)
		}
	}
	ev := cloud.JobEvent{Provider: "github", Org: "admin", Repo: "hanzoai/ci", Token: "jit", Labels: []string{"linux-amd64"}, ID: 199}
	if _, err := launch(s, ctx, ev); !errors.Is(err, errTooManyRunners) || !strings.Contains(err.Error(), "org admin would hold more than half") {
		t.Fatalf("admin's fourth CI runner: %v, want its share's refusal", err)
	}
	if _, err := launch(s, ctx, cloud.JobEvent{Provider: "github", Org: "admin", Repo: "hanzoai/site", Token: "jit", Labels: []string{"deploy-linux-amd64"}, ID: 200}); err != nil {
		t.Fatalf("admin's deploy runner with evo and the quota holding room for it: %v", err)
	}
}

// A spent runner's Job is deleted only if it is still the one read finished: a
// Job made under its name since is a fresh runner, mid-run.
func TestReclaimDeletesOnlyTheJobItRead(t *testing.T) {
	k := fakeK8sRaw(&unstructured.Unstructured{Object: map[string]any{"apiVersion": "batch/v1", "kind": "Job",
		"metadata": map[string]any{"name": "runner-factory-x-1", "namespace": "hanzo", "uid": "u2"}}})
	fake := k.dyn.(*dynamicfake.FakeDynamicClient)
	fake.PrependReactor("get", "jobs", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, &unstructured.Unstructured{Object: map[string]any{"apiVersion": "batch/v1", "kind": "Job",
			"metadata": map[string]any{"name": "runner-factory-x-1", "namespace": "hanzo", "uid": "u1"},
			"status":   map[string]any{"succeeded": int64(1)}}}, nil
	})
	var asked *metav1.Preconditions
	fake.PrependReactor("delete", "jobs", func(a clienttesting.Action) (bool, runtime.Object, error) {
		asked = a.(clienttesting.DeleteAction).GetDeleteOptions().Preconditions
		return false, nil, nil
	})
	if _, err := k.reclaimSpentRunner(context.Background(), "hanzo", "runner-factory-x-1"); err != nil {
		t.Fatal(err)
	}
	if asked == nil || asked.UID == nil || *asked.UID != "u1" {
		t.Fatalf("reclaim deleted with preconditions %+v; want the uid it read (u1)", asked)
	}
}
