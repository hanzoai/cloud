package platform

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/coord"
	"hanzo.ai/cloud/sdk/coord/coordtest"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

// valuedMem wraps a coord.Backend with an in-memory coord.Valued KV so tests
// can exercise persisted forgeQueue snapshots across leader handovers/restarts.
type valuedMem struct {
	coord.Backend
	mu          sync.Mutex
	vals        map[string][]byte
	getErr      error
	setErr      error
	memberErr   error
	readFailed  chan struct{}
	membersRead chan struct{}
	memberRead  chan string
}

func newValuedMem() *valuedMem {
	return &valuedMem{Backend: coord.NewMemory().Backend(), vals: map[string][]byte{}}
}

func (m *valuedMem) Members(ctx context.Context, set string, ttl time.Duration) ([]coord.Record, error) {
	if strings.HasSuffix(set, cloud.ForgeJobDoneMarks) {
		coord.Wake(m.membersRead)
	}
	return m.Backend.Members(ctx, set, ttl)
}

func (m *valuedMem) Member(ctx context.Context, set, id string, ttl time.Duration) (*coord.Record, error) {
	if m.memberErr != nil {
		return nil, m.memberErr
	}
	select {
	case m.memberRead <- id:
	default:
	}
	return m.Backend.(interface {
		Member(context.Context, string, string, time.Duration) (*coord.Record, error)
	}).Member(ctx, set, id, ttl)
}

func (m *valuedMem) Get(_ context.Context, key string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.getErr != nil {
		coord.Wake(m.readFailed)
		return nil, false, m.getErr
	}
	v, ok := m.vals[key]
	if !ok {
		return nil, false, nil
	}
	cp := make([]byte, len(v))
	copy(cp, v)
	return cp, true, nil
}

func (m *valuedMem) Set(_ context.Context, key string, val []byte, _ time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.setErr != nil {
		return m.setErr
	}
	cp := make([]byte, len(val))
	copy(cp, val)
	m.vals[key] = cp
	return nil
}

func (m *valuedMem) Renew(ctx context.Context, key string, val []byte, ttl time.Duration) (bool, error) {
	if err := m.Set(ctx, key, val, ttl); err != nil {
		return false, err
	}
	return true, nil
}

func (m *valuedMem) Release(_ context.Context, key string, _ []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.vals, key)
	return nil
}

func (m *valuedMem) Ping(context.Context) error { return nil }

func queueReplicas(t *testing.T, kv coord.Backend, n int) func(string) *coord.Coord {
	t.Helper()
	leases := coord.NewLeases()
	return func(id string) *coord.Coord {
		c := coord.OnBackend(kv, coord.Config{
			Deployment: "test-queue", Self: coord.Member{ID: id}, Instance: id,
			Declared: n, Secret: coordtest.Secret,
		})
		c.SetStore(leases)
		t.Cleanup(func() { c.Close(context.Background()) })
		return c
	}
}

// oneSlotCluster builds a cluster whose single amd64 node has room for exactly
// one standard job. A one-pod quota makes this independent of VM size.
func oneSlotCluster(t *testing.T) *cloud.Service[state] {
	t.Helper()
	t.Setenv(runnerRuntimeEnv, "")
	n := testNode("amd-one", "amd64", "8", "32Gi", nil)
	rc := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "node.k8s.io/v1", "kind": "RuntimeClass",
		"metadata": map[string]any{"name": microVMRuntime},
		"handler":  runtimeHandlerFor(microVMRuntime),
		"overhead": map[string]any{"podFixed": map[string]any{"cpu": "100m", "memory": "6Gi"}},
	}}
	return clusterService(t, nil, n, rc, runnerQuota(map[string]any{"pods": "1"}))
}

