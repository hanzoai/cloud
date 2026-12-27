package main

import (
	"fmt"
	"os"

	"hanzo.ai/cloud/apps/security"
	_ "hanzo.ai/cloud/internal/driver"
	_ "hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/manifest"
	"hanzo.ai/cloud/sdk"
)

// Standalone entry for the security app.
//
// This is the app's OWN composition root: it links only its own subsystem and
// the cloud request tier, never the whole fleet, so the build is this one app
// and not the ~3040-package union the fused binary was. The light host loads it
// as a plugin; run directly it serves standalone. Its OpenAPI subset comes from
// `security openapi`. Hand-owned — edit the spec below directly.
func main() {
	if err := cloud.Listen([]cloud.Plugin{{
		Name:       "security",
		Price:      cloud.Metered,
		Prefixes:   manifest.PrefixesFor("security"),
		Use:        security.Use,
		Shutdown:   cloud.CtxShutdown(security.Shutdown),
		OwnsHealth: true,
	}}, []string{"security"}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
