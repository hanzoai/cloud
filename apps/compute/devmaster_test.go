package compute

import (
	"os"
	"testing"

	// devmaster keys this test binary: cek opens nothing without a master, and a test
	// process has no KMS to resolve one from.
	_ "hanzo.ai/cloud/sdk/kit/master"
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "compute-test-*")
	if err != nil {
		panic(err)
	}
	if os.Getenv("CLOUD_DATA_DIR") == "" {
		_ = os.Setenv("CLOUD_DATA_DIR", dir)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