// 1. A Factory job deferred for cluster capacity is recorded in the pending
// queue and automatically launched on the next drain() once room frees.
func TestForgePendingQueueDrainsWhenCapacityFrees(t *testing.T) {
	s := oneSlotCluster(t)
	ctx := context.Background()

	ev1 := cloud.JobEvent{Org: "hanzo", Provider: "forge", Repo: "hanzoai/cloud", ID: 101, Labels: []string{"linux-amd64"}}
	ev2 := cloud.JobEvent{Org: "hanzo", Provider: "forge", Repo: "hanzoai/cloud", ID: 102, Labels: []string{"linux-amd64"}}

	job1, err := launch(s, ctx, ev1)
	if err != nil {
		t.Fatalf("first launch: %v", err)
	}
	if _, err := launch(s, ctx, ev2); !errors.Is(err, cloud.ErrRunnerCapacity) {
		t.Fatalf("second launch on full cluster: got %v, want ErrRunnerCapacity", err)
	}
	if got := s.State.pending.len(); got != 1 {
		t.Fatalf("pending len = %d, want 1", got)
	}

	// While full, drain launches nothing and keeps ev2 pending.
	drain(s, ctx)
	if got := s.State.pending.len(); got != 1 {
		t.Fatalf("pending len while full = %d, want 1", got)
	}

	// Free the slot by deleting job1, then run drain(): ev2 must launch.
	if err := deleteJob(ctx, s.State.k8s, "hanzo", job1, ""); err != nil {
		t.Fatalf("delete job1: %v", err)
	}
	s.State.queueWake = make(chan struct{}, 1)
	evictPendingForgeJob(s, ctx, ev1)
	select {
	case <-s.State.queueWake:
	default:
		t.Fatal("completion with pending work did not wake the queue")
	}
	drain(s, ctx)
	if got := s.State.pending.len(); got != 0 {
		t.Fatalf("pending len after drain = %d, want 0", got)
	}
	wantName := cloud.RunnerName("forge", "hanzoai/cloud", 102, 0)
	if _, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Get(ctx, wantName, metav1.GetOptions{}); err != nil {
		t.Fatalf("expected deferred Factory job %s to be launched by drain: %v", wantName, err)
	}
}

// 2. An in_progress or completed transition evicts a pending Factory job so
// drain() never launches a runner for a claimed or cancelled job (both locally
// and across replicas via Coord's ForgeJobDoneMarks / eviction RPC).
func TestForgePendingQueueEvictedOnInProgressAndCompleted(t *testing.T) {
	t.Run("local eviction", func(t *testing.T) {
		s := oneSlotCluster(t)
		ctx := context.Background()

		ev1 := cloud.JobEvent{Org: "hanzo", Provider: "forge", Repo: "hanzoai/cloud", ID: 201, Labels: []string{"linux-amd64"}}
		ev2 := cloud.JobEvent{Org: "hanzo", Provider: "forge", Repo: "hanzoai/cloud", ID: 202, Labels: []string{"linux-amd64"}}
		job1, err := launch(s, ctx, ev1)
		if err != nil {
			t.Fatalf("first launch: %v", err)
		}
		if _, err := launch(s, ctx, ev2); !errors.Is(err, cloud.ErrRunnerCapacity) {
			t.Fatalf("second launch: got %v, want ErrRunnerCapacity", err)
		}

		// Job 202 transitions to completed/in_progress before capacity frees.
		evictPendingForgeJob(s, ctx, cloud.JobEvent{Provider: "forge", Repo: "hanzoai/cloud", ID: 202})
		if got := s.State.pending.len(); got != 0 {
			t.Fatalf("pending len after eviction = %d, want 0", got)
		}
		if err := deleteJob(ctx, s.State.k8s, "hanzo", job1, ""); err != nil {
			t.Fatal(err)
		}
		drain(s, ctx)
		jobs, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").List(ctx, metav1.ListOptions{})
		if err != nil || len(jobs.Items) != 0 {
			t.Fatalf("evicted job must not be launched on drain; jobs=%d err=%v", len(jobs.Items), err)
		}
	})

	t.Run("cross-replica Coord mark evicts before drain", func(t *testing.T) {
		pods := queueReplicas(t, newValuedMem(), 2)
		leader := oneSlotCluster(t)
		leader.Coord = pods("cloud-0")
		peer := oneSlotCluster(t)
		peer.Coord = pods("cloud-1")

		ctx := context.Background()
		ev1 := cloud.JobEvent{Org: "hanzo", Provider: "forge", Repo: "hanzoai/cloud", ID: 211, Labels: []string{"linux-amd64"}}
		ev2 := cloud.JobEvent{Org: "hanzo", Provider: "forge", Repo: "hanzoai/cloud", ID: 212, Labels: []string{"linux-amd64"}}

		// Acquire lease on leader via launch.
		job1, err := launchLocal(leader, ctx, ev1)
		if err != nil {
			t.Fatalf("leader launch1: %v", err)
		}
		if _, err := launchLocal(leader, ctx, ev2); !errors.Is(err, cloud.ErrRunnerCapacity) {
			t.Fatalf("leader launch2: got %v, want ErrRunnerCapacity", err)
		}
		if leader.State.pending.len() != 1 {
			t.Fatalf("leader pending = %d, want 1", leader.State.pending.len())
		}

		// Peer (e.g. separate provider process or non-leader replica) marks job
		// done in Coord's shared ForgeJobDoneMarks set.
		peer.Coord.Mark(ctx, cloud.ForgeJobDoneMarks, forgeDoneKey("hanzoai/cloud", 212), pendingForgeTTL)

		if err := deleteJob(ctx, leader.State.k8s, "hanzo", job1, ""); err != nil {
			t.Fatal(err)
		}
		drain(leader, ctx)
		jobs, err := leader.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").List(ctx, metav1.ListOptions{})
		if err != nil || len(jobs.Items) != 0 {
			t.Fatalf("cross-replica evicted job must not launch; jobs=%d err=%v", len(jobs.Items), err)
		}
	})
}

