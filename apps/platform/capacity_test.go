package platform

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/k8s"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

const (
	gi = int64(1 << 30)
	mi = int64(1 << 20)
)

// open is a LimitRange that declares nothing.
var open = bounds{max: boundless, pod: boundless, ratio: boundless}

// A runner's shape is its workload's history under the node's, the quota's and
// the LimitRange's ceilings: the request from the p90 of its runs, the limit
// from its request and its peaks.
func TestSize(t *testing.T) {
	top := shape{req: amount{16000, 100 * gi, 300 * gi}, lim: amount{20000, 128 * gi, 400 * gi}}
	ten := func(cpu, mem int64) []run {
		var rs []run
		for i := range 10 {
			rs = append(rs, run{cpu * int64(i+1), 2 * cpu * int64(i+1), mem})
		}
		return rs
	}
	for _, c := range []struct {
		name string
		runs []run
		top  shape
		b    bounds
		want shape
	}{
		{"no history asks the baseline, up to the baseline limit", nil, top, open,
			shape{amount{1500, 1536 * mi, 10 * gi}, amount{6000, 24 * gi, 80 * gi}}},
		{"p90 of mean CPU and peak memory, with headroom; limits four and two times them", ten(1000, 4*gi), top, open,
			shape{amount{11250, 5 * gi, 10 * gi}, amount{20000, 10 * gi, 80 * gi}}},
		{"a CPU limit follows the peaks", []run{{1000, 12000, gi}}, top, open,
			shape{amount{1250, 1280 * mi, 10 * gi}, amount{15000, 2560 * mi, 80 * gi}}},
		{"a memory limit reaches the newest run, the request does not", append([]run{{1000, 2000, 10 * gi}}, ten(100, 2*gi)[:9]...), top, open,
			shape{amount{1125, 2560 * mi, 10 * gi}, amount{4500, 12800 * mi, 80 * gi}}},
		{"an idle workload asks the floor", []run{{50, 100, 64 * mi}}, top, open,
			shape{amount{floorCPU, floorMem, 10 * gi}, amount{1000, 512 * mi, 80 * gi}}},
		{"the LimitRange's max caps request and limit", []run{{20000, 30000, 40 * gi}}, top, bounds{max: amount{8000, 32 * gi, unbounded}, pod: boundless, ratio: boundless},
			shape{amount{8000, 32 * gi, 10 * gi}, amount{8000, 32 * gi, 80 * gi}}},
		{"the node's room caps the request, not the limit", []run{{20000, 20000, 4 * gi}}, shape{req: amount{6000, 100 * gi, 300 * gi}, lim: top.lim}, open,
			shape{amount{6000, 5 * gi, 10 * gi}, amount{20000, 10 * gi, 80 * gi}}},
		{"the LimitRange's min raises it", nil, top, bounds{min: amount{2000, 2 * gi, 0}, max: boundless, pod: boundless, ratio: boundless},
			shape{amount{2000, 2 * gi, 10 * gi}, amount{6000, 24 * gi, 80 * gi}}},
		{"the LimitRange's ratio caps the limit", nil, top, bounds{max: boundless, pod: boundless, ratio: amount{4000, 2000, unbounded}},
			shape{amount{1500, 1536 * mi, 10 * gi}, amount{6000, 3072 * mi, 80 * gi}}},
		{"memory rounds up to a whole MiB", []run{{1000, 1000, 1000*mi + 1}}, top, open,
			shape{amount{1250, 1251 * mi, 10 * gi}, amount{5000, 2502 * mi, 80 * gi}}},
	} {
		if got := size(c.runs, c.top, c.b, 25); got != c.want {
			t.Errorf("%s:\n got %+v\nwant %+v", c.name, got, c.want)
		}
	}
}

// machine is a Ready microVM node of arch with cores and GiB, and its accelerator.
func machine(name, arch, accel string, cores, mem int64) node {
	return node{
		name:   name,
		labels: map[string]string{"kubernetes.io/arch": arch, microVMNodeLabel: "true"},
		accel:  accel,
		alloc:  amount{cores * 1000, mem * gi, 400 * gi},
	}
}

// with is n changed by f, sharing nothing with n.
func with(n node, f func(*node)) node {
	n.labels = maps.Clone(n.labels)
	n.taints = slices.Clone(n.taints)
	f(&n)
	return n
}

