package platform

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"hanzo.ai/cloud/sdk"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

func mkRuntimeClass(name string) *unstructured.Unstructured {
	handler := runtimeHandlerFor(name)
	if handler == "" {
		handler = name
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "node.k8s.io/v1",
		"kind":       "RuntimeClass",
		"metadata":   map[string]any{"name": name},
		"handler":    handler,
	}}
}

// Every runner, client, artifact and companion container is fully confined. The
// one exception is daemon, the container that runs buildkitd (empty when the pod
// runs none): it carries exactly what rootlesskit needs, and only in kata-clh.
// The pod-level profiles stay RuntimeDefault, so every companion inherits them.
func assertHardenedPod(t *testing.T, label string, job *unstructured.Unstructured, wantRuntime, daemon string) {
	t.Helper()
	pod := podSpec(job.Object)
	if err := microVMOnly(pod); err != nil {
		t.Errorf("%s: microVMOnly refuses the spec: %v", label, err)
	}

	rc, _ := pod["runtimeClassName"].(string)
	if !microVMClasses[rc] || rc != wantRuntime {
		t.Errorf("%s: runtimeClassName = %q, want %q", label, rc, wantRuntime)
	}
	wantNodeLabel := microVMNodeLabelFor(wantRuntime)
	if sel, _, _ := unstructured.NestedString(pod, "nodeSelector", wantNodeLabel); sel != "true" {
		t.Errorf("%s: expected required microVM node label %s, got %q", label, wantNodeLabel, sel)
	}

	if auto, found, _ := unstructured.NestedBool(pod, "automountServiceAccountToken"); !found || auto {
		t.Errorf("%s: automountServiceAccountToken = %v (found=%v), want false", label, auto, found)
	}
	for _, hostField := range []string{"hostNetwork", "hostPID", "hostIPC"} {
		if v, found, _ := unstructured.NestedBool(pod, hostField); !found || v {
			t.Errorf("%s: %s = %v (found=%v), want false", label, hostField, v, found)
		}
	}
	if vols, _, _ := unstructured.NestedSlice(pod, "volumes"); len(vols) > 0 {
		for _, v := range vols {
			vm := v.(map[string]any)
			if _, hasHostPath := vm["hostPath"]; hasHostPath {
				t.Errorf("%s: volume %v uses forbidden hostPath", label, vm["name"])
			}
		}
	}
	if nonRoot, found, _ := unstructured.NestedBool(pod, "securityContext", "runAsNonRoot"); !found || !nonRoot {
		t.Errorf("%s: pod securityContext.runAsNonRoot = %v (found=%v), want true", label, nonRoot, found)
	}
	checkProfiles := func(name string, parent map[string]any) {
		for _, field := range []string{"seccompProfile", "appArmorProfile"} {
			if got, _, _ := unstructured.NestedString(parent, "securityContext", field, "type"); got != "RuntimeDefault" {
				t.Errorf("%s/%s: %s.type = %q, want RuntimeDefault", label, name, field, got)
			}
		}
	}
	checkProfiles("pod", pod)
	if ann, _, _ := unstructured.NestedStringMap(job.Object, "spec", "template", "metadata", "annotations"); ann != nil {
		for k, v := range ann {
			if (strings.Contains(strings.ToLower(k), "apparmor") || strings.Contains(strings.ToLower(k), "seccomp")) && strings.EqualFold(v, "unconfined") {
				t.Errorf("%s: forbidden unconfined annotation %s=%s", label, k, v)
			}
		}
	}

	checkContainer := func(kind string, raw any) {
		c := raw.(map[string]any)
		cname, _ := c["name"].(string)
		sc, ok := c["securityContext"].(map[string]any)
		if !ok {
			t.Errorf("%s/%s(%s): missing securityContext", label, kind, cname)
			return
		}
		if priv, found, _ := unstructured.NestedBool(sc, "privileged"); !found || priv {
			t.Errorf("%s/%s(%s): privileged = %v (found=%v), want false", label, kind, cname, priv, found)
		}
		if nonRoot, found, _ := unstructured.NestedBool(sc, "runAsNonRoot"); !found || !nonRoot {
			t.Errorf("%s/%s(%s): runAsNonRoot = %v (found=%v), want true", label, kind, cname, nonRoot, found)
		}
		if cname == "runner" {
			if uid, found, _ := unstructured.NestedInt64(sc, "runAsUser"); !found || uid != runnerUID {
				t.Errorf("%s/%s(%s): runAsUser = %d (found=%v), want %d", label, kind, cname, uid, found, runnerUID)
			}
			if gid, found, _ := unstructured.NestedInt64(sc, "runAsGroup"); !found || gid != runnerGID {
				t.Errorf("%s/%s(%s): runAsGroup = %d (found=%v), want %d", label, kind, cname, gid, found, runnerGID)
			}
		}
		if cname == "push" {
			if uid, found, _ := unstructured.NestedInt64(sc, "runAsUser"); !found || uid != pushUID {
				t.Errorf("%s/%s(%s): runAsUser = %d (found=%v), want %d", label, kind, cname, uid, found, pushUID)
			}
			if gid, found, _ := unstructured.NestedInt64(sc, "runAsGroup"); !found || gid != pushGID {
				t.Errorf("%s/%s(%s): runAsGroup = %d (found=%v), want %d", label, kind, cname, gid, found, pushGID)
			}
		}
		flags := ""
		envs, _, _ := unstructured.NestedSlice(c, "env")
		for _, env := range envs {
			if e := env.(map[string]any); e["name"] == "BUILDKITD_FLAGS" {
				flags, _ = e["value"].(string)
			}
		}
		if cname == daemon {
			assertRootless(t, label+"/"+kind+"("+cname+")", sc, flags)
			return
		}
		if flags != "" {
			t.Errorf("%s/%s(%s): BUILDKITD_FLAGS = %q on a container that runs no buildkitd", label, kind, cname, flags)
		}
		if ape, found, _ := unstructured.NestedBool(sc, "allowPrivilegeEscalation"); !found || ape {
			t.Errorf("%s/%s(%s): allowPrivilegeEscalation = %v (found=%v), want false", label, kind, cname, ape, found)
		}
		if drop, _, _ := unstructured.NestedStringSlice(sc, "capabilities", "drop"); !slices.Equal(drop, []string{"ALL"}) {
			t.Errorf("%s/%s(%s): capabilities.drop = %v, want [ALL]", label, kind, cname, drop)
		}
		if _, added, _ := unstructured.NestedFieldNoCopy(sc, "capabilities", "add"); added {
			t.Errorf("%s/%s(%s): capabilities must not be added", label, kind, cname)
		}
		checkProfiles(cname, c)
	}
	if inits, _, _ := unstructured.NestedSlice(pod, "initContainers"); len(inits) > 0 {
		for _, ic := range inits {
			checkContainer("initContainer", ic)
		}
	}
	cs, _, _ := unstructured.NestedSlice(pod, "containers")
	if len(cs) == 0 {
		t.Fatalf("%s: pod has zero containers", label)
	}
	for _, c := range cs {
		checkContainer("container", c)
	}
	if daemon != "" && !seen(pod, daemon) {
		t.Errorf("%s: no container %q runs buildkitd", label, daemon)
	}
	if es, _, _ := unstructured.NestedSlice(pod, "ephemeralContainers"); len(es) != 0 {
		t.Errorf("%s: unexpected ephemeral containers", label)
	}
}