// 3. errElsewhere, errNoNode, errOutgrown, and cloud.ErrRunnerRefused are NOT
// enqueued into the pending Factory queue.
func TestForgePendingQueueIgnoresNonRetryableAndElsewhere(t *testing.T) {
	ctx := context.Background()

	t.Run("ErrRunnerRefused not enqueued", func(t *testing.T) {
		s := oneSlotCluster(t)
		ev := cloud.JobEvent{Org: "hanzo", Provider: "forge", Repo: "unpaired-owner/repo", ID: 301, Labels: []string{"linux-amd64"}}
		if _, err := launchLocal(s, ctx, ev); !errors.Is(err, cloud.ErrRunnerRefused) {
			t.Fatalf("got %v, want ErrRunnerRefused", err)
		}
		if s.State.pending.len() != 0 {
			t.Fatalf("ErrRunnerRefused was enqueued (len=%d)", s.State.pending.len())
		}
	})

	t.Run("errNoNode not enqueued", func(t *testing.T) {
		s := oneSlotCluster(t) // amd64 only
		ev := cloud.JobEvent{Org: "hanzo", Provider: "forge", Repo: "hanzoai/cloud", ID: 302, Labels: []string{"linux-arm64"}}
		if _, err := launchLocal(s, ctx, ev); !errors.Is(err, errNoNode) || errors.Is(err, cloud.ErrRunnerCapacity) {
			t.Fatalf("got %v, want errNoNode without queue acknowledgement", err)
		}
		if s.State.pending.len() != 0 {
			t.Fatalf("errNoNode was enqueued (len=%d)", s.State.pending.len())
		}
	})

	t.Run("errOutgrown not enqueued", func(t *testing.T) {
		s := oneSlotCluster(t)
		work := workload("forge", "hanzoai/cloud", []string{"heavy-linux-amd64"})
		if err := s.State.store.recordRun(ctx, record{
			org: "hanzo", workload: work, arch: "amd64", pod: "p0",
			cpu: 1000, cpuPeak: 2000, mem: 30 * gi, samples: 10,
		}, recent(0)); err != nil {
			t.Fatal(err)
		}
		ev := cloud.JobEvent{Org: "hanzo", Provider: "forge", Repo: "hanzoai/cloud", ID: 303, Labels: []string{"heavy-linux-amd64"}}
		if _, err := launchLocal(s, ctx, ev); !errors.Is(err, errOutgrown) || errors.Is(err, cloud.ErrRunnerCapacity) {
			t.Fatalf("got %v, want errOutgrown without queue acknowledgement", err)
		}
		if s.State.pending.len() != 0 {
			t.Fatalf("errOutgrown was enqueued (len=%d)", s.State.pending.len())
		}
	})

	t.Run("errElsewhere not enqueued", func(t *testing.T) {
		pods := coordtest.Replicas(t, 2)
		leader := oneSlotCluster(t)
		leader.Coord = pods("cloud-0")
		follower := oneSlotCluster(t)
		follower.Coord = pods("cloud-1")

		// Leader claims queueLease.
		if err := leader.Coord.Lead(queueLease).Do(ctx, func(context.Context) {}); err != nil {
			t.Fatalf("leader claim: %v", err)
		}
		ev := cloud.JobEvent{Org: "hanzo", Provider: "forge", Repo: "hanzoai/cloud", ID: 304, Labels: []string{"linux-amd64"}}
		if _, err := launchLocal(follower, ctx, ev); !errors.Is(err, errElsewhere) || errors.Is(err, cloud.ErrRunnerCapacity) {
			t.Fatalf("got %v, want errElsewhere without queue acknowledgement", err)
		}
		if follower.State.pending.len() != 0 {
			t.Fatalf("errElsewhere was enqueued on follower (len=%d)", follower.State.pending.len())
		}
	})
}