// The placement scorer: arch, accelerator, pressure, taints, room left, the
// reservation, live memory, overhead and the quota, on synthetic machines.
func TestPlace(t *testing.T) {
	base := func(nd need) placement {
		return placement{
			need: nd, selector: map[string]string{microVMNodeLabel: "true"}, tolerate: runnerTolerations(nd),
			bounds: open, runs: map[string][]run{}, policy: policy{reserve: 20, headroom: 25, window: 20},
		}
	}
	small, big := machine("a", "amd64", "", 16, 64), machine("b", "amd64", "", 32, 128)
	arm := machine("c", "arm64", "nvidia", 20, 128)
	for _, c := range []struct {
		name  string
		pl    placement
		nodes []node
		want  string // the node, or the refusal's sentinel and text
		err   error
	}{
		{"most room left wins", base(need{}), []node{small, big}, "b", nil},
		{"the architecture asked", base(need{arch: "arm64"}), []node{small, big, arm}, "c", nil},
		{"no node of the architecture is refused outright", base(need{arch: "arm64"}), []node{small, big}, "arch \"arm64\"", errNoNode},
		{"the disk guard's label", base(need{}), []node{small, with(big, func(n *node) {
			n.labels = map[string]string{"kubernetes.io/arch": "amd64", microVMNodeLabel: "true", k8s.DiskLabel: k8s.DiskPressure}
		})}, "a", nil},
		{"a pressure condition", base(need{}), []node{small, with(big, func(n *node) { n.down = "MemoryPressure" })}, "a", nil},
		{"a taint not tolerated", base(need{}), []node{small, with(big, func(n *node) { n.taints = []taint{{"dedicated", "db", "NoSchedule"}} })}, "a", nil},
		{"the no-ci taint is tolerated", base(need{}), []node{small, with(big, func(n *node) { n.taints = []taint{{"hanzo.ai/no-ci", "", "NoSchedule"}} })}, "b", nil},
		{"a soft taint loses to a comparable node", base(need{}), []node{with(big, func(n *node) { n.name = "a"; n.taints = []taint{{"x", "", "PreferNoSchedule"}} }), with(big, func(n *node) { n.name = "b"; n.alloc.cpu = 30000 })}, "b", nil},
		{"a node without the runtime's label", base(need{}), []node{small, with(big, func(n *node) { delete(n.labels, microVMNodeLabel) })}, "a", nil},
		{"a vendor's accelerator", base(need{accel: "nvidia"}), []node{machine("a", "arm64", "nvidia", 20, 128), machine("b", "amd64", "amd", 32, 128)}, "a", nil},
		{"any accelerator", base(need{accel: "gpu"}), []node{small, machine("b", "amd64", "amd", 32, 128)}, "b", nil},
		{"the accelerator outweighs a little more room", base(need{accel: "nvidia"}), []node{machine("a", "amd64", "", 32, 128), machine("b", "amd64", "nvidia", 24, 128)}, "b", nil},
		{"no node with the accelerator is no refusal", base(need{accel: "amd"}), []node{small, arm}, "c", nil},
		{"an idle accelerator loses to a comparable node", base(need{}), []node{machine("a", "amd64", "", 30, 128), machine("b", "amd64", "amd", 32, 128)}, "a", nil},
		{"memory in use is not free", base(need{}), []node{small, with(big, func(n *node) { n.used.mem = 102 * gi })}, "a", nil},
		{"CPU in use weighs in the score", base(need{}), []node{small, with(big, func(n *node) { n.used.cpu = 30000 })}, "a", nil},
		{"CPU in use does not refuse", base(need{}), []node{with(big, func(n *node) { n.used.cpu = 32000 })}, "b", nil},
		{"the reservation is kept: exactly full fits", base(need{}), []node{with(machine("a", "amd64", "", 10, 64), func(n *node) { n.held.cpu = 6500 })}, "a", nil},
		{"the reservation is kept: one millicore over", base(need{}), []node{with(machine("a", "amd64", "", 10, 64), func(n *node) { n.held.cpu = 6501 })}, "a: no room for cpu", errTooManyRunners},
		{"every node says why", base(need{}), []node{with(small, func(n *node) { n.down = "not Ready" }), with(big, func(n *node) { n.held.mem = 102 * gi })}, "a: not Ready; b: no room for memory", errTooManyRunners},
		{"the runtime's overhead is part of the pod", func() placement { p := base(need{}); p.overhead = amount{1000, 0, 0}; return p }(),
			[]node{with(machine("a", "amd64", "", 4, 64), func(n *node) { n.held.cpu = 1000 })}, "a: no room for cpu", errTooManyRunners},
		{"a full quota refuses", func() placement {
			p := base(need{})
			p.quotas = []quota{{name: "q", hard: charge{pods: 2, req: boundless, lim: boundless}, used: charge{pods: 2}}}
			return p
		}(), []node{big}, "quota q pods", errTooManyRunners},
		{"a tie goes to the first by name", base(need{}), []node{with(big, func(n *node) { n.name = "z" }), with(big, func(n *node) { n.name = "m" })}, "m", nil},
	} {
		got, err := c.pl.place(c.nodes)
		if c.err != nil {
			if !errors.Is(err, c.err) || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%s: %v, want %v naming %q", c.name, err, c.err, c.want)
			}
			continue
		}
		if err != nil || got.node != c.want {
			t.Errorf("%s: %q, %v; want %s", c.name, got.node, err, c.want)
		}
	}
}

