package sandbox

import (
	"fmt"
	"os"
	"strings"
)

const (
	hanzoVMClass = "hanzo-vm"
	kvmClass     = "kvm" // backward-compatible alias for hanzo-vm
	visorClass   = "visor"
	preferred    = "kata-fc"
	shared       = "kata-clh"
)

func isNativeVM(name string) bool {
	return name == hanzoVMClass || name == kvmClass
}

func isOptInRuntime(name string) bool {
	return isNativeVM(name) || name == visorClass
}

// Native hanzo-vm is preferred automatically when reachable (see resolveRuntime).
// Operators on L1 hardware-KVM-isolated k3s nodes (carrying
// hanzo.ai.node-restriction.kubernetes.io/kvm-isolated=true) may explicitly opt
// into SANDBOX_RUNTIME=visor for double isolation (L1 KVM + gVisor Sentry).
// Legacy Kata classes (kata-clh / opt-in kata-fc for scratch) remain strictly as
// cluster fallback when hanzo-vm is unavailable.
func leaseClass(volume, network string) string {
	if rt := strings.TrimSpace(os.Getenv("SANDBOX_RUNTIME")); isOptInRuntime(rt) {
		return rt
	}
	if volume != "" || network != "" || os.Getenv("SANDBOX_KATA_FC") != "true" {
		return shared
	}
	return preferred
}

// resolvedLeaseClass returns the microVM class pinned for a specific sandbox
// lease: native hanzo-vm (or backward-compatible kvm alias) when the lease
// selected it, otherwise the deployment's legacy fallback leaseClass.
func resolvedLeaseClass(m Sandbox) string {
	if isNativeVM(m.Runtime) {
		return m.Runtime
	}
	return leaseClass(m.Volume, m.Network)
}

func requestedClass(volume, network, want string) (string, error) {
	required := leaseClass(volume, network)
	want = strings.TrimSpace(want)
	if want == "" || want == required {
		return required, nil
	}
	if isNativeVM(want) {
		return want, nil
	}
	if want == preferred && volume != "" {
		return "", fmt.Errorf("runtime %q cannot mount project volume %q, use %s", want, volume, shared)
	}
	return "", fmt.Errorf("runtime %q is not one we run for this lease, use %s", want, required)
}

func leaseSelector(required string) map[string]any {
	labelKey := "hanzo.ai/" + required
	if required == hanzoVMClass {
		// Native hanzo-vm schedules onto KVM-qualified nodes carrying hanzo.ai/kvm=true.
		labelKey = "hanzo.ai/kvm"
	}
	selector := map[string]any{"kubernetes.io/os": "linux", labelKey: "true"}
	if required == visorClass {
		// Opt-in visor sandboxes require L1 hardware-KVM-isolated nodes so
		// workloads still run inside a dedicated hypervisor boundary + gVisor.
		selector["hanzo.ai.node-restriction.kubernetes.io/kvm-isolated"] = "true"
	}
	if required == preferred {
		// Even scratch jobs need bounded writable emptyDir with fsGroup 1000.
		// Gate FC nodes on that conformance check before scheduling any work.
		selector["hanzo.ai/kata-fc-emptydir"] = "true"
	}
	return selector
}