func TestForgeQueueRequiresStorageBeforeAcknowledgement(t *testing.T) {
	ctx := context.Background()
	kv := newValuedMem()
	s := oneSlotCluster(t)
	s.Coord = queueReplicas(t, kv, 1)("cloud-0")
	s.State.queueWake = make(chan struct{}, 1)
	ev := cloud.JobEvent{Org: "hanzo", Provider: "forge", Repo: "hanzoai/cloud", ID: 310, Labels: []string{"linux-amd64"}}
	if _, err := launchLocal(s, ctx, ev); err != nil {
		t.Fatal(err)
	}
	ev.ID++
	// A fresh process cannot overwrite an unread snapshot or acknowledge a failed write.
	s.State.pending = forgeQueue{}
	for _, op := range []string{"read", "write", "redelivery"} {
		kv.mu.Lock()
		if op == "read" {
			kv.getErr = coord.ErrUnavailable
		} else {
			kv.getErr, kv.setErr = nil, coord.ErrUnavailable
		}
		kv.mu.Unlock()
		_, err := launchLocal(s, ctx, ev)
		if !errors.Is(err, coord.ErrUnavailable) || errors.Is(err, cloud.ErrRunnerCapacity) {
			t.Fatalf("%s: unexpected acknowledgement: %v", op, err)
		}
		if _, remote := unmarshalLaunchReply(marshalLaunchReply("", err)); remote == nil || errors.Is(remote, cloud.ErrRunnerCapacity) {
			t.Fatalf("%s: forwarded failure became an acknowledgement: %v", op, remote)
		}
		if s.State.pending.len() != 0 || len(s.State.queueWake) != 0 {
			t.Fatalf("%s: failed admission retained work or woke the queue", op)
		}
	}
	kv.mu.Lock()
	kv.setErr = nil
	kv.mu.Unlock()
	if _, err := launchLocal(s, ctx, ev); !errors.Is(err, cloud.ErrRunnerCapacity) {
		t.Fatalf("recovered queue did not accept redelivery: %v", err)
	}
	var recovered forgeQueue
	if !recovered.ready(s, ctx) || recovered.len() != 1 {
		t.Fatal("accepted job missing from shared storage")
	}
}

// 4. Entries older than pendingForgeTTL (runnerDeadline = 3h) are pruned
// cleanly and never launched.
func TestForgePendingQueuePrunesExpiredEntries(t *testing.T) {
	s := oneSlotCluster(t)
	ctx := context.Background()
	now := time.Now()

	stale := cloud.JobEvent{Org: "hanzo", Provider: "forge", Repo: "hanzoai/cloud", ID: 401, Labels: []string{"linux-amd64"}}
	fresh := cloud.JobEvent{Org: "hanzo", Provider: "forge", Repo: "hanzoai/cloud", ID: 402, Labels: []string{"linux-amd64"}}

	s.State.pending.enqueueAt(s, ctx, stale, now.Add(-pendingForgeTTL-time.Minute))
	s.State.pending.enqueueAt(s, ctx, fresh, now.Add(-time.Minute))

	if entry, ok := s.State.pending.next(s, ctx, nil); !ok || entry.job.Event.ID != 402 {
		t.Fatalf("head after expiry = %+v, want only job 402", entry)
	}
	if s.State.pending.len() != 1 {
		t.Fatalf("pending len = %d, want 1", s.State.pending.len())
	}
}

