package egress

import (
	"os"
	"path/filepath"
	"testing"

	"hanzo.ai/cloud/sdk/session"
)

func TestChildRequiresHostEgressPolicy(t *testing.T) {
	original := policy.Swap(nil)
	t.Cleanup(func() { policy.Store(original) })
	dir := t.TempDir()
	t.Setenv("ZIP_RUNTIME_DIR", dir)
	if InstallRuntime("test") {
		t.Fatal("standalone process installed a host transport")
	}
	if err := os.WriteFile(filepath.Join(dir, session.SocketName), nil, 0600); err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("child without policy could continue with direct egress")
			}
		}()
		InstallRuntime("test")
	}()
	var gated, direct string
	SetRuntimePolicy(func(app string) bool { gated = app; return false }, func(app string) bool { direct = app; return true })
	if InstallRuntime("test") || gated != "test" || direct != "test" {
		t.Fatal("explicit direct policy was not respected")
	}
}
