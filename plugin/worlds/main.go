package main

import (
	"fmt"
	"hanzo.ai/cloud/apps/worlds"
	_ "hanzo.ai/cloud/internal/driver"
	_ "hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/sdk"
	"os"
)

func main() {
	if err := cloud.Listen([]cloud.Plugin{{Name: "worlds", Price: cloud.Free, Use: worlds.Use}}, []string{"worlds"}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
