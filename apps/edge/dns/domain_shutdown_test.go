package dns

import (
	"path/filepath"
	"testing"

	"hanzo.ai/cloud/sdk"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// Shutdown closes every store Use opened: none keeps a working copy, so each is
// written to its file.
func TestDomainShutdownClosesStores(t *testing.T) {
	work := t.TempDir()
	t.Setenv("HANZO_SQLITE_RAMFS_DIR", work)
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	app := zip.New(zip.Config{Logger: luxlog.New("test"), DisableStartupMessage: true})
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatal(err)
	}
	if err := Shutdown(); err != nil {
		t.Fatal(err)
	}
	if left, _ := filepath.Glob(filepath.Join(work, "*")); len(left) != 0 {
		t.Fatalf("%d store(s) still open after Shutdown", len(left))
	}
}
