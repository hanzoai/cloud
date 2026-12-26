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
	for _, legacy := range []string{"", "runc", "kata-clh", "kata-fc"} {
		r := &runtime{}
		m := Sandbox{Runtime: legacy, Org: "acme", Class: "exec", Pod: "pod"}
		spec := r.podSpec(m, cred{}).Object["spec"].(map[string]any)
		if spec["runtimeClassName"] != hanzoVMClass || spec["nodeSelector"].(map[string]any)["hanzo.ai/kvm"] != "true" {
			t.Fatalf("missing native vm pin: rc=%v sel=%v", spec["runtimeClassName"], spec["nodeSelector"])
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
	for _, name := range []string{"", "runc", "kata-clh", "kata-fc"} {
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

func TestHanzoVMRuntimePlacementVerification(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, handler, label string
		valid                bool
	}{
		{"missing hanzo.ai/kvm selector", hanzoVMHandler, "", false},
		{"false hanzo.ai/kvm selector", hanzoVMHandler, "false", false},
		{"wrong handler runc", "runc", "true", false},
		{"wrong handler runsc", "runsc", "true", false},
		{"wrong handler visor", "visor", "true", false},
		{"wrong handler kata-clh", "kata-clh", "true", false},
		{"wrong handler vm instead of hanzo-vm", "vm", "true", false},
		{"valid hanzo-vm handler and selector", hanzoVMHandler, "true", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sel map[string]any
			if tc.label != "" {
				sel = map[string]any{"hanzo.ai/kvm": tc.label}
			}
			rc := runtimeClass(hanzoVMClass, sel, nil)
			rc.Object["handler"] = tc.handler
			r := &runtime{dyn: fakeClasses(rc)}
			if got := r.installed(ctx, hanzoVMClass); got != tc.valid {
				t.Fatalf("installed(hanzo-vm) = %v, want %v", got, tc.valid)
			}
		})
	}

	// Pod spec for a hanzo-vm lease pins runtimeClassName=hanzo-vm and hanzo.ai/kvm=true.
	r := &runtime{}
	m := Sandbox{ID: "vm_1", Org: "acme", Class: "dev", Volume: "m-acme-p-1", Runtime: hanzoVMClass, Pod: "vm-pod"}
	obj := r.podSpec(m, cred{}).Object
	gotRC, _, _ := unstructured.NestedString(obj, "spec", "runtimeClassName")
	gotLabel, _, _ := unstructured.NestedString(obj, "spec", "nodeSelector", "hanzo.ai/kvm")
	if gotRC != hanzoVMClass || gotLabel != "true" {
		t.Fatalf("hanzo-vm podSpec class=%q selector=%q, want hanzo-vm / true", gotRC, gotLabel)
	}

	// Running pod downgraded off hanzo-vm is rejected by waitRunning.
	pod := runningPod(m.Pod)
	pod.Object["spec"] = map[string]any{"runtimeClassName": "kata-clh"}
	if err := fakeRuntime(pod).waitRunning(ctx, m); err == nil {
		t.Fatal("accepted running pod downgraded from hanzo-vm to kata-clh")
	}
	pod.Object["spec"] = map[string]any{"runtimeClassName": hanzoVMClass}
	if err := fakeRuntime(pod).waitRunning(ctx, m); err != nil {
		t.Fatalf("waitRunning on valid hanzo-vm pod: %v", err)
	}

	// place refuses hanzo-vm when RuntimeClass/hanzo-vm lacks hanzo.ai/kvm=true.
	rcNoLabel := runtimeClass(hanzoVMClass, nil, nil)
	if err := (&runtime{dyn: fakeClasses(rcNoLabel)}).place(ctx, m, cred{}); err == nil {
		t.Fatal("place accepted hanzo-vm without hanzo.ai/kvm=true nodeSelector")
	}
}

func TestHanzoVMCanonicalSelectionAndFailClosed(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name    string
		sandbox Sandbox
	}{
		{"scratch default", Sandbox{Class: "exec"}},
		{"persistent project volume", Sandbox{Class: "dev", Volume: "m-acme-p-1"}},
		{"zero trust network", Sandbox{Class: "exec", Network: networkZT}},
		{"volume plus zero trust", Sandbox{Class: "dev", Volume: "m-acme-p-1", Network: networkZT}},
	}

	vmRC := runtimeClass(hanzoVMClass, map[string]any{"hanzo.ai/kvm": "true"}, nil)
	for _, cluster := range []struct {
		name string
		rt   *runtime
	}{
		{"installed_hanzo_vm", &runtime{dyn: fakeClasses(vmRC)}},
		{"no_classes", &runtime{dyn: fakeClasses()}},
		{"nil_dyn", &runtime{}},
	} {
		for _, tc := range cases {
			t.Run(cluster.name+"/"+tc.name, func(t *testing.T) {
				t.Setenv("SANDBOX_RUNTIME", "")
				got, err := cluster.rt.resolveRuntime(ctx, tc.sandbox, "")
				if err != nil || got != hanzoVMClass {
					t.Fatalf("resolveRuntime(\"\") = (%q, %v), want (%q, nil)", got, err, hanzoVMClass)
				}
				gotExplicit, err := cluster.rt.resolveRuntime(ctx, tc.sandbox, hanzoVMClass)
				if err != nil || gotExplicit != hanzoVMClass {
					t.Fatalf("resolveRuntime(%s) = (%q, %v), want (%q, nil)", hanzoVMClass, gotExplicit, err, hanzoVMClass)
				}
				t.Setenv("SANDBOX_RUNTIME", visorClass)
				gotVisor, err := cluster.rt.resolveRuntime(ctx, tc.sandbox, visorClass)
				if err != nil || gotVisor != visorClass {
					t.Fatalf("resolveRuntime(%s) = (%q, %v), want (%q, nil)", visorClass, gotVisor, err, visorClass)
				}
				t.Setenv("SANDBOX_RUNTIME", "")
				for _, bad := range []string{"hanzo-vm", "runsc", "kvm", "runc", "kata-clh", "kata-fc"} {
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
