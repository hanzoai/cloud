package edge

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A policy database that will not open at boot is opened later, not ignored.
func TestStoreReopens(t *testing.T) {
	prevFirst, prevMax := reopenFirst, reopenMax
	reopenFirst, reopenMax = 10*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { reopenFirst, reopenMax = prevFirst, prevMax })
	t.Setenv("CLOUD_SQL_DSN", "")

	dir := filepath.Join(t.TempDir(), "data")
	if err := os.WriteFile(dir, nil, 0o600); err != nil { // a file where the directory goes
		t.Fatal(err)
	}
	s, err := New(dir, "admin", Policy{})
	if err == nil {
		t.Fatal("New opened a database under a file")
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	for range 500 {
		if s.db.Load() != nil {
			if _, _, err := s.Get(context.Background(), "acme"); err != nil {
				t.Fatal(err)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the policy database was never opened")
}
