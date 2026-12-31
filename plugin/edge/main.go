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

// Standalone entry for the edge app.
func main() {
	if err := cloud.Listen([]cloud.Plugin{{
		Name: "edge",
		// Free: CDN and DNS routes relay on the caller's credential, domain
		// purchases bill themselves, ingress and gateway are platform control planes.
		Price:    cloud.Free,
		Use:      edge.Use,
		Shutdown: edge.Shutdown,
		Prefixes: manifest.PrefixesFor("edge"),
	}}, []string{"edge"}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
