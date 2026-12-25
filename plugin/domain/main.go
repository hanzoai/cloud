package main

import (
	"fmt"
	"os"

	"hanzo.ai/cloud/apps/domain"
	_ "hanzo.ai/cloud/internal/driver"
	_ "hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/sdk"
)

// Standalone entry for the domain app.
//
// This is the app's OWN composition root: it links only its own subsystem and
// the cloud request tier, never the whole fleet, so the build is this one app
// and not the ~3040-package union the fused binary was. The light host loads it
// as a plugin; run directly it serves standalone. Its OpenAPI subset comes from
// `domain openapi`. Hand-owned — edit the spec below directly.
//
// Metered, not Free: registering, renewing and transferring a name all debit the
// reseller account at the registrar, and this surface already authorizes and
// captures that spend through its own meter (apps/domain/mount.go's meterBiller,
// wrapping Base.Bill). The declaration was the only part that had not caught up —
// it said the surface costs nothing while the handlers underneath it moved money
// correctly, which is exactly the drift Metered exists to state.
func main() {
	if err := cloud.Listen([]cloud.Plugin{{
		Name:       "domain",
		OwnsHealth: true,
		Price:      cloud.Metered,
		Use:        domain.Use,
		Shutdown:   cloud.CtxShutdown(domain.Shutdown),
	}}, []string{"domain"}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
