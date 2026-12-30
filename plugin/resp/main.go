package main

import (
	"fmt"
	"os"

	"hanzo.ai/cloud/apps/resp"
	_ "hanzo.ai/cloud/internal/driver"
	_ "hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/sdk"
)

// Standalone entry for the resp app.
//
// This is the app's OWN composition root: it links only its own subsystem and
// the cloud request tier, never the whole fleet, so the build is this one app
// and not the ~3040-package union the fused binary was. The light host loads it
// as a lazy Wire-port plugin (:6379); run directly it serves standalone. Its
// OpenAPI subset comes from `resp openapi`. Hand-owned — edit the spec below
// directly.
func main() {
	if err := cloud.Listen([]cloud.Plugin{{
		Name:     "resp",
		Price:    cloud.Free,
		Use:      resp.Use,
		Shutdown: resp.Shutdown,
	}}, []string{"resp"}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