func TestCIRunnerPodHardeningAndFactoryPrefix(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name         string
		provider     string
		wantPrefix   string
		classes      []string
		envOverride  string
		wantRuntime  string
		labels       []string
		wantRunnerLb string
	}{
		{
			name:         "factory provider uses canonical vm over visor",
			provider:     "factory",
			wantPrefix:   "runner-factory-",
			classes:      []string{"visor", vmRuntime},
			wantRuntime:  vmRuntime,
			labels:       []string{"linux-amd64"},
			wantRunnerLb: "factory",
		},
		{
			name:         "legacy forge provider maps to runner-factory- prefix and uses canonical vm",
			provider:     "forge",
			wantPrefix:   "runner-factory-",
			classes:      []string{"visor", vmRuntime},
			wantRuntime:  vmRuntime,
			labels:       []string{"linux-arm64"},
			wantRunnerLb: "forge",
		},
		{
			name:         "github provider uses explicitly required vm class",
			provider:     "github",
			wantPrefix:   "runner-github-",
			classes:      []string{vmRuntime, "visor"},
			envOverride:  vmRuntime,
			wantRuntime:  vmRuntime,
			labels:       []string{"hanzo-build-linux-amd64"},
			wantRunnerLb: "github",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(runnerRuntimeEnv, tc.envOverride)
			s := runnerService(t, tc.classes...)
			name, err := launch(s, ctx, cloud.JobEvent{
				Org: "hanzo", Provider: tc.provider, Repo: "hanzoai/cloud", ID: 9001,
				Labels: tc.labels, URL: "https://factory.hanzo.ai", Token: "reg-token",
			})
			if err != nil {
				t.Fatalf("launch: %v", err)
			}
			if !strings.HasPrefix(name, tc.wantPrefix) {
				t.Errorf("runner job name = %q, want prefix %q", name, tc.wantPrefix)
			}
			job, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("get job: %v", err)
			}
			assertHardenedPod(t, tc.name, job, tc.wantRuntime, "")
			// Verify pod label still matches NetworkPolicy selector (hanzo.ai/runner Exists).
			podLabels, _, _ := unstructured.NestedStringMap(job.Object, "spec", "template", "metadata", "labels")
			if podLabels["hanzo.ai/runner"] != tc.wantRunnerLb {
				t.Errorf("pod label hanzo.ai/runner = %q, want %q", podLabels["hanzo.ai/runner"], tc.wantRunnerLb)
			}
			// Verify runner UID matches unified Native Hanzo OS Runner non-root user (1000).
			uid, _, _ := unstructured.NestedInt64(podSpec(job.Object), "securityContext", "runAsUser")
			if uid != runnerUID {
				t.Errorf("runner runAsUser = %d, want %d", uid, runnerUID)
			}
		})
	}
}

