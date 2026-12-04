package main

import (
	"fmt"
	"os"

	"hanzo.ai/cloud/apps/triage"
	_ "hanzo.ai/cloud/internal/driver"
	_ "hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/manifest"
	"hanzo.ai/cloud/sdk"
)

// Standalone entry for the triage app: its own composition root, linking only
// apps/triage and the cloud request tier.
func main() {
	if err := cloud.Listen([]cloud.Plugin{{
		Name:     "triage",
		Prefixes: manifest.PrefixesFor("triage"),
		Price:    cloud.Free,
		Use:      triage.Use,
		Shutdown: triage.Shutdown,
	}}, []string{"triage"}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
