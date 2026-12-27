package sandbox

import (
	"fmt"
	"strings"
)

const (
	hanzoVMClass   = "vm"
	hanzoVMHandler = "hanzo-vm"
	shared         = hanzoVMClass
)

func isNativeVM(name string) bool {
	return name == hanzoVMClass
}

func expectedHandler(name string) string {
	if name == hanzoVMClass {
		return hanzoVMHandler
	}
	return name
}

// Native "vm" (handler hanzo-vm) is the single canonical microVM runtime for
// every sandbox lease. Visor, raw runsc, and legacy Kata classes (kata-clh,
// kata-fc) are retired and refused fail-closed.
func leaseClass(_, _ string) string {
	return hanzoVMClass
}

// resolvedLeaseClass always returns canonical "vm".
func resolvedLeaseClass(_ Sandbox) string {
	return hanzoVMClass
}

func requestedClass(_, _, want string) (string, error) {
	want = strings.TrimSpace(want)
	switch want {
	case "", hanzoVMClass:
		return hanzoVMClass, nil
	default:
		return "", fmt.Errorf("runtime %q is not one we run for this lease (visor/runsc/kata are retired), use %s", want, hanzoVMClass)
	}
}

func leaseSelector(_ string) map[string]any {
	// Native vm (handler hanzo-vm) schedules onto KVM-qualified nodes carrying hanzo.ai/kvm=true.
	return map[string]any{"kubernetes.io/os": "linux", "hanzo.ai/kvm": "true"}
}