func TestBuildKitAndArtifactPodHardening(t *testing.T) {
	publishing(t)
	ctx := context.Background()

	t.Run("estate runner spec", func(t *testing.T) {
		t.Setenv(buildRuntimeEnv, "")
		k := fakeK8s()
		job := k.buildJobSpec(estate, "pf-runner-est", "bld_est", "hanzo", "runner", "push-hanzoai", "",
			[]any{runnerBinPath, "oci-push"}, defaultArch, nil)
		assertHardenedPod(t, "estate-runner", job, microVMRuntime, "")
	})

	t.Run("estate runner with native IAM factory-identity initContainer", func(t *testing.T) {
		t.Setenv(buildRuntimeEnv, "")
		k := fakeK8s()
		job := k.buildJobSpec(estate, "pf-runner-iam", "bld_iam", "hanzo", "runner", "push-hanzoai", "",
			[]any{runnerBinPath, "oci-push"}, defaultArch, []solveSecret{forgeRead, registryRead})
		if inits, _ := podSpec(job.Object)["initContainers"].([]any); len(inits) == 0 || inits[0].(map[string]any)["name"] != "factory-identity" {
			t.Fatal("an estate build handed Hanzo Factory carries no factory-identity init container")
		}
		assertHardenedPod(t, "estate-runner-iam", job, microVMRuntime, "")
		// Ensure projected SA token volume is mounted ONLY in factory-identity, NEVER in runner.
		buildCtr := podSpec(job.Object)["containers"].([]any)[0].(map[string]any)
		for _, vm := range buildCtr["volumeMounts"].([]any) {
			if vm.(map[string]any)["name"] == "factory-assertion" {
				t.Fatal("runner container must never mount factory-assertion SA token")
			}
		}
	})

	t.Run("customer runner + oci-push spec", func(t *testing.T) {
		t.Setenv(buildRuntimeEnv, "")
		k := fakeK8s()
		job := k.buildJobSpec(customer, "pf-runner-cust", "bld_cust", "acme", "app", "push-hanzoai",
			"ghcr.io/hanzoai/app:v1", []any{runnerBinPath, "oci-push"}, defaultArch, nil)
		assertHardenedPod(t, "customer-runner", job, microVMRuntime, "")
	})

	t.Run("multi-arch index spec", func(t *testing.T) {
		t.Setenv(buildRuntimeEnv, "")
		k := fakeK8s()
		job := k.buildJobSpec(estate, "pf-runner-idx", "bld_idx", "hanzo", "runner", "push-hanzoai", "ghcr.io/hanzoai/app:v1",
			indexCmd("ghcr.io/hanzoai/app:v1", []string{"linux/amd64", "linux/arm64"}), "", nil)
		assertHardenedPod(t, "index-runner", job, microVMRuntime, "")
	})

	t.Run("artifact build spec", func(t *testing.T) {
		t.Setenv(buildRuntimeEnv, "")
		k := fakeK8s()
		bins := []binarySpec{{Name: "cloud", Image: "golang:1.25", Main: "./cmd/cloud"}}
		job := k.artifactJobSpec("pf-artifact-1", estate, "hanzo", "https://github.com/hanzoai/cloud", "main", "v1.0.0",
			"https://s3.hanzo.ai/bin", "http://s3.hanzo.svc:9000/bin", bins)
		assertHardenedPod(t, "artifact-build", job, microVMRuntime, "")
	})

	t.Run("launchDirectBuild requires canonical vm runtime (opt-in visor for local DX, zero runsc/kata)", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			classes     []runtime.Object
			envOverride string
			wantRuntime string
			wantErr     bool
		}{
			{"prefers canonical vm over visor", []runtime.Object{mkRuntimeClass("visor"), mkRuntimeClass(vmRuntime)}, "", vmRuntime, false},
			{"refuses visor only when unset", []runtime.Object{mkRuntimeClass("visor")}, "", "", true},
			{"refuses microvm alias only", []runtime.Object{mkRuntimeClass("microvm")}, "", "", true},
			{"refuses retired runsc even when present", []runtime.Object{mkRuntimeClass("runsc")}, "runsc", "", true},
			{"refuses explicit microvm alias", []runtime.Object{mkRuntimeClass("microvm"), mkRuntimeClass(vmRuntime)}, "microvm", "", true},
			{"refuses legacy kata-clh even when present", []runtime.Object{mkRuntimeClass("kata-clh")}, "kata-clh", "", true},
			{"refuses legacy kata-fc even when present", []runtime.Object{mkRuntimeClass("kata-fc")}, "kata-fc", "", true},
			{"refuses legacy kvm alias", []runtime.Object{mkRuntimeClass("kvm")}, "kvm", "", true},
			{"refuses legacy hanzo-vm alias", []runtime.Object{mkRuntimeClass("hanzo-vm")}, "hanzo-vm", "", true},
			{"accepts explicit vm", []runtime.Object{mkRuntimeClass(vmRuntime)}, vmRuntime, vmRuntime, false},
			{"refuses missing vm override", []runtime.Object{mkRuntimeClass("visor")}, vmRuntime, "", true},
			{"refuses launch when no sandbox runtime installed", nil, "", "", true},
			{"refuses forbidden runc override", []runtime.Object{mkRuntimeClass("visor")}, "runc", "", true},
			{"refuses forbidden qemu override", []runtime.Object{mkRuntimeClass("visor")}, "kata-qemu", "", true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv(buildRuntimeEnv, tc.envOverride)
				k := fakeK8sRaw(tc.classes...)
				jobName, err := k.launchDirectBuild(ctx, estate, "hanzo", "", "https://github.com/hanzoai/app", "main",
					"ghcr.io/hanzoai/app:v1", "Dockerfile", "", "", "bld_sec", nil, nil)
				if tc.wantErr {
					if err == nil {
						t.Fatalf("expected error, got job %q", jobName)
					}
					return
				}
				if err != nil {
					t.Fatalf("launchDirectBuild: %v", err)
				}
				job, err := k.dyn.Resource(jobsGVR).Namespace(k.buildNS).Get(ctx, jobName, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("get job: %v", err)
				}
				assertHardenedPod(t, tc.name, job, tc.wantRuntime, "")
			})
		}
	})
}

