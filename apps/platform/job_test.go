package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/k8s"

	"github.com/luxfi/log"
	"hanzo.ai/cloud/sdk"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

func jobService(t *testing.T) *cloud.Service[state] {
	t.Helper()
	t.Setenv(runnerRuntimeEnv, "")
	return runnerService(t, microVMRuntime)
}

// runnerService is a platform on the LAN cluster's three machines (lanNodes)
// that installs these runtime classes, with a store for runner usage.
func runnerService(t *testing.T, classes ...string) *cloud.Service[state] {
	t.Helper()
	return clusterService(t, classes, lanNodes()...)
}

// clusterService is a platform whose cluster holds objs and installs these
// runtime classes, with a store for runner usage.
func clusterService(t *testing.T, classes []string, objs ...runtime.Object) *cloud.Service[state] {
	t.Helper()
	t.Setenv(runnerImageEnv, "oci.hanzo.ai/hanzoai/git-runner:4")
	t.Setenv(runnerNamespaceEnv, "hanzo")
	for _, c := range classes {
		objs = append(objs, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "node.k8s.io/v1", "kind": "RuntimeClass",
			"metadata": map[string]any{"name": c}, "handler": c,
		}})
	}
	return &cloud.Service[state]{Log: log.New("test"), Brand: "hanzo", State: state{k8s: fakeK8sRaw(objs...), store: newTestStore(t)}}
}

// testNode is a Ready node with this much allocatable CPU and memory, 400Gi of
// disk, and these labels beside its arch and the microVM runtime's.
func testNode(name, arch, cpu, mem string, labels map[string]any, taints ...map[string]any) *unstructured.Unstructured {
	l := map[string]any{"kubernetes.io/arch": arch, "kubernetes.io/hostname": name, microVMNodeLabel: "true", ciPool: "true"}
	maps.Copy(l, labels)
	var ts []any
	for _, t := range taints {
		ts = append(ts, t)
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Node",
		"metadata": map[string]any{"name": name, "labels": l},
		"spec":     map[string]any{"taints": ts},
		"status": map[string]any{
			"allocatable": map[string]any{"cpu": cpu, "memory": mem, "ephemeral-storage": "400Gi"},
			"conditions":  []any{map[string]any{"type": "Ready", "status": "True"}},
		},
	}}
}

// lanNodes is the LAN cluster: dgx (arm64, NVIDIA), evo (amd64, AMD GPU, with
// the no-ci taint a runner tolerates) and van (amd64, its disk under pressure).
func lanNodes() []runtime.Object {
	return []runtime.Object{
		testNode("dgx", "arm64", "20", "128Gi", map[string]any{gpuLabel: "nvidia"}),
		testNode("evo", "amd64", "32", "128Gi", map[string]any{gpuLabel: "amd"},
			map[string]any{"key": "hanzo.ai/no-ci", "effect": "NoSchedule"}),
		testNode("van", "amd64", "56", "64Gi", map[string]any{k8s.DiskLabel: k8s.DiskPressure}),
	}
}

// runnerQuota is a ResourceQuota in namespace hanzo counting hanzo-ci runners,
// as universe's runner-quota.yaml declares one: pods, and CPU and memory
// requests when given.
func runnerQuota(pods, cpu, mem string) *unstructured.Unstructured {
	hard := map[string]any{"pods": pods}
	if cpu != "" {
		hard["requests.cpu"] = cpu
	}
	if mem != "" {
		hard["requests.memory"] = mem
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ResourceQuota",
		"metadata": map[string]any{"name": "hanzo-ci-quota", "namespace": "hanzo"},
		"spec": map[string]any{"hard": hard, "scopeSelector": map[string]any{"matchExpressions": []any{
			map[string]any{"scopeName": "PriorityClass", "operator": "In", "values": []any{"hanzo-ci", "hanzo-besteffort"}},
		}}},
	}}
}

// quotaService is jobService on a namespace that declares q.
func quotaService(t *testing.T, q *unstructured.Unstructured) *cloud.Service[state] {
	t.Helper()
	t.Setenv(runnerRuntimeEnv, "")
	return clusterService(t, []string{microVMRuntime}, append(lanNodes(), q)...)
}