// A workload's history sizes it per architecture; a request is held to half of
// the quota's requests, and a limit to what the quota's limits have left.
func TestPlaceSizesPerArchitectureUnderTheQuota(t *testing.T) {
	pl := placement{
		selector: map[string]string{microVMNodeLabel: "true"}, bounds: open, overhead: amount{500, 0, 0},
		runs:   map[string][]run{"amd64": {{12000, 20000, 8 * gi}}, "arm64": {{2000, 4000, 2 * gi}}},
		policy: policy{reserve: 20, headroom: 0},
	}
	amd := []node{machine("amd", "amd64", "", 32, 128)}
	c, err := pl.place(amd)
	if err != nil || c.shape.req.cpu != 12000 || c.shape.req.mem != 8*gi || c.shape.lim.mem != 16*gi || c.runs != 1 {
		t.Fatalf("amd64: %+v, %v", c, err)
	}
	c, err = pl.place([]node{machine("arm", "arm64", "", 32, 128)})
	if err != nil || c.shape.req.cpu != 2000 || c.shape.req.mem != 2*gi {
		t.Fatalf("arm64: %+v, %v", c, err)
	}
	pl.quotas = []quota{{name: "q", hard: charge{pods: unbounded, req: amount{8000, unbounded, unbounded}, lim: boundless}}}
	if c, err = pl.place(amd); err != nil || c.shape.req.cpu != 3500 {
		t.Fatalf("under a quota of 8 cores with 0.5 of overhead: %+v, %v; want half of it less the overhead, 3.5 cores", c, err)
	}
	pl.quotas = []quota{{name: "q", hard: charge{pods: unbounded, req: boundless, lim: amount{unbounded, 40 * gi, unbounded}}, used: charge{lim: amount{0, 30 * gi, 0}}}}
	if c, err = pl.place(amd); err != nil || c.shape.req.mem != 8*gi || c.shape.lim.mem != 10*gi {
		t.Fatalf("with 10Gi of the quota's limits left: %+v, %v; want a limit of 10Gi", c, err)
	}
	pl.quotas[0].used.lim.mem = 33 * gi
	if _, err = pl.place(amd); !errors.Is(err, errTooManyRunners) || !strings.Contains(err.Error(), "no quota left for limits.memory") {
		t.Fatalf("with 7Gi of the quota's limits left for 8Gi of request: %v", err)
	}
	// A Pod LimitRange's max counts the overhead too.
	pl.quotas, pl.bounds.pod = nil, amount{6000, unbounded, unbounded}
	if c, err = pl.place(amd); err != nil || c.shape.req.cpu != 5500 || c.shape.lim.cpu != 5500 {
		t.Fatalf("under a Pod max of 6 cores with 0.5 of overhead: %+v, %v; want 5.5 cores", c, err)
	}
}