func TestSandboxRuntimeRejectsUnprotectedAndRetired(t *testing.T) {
	ctx := context.Background()
	for _, bad := range []string{"runc", "runsc", "hanzo-vm", "kvm", "default", "default-runc", "qemu", "kata-qemu", "kata-clh", "kata-fc", "gvisor", "microvm", "unknown"} {
		t.Run("runner/"+bad, func(t *testing.T) {
			t.Setenv(runnerRuntimeEnv, bad)
			s := runnerService(t, vmRuntime, bad)
			if _, err := launch(s, ctx, cloud.JobEvent{
				Org: "hanzo", Provider: "factory", Repo: "hanzoai/cloud", ID: 123,
				Labels: []string{"linux-amd64"}, URL: "https://factory.hanzo.ai", Token: "tok",
			}); err == nil {
				t.Fatalf("runner launch accepted forbidden runtime %q", bad)
			}
		})
	}
}

// An operator may misconfigure the handler even when the class name is right.
// Never create a Job or credential on any of these failures.
func TestSandboxRuntimeFailsClosedBeforeCreation(t *testing.T) {
	for _, tc := range []struct {
		name        string
		handler     string
		lookupFails bool
	}{
		{"wrong handler", "runc", false},
		{"wrong handler name equals class", vmRuntime, false},
		{"unavailable API", vmHandler, true},
		{"missing handler", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			t.Setenv(buildRuntimeEnv, "")
			t.Setenv(runnerRuntimeEnv, "")
			s := runnerService(t)
			rc := mkRuntimeClass(vmRuntime)
			if tc.handler == "" {
				delete(rc.Object, "handler")
			} else {
				rc.Object["handler"] = tc.handler
			}
			k := fakeK8sRaw(rc, mkRuntimeClass("visor"), mkRuntimeClass("microvm"))
			s.State.k8s = k
			dyn := k.dyn.(*dynamicfake.FakeDynamicClient)
			if tc.lookupFails {
				dyn.PrependReactor("*", "runtimeclasses", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("runtimeclass lookup failed")
				})
			}
			if _, err := launch(s, ctx, cloud.JobEvent{
				Org: "hanzo", Provider: "factory", Repo: "hanzoai/cloud", ID: 123,
				Labels: []string{"linux-amd64"}, URL: "https://factory.hanzo.ai", Token: "tok",
			}); err == nil || !strings.Contains(err.Error(), "RuntimeClass") {
				t.Fatalf("runner must reject an unverifiable class, got %v", err)
			}
			if _, err := k.launchDirectBuild(ctx, estate, "hanzo", "", "https://github.com/hanzoai/app", "main",
				"ghcr.io/hanzoai/app:v1", "Dockerfile", "", "", "bld_sec", nil, nil); err == nil || !strings.Contains(err.Error(), "RuntimeClass") {
				t.Fatalf("build must reject an unverifiable class, got %v", err)
			}
			for _, a := range dyn.Actions() {
				if a.GetVerb() == "create" && (a.GetResource().Resource == "jobs" || a.GetResource().Resource == "secrets") {
					t.Errorf("unexpected creation of %s", a.GetResource().Resource)
				}
			}
		})
	}
}

