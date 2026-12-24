package git

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNewStorageStatelessSkipsReadOnlyDataDir(t *testing.T) {
	roDir := t.TempDir()
	if err := os.Chmod(roDir, 0o500); err != nil {
		t.Fatalf("chmod 0500: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(roDir, 0o700) })

	t.Setenv("CLOUD_STATELESS", "true")
	gitRoot := filepath.Join(roDir, "git")

	st, err := newStorage(gitRoot)
	if err != nil {
		t.Fatalf("newStorage(%q) under CLOUD_STATELESS=true failed: %v", gitRoot, err)
	}
	if st == nil || st.rootDir != gitRoot {
		t.Fatalf("unexpected storage: %+v", st)
	}
	if _, statErr := os.Stat(gitRoot); !os.IsNotExist(statErr) {
		t.Fatalf("newStorage created %q under CLOUD_STATELESS=true (statErr=%v)", gitRoot, statErr)
	}
}