// The quota arithmetic: which quotas count a runner, what overflows them, and
// when the forge holds its half.
func TestQuota(t *testing.T) {
	ci := []scope{{name: "PriorityClass", op: "In", values: []string{"hanzo-ci", "hanzo-besteffort"}}}
	for _, c := range []struct {
		scopes   []scope
		priority string
		covers   bool
	}{
		{nil, "hanzo-ci", true},
		{nil, "hanzo-deploy", true},
		{ci, "hanzo-ci", true},
		{ci, "hanzo-deploy", false},
		{[]scope{{name: "PriorityClass", op: "NotIn", values: []string{"hanzo-deploy"}}}, "hanzo-deploy", false},
		{[]scope{{name: "PriorityClass"}}, "hanzo-ci", true},
		// The deadline is the Job's, not the pod's: a runner pod is NotTerminating.
		{[]scope{{name: "Terminating"}}, "hanzo-ci", false},
		{[]scope{{name: "NotTerminating"}}, "hanzo-ci", true},
		{[]scope{{name: "NotBestEffort"}}, "hanzo-ci", true},
		{[]scope{{name: "BestEffort"}}, "hanzo-ci", false},
		{[]scope{{name: "Terminating", op: "DoesNotExist"}}, "hanzo-ci", true},
	} {
		if got := (quota{scopes: c.scopes}).covers(c.priority); got != c.covers {
			t.Errorf("%+v covers %s: %v, want %v", c.scopes, c.priority, got, c.covers)
		}
	}
	// A deploy runner is held to the quota that holds hanzo-ci.
	for _, c := range []struct {
		scopes   []scope
		priority string
		counts   bool
	}{
		{ci, "hanzo-deploy", true},
		{ci, "hanzo-ci", true},
		{[]scope{{name: "PriorityClass", op: "In", values: []string{"hanzo-besteffort"}}}, "hanzo-deploy", false},
		{[]scope{{name: "PriorityClass", op: "In", values: []string{"hanzo-besteffort"}}}, "hanzo-ci", false},
	} {
		if got := (quota{scopes: c.scopes}).counts(c.priority); got != c.counts {
			t.Errorf("%+v counts %s: %v, want %v", c.scopes, c.priority, got, c.counts)
		}
	}

	q := quota{hard: charge{pods: 4, req: amount{12000, 24 * gi, unbounded}, lim: amount{32000, 72 * gi, unbounded}}}
	pod := charge{pods: 1, req: amount{2500, 2 * gi, 10 * gi}, lim: amount{9000, 32 * gi, 80 * gi}}
	for _, c := range []struct {
		used charge
		want string
	}{
		{charge{}, ""},
		{charge{pods: 3, req: amount{9500, 22 * gi, 0}, lim: amount{23000, 40 * gi, 0}}, ""},
		{charge{pods: 4}, "pods"},
		{charge{pods: 1, req: amount{10000, 0, 0}}, "requests.cpu"},
		{charge{pods: 1, req: amount{0, 23 * gi, 0}}, "requests.memory"},
		{charge{pods: 1, lim: amount{0, 41 * gi, 0}}, "limits.memory"},
	} {
		q.used = c.used
		if got := q.overflows(pod); got != c.want {
			t.Errorf("used %+v: overflows %q, want %q", c.used, got, c.want)
		}
	}

	for _, c := range []struct {
		hard, held charge
		half       bool
	}{
		{charge{pods: 6, req: boundless, lim: boundless}, charge{pods: 2}, false},
		{charge{pods: 6, req: boundless, lim: boundless}, charge{pods: 3}, true},
		{charge{pods: 4, req: boundless, lim: boundless}, charge{pods: 2}, true},
		{charge{pods: unbounded, req: amount{12000, unbounded, unbounded}, lim: boundless}, charge{pods: 1, req: amount{6000, 0, 0}}, true},
		{charge{pods: unbounded, req: amount{12000, 24 * gi, unbounded}, lim: boundless}, charge{pods: 1, req: amount{5000, 11 * gi, 0}}, false},
		{charge{pods: unbounded, req: boundless, lim: boundless}, charge{pods: 99, req: amount{99000, 99 * gi, 0}}, false},
		// Limits count as requests do.
		{charge{pods: unbounded, req: boundless, lim: amount{128000, 224 * gi, unbounded}}, charge{pods: 3, lim: amount{21000, 112 * gi, 0}}, true},
		{charge{pods: unbounded, req: boundless, lim: amount{128000, 224 * gi, unbounded}}, charge{pods: 3, lim: amount{64000, 0, 0}}, true},
		{charge{pods: unbounded, req: boundless, lim: amount{128000, 224 * gi, unbounded}}, charge{pods: 3, lim: amount{63000, 111 * gi, 0}}, false},
	} {
		if got := (quota{hard: c.hard}).half(c.held); got != c.half {
			t.Errorf("hard %+v held %+v: half %v, want %v", c.hard, c.held, got, c.half)
		}
	}
}