// assertRootless pins what the buildkitd container may hold, field by field, so a
// widening of rootlessContext fails here rather than passing as "unconfined".
// Each value is one rootlesskit needs (rootlessContext): file-capability
// newuidmap/newgidmap need SETUID/SETGID in the bounding set and no_new_privs
// off, and the namespace setup needs seccomp and AppArmor out of the way.
func assertRootless(t *testing.T, label string, sc map[string]any, flags string) {
	t.Helper()
	if priv, found, _ := unstructured.NestedBool(sc, "privileged"); !found || priv {
		t.Errorf("%s: privileged = %v (found=%v), want false", label, priv, found)
	}
	if ape, found, _ := unstructured.NestedBool(sc, "allowPrivilegeEscalation"); !found || !ape {
		t.Errorf("%s: allowPrivilegeEscalation = %v (found=%v), want true: no_new_privs strips newuidmap's file capabilities", label, ape, found)
	}
	if drop, _, _ := unstructured.NestedStringSlice(sc, "capabilities", "drop"); !slices.Equal(drop, []string{"ALL"}) {
		t.Errorf("%s: capabilities.drop = %v, want [ALL]", label, drop)
	}
	if add, _, _ := unstructured.NestedStringSlice(sc, "capabilities", "add"); !slices.Equal(add, []string{"SETUID", "SETGID"}) {
		t.Errorf("%s: capabilities.add = %v, want exactly [SETUID SETGID]", label, add)
	}
	for _, field := range []string{"seccompProfile", "appArmorProfile"} {
		if got, _, _ := unstructured.NestedString(sc, field, "type"); got != "Unconfined" {
			t.Errorf("%s: %s.type = %q, want Unconfined", label, field, got)
		}
	}
	if flags != "--oci-worker-no-process-sandbox" {
		t.Errorf("%s: BUILDKITD_FLAGS = %q, want --oci-worker-no-process-sandbox", label, flags)
	}
}

// seen reports whether the pod has a container or init container named name.
func seen(pod map[string]any, name string) bool {
	for _, field := range []string{"initContainers", "containers"} {
		cs, _ := pod[field].([]any)
		for _, c := range cs {
			if c.(map[string]any)["name"] == name {
				return true
			}
		}
	}
	return false
}

