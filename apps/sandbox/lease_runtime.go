package sandbox

import (
	"fmt"
	"strings"
)

const (
	hanzoVMClass   = "vm"
	hanzoVMHandler = "hanzo-vm"
	visorClass     = "visor"
	shared         = hanzoVMClass
)

func isNativeVM(name string) bool {
	return name == hanzoVMClass
}

func expectedHandler(name string) string {
	switch name {
	case hanzoVMClass:
		return hanzoVMHandler
	case visorClass:
		return visorClass
	default:
		return name
	}
}

// Native "vm" (handler hanzo-vm) is the single canonical default microVM
// runtime for every sandbox lease. Explicit "visor" is retained strictly as an
// opt-in local DX option and is never the default. Raw runsc and legacy Kata
// classes (kata-clh, kata-fc) are retired and never selected.
func leaseClass(_, _ string) string {
	return hanzoVMClass
}

// resolvedLeaseClass returns the runtime class pinned for an existing lease:
// explicit opt-in "visor" when recorded on the row, otherwise canonical "vm".
func resolvedLeaseClass(m Sandbox) string {
	if m.Runtime == visorClass {
		return visorClass
	}
	return hanzoVMClass
}

func requestedClass(_, _, want string) (string, error) {
	want = strings.TrimSpace(want)
	switch want {
	case "", hanzoVMClass:
		return hanzoVMClass, nil
	case visorClass:
		return visorClass, nil
	default:
		return "", fmt.Errorf("runtime %q is not one we run for this lease (runsc/kata are retired), use %s (or explicit %s for local DX)", want, hanzoVMClass, visorClass)
	}
}

func leaseSelector(name string) map[string]any {
	if name == visorClass {
		return map[string]any{"kubernetes.io/os": "linux", "hanzo.ai/visor": "true"}
	}
	// Native vm (handler hanzo-vm) schedules onto KVM-qualified nodes carrying hanzo.ai/kvm=true.
	return map[string]any{"kubernetes.io/os": "linux", "hanzo.ai/kvm": "true"}
}