// What readCluster makes of the objects a cluster serves: allocatable, every
// pod's requests on its node (the largest init container, the runtime overhead),
// a runner pinned and not yet bound held on its node, a runner whose pod is not
// made yet charged to the quota, the LimitRange, and live usage.
func TestReadCluster(t *testing.T) {
	ns := "hanzo"
	serving := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": "web", "namespace": "tenant-acme"},
		"spec": map[string]any{
			"nodeName":       "evo",
			"containers":     []any{map[string]any{"name": "web", "resources": map[string]any{"requests": map[string]any{"cpu": "2", "memory": "4Gi"}}}},
			"initContainers": []any{map[string]any{"name": "migrate", "resources": map[string]any{"requests": map[string]any{"cpu": "3", "memory": "1Gi"}}}},
			"overhead":       map[string]any{"cpu": "250m", "memory": "32Mi"},
		},
		"status": map[string]any{"phase": "Running"},
	}}
	done := serving.DeepCopy()
	done.SetName("done")
	_ = unstructured.SetNestedField(done.Object, "Succeeded", "status", "phase")
	runnerJob := func(name, node, cpu, priority string) *unstructured.Unstructured {
		pod := map[string]any{
			"priorityClassName": priority,
			"nodeSelector":      map[string]any{"kubernetes.io/arch": "amd64"},
			"containers": []any{map[string]any{"name": "runner", "resources": map[string]any{
				"requests": map[string]any{"cpu": cpu, "memory": "2Gi", "ephemeral-storage": "10Gi"},
				"limits":   map[string]any{"cpu": "8", "memory": "32Gi", "ephemeral-storage": "80Gi"},
			}}},
		}
		pin(pod, node)
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "batch/v1", "kind": "Job",
			"metadata": map[string]any{"name": name, "namespace": ns, "labels": map[string]any{"hanzo.ai/managed-by": "platform", "hanzo.ai/runner": "forge"}},
			"spec":     map[string]any{"template": map[string]any{"spec": pod}},
		}}
	}
	boundPod := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": "runner-b-x", "namespace": ns, "labels": map[string]any{"hanzo.ai/runner": "forge", "job-name": "runner-b"}},
		"spec": map[string]any{"nodeName": "evo", "overhead": map[string]any{"cpu": "1"}, "containers": []any{map[string]any{"name": "runner",
			"resources": map[string]any{"requests": map[string]any{"cpu": "4", "memory": "2Gi", "ephemeral-storage": "10Gi"}}}}},
		"status": map[string]any{"phase": "Running"},
	}}
	// runner-d is a deploy runner, made and waiting for evo: the quota's scope does
	// not name it, so its status does not count it, and readCluster does.
	pendingPod := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": "runner-d-x", "namespace": ns, "labels": map[string]any{"hanzo.ai/runner": "github", "job-name": "runner-d"}},
		"spec":     map[string]any{"containers": []any{map[string]any{"name": "runner"}}},
		"status":   map[string]any{"phase": "Pending"},
	}}
	q := runnerQuota(map[string]any{"pods": "8", "requests.cpu": "12", "requests.memory": "24Gi"})
	_ = unstructured.SetNestedStringMap(q.Object, map[string]string{"pods": "1", "requests.cpu": "5", "requests.memory": "2Gi"}, "status", "used")
	lr := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "LimitRange", "metadata": map[string]any{"name": "lr", "namespace": ns},
		"spec": map[string]any{"limits": []any{
			map[string]any{"type": "Container", "max": map[string]any{"cpu": "32", "memory": "56Gi"}, "min": map[string]any{"cpu": "100m"}, "maxLimitRequestRatio": map[string]any{"memory": "8"}},
			map[string]any{"type": "Container", "max": map[string]any{"cpu": "8"}},
			map[string]any{"type": "Pod", "max": map[string]any{"memory": "60Gi"}},
		}},
	}}
	rc := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "node.k8s.io/v1", "kind": "RuntimeClass", "metadata": map[string]any{"name": microVMRuntime}, "handler": microVMRuntime,
		"overhead":   map[string]any{"podFixed": map[string]any{"cpu": "1", "memory": "32Mi"}},
		"scheduling": map[string]any{"nodeSelector": map[string]any{microVMNodeLabel: "true"}, "tolerations": []any{map[string]any{"key": "dedicated", "operator": "Equal", "value": "ci-runner", "effect": "NoSchedule"}}},
	}}
	usage := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "metrics.k8s.io/v1beta1", "kind": "NodeMetrics", "metadata": map[string]any{"name": "evo"},
		"usage": map[string]any{"cpu": "9500m", "memory": "40Gi"},
	}}
	objs := append(lanNodes(), serving, done, runnerJob("runner-a", "dgx", "1500m", "hanzo-ci"), runnerJob("runner-b", "evo", "4", "hanzo-ci"),
		runnerJob("runner-d", "evo", "1500m", "hanzo-deploy"), boundPod, pendingPod, q, lr, rc)
	k := fakeK8sRaw(objs...)
	// The fake files an object under the resource its kind guesses (nodemetrics);
	// the metrics API serves NodeMetrics as nodes.
	if err := k.dyn.(*dynamicfake.FakeDynamicClient).Tracker().Create(k8s.NodeMetrics, usage, ""); err != nil {
		t.Fatal(err)
	}
	v, err := k.readCluster(context.Background(), ns)
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]node{}
	for _, n := range v.nodes {
		by[n.name] = n
	}
	// evo: web (3 of init, 4Gi of containers, with overhead), runner-b's bound pod
	// and runner-d, pinned to it and not bound, with the runtime's overhead.
	if got, want := by["evo"].held, (amount{3250 + 5000 + 2500, 4*gi + 32*mi + 2*gi + 2*gi + 32*mi, 20 * gi}); got != want {
		t.Errorf("evo held %+v, want %+v", got, want)
	}
	// dgx: runner-a, pinned and not bound, with the runtime's overhead.
	if got, want := by["dgx"].held, (amount{2500, 2*gi + 32*mi, 10 * gi}); got != want {
		t.Errorf("dgx held %+v, want %+v", got, want)
	}
	if !v.metrics || by["evo"].used != (amount{9500, 40 * gi, 0}) || by["dgx"].used != (amount{}) {
		t.Errorf("usage: metrics %v, evo %+v, dgx %+v", v.metrics, by["evo"].used, by["dgx"].used)
	}
	if by["evo"].alloc != (amount{29000, 98 * gi, 400 * gi}) || by["evo"].accel != "" || by["van"].labels[k8s.DiskLabel] != k8s.DiskPressure {
		t.Errorf("evo %+v van %+v", by["evo"], by["van"])
	}
	if len(v.runners) != 3 {
		t.Fatalf("runners %+v", v.runners)
	}
	if len(v.stranded()) != 0 {
		t.Errorf("stranded %v on nodes that take pods", v.stranded())
	}
	// The quota's own count, runner-a, whose pod is not made yet, and runner-d,
	// whose pod the quota's scope does not hold.
	if len(v.quotas) != 1 {
		t.Fatalf("quotas %+v", v.quotas)
	}
	one := charge{pods: 1, req: amount{2500, 2*gi + 32*mi, 10 * gi}, lim: amount{9000, 32*gi + 32*mi, 80 * gi}}
	if got, want := v.quotas[0].used, (charge{pods: 1, req: amount{5000, 2 * gi, 0}}).add(one).add(one); got != want {
		t.Errorf("quota used %+v, want %+v", got, want)
	}
	if got, want := v.quotas[0].hard, (charge{pods: 8, req: amount{12000, 24 * gi, unbounded}, lim: boundless}); got != want {
		t.Errorf("quota hard %+v, want %+v", got, want)
	}
	if v.bounds.max != (amount{8000, 56 * gi, unbounded}) || v.bounds.pod != (amount{unbounded, 60 * gi, unbounded}) ||
		v.bounds.min != (amount{100, 0, 0}) || v.bounds.ratio != (amount{unbounded, 8000, unbounded}) {
		t.Errorf("bounds %+v", v.bounds)
	}
	if v.runtime.overhead != (amount{1000, 32 * mi, 0}) || len(v.runtime.tolerate) != 1 || v.runtime.selector[microVMNodeLabel] != "true" {
		t.Errorf("runtime %+v", v.runtime)
	}
}