// Every native hanzo-vm build spec (estate, index, customer, artifact) runs
// strictly confined under RuntimeClass vm, and any relaxation is refused the
// moment a pod leaves RuntimeClass vm. A privileged pod is refused everywhere.
func TestRootlessBuildkitOnlyInsideKata(t *testing.T) {
	t.Setenv(buildRuntimeEnv, "")
	k := fakeK8s()
	specs := map[string]*unstructured.Unstructured{
		"estate": k.buildJobSpec(estate, "pf-runner-e", "bld_e", "hanzo", "runner", "push-hanzoai", "",
			[]any{runnerBinPath, "oci-push"}, defaultArch, nil),
		"index": k.buildJobSpec(estate, "pf-runner-i", "bld_i", "hanzo", "runner", "push-hanzoai", "ghcr.io/hanzoai/app:v1",
			indexCmd("ghcr.io/hanzoai/app:v1", []string{"linux/amd64", "linux/arm64"}), "", nil),
	}
	customerSpec := k.buildJobSpec(customer, "pf-runner-c", "bld_c", "acme", "app", "push-hanzoai",
		"ghcr.io/hanzoai/app:v1", []any{runnerBinPath, "oci-push"}, defaultArch, nil)
	t.Run("a customer's solve relaxes nothing", func(t *testing.T) {
		assertHardenedPod(t, "customer", customerSpec, microVMRuntime, "")
	})
	for name, job := range specs {
		t.Run(name, func(t *testing.T) {
			assertHardenedPod(t, name, job, microVMRuntime, "")

			// Relaxing SETUID/SETGID + Unconfined is admitted ONLY inside RuntimeClass vm,
			// and refused on runc, kata-fc, or an omitted runtimeClassName.
			relaxed := job.DeepCopy()
			rc := podSpec(relaxed.Object)["containers"].([]any)[0].(map[string]any)["securityContext"].(map[string]any)
			rc["allowPrivilegeEscalation"] = true
			rc["capabilities"] = map[string]any{"drop": []any{"ALL"}, "add": []any{"SETUID", "SETGID"}}
			rc["seccompProfile"] = map[string]any{"type": "Unconfined"}
			rc["appArmorProfile"] = map[string]any{"type": "Unconfined"}
			if err := microVMOnly(podSpec(relaxed.Object)); err != nil {
				t.Fatalf("relaxed container inside vm: microVMOnly = %v", err)
			}

			off := relaxed.DeepCopy()
			podSpec(off.Object)["runtimeClassName"] = "runc"
			if err := microVMOnly(podSpec(off.Object)); err == nil || !strings.Contains(err.Error(), "runner") {
				t.Errorf("relaxed container on runc: microVMOnly = %v, want a refusal naming the container", err)
			}
			fc := relaxed.DeepCopy()
			podSpec(fc.Object)["runtimeClassName"] = "kata-fc"
			if err := microVMOnly(podSpec(fc.Object)); err == nil || !strings.Contains(err.Error(), "runner") {
				t.Errorf("relaxed container under kata-fc: microVMOnly = %v, want a refusal naming the container", err)
			}
			gone := relaxed.DeepCopy()
			delete(podSpec(gone.Object), "runtimeClassName")
			if err := microVMOnly(podSpec(gone.Object)); err == nil {
				t.Error("relaxed container with no runtime class: microVMOnly accepted it")
			}
		})
	}

	t.Run("confined pods are admitted on any runtime", func(t *testing.T) {
		estateConfined := specs["estate"].DeepCopy()
		artifact := k.artifactJobSpec("pf-artifact-x", estate, "hanzo", "https://github.com/hanzoai/cloud", "main", "v1.0.0",
			"https://s3.hanzo.ai/bin", "http://s3.hanzo.svc:9000/bin", []binarySpec{{Name: "cloud", Image: "golang:1.25", Main: "./cmd/cloud"}})
		for name, job := range map[string]*unstructured.Unstructured{"estate": estateConfined, "customer": customerSpec.DeepCopy(), "artifact": artifact} {
			podSpec(job.Object)["runtimeClassName"] = "runc"
			if err := microVMOnly(podSpec(job.Object)); err != nil {
				t.Errorf("%s relaxes nothing, microVMOnly = %v", name, err)
			}
		}
	})

	t.Run("a companion that relaxes is refused off kata", func(t *testing.T) {
		job := customerSpec.DeepCopy()
		pod := podSpec(job.Object)
		pod["runtimeClassName"] = "runc"
		build := pod["initContainers"].([]any)[0].(map[string]any)
		build["securityContext"] = hardenedContainerSecurityContext(runnerUID, runnerGID)
		build["env"] = []any{}
		if err := microVMOnly(pod); err != nil {
			t.Fatalf("every container confined: microVMOnly = %v", err)
		}
		push := pod["containers"].([]any)[0].(map[string]any)
		push["securityContext"].(map[string]any)["allowPrivilegeEscalation"] = true
		if err := microVMOnly(pod); err == nil || !strings.Contains(err.Error(), "push") {
			t.Errorf("push with privilege escalation on runc: microVMOnly = %v, want a refusal naming push", err)
		}
	})

	t.Run("the microVM relaxes no more than rootlesskit needs", func(t *testing.T) {
		cases := map[string]func(pod, sc map[string]any){
			"another capability": func(_, sc map[string]any) {
				sc["capabilities"].(map[string]any)["add"] = []any{"SETUID", "SETGID", "SYS_ADMIN"}
			},
			"drop not ALL": func(_, sc map[string]any) {
				sc["capabilities"].(map[string]any)["drop"] = []any{"NET_RAW"}
			},
			"Localhost seccomp": func(_, sc map[string]any) {
				sc["seccompProfile"] = map[string]any{"type": "Localhost", "localhostProfile": "allow-all.json"}
			},
			"root": func(_, sc map[string]any) { sc["runAsUser"] = int64(0) },
			"pod-level Unconfined": func(pod, _ map[string]any) {
				pod["securityContext"].(map[string]any)["seccompProfile"] = map[string]any{"type": "Unconfined"}
			},
			"hostNetwork":    func(pod, _ map[string]any) { pod["hostNetwork"] = true },
			"hostIPC":        func(pod, _ map[string]any) { pod["hostIPC"] = true },
			"unmasked /proc": func(_, sc map[string]any) { sc["procMount"] = "Unmasked" },
			"hostPath": func(pod, _ map[string]any) {
				pod["volumes"] = append(pod["volumes"].([]any), map[string]any{"name": "host", "hostPath": map[string]any{"path": "/"}})
			},
		}
		for name, relax := range cases {
			job := specs["estate"].DeepCopy()
			pod := podSpec(job.Object)
			relax(pod, pod["containers"].([]any)[0].(map[string]any)["securityContext"].(map[string]any))
			if err := microVMOnly(pod); err == nil {
				t.Errorf("%s under kata-clh: microVMOnly admitted it", name)
			}
		}
	})

	// The spec is read as the API server reads it, so a field carried by an
	// unexpected Go type is checked like any other.
	t.Run("an unexpected Go type hides nothing", func(t *testing.T) {
		confined := func() map[string]any {
			return map[string]any{
				"runtimeClassName": "runc",
				"securityContext": map[string]any{"runAsNonRoot": true,
					"seccompProfile": map[string]any{"type": "RuntimeDefault"}, "appArmorProfile": map[string]any{"type": "RuntimeDefault"}},
				"containers": []any{map[string]any{"name": "app", "securityContext": hardenedContainerSecurityContext(1000, 1000)}},
			}
		}
		if err := microVMOnly(confined()); err != nil {
			t.Fatalf("a confined pod on runc: microVMOnly = %v", err)
		}
		container := func(pod map[string]any) map[string]any {
			return pod["containers"].([]any)[0].(map[string]any)["securityContext"].(map[string]any)
		}
		cases := map[string]func(pod map[string]any){
			"privileged containers as []map[string]any": func(pod map[string]any) {
				pod["containers"] = []map[string]any{{"name": "app", "securityContext": map[string]any{"privileged": true}}}
			},
			"hostPath volumes as []map[string]any": func(pod map[string]any) {
				pod["volumes"] = []map[string]any{{"name": "host", "hostPath": map[string]any{"path": "/"}}}
			},
			"capabilities added as []string": func(pod map[string]any) {
				container(pod)["capabilities"] = map[string]any{"drop": []any{"ALL"}, "add": []string{"SYS_ADMIN", "SYS_PTRACE"}}
			},
			"runAsUser int32(0) with runAsNonRoot unset": func(pod map[string]any) {
				delete(container(pod), "runAsNonRoot")
				container(pod)["runAsUser"] = int32(0)
			},
			"runAsUser uint32(0)":   func(pod map[string]any) { container(pod)["runAsUser"] = uint32(0) },
			"pod fsGroup uint64(0)": func(pod map[string]any) { pod["securityContext"].(map[string]any)["fsGroup"] = uint64(0) },
			"pod supplementalGroups []int32{0}": func(pod map[string]any) {
				pod["securityContext"].(map[string]any)["supplementalGroups"] = []int32{0}
			},
			"a spec that does not decode": func(pod map[string]any) { pod["containers"] = "app" },
		}
		for name, edit := range cases {
			pod := confined()
			edit(pod)
			if err := microVMOnly(pod); err == nil {
				t.Errorf("%s: microVMOnly admitted it", name)
			}
		}
	})

	t.Run("privileged is refused inside kata too", func(t *testing.T) {
		job := specs["estate"].DeepCopy()
		c := podSpec(job.Object)["containers"].([]any)[0].(map[string]any)
		c["securityContext"].(map[string]any)["privileged"] = true
		if err := microVMOnly(podSpec(job.Object)); err == nil || !strings.Contains(err.Error(), "privileged") {
			t.Errorf("privileged buildkit under kata-clh: microVMOnly = %v, want a refusal", err)
		}
	})
}