// A runner needs Kata. A cluster without it gets no Job at all — a Job
// naming a missing class gets no pod and holds a runner slot until its deadline.
func TestARunnerRequiresKata(t *testing.T) {
	t.Setenv(runnerRuntimeEnv, "")
	for _, c := range []struct {
		have []string
		ok   bool
	}{
		{[]string{"kata-clh"}, true},
		{[]string{"gvisor", "visor"}, false},
		{[]string{"microvm"}, false},
		{[]string{"gvisor"}, false},
		{nil, false},
	} {
		s := runnerService(t, c.have...)
		name, err := launch(s, context.Background(), cloud.JobEvent{
			Org: "hanzo", Provider: "forge", Repo: "hanzoai/gui", ID: 7,
			Labels: []string{"linux-amd64"}, URL: "https://git.hanzo.ai", Token: "reg-token",
		})
		if !c.ok {
			if err == nil {
				t.Fatalf("%v: a cluster without kata-clh must refuse the launch, got Job %q", c.have, name)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%v: launch: %v", c.have, err)
		}
		job, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Get(context.Background(), name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("job not created: %v", err)
		}
		spec := job.Object["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
		if spec["runtimeClassName"] != "kata-clh" {
			t.Fatalf("runtimeClassName %v, want kata-clh", spec["runtimeClassName"])
		}
	}
}

// A forge job becomes one Job in this namespace: the runner image, the guest
// runtime, the forge's URL and registration, and the labels the job asked for
// as host-executor labels.
func TestLaunchRendersAForgeRunner(t *testing.T) {
	s := jobService(t)
	name, err := launch(s, context.Background(), cloud.JobEvent{
		Org: "hanzo", Provider: "forge", Repo: "hanzoai/gui", ID: 42,
		Labels: []string{"hanzo-build-linux-amd64"}, URL: "https://git.hanzo.ai", Token: "reg-token",
	})
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	if name != "runner-factory-gui-42" {
		t.Fatalf("name %q", name)
	}
	job, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("job not created: %v", err)
	}
	spec := job.Object["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	if spec["runtimeClassName"] != "kata-clh" {
		t.Fatalf("runtimeClassName %v", spec["runtimeClassName"])
	}
	c := spec["containers"].([]any)[0].(map[string]any)
	if c["image"] != "oci.hanzo.ai/hanzoai/git-runner:4" {
		t.Fatalf("image %v", c["image"])
	}
	env := map[string]string{}
	var ref map[string]any
	for _, e := range c["env"].([]any) {
		m := e.(map[string]any)
		if v, ok := m["value"].(string); ok {
			env[m["name"].(string)] = v
		}
		if m["name"] == "GIT_RUNNER_TOKEN" {
			ref, _ = m["valueFrom"].(map[string]any)["secretKeyRef"].(map[string]any)
		}
	}
	if env["GIT_RUNNER_URL"] != "https://git.hanzo.ai" {
		t.Fatalf("registration env %v", env)
	}
	// The registration is read from a Secret the Job owns; the Job itself
	// carries no credential anywhere.
	if ref["name"] != name || ref["key"] != "token" {
		t.Fatalf("GIT_RUNNER_TOKEN must be a secretKeyRef to %s/token, got %v", name, ref)
	}
	raw, _ := json.Marshal(job.Object)
	if strings.Contains(string(raw), "reg-token") {
		t.Fatal("the Job object carries the registration in the clear")
	}
	secret, err := s.State.k8s.dyn.Resource(secretsGVR).Namespace("hanzo").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("registration secret not created: %v", err)
	}
	if secret.Object["stringData"].(map[string]any)["token"] != "reg-token" {
		t.Fatalf("secret holds %v", secret.Object["stringData"])
	}
	owners := secret.GetOwnerReferences()
	if len(owners) != 1 || owners[0].Kind != "Job" || owners[0].Name != name || owners[0].UID != job.GetUID() {
		t.Fatalf("the secret must be owned by its Job, so it goes when the Job does: %+v", owners)
	}
	if env["RUNNER_LABELS"] != "hanzo-build-linux-amd64:host" {
		t.Fatalf("labels %q", env["RUNNER_LABELS"])
	}
	if env["RUNNER_FETCH_TIMEOUT"] != runnerFetchTimeout || env["RUNNER_FETCH_INTERVAL"] != runnerFetchInterval || env["RUNNER_FETCH_INTERVAL_MAX"] != runnerFetchIntervalMax {
		t.Fatalf("a forge runner polls with %q/%q/%q, want %s/%s/%s", env["RUNNER_FETCH_TIMEOUT"], env["RUNNER_FETCH_INTERVAL"], env["RUNNER_FETCH_INTERVAL_MAX"], runnerFetchTimeout, runnerFetchInterval, runnerFetchIntervalMax)
	}
	if env["RUNNER_JITCONFIG"] != "" {
		t.Fatalf("a forge runner carries no JIT configuration")
	}
	if env["GIT_TERMINAL_PROMPT"] != "0" {
		t.Fatalf("GIT_TERMINAL_PROMPT %q, want 0", env["GIT_TERMINAL_PROMPT"])
	}
	if b := job.Object["spec"].(map[string]any)["backoffLimit"]; b != int64(0) {
		t.Fatalf("backoffLimit %v, want 0: a retried runner holds a slot it cannot use", b)
	}
	// Six cloud gates on one node without a disk request: the scheduler saw room,
	// the kubelet evicted them mid-run.
	res := c["resources"].(map[string]any)
	if res["requests"].(map[string]any)["ephemeral-storage"] == nil {
		t.Fatal("no ephemeral-storage request: the runner is best-effort for disk and evicted first")
	}
	if res["limits"].(map[string]any)["ephemeral-storage"] == nil {
		t.Fatal("no ephemeral-storage limit: one runaway job evicts every neighbour")
	}
	// The request is what a job uses: CPU p50 1.12 cores, memory p90 1.4Gi.
	// Under it the scheduler packs runners past the node's cores and all starve;
	// over it memory fills a node's requests while most of it sits unused.
	req := res["requests"].(map[string]any)
	if cpu := resource.MustParse(req["cpu"].(string)); cpu.MilliValue() < 1500 {
		t.Fatalf("cpu request %s is below what a job uses", req["cpu"])
	}
	if mem := resource.MustParse(req["memory"].(string)); mem.Value() > 1536<<20 {
		t.Fatalf("memory request %s reserves memory a job does not use", req["memory"])
	}
}