// 5. A full queue refuses new work and preserves every accepted job.
func TestForgePendingQueueBoundedCap(t *testing.T) {
	s := oneSlotCluster(t)
	ctx := context.Background()
	base := time.Now().Add(-time.Hour)

	const total = pendingForgeMax + 44
	for i := range total {
		ev := cloud.JobEvent{
			Org:      "hanzo",
			Provider: "forge",
			Repo:     fmt.Sprintf("hanzoai/repo-%d", i),
			ID:       int64(i + 1),
			Labels:   []string{"linux-amd64"},
		}
		err := s.State.pending.enqueueAt(s, ctx, ev, base.Add(time.Duration(i)*time.Second))
		if (err == nil) != (i < pendingForgeMax) || errors.Is(err, cloud.ErrRunnerCapacity) {
			t.Fatalf("admitting job %d at cap %d: %v", ev.ID, pendingForgeMax, err)
		}
	}
	if got := s.State.pending.len(); got != pendingForgeMax {
		t.Fatalf("pending len = %d, want bounded cap %d", got, pendingForgeMax)
	}
	// Redelivery still succeeds at the cap without moving the head.
	first := cloud.JobEvent{Org: "hanzo", Provider: "forge", Repo: "hanzoai/repo-0", ID: 1, Labels: []string{"linux-amd64"}}
	if err := s.State.pending.enqueue(s, ctx, first); err != nil {
		t.Fatalf("duplicate at cap: %v", err)
	}
	for id := int64(1); id <= pendingForgeMax; id++ {
		entry, ok := s.State.pending.next(s, ctx, nil)
		if !ok || entry.job.Event.ID != id {
			t.Fatalf("next = %+v, want job %d", entry, id)
		}
		s.State.pending.remove(s, ctx, entry.key)
	}
	if s.State.pending.ready(s, ctx) {
		t.Fatal("index retained an empty pool")
	}
}

func TestForgePendingQueuePeerCannotOverwriteNewerJobs(t *testing.T) {
	pods := queueReplicas(t, newValuedMem(), 2)
	leader, peer := oneSlotCluster(t), oneSlotCluster(t)
	leader.Coord, peer.Coord = pods("cloud-0"), pods("cloud-1")
	first := cloud.JobEvent{Org: "hanzo", Provider: "forge", Repo: "hanzoai/cloud", ID: 501}
	next := first
	next.ID++
	if err := leader.Coord.Lead(queueLease).Do(context.Background(), func(ctx context.Context) {
		leader.State.pending.enqueue(leader, ctx, first)
		if !peer.State.pending.ready(peer, ctx) || peer.State.pending.len() != 1 {
			t.Fatal("peer did not load the first job")
		}
		leader.State.pending.enqueue(leader, ctx, next)
		// Simulate the local eviction before the peer forwards the completion.
		peer.State.pending.evict(peer, ctx, first.Repo, first.ID)
		var recovered forgeQueue
		if !recovered.ready(leader, ctx) || recovered.len() != 2 {
			t.Fatal("peer changed the leader's snapshot")
		}
		recovered.evict(leader, ctx, first.Repo, first.ID)
		if got, ok := recovered.next(leader, ctx, nil); !ok || got.job.Event.ID != next.ID {
			t.Fatalf("lost newer admission: %v", got)
		}
	}); err != nil {
		t.Fatal(err)
	}
}

