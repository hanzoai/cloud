package sandbox

import "testing"

func TestLeaseClassPolicy(t *testing.T) {
	t.Setenv("SANDBOX_RUNTIME", "")
	for _, c := range []struct{ volume, network, class string }{
		{"", "", hanzoVMClass},
		{"project", "", hanzoVMClass},
		{"anonymous-disk", "", hanzoVMClass},
		{"", "zt", hanzoVMClass},
		{"project", "zt", hanzoVMClass},
	} {
		for _, ask := range []string{"", "hanzo-vm", "kvm", "kata-fc", "kata-clh", "visor", "runc", "gvisor", "kata-qemu", "KATA-FC", "unknown"} {
			got, err := requestedClass(c.volume, c.network, ask)
			if ask == "" || ask == c.class {
				if got != c.class || err != nil {
					t.Errorf("%+v %q returned %q %v", c, ask, got, err)
				}
			} else if isNativeVM(ask) {
				if got != ask || err != nil {
					t.Errorf("%+v %q returned %q %v", c, ask, got, err)
				}
			} else if got != "" || err == nil {
				t.Errorf("%+v accepted %q", c, ask)
			}
		}
		s := leaseSelector(leaseClass(c.volume, c.network))
		if s["kubernetes.io/os"] != "linux" || s["hanzo.ai/kvm"] != "true" || len(s) != 2 {
			t.Errorf("wrong selectors for %+v: %v", c, s)
		}
	}
}

func TestSandboxKVMRuntimeClassOptInAndSelectors(t *testing.T) {
	t.Setenv("SANDBOX_RUNTIME", "kvm")
	for _, c := range []struct{ volume, network string }{
		{"", ""},
		{"project", ""},
		{"anonymous-disk", ""},
		{"", "zt"},
		{"project", "zt"},
	} {
		if got, err := requestedClass(c.volume, c.network, ""); err != nil || got != kvmClass {
			t.Fatalf("%+v default under SANDBOX_RUNTIME=kvm: got %q, %v", c, got, err)
		}
		if got, err := requestedClass(c.volume, c.network, kvmClass); err != nil || got != kvmClass {
			t.Fatalf("%+v explicit kvm: got %q, %v", c, got, err)
		}
		if got, err := requestedClass(c.volume, c.network, "runc"); err == nil || got != "" {
			t.Fatalf("%+v accepted runc under SANDBOX_RUNTIME=kvm", c)
		}
		if got, err := requestedClass(c.volume, c.network, "visor"); err == nil || got != "" {
			t.Fatalf("%+v accepted visor under SANDBOX_RUNTIME=kvm", c)
		}
		if got, err := requestedClass(c.volume, c.network, "kata-clh"); err == nil || got != "" {
			t.Fatalf("%+v accepted kata-clh under SANDBOX_RUNTIME=kvm", c)
		}
		if got, err := requestedClass(c.volume, c.network, "kata-fc"); err == nil || got != "" {
			t.Fatalf("%+v accepted kata-fc under SANDBOX_RUNTIME=kvm", c)
		}
		s := leaseSelector(kvmClass)
		if s["kubernetes.io/os"] != "linux" || s["hanzo.ai/kvm"] != "true" || len(s) != 2 {
			t.Fatalf("wrong kvm selector: %v", s)
		}
	}
}

func TestSandboxVisorRuntimeClassOptInRequiresKVMIsolatedNode(t *testing.T) {
	t.Setenv("SANDBOX_RUNTIME", "visor")
	for _, c := range []struct{ volume, network string }{
		{"", ""},
		{"project", ""},
		{"anonymous-disk", ""},
		{"", "zt"},
		{"project", "zt"},
	} {
		if got, err := requestedClass(c.volume, c.network, ""); err != nil || got != visorClass {
			t.Fatalf("%+v default under SANDBOX_RUNTIME=visor: got %q, %v", c, got, err)
		}
		if got, err := requestedClass(c.volume, c.network, visorClass); err != nil || got != visorClass {
			t.Fatalf("%+v explicit visor: got %q, %v", c, got, err)
		}
		if got, err := requestedClass(c.volume, c.network, "runc"); err == nil || got != "" {
			t.Fatalf("%+v accepted runc under SANDBOX_RUNTIME=visor", c)
		}
		if got, err := requestedClass(c.volume, c.network, "kata-clh"); err == nil || got != "" {
			t.Fatalf("%+v accepted kata-clh under SANDBOX_RUNTIME=visor", c)
		}
		if got, err := requestedClass(c.volume, c.network, "kata-fc"); err == nil || got != "" {
			t.Fatalf("%+v accepted kata-fc under SANDBOX_RUNTIME=visor", c)
		}
		s := leaseSelector(visorClass)
		if s["kubernetes.io/os"] != "linux" || s["hanzo.ai/visor"] != "true" ||
			s["hanzo.ai.node-restriction.kubernetes.io/kvm-isolated"] != "true" || len(s) != 3 {
			t.Fatalf("wrong visor selector: %v", s)
		}
	}
}

func TestDefaultUsesNativeHanzoVM(t *testing.T) {
	for _, value := range []string{"", "kata-clh", "kata-fc", "runc"} {
		t.Setenv("SANDBOX_RUNTIME", value)
		if c, err := requestedClass("", "", ""); err != nil || c != hanzoVMClass {
			t.Fatalf("%q: %q %v", value, c, err)
		}
		if c, err := requestedClass("", "", "kata-clh"); err == nil || c != "" {
			t.Fatalf("%q: kata-clh accepted", value)
		}
		if c, err := requestedClass("", "", "kata-fc"); err == nil || c != "" {
			t.Fatalf("%q: kata-fc accepted", value)
		}
	}
}