// A job that names no architecture runs on either: its selector holds only the
// microVM label, and placement pins it to the node with the most room, off the
// node under disk pressure. No class, no class taint, no spread.
func TestLaunchPinsAnUnnamedJobToTheRoomiestNode(t *testing.T) {
	s := jobService(t)
	name, err := launch(s, context.Background(), cloud.JobEvent{
		Org: "hanzo", Provider: "forge", Repo: "hanzoai/gui", ID: 43,
		Labels: []string{"ubuntu-latest"}, URL: "https://git.hanzo.ai", Token: "reg-token",
	})
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	job, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("job not created: %v", err)
	}
	tmpl, _, _ := unstructured.NestedMap(job.Object, "spec", "template")
	spec := tmpl["spec"].(map[string]any)
	if sel, _, _ := unstructured.NestedStringMap(spec, "nodeSelector"); len(sel) != 1 || sel["hanzo.ai/kata-clh"] != "true" {
		t.Fatalf("nodeSelector %v: a job that names no platform runs on either Kata architecture", spec["nodeSelector"])
	}
	// evo has the most room left: dgx is the smaller machine, van is under disk pressure.
	if got := pinned(spec); got != "evo" {
		t.Fatalf("pinned to %q, want evo", got)
	}
	if ann, _, _ := unstructured.NestedStringMap(tmpl, "metadata", "annotations"); ann[archAnnotation] != "amd64" ||
		ann[workloadAnnotation] != "forge/hanzoai/gui/ubuntu-latest" || ann[orgAnnotation] != "hanzo" {
		t.Fatalf("annotations %v: the sampler records the runner under its workload, org and node's arch", ann)
	}
	if _, ok := spec["topologySpreadConstraints"]; ok {
		t.Fatalf("spread %v: placement decides the node", spec["topologySpreadConstraints"])
	}
	if !avoidsPressure(spec) {
		t.Fatalf("affinity %v: a runner lands on a node under disk pressure", spec["affinity"])
	}
	var tolerates []string
	for _, tol := range spec["tolerations"].([]any) {
		tolerates = append(tolerates, tol.(map[string]any)["key"].(string))
	}
	if !slices.Equal(tolerates, []string{"hanzo.ai/no-ci"}) {
		t.Fatalf("tolerations %v: a job that asks no accelerator tolerates evo's no-ci taint and nothing else", tolerates)
	}
}

// A deploy job outranks every other runner and stays below every workload: it is
// placed first when a node frees.
func TestADeployJobOutranksTheOtherRunners(t *testing.T) {
	for i, c := range []struct {
		labels   []string
		priority string
	}{
		{[]string{"deploy-linux-amd64"}, "hanzo-deploy"},
		{[]string{"Deploy-Linux-AMD64"}, "hanzo-deploy"},
		{[]string{"linux-amd64"}, "hanzo-ci"},
		{[]string{"deployer-linux-amd64"}, "hanzo-ci"},
	} {
		s := jobService(t)
		name, err := launch(s, context.Background(), cloud.JobEvent{
			Org: "hanzo", Provider: "github", Repo: "hanzo-inc/app", ID: int64(300 + i),
			Labels: c.labels, Token: "jit",
		})
		if err != nil {
			t.Fatalf("%v: launch: %v", c.labels, err)
		}
		job, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Get(context.Background(), name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("%v: job not created: %v", c.labels, err)
		}
		spec, _, _ := unstructured.NestedMap(job.Object, "spec", "template", "spec")
		if got := spec["priorityClassName"]; got != c.priority {
			t.Errorf("%v: priority %v, want %s", c.labels, got, c.priority)
		}
	}
}