// Without metrics.k8s.io placement goes by requests alone; without the nodes it
// does not go at all.
func TestReadClusterDegradesOnlyWithoutMetrics(t *testing.T) {
	k := fakeK8sRaw(append(lanNodes(), &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "node.k8s.io/v1", "kind": "RuntimeClass", "metadata": map[string]any{"name": microVMRuntime}, "handler": microVMRuntime,
	}})...)
	fake := k.dyn.(*dynamicfake.FakeDynamicClient)
	fake.PrependReactor("list", "nodes", func(a clienttesting.Action) (bool, runtime.Object, error) {
		return a.GetResource().Group == k8s.NodeMetrics.Group, nil, apierrors.NewNotFound(k8s.NodeMetrics.GroupResource(), "")
	})
	v, err := k.readCluster(context.Background(), "hanzo")
	if err != nil || v.metrics || len(v.nodes) != 3 {
		t.Fatalf("no metrics API: %v, metrics %v, %d nodes", err, v.metrics, len(v.nodes))
	}
	fake.PrependReactor("list", "nodes", func(a clienttesting.Action) (bool, runtime.Object, error) {
		return a.GetResource().Group == "", nil, apierrors.NewForbidden(k8s.Nodes.GroupResource(), "", errors.New("no grant"))
	})
	if _, err := k.readCluster(context.Background(), "hanzo"); err == nil || !strings.Contains(err.Error(), "nodes") {
		t.Fatalf("nodes unreadable: %v, want the read to fail", err)
	}
}

