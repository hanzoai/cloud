package main

import (
	"fmt"
	"os"

	"hanzo.ai/cloud/apps/social"
	_ "hanzo.ai/cloud/internal/driver"
	_ "hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/sdk"
)

// Standalone entry for the post plugin app (/v1/post, /v1/channel).
func main() {
	if err := cloud.Listen([]cloud.Plugin{{
		Name:     "post",
		Price:    cloud.Free,
		Use:      social.MountPost,
		Shutdown: cloud.CtxShutdown(social.Shutdown),
	}}, []string{"post"}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
