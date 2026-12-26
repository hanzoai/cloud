package sandbox

import (
	"fmt"
	"strings"
)

const (
	hanzoVMClass = "hanzo-vm"
	shared       = hanzoVMClass
)

func isNativeVM(name string) bool {
	return name == hanzoVMClass
}

// Native hanzo-vm is the single canonical microVM runtime for every sandbox
// lease. Visor, runsc, and legacy Kata classes (kata-clh, kata-fc) are retired
// and never selected.
func leaseClass(_, _ string) string {
	return hanzoVMClass
}

// resolvedLeaseClass returns the canonical hanzo-vm class pinned for every
// sandbox lease.
func resolvedLeaseClass(_ Sandbox) string {
	return hanzoVMClass
}

func requestedClass(_, _, want string) (string, error) {
	want = strings.TrimSpace(want)
	if want == "" || want == hanzoVMClass {
		return hanzoVMClass, nil
	}
	return "", fmt.Errorf("runtime %q is not one we run for this lease (visor/runsc/kata are retired), use %s", want, hanzoVMClass)
}

func leaseSelector(_ string) map[string]any {
	// Native hanzo-vm schedules onto KVM-qualified nodes carrying hanzo.ai/kvm=true.
	return map[string]any{"kubernetes.io/os": "linux", "hanzo.ai/kvm": "true"}
}
