package main

import (
	"fmt"
	"os"

	"hanzo.ai/cloud/apps/device"
	_ "hanzo.ai/cloud/internal/driver"
	_ "hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/sdk"
)

// Standalone entry for the machines app (/v1/machines — linked personal
// machines + cloud compute VMs/GPUs).
func main() {
	if err := cloud.Listen([]cloud.Plugin{{
		Name:     "machines",
		Price:    cloud.Free,
		Use:      device.UseMachines,
		Shutdown: device.Shutdown,
	}}, []string{"machines"}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