// How many baseline runners the queue loop asks for: the nodes' room, held to
// the quota.
func TestViewRoom(t *testing.T) {
	sel := map[string]string{microVMNodeLabel: "true"}
	v := view{
		nodes:   []node{machine("a", "amd64", "", 10, 64), machine("b", "arm64", "", 20, 128), with(machine("c", "amd64", "", 56, 64), func(n *node) { n.down = "DiskPressure" })},
		runtime: runtimeClass{selector: sel},
		bounds:  open,
	}
	// a: 8 cores of room, 5 runners; b: 16, 10 runners; c is under pressure.
	if got := v.room(policy{reserve: 20}); got != 15 {
		t.Fatalf("room %d, want 15", got)
	}
	v.quotas = []quota{{name: "q", scopes: []scope{{name: "PriorityClass", op: "In", values: []string{"hanzo-ci"}}},
		hard: charge{pods: 8, req: boundless, lim: boundless}, used: charge{pods: 3}}}
	if got := v.room(policy{reserve: 20}); got != 5 {
		t.Fatalf("room under a quota of 8 pods with 3 used: %d, want 5", got)
	}
	// Each baseline runner may burst to 24Gi; 100Gi of limits holds four.
	v.quotas[0].hard.lim = amount{unbounded, 100 * gi, unbounded}
	if got := v.room(policy{reserve: 20}); got != 4 {
		t.Fatalf("room under 100Gi of memory limits: %d, want 4", got)
	}
}

// A runner whose pod waits for a node that takes no pod now is stranded; one
// bound, not made yet, or waiting for a node that takes it, is not.
func TestStranded(t *testing.T) {
	v := view{
		nodes: []node{
			machine("evo", "amd64", "", 29, 98),
			with(machine("van", "amd64", "", 56, 64), func(n *node) { n.labels[k8s.DiskLabel] = k8s.DiskPressure }),
			with(machine("dgx", "arm64", "", 20, 128), func(n *node) { n.taints = []taint{{"x", "", "NoSchedule"}} }),
		},
		runners: []runner{
			{name: "on-van", born: true, node: "van"},
			{name: "gone", born: true, node: "old"},
			{name: "fine", born: true, node: "evo"},
			{name: "bound", born: true, bound: true, node: "van"},
			{name: "unborn", node: "van"},
			{name: "tolerates", born: true, node: "dgx", tolerate: []toleration{{key: "x", op: "Exists"}}},
			{name: "untolerated", born: true, node: "dgx"},
		},
	}
	want := map[string]string{"on-van": "van: disk pressure", "gone": "old: gone", "untolerated": "dgx: taint x"}
	if got := v.stranded(); !maps.Equal(got, want) {
		t.Fatalf("stranded %v, want %v", got, want)
	}
	// The queue loop deletes a stranded runner's Job, and only that.
	job := func(name string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "batch/v1", "kind": "Job",
			"metadata": map[string]any{"name": name, "namespace": "hanzo", "labels": map[string]any{"hanzo.ai/managed-by": "platform", "hanzo.ai/runner": "forge"}},
		}}
	}
	s := clusterService(t, nil, job("on-van"), job("fine"))
	reapStranded(s, context.Background(), "hanzo", v)
	list, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").List(context.Background(), metav1.ListOptions{})
	if err != nil || len(list.Items) != 1 || list.Items[0].GetName() != "fine" {
		t.Fatalf("after reaping: %v, %v; want fine alone", list, err)
	}
}

// Each runner read the process is not granted is named.
func TestMissingGrants(t *testing.T) {
	k := fakeK8sRaw()
	k.dyn.(*dynamicfake.FakeDynamicClient).PrependReactor("create", "selfsubjectaccessreviews", func(a clienttesting.Action) (bool, runtime.Object, error) {
		obj := a.(clienttesting.CreateAction).GetObject().(*unstructured.Unstructured).DeepCopy()
		attrs, _, _ := unstructured.NestedStringMap(obj.Object, "spec", "resourceAttributes")
		denied := attrs["resource"] == "limitranges" || attrs["group"] == "metrics.k8s.io" && attrs["resource"] == "nodes"
		_ = unstructured.SetNestedField(obj.Object, !denied, "status", "allowed")
		return true, obj, nil
	})
	missing, err := k.missingGrants(context.Background(), "hanzo")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, g := range missing {
		got = append(got, g.String())
	}
	if want := []string{"list limitranges.core in hanzo", "list nodes.metrics.k8s.io in every namespace"}; !slices.Equal(got, want) {
		t.Fatalf("missing %v, want %v", got, want)
	}
}