// 6. Pending Factory jobs persist in Coord KV (Values) so a new replica or
// restarted leader recovers and launches them on drain().
func TestForgePendingQueuePersistsInCoordKV(t *testing.T) {
	t.Setenv(runnerRuntimeEnv, "")
	kv := newValuedMem()
	cfg := func(id string) coord.Config {
		return coord.Config{
			Deployment: "test-forge-queue",
			Self:       coord.Member{ID: id},
			Instance:   id + "-inst",
			Secret:     coordtest.Secret,
		}
	}
	c1 := coord.OnBackend(kv, cfg("cloud-0"))
	t.Cleanup(func() { c1.Close(context.Background()) })
	c2 := coord.OnBackend(kv, cfg("cloud-1"))
	t.Cleanup(func() { c2.Close(context.Background()) })

	objs := []runtime.Object{
		testNode("amd-one", "amd64", "8", "32Gi", nil),
		&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "node.k8s.io/v1", "kind": "RuntimeClass",
			"metadata": map[string]any{"name": microVMRuntime},
			"handler":  runtimeHandlerFor(microVMRuntime),
			"overhead": map[string]any{"podFixed": map[string]any{"cpu": "100m", "memory": "6Gi"}},
		}},
	}
	s1 := clusterService(t, nil, objs...)
	s1.Coord = c1
	s2 := clusterService(t, nil, objs...)
	s2.Coord = c2

	ctx := context.Background()
	ev := cloud.JobEvent{Org: "hanzo", Provider: "forge", Repo: "hanzoai/cloud", ID: 505, Labels: []string{"linux-amd64"}}
	if err := s1.State.pending.enqueue(s1, ctx, ev); err != nil {
		t.Fatal(err)
	}

	// Fresh replica s2 (empty in-memory queue) must recover ev from Coord KV and launch it.
	if s2.State.pending.len() != 0 {
		t.Fatalf("fresh replica started non-empty: %d", s2.State.pending.len())
	}
	drain(s2, ctx)
	wantName := cloud.RunnerName("forge", "hanzoai/cloud", 505, 0)
	if _, err := s2.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Get(ctx, wantName, metav1.GetOptions{}); err != nil {
		t.Fatalf("new replica did not recover and launch persisted Factory job %s: %v", wantName, err)
	}
	if s2.State.pending.len() != 0 {
		t.Fatalf("persisted job remained pending after launch: %d", s2.State.pending.len())
	}
}

func TestForgePendingQueueRejectsMissingSharedKV(t *testing.T) {
	s := oneSlotCluster(t)
	ctx := context.Background()
	s.Coord = coord.NewMemory().Pod("cloud-0") // shared marks but no Values
	t.Cleanup(func() { s.Coord.Close(ctx) })
	ev := cloud.JobEvent{Org: "hanzo", Provider: "forge", Repo: "hanzoai/cloud", ID: 510, Labels: []string{"linux-amd64"}}
	if _, err := launchLocal(s, ctx, ev); err != nil {
		t.Fatal(err)
	}
	ev.ID++
	_, err := launchLocal(s, ctx, ev)
	if !errors.Is(err, coord.ErrNoValues) || errors.Is(err, cloud.ErrRunnerCapacity) || s.State.pending.len() != 0 {
		t.Fatalf("shared deployment without durable storage acknowledged a job: %v", err)
	}
}

func TestForgePendingQueueDuplicatePreservesAgeAndWake(t *testing.T) {
	s := oneSlotCluster(t)
	ctx := context.Background()
	kv := newValuedMem()
	kv.membersRead = make(chan struct{}, 1)
	kv.memberRead = make(chan string, 2)
	s.Coord = queueReplicas(t, kv, 1)("cloud-0")
	if err := s.Coord.Lead(queueLease).Do(ctx, func(context.Context) {}); err != nil {
		t.Fatal(err)
	}
	s.State.queueWake = make(chan struct{}, 1)
	q := &s.State.pending
	ev := cloud.JobEvent{Org: "hanzo", Provider: "forge", Repo: "hanzoai/cloud", ID: 601, Labels: []string{"linux-amd64"}}
	first := time.Now().Add(-time.Minute)
	if err := q.enqueueAt(s, ctx, ev, first); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-kv.memberRead:
		if id != forgeDoneKey(ev.Repo, ev.ID) {
			t.Fatalf("checked completion of %q", id)
		}
	default:
		t.Fatal("new job did not check shared completions")
	}
	select {
	case <-s.State.queueWake:
	default:
		t.Fatal("new job did not wake the queue")
	}
	if err := q.enqueue(s, ctx, ev); err != nil {
		t.Fatal(err)
	}
	if len(kv.memberRead) != 0 || len(kv.membersRead) != 0 || len(s.State.queueWake) != 0 {
		t.Fatal("duplicate read shared completions or woke the queue")
	}
	kv.memberErr = coord.ErrUnavailable
	if _, ok := q.next(s, ctx, nil); ok || q.len() != 1 {
		t.Fatal("unknown completion must preserve the job without launching it")
	}
	kv.memberErr = nil
	if entry, ok := q.next(s, ctx, nil); !ok || !entry.job.QueuedAt.Equal(first) {
		t.Fatalf("duplicate changed queue age: %+v", entry)
	}
	if len(kv.membersRead) != 0 || len(kv.memberRead) != 1 {
		t.Fatal("next must read exactly one completion")
	}
}

