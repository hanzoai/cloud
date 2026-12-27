package main

import (
	"fmt"
	"os"

	"hanzo.ai/cloud/apps/search"
	_ "hanzo.ai/cloud/internal/driver"
	_ "hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/manifest"
	"hanzo.ai/cloud/sdk"
)

// Standalone entry for the search app — the org-scoped hybrid query surface at
// POST /v1/search. Its own composition root: it links its own subsystem and the
// cloud request tier, never the whole fleet. The light host loads it as a
// plugin; run directly it serves standalone.
func main() {
	if err := cloud.Listen([]cloud.Plugin{{
		Name:     "search",
		Price:    cloud.Free,
		Use:      search.Use,
		Shutdown: search.Shutdown,
		Prefixes: manifest.PrefixesFor("search"),
	}}, []string{"search"}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