func TestRunnerAccel(t *testing.T) {
	for _, c := range []struct {
		labels []string
		want   string
	}{
		{[]string{"linux-amd64"}, ""},
		{[]string{"cuda-linux-arm64"}, "nvidia"},
		{[]string{"Linux-ARM64-CUDA"}, "nvidia"},
		{[]string{"rocm-linux-amd64"}, "amd"},
		{[]string{"gpu-linux-amd64"}, "gpu"},
		{[]string{"gpu", "cuda-linux-arm64"}, "nvidia"},
		{[]string{"gpus-linux-amd64"}, ""},
		{[]string{"linux-amd64-gpu_build"}, ""},
	} {
		if got := runnerAccel(c.labels); got != c.want {
			t.Errorf("%v: %q, want %q", c.labels, got, c.want)
		}
	}
}

func TestWorkload(t *testing.T) {
	if a, b := workload("factory", "Hanzo-Inc/Cloud", []string{"Linux-AMD64", "release", "release"}), workload("forge", "hanzo-inc/cloud", []string{"release", "linux-amd64"}); a != b || a != "forge/hanzo-inc/cloud/linux-amd64,release" {
		t.Fatalf("%q and %q, want one workload", a, b)
	}
}

// The sampler records a run once, when its pod ends, with its mean CPU and its
// peaks, and follows no pod that carries no workload.
func TestFold(t *testing.T) {
	seen := map[string]*trace{}
	a := sampled{name: "a", org: "hanzo", workload: "w", arch: "amd64", running: true}
	legacy := sampled{name: "old", running: true}
	if got := fold(seen, []sampled{a, legacy}, map[string]amount{"a": {1000, 1 * gi, 0}, "old": {9000, 9 * gi, 0}}); len(got) != 0 {
		t.Fatalf("pass 1 recorded %+v", got)
	}
	// A pass the metrics server has no reading for adds nothing and ends nothing.
	if got := fold(seen, []sampled{a}, map[string]amount{}); len(got) != 0 {
		t.Fatalf("pass 2 recorded %+v", got)
	}
	if got := fold(seen, []sampled{a}, map[string]amount{"a": {3000, 2 * gi, 0}}); len(got) != 0 {
		t.Fatalf("pass 3 recorded %+v", got)
	}
	a.running = false
	got := fold(seen, []sampled{a}, map[string]amount{"a": {9999, 9 * gi, 0}})
	want := record{org: "hanzo", workload: "w", arch: "amd64", pod: "a", cpu: 2000, cpuPeak: 3000, mem: 2 * gi, samples: 2}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("finished: %+v, want %+v", got, want)
	}
	if got := fold(seen, nil, nil); len(got) != 0 || len(seen) != 0 {
		t.Fatalf("recorded twice: %+v, seen %v", got, seen)
	}
	// A pod that is gone is recorded as finished.
	b := sampled{name: "b", org: "hanzo", workload: "w", arch: "arm64", running: true}
	fold(seen, []sampled{b}, map[string]amount{"b": {500, gi, 0}})
	if got := fold(seen, nil, nil); len(got) != 1 || got[0].pod != "b" {
		t.Fatalf("gone: %+v", got)
	}
}

// The table keeps one row per pod, answers a workload's newest runs on one
// architecture first, and keeps only the newest usageKept of them.
func TestRunnerUsageStore(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	rec := func(pod, arch string, cpu int64, at int64) {
		t.Helper()
		if err := st.recordRun(ctx, record{org: "hanzo", workload: "w", arch: arch, pod: pod, cpu: cpu, cpuPeak: cpu, mem: cpu * mi}, time.Unix(at, 0)); err != nil {
			t.Fatal(err)
		}
	}
	for i := range usageKept + 5 {
		rec(fmt.Sprintf("p%03d", i), "amd64", int64(i+1), int64(1000+i))
	}
	rec("p204", "amd64", 999999, 999999) // the same pod again changes nothing
	rec("arm", "arm64", 7, 5000)
	runs, err := st.runs(ctx, "hanzo", "w", "amd64", 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 3 || runs[0] != (run{usageKept + 5, usageKept + 5, (usageKept + 5) * mi}) || runs[2].cpu != usageKept+3 {
		t.Fatalf("newest three: %+v", runs)
	}
	all, err := st.runs(ctx, "hanzo", "w", "amd64", 1000)
	if err != nil || len(all) != usageKept || all[len(all)-1].cpu != 6 {
		t.Fatalf("kept %d (oldest %+v), %v; want the newest %d", len(all), all[len(all)-1], err, usageKept)
	}
	if other, err := st.runs(ctx, "acme", "w", "amd64", 10); err != nil || len(other) != 0 {
		t.Fatalf("another org read %d runs, %v", len(other), err)
	}
	if arm, err := st.runs(ctx, "hanzo", "w", "arm64", 10); err != nil || len(arm) != 1 || arm[0].cpu != 7 {
		t.Fatalf("arm64: %+v, %v", arm, err)
	}
}