func TestCompletionEvictsOnlyMatchingAttempts(t *testing.T) {
	s := jobService(t)
	ctx := t.Context()
	q := &s.State.pending
	ev := cloud.JobEvent{Org: "hanzo", Provider: "forge", Repo: "hanzoai/cloud", ID: 701}
	for _, repo := range []string{ev.Repo, "hanzoai/ci"} {
		for attempt := range 3 {
			ev.Repo, ev.Try = repo, attempt
			if err := q.enqueue(s, ctx, ev); err != nil {
				t.Fatal(err)
			}
		}
	}
	q.evict(s, ctx, "hanzoai/cloud", ev.ID)
	q.evict(s, ctx, "hanzoai/cloud", ev.ID)
	if q.len() != 3 || len(q.attempts) != 1 || len(q.attempts[forgeDoneKey(ev.Repo, ev.ID)]) != 3 {
		t.Fatalf("unrelated attempts changed: %v", q.attempts)
	}
	q.evict(s, ctx, ev.Repo, ev.ID)
	if q.len()+len(q.attempts)+len(q.pools)+len(q.heads) != 0 {
		t.Fatal("completion left a stale index")
	}
}

func TestForgePendingQueueSurvivesSettingsOutage(t *testing.T) {
	s := jobService(t)
	ctx := t.Context()
	q := &s.State.pending
	ev := cloud.JobEvent{Org: "hanzo", Provider: "factory", Repo: "hanzoai/cloud", ID: 721, Labels: []string{"linux-amd64"}}
	if err := q.enqueue(s, ctx, ev); err != nil {
		t.Fatal(err)
	}
	// A failed SQL read during a drain must leave the accepted job intact.
	// Give the service an unavailable settings store, then restore the original.
	healthy := s.State.store
	s.State.store = newTestStore(t)
	if err := s.State.store.db.Close(); err != nil {
		t.Fatal(err)
	}
	signs := 0
	s.State.credential = func(ctx context.Context, in *client.RunnerIn) (*client.RunnerOut, error) {
		signs++
		return signed(ctx, in)
	}
	if _, err := launchLocal(s, ctx, ev); !errors.Is(err, errRunnerSettings) || errors.Is(err, cloud.ErrRunnerRefused) {
		t.Fatalf("settings failure reported as %v", err)
	}
	if n := drainForgePending(s, ctx, 1); n != 0 || q.len() != 1 || signs != 0 {
		t.Fatalf("outage: launched %d, pending %d, credentials signed %d", n, q.len(), signs)
	}
	s.State.store = healthy
	if n := drainForgePending(s, ctx, 1); n != 1 || q.len() != 0 || signs != 1 {
		t.Fatalf("recovery: launched %d, pending %d, credentials signed %d", n, q.len(), signs)
	}
}

func TestForgePendingQueueSkipsBlockedPool(t *testing.T) {
	s := jobService(t)
	ctx := context.Background()
	q := &s.State.pending
	ev := cloud.JobEvent{Org: "hanzo", Provider: "forge", Repo: "hanzoai/cloud", Labels: []string{"linux-amd64"}}
	for id := int64(701); id <= 712; id++ {
		ev.ID = id
		ev.Repo = fmt.Sprintf("hanzoai/repo-%d", id)
		q.enqueue(s, ctx, ev)
	}
	ev.Repo, ev.ID, ev.Labels = "hanzoai/node", 720, []string{"linux-arm64"}
	q.enqueue(s, ctx, ev)
	s.State.queueWake = make(chan struct{}, 1)

	dyn := s.State.k8s.dyn.(*dynamicfake.FakeDynamicClient)
	attempts := 0
	dyn.PrependReactor("create", "jobs", func(clienttesting.Action) (bool, runtime.Object, error) {
		attempts++
		if attempts == 1 {
			return true, nil, errTooManyRunners
		}
		return false, nil, nil
	})
	if got := drainForgePending(s, ctx, 3); got != 1 || attempts != 2 || q.len() != 12 {
		t.Fatalf("launched %d, attempted %d, pending %d, want 1, 2, 12", got, attempts, q.len())
	}
	if len(s.State.queueWake) != 0 {
		t.Fatal("capacity retry woke itself")
	}
	name := cloud.RunnerName("forge", ev.Repo, ev.ID, 0)
	if _, err := dyn.Resource(jobsGVR).Namespace("hanzo").Get(ctx, name, metav1.GetOptions{}); err != nil {
		t.Fatalf("arm64 job never ran: %v", err)
	}
}

