package main

import (
	"fmt"
	"os"

	"hanzo.ai/cloud/apps/rlvr"
	_ "hanzo.ai/cloud/internal/driver"
	_ "hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/sdk"
)

// Standalone entry for the isolated /v1/rlvr public task broker, deterministic
// verifier, and PoAI credit ledger.
func main() {
	if err := cloud.Listen([]cloud.Plugin{{
		Name:       "rlvr",
		Price:      cloud.Free,
		OwnsHealth: true,
		Use:        rlvr.Use,
		Shutdown:   cloud.CtxShutdown(rlvr.Shutdown),
	}}, []string{"rlvr"}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