// A runner is sized by what its workload used before, and a workload with no
// history asks the baseline. The limit is the LimitRange's max or the node's
// allocatable, whichever is smaller, for every workload alike.
func TestALaunchIsSizedByItsWorkload(t *testing.T) {
	limits := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "LimitRange",
		"metadata": map[string]any{"name": "hanzo-default-limits", "namespace": "hanzo"},
		"spec": map[string]any{"limits": []any{map[string]any{
			"type": "Container", "max": map[string]any{"cpu": "24", "memory": "56Gi"},
		}}},
	}}
	t.Setenv(runnerRuntimeEnv, "")
	s := clusterService(t, []string{microVMRuntime}, append(lanNodes(), limits)...)
	ctx := context.Background()
	release := []string{"linux-amd64", "release"}
	work := workload("forge", "hanzo-inc/cloud", release)
	// A release build: 11-12.5 cores on average, 20-30Gi at its peak.
	for i, r := range []run{{12000, 20 << 30}, {11000, 22 << 30}, {12500, 30 << 30}} {
		if err := s.State.store.recordRun(ctx, record{org: "hanzo", workload: work, arch: "amd64", pod: fmt.Sprint("p", i),
			cpu: r.cpu, cpuPeak: 32000, mem: r.mem, samples: 40}, time.Unix(int64(1000+i), 0)); err != nil {
			t.Fatal(err)
		}
	}
	for i, c := range []struct {
		labels             []string
		cpu, mem           string
		cpuLimit, memLimit string
	}{
		// The p90 of the mean CPU (12.5 cores) and of the peak memory (30Gi), each
		// with 25% headroom.
		{release, "15625m", "38400Mi", "24", "56Gi"},
		// Nothing recorded: the baseline, on evo, limited at the LimitRange's max.
		{[]string{"linux-amd64"}, "1500m", "1536Mi", "24", "56Gi"},
		// On dgx, whose 20 cores are below the LimitRange's 24.
		{[]string{"linux-arm64"}, "1500m", "1536Mi", "20", "56Gi"},
	} {
		name, err := launch(s, ctx, cloud.JobEvent{
			Org: "hanzo", Provider: "forge", Repo: "hanzo-inc/cloud", ID: int64(10 + i),
			Labels: c.labels, URL: "https://git.hanzo.ai", Token: "reg-token",
		})
		if err != nil {
			t.Fatalf("%v: launch: %v", c.labels, err)
		}
		job, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		containers, _, _ := unstructured.NestedSlice(job.Object, "spec", "template", "spec", "containers")
		res := containers[0].(map[string]any)["resources"].(map[string]any)
		req, lim := res["requests"].(map[string]any), res["limits"].(map[string]any)
		if req["cpu"] != c.cpu || req["memory"] != c.mem || lim["cpu"] != c.cpuLimit || lim["memory"] != c.memLimit {
			t.Errorf("%v: %v up to %v, want cpu %s memory %s up to %s / %s", c.labels, req, lim, c.cpu, c.mem, c.cpuLimit, c.memLimit)
		}
		if req["ephemeral-storage"] != "10Gi" || lim["ephemeral-storage"] != "80Gi" {
			t.Errorf("%v: disk %v up to %v, want 10Gi up to 80Gi", c.labels, req["ephemeral-storage"], lim["ephemeral-storage"])
		}
	}
}

