package main

import (
	"fmt"
	"os"

	"hanzo.ai/cloud/apps/compute"
	_ "hanzo.ai/cloud/internal/driver"
	_ "hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/manifest"
	"hanzo.ai/cloud/sdk"
)

// Standalone entry for the unified compute app (/v1/compute, /v1/gpus, /v1/devices, /v1/link, /v1/node).
func main() {
	if err := cloud.Listen([]cloud.Plugin{{
		Name:     "compute",
		Price:    cloud.Metered,
		Use:      compute.Use,
		Shutdown: compute.Shutdown,
		Prefixes: manifest.PrefixesFor("compute"),
	}}, []string{"compute"}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
