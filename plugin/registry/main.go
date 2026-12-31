package main

import (
	"fmt"
	"os"

	"hanzo.ai/cloud/apps/registry"
	_ "hanzo.ai/cloud/internal/driver"
	_ "hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/manifest"
	"hanzo.ai/cloud/sdk"
)

// Standalone entry for the registry app.
//
// This is the app's OWN composition root — it links only apps/registry and the
// cloud request tier, never package apps, so the build is this one subsystem
// and not the whole fleet. The light host loads it as a plugin; run directly it
// serves standalone. Its OpenAPI subset comes from `registry openapi`.
//
// Scaffolded by plugin/gen-app-cmds from the manifest.Apps row; now hand-owned —
// add a Shutdown/OwnsHealth/metered Price here if the app grows to need one.
func main() {
	if err := cloud.Listen([]cloud.Plugin{{
		Name:     "registry",
		Price:    cloud.Free,
		Prefixes: manifest.PrefixesFor("registry"),
		Use:      registry.Use,
	}}, []string{"registry"}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
