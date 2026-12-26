package sandbox

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestLeasePlacementRequiresLiveNativeVMHandler(t *testing.T) {
	t.Setenv("SANDBOX_RUNTIME", "")
	for _, handler := range []string{"", "runc", "visor", "kata-clh"} {
		rc := runtimeClass(shared, map[string]any{"hanzo.ai/kvm": "true"}, nil)
		rc.Object["handler"] = handler
		client := fakeClasses(rc)
		r := &runtime{dyn: client}
		if err := r.place(context.Background(), Sandbox{Runtime: shared, Volume: "project"}, cred{}); err == nil {
			t.Fatalf("accepted handler %q", handler)
		}
		for _, a := range client.Actions() {
			if a.GetVerb() != "list" {
				t.Fatalf("invalid handler triggered %s", a.GetVerb())
			}
		}
	}
	deleting := runtimeClass(shared, map[string]any{"hanzo.ai/kvm": "true"}, nil)
	deleting.Object["metadata"].(map[string]any)["deletionTimestamp"] = "2026-12-15T18:00:00Z"
	if (&runtime{dyn: fakeClasses(deleting)}).installed(context.Background(), shared) {
		t.Fatal("accepted terminating RuntimeClass")
	}
	r := &runtime{dyn: fakeClasses()}
	if err := r.place(context.Background(), Sandbox{Runtime: hanzoVMClass}, cred{}); err == nil {
		t.Fatal("accepted missing RuntimeClass")
	}
	for _, value := range []string{"", "runc", "visor", "kata-clh", "kata-fc"} {
		r := &runtime{dyn: fakeClasses(runtimeClass(shared, map[string]any{"hanzo.ai/kvm": "true"}, nil))}
		if err := r.place(context.Background(), Sandbox{Runtime: value, Volume: "project"}, cred{}); err == nil {
			t.Fatalf("used stale runtime %q", value)
		}
	}
}

func TestLeasePodIsPinnedEvenForLegacyRows(t *testing.T) {
	t.Setenv("SANDBOX_RUNTIME", "")
	for _, legacy := range []string{"", "runc", "visor", "kata-clh", "kata-fc"} {
		r := &runtime{}
		m := Sandbox{Runtime: legacy, Org: "acme", Class: "exec", Pod: "pod"}
		spec := r.podSpec(m, cred{}).Object["spec"].(map[string]any)
		if spec["runtimeClassName"] != hanzoVMClass || spec["nodeSelector"].(map[string]any)["hanzo.ai/kvm"] != "true" {
			t.Fatalf("missing native hanzo-vm pin: rc=%v sel=%v", spec["runtimeClassName"], spec["nodeSelector"])
		}
		container := spec["containers"].([]any)[0].(map[string]any)
		for _, obj := range []map[string]any{spec, container} {
			for _, profile := range []string{"seccompProfile", "appArmorProfile"} {
				got, _, _ := unstructured.NestedString(obj, "securityContext", profile, "type")
				if got != "RuntimeDefault" {
					t.Fatalf("%s = %q", profile, got)
				}
			}
		}
		sc := container["securityContext"].(map[string]any)
		if sc["privileged"] != false || sc["allowPrivilegeEscalation"] != false {
			t.Fatal("privileged container")
		}
	}
}

func TestLeaseRefusesLegacySessionsAndDowngradedPods(t *testing.T) {
	t.Setenv("SANDBOX_RUNTIME", "")
	for _, name := range []string{"", "visor", "runc", "kata-clh", "kata-fc"} {
		pod := runningPod("old")
		pod.Object["spec"] = map[string]any{"runtimeClassName": name}
		r := fakeRuntime(pod)
		m := Sandbox{Runtime: name, Pod: "old", Status: statusRunning}
		if _, err := r.forSession(context.Background(), m); err == nil {
			t.Fatalf("accepted legacy session %q", name)
		}
		m.Runtime = hanzoVMClass
		if err := r.waitRunning(context.Background(), m); err == nil {
			t.Fatalf("accepted running pod with runtime %q", name)
		}
	}
}

