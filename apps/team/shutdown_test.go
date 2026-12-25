package team

import (
	"path/filepath"
	"testing"
)

// Shutdown closes every store the mount opened: none keeps a working copy, so
// each is written to its file.
func TestShutdownClosesStores(t *testing.T) {
	work := t.TempDir()
	t.Setenv("HANZO_SQLITE_RAMFS_DIR", work)
	mountTeam(t)
	if err := Shutdown(); err != nil {
		t.Fatal(err)
	}
	if left, _ := filepath.Glob(filepath.Join(work, "*")); len(left) != 0 {
		t.Fatalf("%d store(s) still open after Shutdown", len(left))
	}
}