// createBuildJob is the one place a build Job is created, so the refusal holds
// there: it sets the verified class itself, and a spec that reaches the host
// creates nothing on any class.
func TestCreateBuildJobRefusesHostReach(t *testing.T) {
	ctx := context.Background()
	t.Setenv(buildRuntimeEnv, "")
	k := fakeK8sRaw(mkRuntimeClass(vmRuntime))
	job := k.buildJobSpec(estate, "pf-runner-off", "bld_off", "hanzo", "runner", "push-hanzoai", "",
		[]any{runnerBinPath, "oci-push"}, defaultArch, nil)
	pod := podSpec(job.Object)
	pod["volumes"] = append(pod["volumes"].([]any), map[string]any{"name": "host", "hostPath": map[string]any{"path": "/"}})
	if _, err := k.createBuildJob(ctx, job); err == nil || !strings.Contains(err.Error(), "hostPath") {
		t.Fatalf("createBuildJob = %v, want a refusal naming the hostPath", err)
	}
	for _, a := range k.dyn.(*dynamicfake.FakeDynamicClient).Actions() {
		if a.GetVerb() == "create" {
			t.Errorf("unexpected create of %s", a.GetResource().Resource)
		}
	}

	ok := k.buildJobSpec(estate, "pf-runner-on", "bld_on", "hanzo", "runner", "push-hanzoai", "",
		[]any{runnerBinPath, "oci-push"}, defaultArch, nil)
	if _, err := k.createBuildJob(ctx, ok); err != nil {
		t.Fatalf("createBuildJob of the door's own spec: %v", err)
	}
}