func TestZeroTrustUsesNativeHanzoVM(t *testing.T) {
	t.Setenv("SANDBOX_RUNTIME", "")
	t.Setenv("SANDBOX_DEFAULT_NETWORK", networkZT)
	ctx := context.Background()
	network, _, err := resolveNetwork("", nil)
	if err != nil || network != networkZT {
		t.Fatalf("default network: %q %v", network, err)
	}
	m := Sandbox{ID: "test", Org: "acme", Network: network, Runtime: shared, Pod: "zt", Class: "exec"}
	r := &runtime{}
	if got, err := r.runtimeFor(m, "", ""); got != shared || err != nil {
		t.Fatalf("Zero Trust scratch selected %q, %v", got, err)
	}
	if _, err := r.runtimeFor(m, "kata-fc", ""); err == nil {
		t.Fatal("accepted a retired Kata Firecracker request with a ZT tunnel")
	}
	obj := r.podSpec(m, cred{}).Object
	got, _, _ := unstructured.NestedString(obj, "spec", "runtimeClassName")
	pool, _, _ := unstructured.NestedString(obj, "spec", "nodeSelector", "hanzo.ai/kvm")
	if got != shared || pool != "true" {
		t.Fatalf("ZT pod class=%s, KVM selector=%s", got, pool)
	}
	m.Runtime = "kata-fc"
	if _, err := r.forSession(ctx, m); err == nil {
		t.Fatal("resumed a ZT session on retired Kata")
	}
	pod := runningPod(m.Pod)
	pod.Object["spec"] = map[string]any{"runtimeClassName": "kata-clh"}
	m.Runtime = shared
	if err := fakeRuntime(pod).waitRunning(ctx, m); err == nil {
		t.Fatal("accepted a running ZT pod on retired Kata")
	}
}

func TestKVMRuntimePlacementVerification(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, handler, label string
		valid                bool
	}{
		{"missing hanzo.ai/kvm selector", kvmClass, "", false},
		{"false hanzo.ai/kvm selector", kvmClass, "false", false},
		{"wrong handler runc", "runc", "true", false},
		{"wrong handler kata-clh", "kata-clh", "true", false},
		{"valid kvm handler and selector", kvmClass, "true", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sel map[string]any
			if tc.label != "" {
				sel = map[string]any{"hanzo.ai/kvm": tc.label}
			}
			rc := runtimeClass(kvmClass, sel, nil)
			rc.Object["handler"] = tc.handler
			r := &runtime{dyn: fakeClasses(rc)}
			if got := r.installed(ctx, kvmClass); got != tc.valid {
				t.Fatalf("installed(kvm) = %v, want %v", got, tc.valid)
			}
		})
	}

	// Pod spec for a kvm lease pins runtimeClassName=kvm and hanzo.ai/kvm=true.
	r := &runtime{}
	m := Sandbox{ID: "kvm_1", Org: "acme", Class: "dev", Volume: "m-acme-p-1", Runtime: kvmClass, Pod: "kvm-pod"}
	obj := r.podSpec(m, cred{}).Object
	gotRC, _, _ := unstructured.NestedString(obj, "spec", "runtimeClassName")
	gotLabel, _, _ := unstructured.NestedString(obj, "spec", "nodeSelector", "hanzo.ai/kvm")
	if gotRC != kvmClass || gotLabel != "true" {
		t.Fatalf("kvm podSpec class=%q selector=%q, want kvm / true", gotRC, gotLabel)
	}

	// Running pod downgraded off kvm is rejected by waitRunning.
	pod := runningPod(m.Pod)
	pod.Object["spec"] = map[string]any{"runtimeClassName": "kata-clh"}
	if err := fakeRuntime(pod).waitRunning(ctx, m); err == nil {
		t.Fatal("accepted running pod downgraded from kvm to kata-clh")
	}
	pod.Object["spec"] = map[string]any{"runtimeClassName": kvmClass}
	if err := fakeRuntime(pod).waitRunning(ctx, m); err != nil {
		t.Fatalf("waitRunning on valid kvm pod: %v", err)
	}

	// place refuses kvm when RuntimeClass/kvm lacks hanzo.ai/kvm=true.
	rcNoLabel := runtimeClass(kvmClass, nil, nil)
	if err := (&runtime{dyn: fakeClasses(rcNoLabel)}).place(ctx, m, cred{}); err == nil {
		t.Fatal("place accepted kvm without hanzo.ai/kvm=true nodeSelector")
	}
}

