package main

import (
	"fmt"
	"os"

	"hanzo.ai/cloud/apps/edge"
	_ "hanzo.ai/cloud/internal/driver"
	_ "hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/manifest"
	"hanzo.ai/cloud/sdk"
)

// Standalone entry for the unified edge app (/v1/edge, /v1/ingress, /v1/gateway).
func main() {
	if err := cloud.Listen([]cloud.Plugin{{
		Name: "edge",
		// Free: CDN routes relay on the org's credential; ingress and gateway
		// are platform edge control planes.
		Price:    cloud.Free,
		Use:      edge.Use,
		Shutdown: edge.Shutdown,
		Prefixes: manifest.PrefixesFor("edge"),
	}}, []string{"edge"}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
