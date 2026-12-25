package limits

import (
	"path/filepath"
	"testing"
)

// Close closes the shared limiter's store, which writes it to its file.
func TestCloseClosesTheSharedStore(t *testing.T) {
	work := t.TempDir()
	t.Setenv("HANZO_SQLITE_RAMFS_DIR", work)
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	if _, err := Shared(); err != nil {
		t.Fatal(err)
	}
	if err := Close(); err != nil {
		t.Fatal(err)
	}
	if left, _ := filepath.Glob(filepath.Join(work, "*")); len(left) != 0 {
		t.Fatalf("%d store(s) still open after Close", len(left))
	}
}
