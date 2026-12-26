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
		for _, ask := range []string{"", "vm", "visor", "hanzo-vm", "kvm", "kata-fc", "kata-clh", "runsc", "runc", "gvisor", "kata-qemu", "KATA-FC", "unknown"} {
			got, err := requestedClass(c.volume, c.network, ask)
			switch ask {
			case "", c.class:
				if got != c.class || err != nil {
					t.Errorf("%+v %q returned %q %v", c, ask, got, err)
				}
			case visorClass:
				if got != visorClass || err != nil {
					t.Errorf("%+v %q returned %q %v", c, ask, got, err)
				}
			default:
				if got != "" || err == nil {
					t.Errorf("%+v accepted %q", c, ask)
				}
			}
		}
		s := leaseSelector(leaseClass(c.volume, c.network))
		if s["kubernetes.io/os"] != "linux" || s["hanzo.ai/kvm"] != "true" || len(s) != 2 {
			t.Errorf("wrong selectors for %+v: %v", c, s)
		}
	}
}

func TestDefaultAlwaysUsesCanonicalHanzoVM(t *testing.T) {
	for _, value := range []string{"", "visor", "runsc", "kvm", "hanzo-vm", "kata-clh", "kata-fc", "runc"} {
		t.Setenv("SANDBOX_RUNTIME", value)
		if c, err := requestedClass("", "", ""); err != nil || c != hanzoVMClass {
			t.Fatalf("%q: %q %v", value, c, err)
		}
		for _, retired := range []string{"hanzo-vm", "runsc", "kvm", "kata-clh", "kata-fc", "runc"} {
			if c, err := requestedClass("", "", retired); err == nil || c != "" {
				t.Fatalf("SANDBOX_RUNTIME=%q: retired %q accepted", value, retired)
			}
		}
	}
}