// An accelerator part in a Linux label places the runner on a node with that
// accelerator and tolerates the taints that keep other work off it. A job no
// node of this cluster can run — CUDA on amd64 here, where the NVIDIA node is
// arm64 — is refused outright, not as a wait for room.
func TestAnAcceleratorJobGoesToItsNode(t *testing.T) {
	for i, c := range []struct {
		labels []string
		node   string
	}{
		{[]string{"cuda-linux-arm64"}, "dgx"},
		{[]string{"rocm-linux-amd64"}, "evo"},
		{[]string{"gpu-linux-amd64"}, "evo"},
		{[]string{"cuda-linux-amd64"}, ""},
	} {
		s := jobService(t)
		name, err := launch(s, context.Background(), cloud.JobEvent{
			Org: "hanzo", Provider: "github", Repo: "hanzoai/engine", ID: int64(500 + i), Labels: c.labels, Token: "jit",
		})
		if c.node == "" {
			if !errors.Is(err, errNoNode) || errors.Is(err, errTooManyRunners) {
				t.Errorf("%v: %v, want errNoNode and not a wait for room", c.labels, err)
			}
			jobs, _ := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").List(context.Background(), metav1.ListOptions{})
			if len(jobs.Items) != 0 {
				t.Errorf("%v: %d Jobs created for a refused job", c.labels, len(jobs.Items))
			}
			continue
		}
		if err != nil {
			t.Fatalf("%v: launch: %v", c.labels, err)
		}
		job, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Get(context.Background(), name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		spec, _, _ := unstructured.NestedMap(job.Object, "spec", "template", "spec")
		if got := pinned(spec); got != c.node {
			t.Errorf("%v: pinned to %q, want %s", c.labels, got, c.node)
		}
		var keys []string
		for _, tol := range spec["tolerations"].([]any) {
			keys = append(keys, tol.(map[string]any)["key"].(string))
		}
		if !slices.Contains(keys, gpuLabel) || !slices.Contains(keys, "nvidia.com/gpu") {
			t.Errorf("%v: tolerations %v, want the GPU taints", c.labels, keys)
		}
	}
}

// A job has one limit, three hours, held in three places: the runner
// (act_runner's default), the forge ([actions] ENDLESS_TASK_TIMEOUT in
// universe's hanzo-git values) and the pod's deadline.
func TestARunnerPodLivesAsLongAsAJobMay(t *testing.T) {
	s := jobService(t)
	name, err := launch(s, context.Background(), cloud.JobEvent{
		Org: "hanzo", Provider: "forge", Repo: "hanzo-inc/cloud", ID: 9,
		Labels: []string{"linux-amd64"}, URL: "https://git.hanzo.ai", Token: "reg-token",
	})
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	job, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("job not created: %v", err)
	}
	if d := job.Object["spec"].(map[string]any)["activeDeadlineSeconds"]; d != int64(3*60*60) {
		t.Fatalf("activeDeadlineSeconds %v, want 10800: the runner and the forge end a job at three hours", d)
	}
}

// The autoscaler does not take a runner's node from under it: a runner evicted
// mid-job strands its task on the forge for three hours.
func TestTheAutoscalerLeavesARunnerItsNode(t *testing.T) {
	s := jobService(t)
	for _, ev := range []cloud.JobEvent{
		{Org: "hanzo", Provider: "forge", Repo: "hanzo-inc/cloud", ID: 12, Labels: []string{"linux-amd64"}, URL: "https://git.hanzo.ai", Token: "reg-token"},
		{Org: "hanzo", Provider: "github", Repo: "hanzoai/gui", ID: 13, Labels: []string{"linux-amd64"}, Token: "jit"},
	} {
		name, err := launch(s, context.Background(), ev)
		if err != nil {
			t.Fatalf("launch %s: %v", ev.Provider, err)
		}
		job, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Get(context.Background(), name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("job not created: %v", err)
		}
		meta := job.Object["spec"].(map[string]any)["template"].(map[string]any)["metadata"].(map[string]any)
		ann, _ := meta["annotations"].(map[string]any)
		if ann["cluster-autoscaler.kubernetes.io/safe-to-evict"] != "false" {
			t.Fatalf("%s runner pod annotations %v: the autoscaler may evict it mid-job", ev.Provider, ann)
		}
		if meta["labels"].(map[string]any)["hanzo.ai/runner"] != ev.Provider {
			t.Fatalf("%s runner pod lost its labels: %v", ev.Provider, meta["labels"])
		}
	}
}

func TestLaunchRendersAGitHubRunner(t *testing.T) {
	s := jobService(t)
	name, err := launch(s, context.Background(), cloud.JobEvent{
		Org: "hanzo", Provider: "github", Repo: "hanzoai/gui", ID: 7, Labels: []string{"hanzo-build-linux-amd64"}, Token: "jit",
	})
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	job, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("job not created: %v", err)
	}
	c := job.Object["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)
	var names []string
	for _, e := range c["env"].([]any) {
		names = append(names, e.(map[string]any)["name"].(string))
	}
	if strings.Join(names, ",") != "RUNNER_JITCONFIG,GIT_TERMINAL_PROMPT,RUNNER_NAME" {
		t.Fatalf("env %v", names)
	}
	if b := job.Object["spec"].(map[string]any)["backoffLimit"]; b != int64(0) {
		t.Fatalf("backoffLimit %v, want 0: a just-in-time registration is single-use", b)
	}
	// The queue loop's second runner for the same job is a second name, the one
	// its registration was minted under.
	name, err = launch(s, context.Background(), cloud.JobEvent{
		Org: "hanzo", Provider: "github", Repo: "hanzoai/gui", ID: 7, Labels: []string{"hanzo-build-linux-amd64"}, Token: "jit", Try: 2,
	})
	if err != nil || name != "runner-github-gui-7-r2" {
		t.Fatalf("try 2: %q, %v; want runner-github-gui-7-r2", name, err)
	}
}