// A repository whose waiting build is replaced at every push still gets its
// turn, and one that was just served waits behind the others.
func TestForgePendingQueueServesTheLongestUnservedPool(t *testing.T) {
	ctx := context.Background()
	start := time.Now()
	job := func(repo string, id int64) cloud.JobEvent {
		return cloud.JobEvent{Org: "hanzo", Provider: "factory", Repo: "hanzoai/" + repo, ID: id, Labels: []string{"linux-amd64"}}
	}
	var q forgeQueue
	add := func(ev cloud.JobEvent, at time.Duration) {
		t.Helper()
		if err := q.enqueueAt(nil, ctx, ev, start.Add(at)); err != nil {
			t.Fatal(err)
		}
	}
	head := func(want int64) cloud.JobEvent {
		t.Helper()
		entry, ok := q.next(nil, ctx, nil)
		if !ok || entry.job.Event.ID != want {
			t.Fatalf("next = %+v, want job %d", entry, want)
		}
		return entry.job.Event
	}

	add(job("cloud", 1), 0)
	add(job("cloud", 2), time.Second)
	add(job("git", 3), 2*time.Second)
	q.launch(nil, ctx, head(1), start.Add(3*time.Second)) // neither was served: the oldest job goes

	// A push replaces git's build with one younger than everything waiting.
	q.evict(nil, ctx, "hanzoai/git", 3)
	add(job("git", 4), 4*time.Second)
	q.launch(nil, ctx, head(4), start.Add(5*time.Second))

	// Both were served, cloud longer ago.
	add(job("git", 5), 6*time.Second)
	q.launch(nil, ctx, head(2), start.Add(7*time.Second))
	q.launch(nil, ctx, head(5), start.Add(8*time.Second))
	if q.len()+len(q.pools)+len(q.heads) != 0 {
		t.Fatalf("queue kept %d jobs, %d pools, %d heads", q.len(), len(q.pools), len(q.heads))
	}
}

// Forgetting launches too old to matter reorders the pools they belonged to.
func TestForgePendingQueueStaysOrderedAsLaunchesAge(t *testing.T) {
	ctx := context.Background()
	start := time.Now()
	var q forgeQueue
	ev := cloud.JobEvent{Org: "hanzo", Provider: "factory", Labels: []string{"linux-amd64"}}
	for i, repo := range []string{"a", "b", "c"} {
		ev.Repo, ev.ID = "hanzoai/"+repo, int64(10+i)
		q.launch(nil, ctx, ev, start.Add(time.Duration(i)*time.Second-pendingForgeTTL))
	}
	for i, repo := range []string{"c", "b", "a"} {
		ev.Repo, ev.ID = "hanzoai/"+repo, int64(20+i)
		if err := q.enqueueAt(nil, ctx, ev, start.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	ev.Repo, ev.ID = "hanzoai/d", 30
	q.launch(nil, ctx, ev, start.Add(time.Minute))
	if !slices.IsSortedFunc(q.heads, q.compareHeads) || len(q.heads) != 3 {
		t.Fatalf("heads out of order: %v", q.heads)
	}
	for _, id := range []int64{20, 21, 22} {
		entry, ok := q.next(nil, ctx, nil)
		if !ok || entry.job.Event.ID != id {
			t.Fatalf("next = %+v, want job %d", entry, id)
		}
		q.launch(nil, ctx, entry.job.Event, start.Add(2*time.Minute))
	}
}