func TestKVMAutoSelectionAndNativeFallback(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name    string
		sandbox Sandbox
		wantFB  string
	}{
		{"scratch default", Sandbox{Class: "exec"}, hanzoVMClass},
		{"persistent project volume", Sandbox{Class: "dev", Volume: "m-acme-p-1"}, hanzoVMClass},
		{"zero trust network", Sandbox{Class: "exec", Network: networkZT}, hanzoVMClass},
		{"volume plus zero trust", Sandbox{Class: "dev", Volume: "m-acme-p-1", Network: networkZT}, hanzoVMClass},
	}

	// Cluster WITH valid RuntimeClass/kvm installed auto-selects "kvm".
	kvmRC := runtimeClass(kvmClass, map[string]any{"hanzo.ai/kvm": "true"}, nil)
	rWithKVM := &runtime{dyn: fakeClasses(kvmRC)}
	for _, tc := range cases {
		t.Run("installed_kvm/"+tc.name, func(t *testing.T) {
			t.Setenv("SANDBOX_RUNTIME", "")
			got, err := rWithKVM.resolveRuntime(ctx, tc.sandbox, "")
			if err != nil || got != kvmClass {
				t.Fatalf("resolveRuntime(kvm installed) = (%q, %v), want (%q, nil)", got, err, kvmClass)
			}
			// Explicit hanzo-vm request is respected.
			gotExplicit, err := rWithKVM.resolveRuntime(ctx, tc.sandbox, hanzoVMClass)
			if err != nil || gotExplicit != hanzoVMClass {
				t.Fatalf("resolveRuntime(explicit %s) = (%q, %v), want (%q, nil)", hanzoVMClass, gotExplicit, err, hanzoVMClass)
			}
		})
	}

	// Cluster WITHOUT RuntimeClass/kvm defaults to native hanzo-vm and refuses Kata/runc.
	unqualifiedKVM := runtimeClass(kvmClass, nil, nil)
	for _, cluster := range []struct {
		name string
		rt   *runtime
	}{
		{"no_kvm_class", &runtime{dyn: fakeClasses()}},
		{"unqualified_kvm_class", &runtime{dyn: fakeClasses(unqualifiedKVM)}},
		{"nil_dyn", &runtime{}},
	} {
		for _, tc := range cases {
			t.Run("fallback_"+cluster.name+"/"+tc.name, func(t *testing.T) {
				t.Setenv("SANDBOX_RUNTIME", "")
				got, err := cluster.rt.resolveRuntime(ctx, tc.sandbox, "")
				if err != nil || got != tc.wantFB {
					t.Fatalf("resolveRuntime(fallback) = (%q, %v), want (%q, nil)", got, err, tc.wantFB)
				}
				for _, bad := range []string{"runc", "kata-clh", "kata-fc"} {
					if res, err := cluster.rt.resolveRuntime(ctx, tc.sandbox, bad); err == nil || res != "" {
						t.Fatalf("resolveRuntime(%s) = (%q, %v), want refusal", bad, res, err)
					}
				}
			})
		}
	}
}

func TestSandboxAppArmorProfileEnv(t *testing.T) {
	m := Sandbox{ID: "m_aa1", Org: "hanzo", Class: "dev", Pod: "m-aa1", Runtime: shared, Network: networkZT}
	r := &runtime{}

	check := func(t *testing.T, want string) {
		t.Helper()
		spec := r.podSpec(m, cred{}).Object["spec"].(map[string]any)
		containers := spec["containers"].([]any)
		if len(containers) < 2 {
			t.Fatalf("expected sandbox + zt-tunnel containers, got %d", len(containers))
		}
		targets := []map[string]any{spec}
		for _, raw := range containers {
			targets = append(targets, raw.(map[string]any))
		}
		for i, obj := range targets {
			gotAA, _, _ := unstructured.NestedString(obj, "securityContext", "appArmorProfile", "type")
			if gotAA != want {
				t.Fatalf("target[%d] appArmorProfile = %q, want %q", i, gotAA, want)
			}
			gotSec, _, _ := unstructured.NestedString(obj, "securityContext", "seccompProfile", "type")
			if gotSec != "RuntimeDefault" {
				t.Fatalf("target[%d] seccompProfile = %q, want RuntimeDefault", i, gotSec)
			}
		}
	}

	t.Run("defaults to RuntimeDefault", func(t *testing.T) {
		t.Setenv("SANDBOX_APPARMOR_PROFILE", "")
		check(t, "RuntimeDefault")
	})

	t.Run("unknown value fails closed to RuntimeDefault", func(t *testing.T) {
		t.Setenv("SANDBOX_APPARMOR_PROFILE", "Localhost")
		check(t, "RuntimeDefault")
	})

	t.Run("explicit Unconfined for L1 KVM nodes without host AppArmor", func(t *testing.T) {
		t.Setenv("SANDBOX_APPARMOR_PROFILE", "Unconfined")
		check(t, "Unconfined")
	})
}