// What a provider sends reaches a Job name and an env value, so every field is
// held to a hostname's alphabet before anything is created.
func TestLaunchRefusesWhatItCannotName(t *testing.T) {
	s := jobService(t)
	good := cloud.JobEvent{Org: "hanzo", Provider: "forge", Repo: "hanzoai/gui", ID: 1, Labels: []string{"ok"}, URL: "https://git.hanzo.ai", Token: "t"}
	for name, mutate := range map[string]func(*cloud.JobEvent){
		"no slash in repo":  func(e *cloud.JobEvent) { e.Repo = "gui" },
		"shell in repo":     func(e *cloud.JobEvent) { e.Repo = "hanzoai/gui;rm" },
		"space in label":    func(e *cloud.JobEvent) { e.Labels = []string{"a b"} },
		"no token":          func(e *cloud.JobEvent) { e.Token = "" },
		"no labels (forge)": func(e *cloud.JobEvent) { e.Labels = nil },
		"plain http forge":  func(e *cloud.JobEvent) { e.URL = "http://git" },
		"unknown provider":  func(e *cloud.JobEvent) { e.Provider = "gitlab" },
		"zero id":           func(e *cloud.JobEvent) { e.ID = 0 },
		"negative try":      func(e *cloud.JobEvent) { e.Try = -1 },
	} {
		ev := good
		mutate(&ev)
		if _, err := launch(s, context.Background(), ev); err == nil {
			t.Errorf("%s: launched", name)
		}
	}
}

// A runner is refused once the namespace's quota is full.
//
// The failure this prevents: one delivery became one kata microVM with no bound,
// so a busy repository put seven runners up at once and twelve across the
// cluster, 9-10 GB of guest RAM apiece, until the kernel started killing
// processes. The bound is the quota universe declares, read from the cluster.
func TestLaunchRefusesOverTheQuota(t *testing.T) {
	s := quotaService(t, runnerQuota("4", "", ""))
	ev := cloud.JobEvent{Provider: "github", Org: "hanzo", Repo: "hanzoai/gui", Token: "jit", Labels: []string{"hanzo-build-linux-amd64"}}
	for i := range 4 {
		ev.ID = int64(100 + i)
		if _, err := launch(s, context.Background(), ev); err != nil {
			t.Fatalf("runner %d of 4 refused early: %v", i+1, err)
		}
	}
	ev.ID = 999
	_, err := launch(s, context.Background(), ev)
	if !errors.Is(err, errTooManyRunners) || !strings.Contains(err.Error(), "quota hanzo-ci-quota pods") {
		t.Fatalf("over the quota must refuse with errTooManyRunners naming it, got %v", err)
	}
	if !errors.Is(err, cloud.ErrRunnerCapacity) {
		t.Fatalf("the refusal must be cloud.ErrRunnerCapacity, which receivers answer 202, got %v", err)
	}
	// The quota counts hanzo-ci; a deploy runner is outside its scope.
	ev.ID, ev.Labels = 1000, []string{"deploy-linux-amd64"}
	if _, err := launch(s, context.Background(), ev); err != nil {
		t.Fatalf("a deploy runner outside the quota's scope was refused: %v", err)
	}
}

// The forge holds at most half the quota, and GitHub may take the rest.
//
// A refused forge job stays in the forge's queue and starts on a later tick. A
// refused GitHub job is delivered again only a few times and only while there is
// room, and GitHub fails it after a day. cloud's own train keeps forge jobs
// queued most of the day, so a forge drained first held every slot and no GitHub
// workflow ran at all.
func TestTheForgeCannotHoldTheWholeQuota(t *testing.T) {
	s := quotaService(t, runnerQuota("6", "", ""))
	forge := cloud.JobEvent{
		Provider: "forge", Org: "hanzo", Repo: "hanzo/cloud",
		URL: "https://git.hanzo.ai", Token: "tok", Labels: []string{"hanzo-build-linux-amd64"},
	}
	for i := range 3 {
		forge.ID = int64(100 + i)
		if _, err := launch(s, context.Background(), forge); err != nil {
			t.Fatalf("forge runner %d of its 3 refused early: %v", i+1, err)
		}
	}
	forge.ID = 999
	if _, err := launch(s, context.Background(), forge); !errors.Is(err, errTooManyRunners) {
		t.Fatalf("a forge runner past half of 6 pods must be refused, got %v", err)
	}
	gh := cloud.JobEvent{Provider: "github", Org: "hanzo", Repo: "hanzoai/gui", Token: "jit", Labels: []string{"hanzo-build-linux-amd64"}}
	for i := range 3 {
		gh.ID = int64(200 + i)
		if _, err := launch(s, context.Background(), gh); err != nil {
			t.Fatalf("github runner %d of the 3 the forge left refused: %v", i+1, err)
		}
	}
}