func TestCanonicalHanzoVMRuntimePolicy(t *testing.T) {
	t.Run("desiredSandboxRuntime allows only canonical vm and refuses visor/runsc/kata", func(t *testing.T) {
		for _, tc := range []struct {
			in, want string
		}{
			{"", vmRuntime},
			{vmRuntime, vmRuntime},
		} {
			t.Setenv(runnerRuntimeEnv, tc.in)
			t.Setenv(buildRuntimeEnv, tc.in)
			got, err := desiredSandboxRuntime(runnerRuntimeEnv)
			if err != nil || got != tc.want {
				t.Fatalf("runnerRuntimeEnv=%q: got (%q, %v), want (%q, nil)", tc.in, got, err, tc.want)
			}
			gotBuild, err := desiredSandboxRuntime(buildRuntimeEnv)
			if err != nil || gotBuild != tc.want {
				t.Fatalf("buildRuntimeEnv=%q: got (%q, %v), want (%q, nil)", tc.in, gotBuild, err, tc.want)
			}
		}
		for _, retired := range []string{"visor", "hanzo-vm", "runsc", "gvisor", "kvm", "kata-clh", "kata-fc", "runc"} {
			t.Setenv(runnerRuntimeEnv, retired)
			t.Setenv(buildRuntimeEnv, retired)
			if g, err := desiredSandboxRuntime(runnerRuntimeEnv); err == nil || g != "" {
				t.Fatalf("runnerRuntimeEnv=%s should be refused, got (%q, %v)", retired, g, err)
			}
			if g, err := desiredSandboxRuntime(buildRuntimeEnv); err == nil || g != "" {
				t.Fatalf("buildRuntimeEnv=%s should be refused, got (%q, %v)", retired, g, err)
			}
		}
	})

	t.Run("vm nodeSelector requires hanzo.ai/kvm=true", func(t *testing.T) {
		sel := microVMNodeSelectorFor(vmRuntime)
		if sel[microVMNodeLabel] != "true" || len(sel) != 1 {
			t.Fatalf("microVMNodeSelectorFor(vm) = %v, want %s=true", sel, microVMNodeLabel)
		}
	})

	t.Run("SANDBOX_APPARMOR_PROFILE=Unconfined omits appArmorProfile and non-vm refuses relaxation", func(t *testing.T) {
		t.Setenv("SANDBOX_APPARMOR_PROFILE", "Unconfined")
		podSC := hardenedPodSecurityContext(runnerUID, runnerGID, true)
		ctrSC := hardenedContainerSecurityContext(runnerUID, runnerGID)
		rootSC := rootlessContext()
		if _, exists := podSC["appArmorProfile"]; exists {
			t.Fatalf("expected pod appArmorProfile omitted when SANDBOX_APPARMOR_PROFILE=Unconfined, got %v", podSC["appArmorProfile"])
		}
		if _, exists := ctrSC["appArmorProfile"]; exists {
			t.Fatalf("expected container appArmorProfile omitted when SANDBOX_APPARMOR_PROFILE=Unconfined, got %v", ctrSC["appArmorProfile"])
		}
		if _, exists := rootSC["appArmorProfile"]; exists {
			t.Fatalf("expected rootlessContext appArmorProfile omitted when SANDBOX_APPARMOR_PROFILE=Unconfined, got %v", rootSC["appArmorProfile"])
		}
		pod := map[string]any{
			"runtimeClassName": vmRuntime,
			"securityContext":  podSC,
			"containers": []any{
				map[string]any{
					"name":            "runner",
					"image":           defaultRunnerImage,
					"securityContext": ctrSC,
				},
			},
		}
		if err := microVMOnly(pod); err != nil {
			t.Fatalf("confined vm runner with omitted appArmorProfile refused: %v", err)
		}
		// Seccomp Unconfined must be refused on visor (only vm may relax).
		pod["runtimeClassName"] = "visor"
		c := pod["containers"].([]any)[0].(map[string]any)
		c["securityContext"].(map[string]any)["seccompProfile"] = map[string]any{"type": "Unconfined"}
		if err := microVMOnly(pod); err == nil {
			t.Fatal("expected seccompProfile Unconfined on visor to be refused")
		}
	})

	t.Run("hanzo-vm sizing keeps full microVM memory request=limit=baselineMem", func(t *testing.T) {
		p := policy{reserve: 15, headroom: 25}
		vmNode := node{
			name: "dgx-vm",
			labels: map[string]string{
				"kubernetes.io/arch":                "arm64",
				microVMNodeLabelFor(microVMRuntime): "true",
			},
			alloc: amount{cpu: 16000, mem: 44 * gi, disk: 500 * gi},
			held:  amount{cpu: 2000, mem: 9 * gi, disk: 40 * gi},
			used:  amount{cpu: 1500, mem: 8 * gi, disk: 40 * gi},
			other: 9 * gi,
		}
		v := view{
			runtime: runtimeClass{name: microVMRuntime},
			bounds:  bounds{max: boundless, pod: boundless, ratio: boundless},
			nodes:   []node{vmNode},
		}
		ch, err := v.placement(need{arch: "arm64"}, runnerPriorityClass, p, nil).place(v.nodes)
		if err != nil {
			t.Fatalf("hanzo-vm placement on dgx-sized node failed: %v", err)
		}
		if ch.shape.req.mem != baselineMem || ch.shape.lim.mem != baselineMem {
			t.Fatalf("hanzo-vm choice = %+v, want req.mem=lim.mem=%d", ch, baselineMem)
		}
	})

	t.Run("runner launch forward reply preserves sentinel errors", func(t *testing.T) {
		name, err := unmarshalLaunchReply(marshalLaunchReply("runner-factory-dmz-1", nil))
		if err != nil || name != "runner-factory-dmz-1" {
			t.Fatalf("ok reply: got (%q, %v)", name, err)
		}
		_, capErr := unmarshalLaunchReply(marshalLaunchReply("", fmt.Errorf("full: %w", cloud.ErrRunnerCapacity)))
		if !errors.Is(capErr, cloud.ErrRunnerCapacity) {
			t.Fatalf("capacity reply: got %v, want ErrRunnerCapacity", capErr)
		}
		_, refErr := unmarshalLaunchReply(marshalLaunchReply("", fmt.Errorf("unpaired: %w", cloud.ErrRunnerRefused)))
		if !errors.Is(refErr, cloud.ErrRunnerRefused) {
			t.Fatalf("refused reply: got %v, want ErrRunnerRefused", refErr)
		}
	})
}
