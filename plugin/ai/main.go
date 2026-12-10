package main

import (
	"fmt"
	"os"

	"hanzo.ai/cloud/apps/ai"
	_ "hanzo.ai/cloud/internal/driver"
	_ "hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/sdk"
)

func main() {
	if err := cloud.Listen([]cloud.Plugin{{
		Name:     "ai",
		Price:    cloud.Metered,
		Root:     ai.Use,
		Shutdown: ai.Shutdown,
	}}, []string{"ai"}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