// Forge runners of one architecture do not hold the forge's half of the other.
//
// Five arm64 legs of cloud's train sat Pending on a full arm64 node and held the
// forge's whole half, so every new amd64 forge job was refused while the amd64
// nodes were idle.
func TestArm64ForgeRunnersDoNotBlockAnAmd64ForgeJob(t *testing.T) {
	s := quotaService(t, runnerQuota("10", "", ""))
	ctx := context.Background()
	arm := cloud.JobEvent{
		Provider: "forge", Org: "hanzo", Repo: "hanzo-inc/cloud",
		URL: "https://git.hanzo.ai", Token: "tok", Labels: []string{"linux-arm64"},
	}
	for i := range 5 {
		arm.ID = int64(100 + i)
		if _, err := launch(s, ctx, arm); err != nil {
			t.Fatalf("arm64 runner %d of 5 refused: %v", i+1, err)
		}
	}
	arm.ID = 105
	if _, err := launch(s, ctx, arm); !errors.Is(err, errTooManyRunners) {
		t.Fatalf("a sixth arm64 forge runner must be refused, got %v", err)
	}
	amd := arm
	amd.ID, amd.Labels = 200, []string{"linux-amd64"}
	if _, err := launch(s, ctx, amd); err != nil {
		t.Fatalf("an amd64 forge job behind 5 arm64 runners must be admitted, got %v", err)
	}
}

func TestRunnerNode(t *testing.T) {
	for _, c := range []struct {
		labels []string
		arch   string
		refuse bool
	}{
		{labels: []string{"linux-amd64"}, arch: "amd64"},
		{labels: []string{"linux-arm64"}, arch: "arm64"},
		{labels: []string{"hanzo-build-linux-amd64"}, arch: "amd64"},
		{labels: []string{"ubuntu-latest"}, arch: ""},
		{labels: []string{"depot-ubuntu-24.04"}, arch: ""},
		{labels: []string{}, arch: ""},
		{labels: []string{"self-hosted", "linux-arm64"}, arch: "arm64"},
		{labels: []string{"macos-arm64"}, refuse: true},
		{labels: []string{"win-amd64"}, refuse: true},
		{labels: []string{"windows-latest"}, refuse: true},
		// GitHub's own spellings, in its own case.
		{labels: []string{"self-hosted", "Linux", "ARM64"}, arch: "arm64"},
		{labels: []string{"self-hosted", "Linux", "X64"}, arch: "amd64"},
		{labels: []string{"self-hosted", "macOS", "ARM64"}, refuse: true},
		{labels: []string{"self-hosted", "Windows", "X64"}, refuse: true},
		{labels: []string{"macos14"}, refuse: true},
		{labels: []string{"osx-arm64"}, refuse: true},
		{labels: []string{"self_hosted_mac"}, refuse: true},
		{labels: []string{"self-hosted", "M1"}, refuse: true},
		{labels: []string{"metal"}, refuse: true},
		{labels: []string{"cuda"}, refuse: true},
		{labels: []string{"rocm"}, refuse: true},
		{labels: []string{"win32"}, refuse: true},
		{labels: []string{"self-hosted", "windmill", "linux-arm64"}, arch: "arm64"},
		{labels: []string{"linux-win-cross"}, arch: ""},
	} {
		arch, err := runnerNode(c.labels)
		if c.refuse {
			if err == nil {
				t.Errorf("%v: wanted a refusal, got %q", c.labels, arch)
			}
			continue
		}
		if err != nil {
			t.Errorf("%v: %v", c.labels, err)
		} else if arch != c.arch {
			t.Errorf("%v: got %q, want %q", c.labels, arch, c.arch)
		}
	}
}

