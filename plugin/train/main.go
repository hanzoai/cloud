package main

import (
	"fmt"
	"os"

	"hanzo.ai/cloud/apps/train"
	_ "hanzo.ai/cloud/internal/driver"
	_ "hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/sdk"
)

// Standalone entry for the train app (HIP-1333).
func main() {
	if err := cloud.Listen([]cloud.Plugin{{
		Name:     "train",
		Price:    cloud.Metered,
		Use:      train.Use,
		Shutdown: cloud.CtxShutdown(train.Shutdown),
	}}, []string{"train"}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