// TestRunnerNameIsAValidObjectName: a repository name is not an object name.
//
// `safeLabel` admits `_` on purpose — a repository may carry one — so the two
// alphabets differ, and the Job name has to be composed in Kubernetes's. It was
// composed in the repository's instead, which the API server refuses:
//
//	Job.batch "runner-factory-hanzoai_extension-3903" is invalid: metadata.name:
//	a lowercase RFC 1123 subdomain must consist of lowercase alphanumeric
//	characters, '-' or '.'
//
// The create failed and the webhook answered 500, so every repository with `_`
// in its name could never run CI at all. Three of them were stuck when this was
// found.
func TestRunnerNameIsAValidObjectName(t *testing.T) {
	// The API server's own rule for a Job name.
	rfc1123 := regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)

	for _, tc := range []struct{ in, want string }{
		{"hanzoai_extension", "hanzoai-extension"},
		{"hanzoai_universe", "hanzoai-universe"},
		{"Console", "console"},
		{"hanzo.ai", "hanzo.ai"},
		{"weird__name__", "weird--name"},
		{"_leading", "leading"},
	} {
		if got, want := cloud.RunnerName("forge", tc.in, 3903, 0), "runner-factory-"+tc.want+"-3903"; got != want {
			t.Errorf("RunnerName(%q) = %q, want %q", tc.in, got, want)
		}
	}

	// The composed name, which is what actually reaches the API server.
	for _, repo := range []string{"hanzoai_extension", "console", "hanzo.ai", "A_B_C", strings.Repeat("long_", 20)} {
		for try := range 10 {
			name := cloud.RunnerName("github", repo, 52011983745, try)
			if !rfc1123.MatchString(name) || len(name) > 63 {
				t.Errorf("Job name %q (repo %q) is not a valid object name", name, repo)
			}
		}
	}

	// A long repository is shortened and the id kept, so two of its jobs are two
	// names; a later try ends in -r<n>.
	long := strings.Repeat("a", 80)
	a, b := cloud.RunnerName("github", long, 52011983745, 0), cloud.RunnerName("github", long, 52011983746, 0)
	if a == b || !strings.HasSuffix(a, "-52011983745") || !strings.HasSuffix(b, "-52011983746") {
		t.Errorf("long repository: %q and %q, want each to end in its whole job id", a, b)
	}
	if got := cloud.RunnerName("github", long, 52011983745, 3); len(got) > 63 || !strings.HasSuffix(got, "-52011983745-r3") {
		t.Errorf("try 3 of a long repository: %q", got)
	}
	if got := cloud.RunnerName("github", "dev", 71, 1); got != "runner-github-dev-71-r1" {
		t.Errorf("try 1: %q, want runner-github-dev-71-r1", got)
	}
}

// A runner holds its node's room from the moment it is admitted, so a full node
// refuses the next runner of its architecture — and only of its architecture:
// amd64 runners queued on a full amd64 node once held every slot while the
// arm64 node sat idle. Binding a runner's pod moves its hold from the pin to the
// pod and changes nothing.
func TestAFullNodeRefusesOnlyItsOwnArchitecture(t *testing.T) {
	s := jobService(t)
	ctx := context.Background()
	ev := cloud.JobEvent{Provider: "github", Org: "hanzo", Repo: "hanzoai/gui", Token: "jit", Labels: []string{"linux-arm64"}}
	// dgx: 20 cores, 80% of them for runners, 1.5 a runner.
	for i := range 10 {
		ev.ID = int64(300 + i)
		name, err := launch(s, ctx, ev)
		if err != nil {
			t.Fatalf("arm64 runner %d of 10 refused: %v", i+1, err)
		}
		if i%2 == 0 {
			bind(t, s, name, "dgx")
		}
	}
	ev.ID = 999
	if _, err := launch(s, ctx, ev); !errors.Is(err, errTooManyRunners) || !strings.Contains(err.Error(), "dgx: no room for cpu") {
		t.Fatalf("an eleventh arm64 runner on a full dgx must be refused for room, got %v", err)
	}
	ev.ID, ev.Labels = 1000, []string{"linux-amd64"}
	if _, err := launch(s, ctx, ev); err != nil {
		t.Fatalf("an amd64 runner was refused behind a full arm64 node: %v", err)
	}
}

// bind stands in for the Job controller and the scheduler: runner Job name's pod,
// with the Job's template, is made and placed on node.
func bind(t *testing.T, s *cloud.Service[state], name, node string) {
	t.Helper()
	job, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("bind %s: %v", name, err)
	}
	spec, _, _ := unstructured.NestedMap(job.Object, "spec", "template", "spec")
	spec["nodeName"] = node
	pod := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{
			"name": name + "-pod", "namespace": "hanzo",
			"labels": map[string]any{"hanzo.ai/runner": job.GetLabels()["hanzo.ai/runner"], "job-name": name, "batch.kubernetes.io/job-name": name},
		},
		"spec": spec,
	}}
	if _, err := s.State.k8s.dyn.Resource(k8s.Pods).Namespace("hanzo").Create(context.Background(), pod, metav1.CreateOptions{}); err != nil {
		t.Fatalf("bind %s: %v", name, err)
	}
}
