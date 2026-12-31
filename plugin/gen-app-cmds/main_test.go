package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"hanzo.ai/cloud/manifest"
)

const testDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestLockedApps_ParsesPinnedStanzas(t *testing.T) {
	dir := t.TempDir()

	// Missing file returns empty map without error.
	got, err := lockedApps(filepath.Join(dir, "missing.lock"))
	if err != nil {
		t.Fatalf("missing lock: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("expected empty map for missing lock, got %v", got)
	}

	lockPath := filepath.Join(dir, "plugins.lock")
	body := strings.Join([]string{
		"# pinned plugins",
		"dns hanzoai/dns v1.2.3",
		"  linux/amd64 https://s3.hanzo.ai/p/dns " + testDigest,
		"",
		"skills hanzoai/skills v0.4.1",
		"  linux/arm64 https://s3.hanzo.ai/p/skills " + testDigest,
	}, "\n") + "\n"
	if err := os.WriteFile(lockPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = lockedApps(lockPath)
	if err != nil {
		t.Fatalf("lockedApps: %v", err)
	}
	if !got["dns"] || !got["skills"] || len(got) != 2 {
		t.Fatalf("lockedApps = %v, want {dns, skills}", got)
	}
}

func TestSync_SkipsPinnedAppAndRejectsInTreeDuplicate(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sdk", "pin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "apps", "alpha"), 0o755); err != nil {
		t.Fatal(err)
	}
	lockBody := "dns hanzoai/dns v1.2.3\n  linux/amd64 https://s3.hanzo.ai/p/dns " + testDigest + "\n"
	if err := os.WriteFile(filepath.Join(root, "sdk", "pin", "plugins.lock"), []byte(lockBody), 0o644); err != nil {
		t.Fatal(err)
	}

	apps := []manifest.App{{Name: "dns"}, {Name: "alpha"}}
	if err := sync(root, apps); err != nil {
		t.Fatalf("sync: %v", err)
	}

	// Unlocked app is scaffolded; pinned app is skipped completely.
	if _, err := os.Stat(filepath.Join(root, "plugin", "alpha", "main.go")); err != nil {
		t.Fatalf("expected alpha main.go to be scaffolded: %v", err)
	}
	for _, p := range []string{
		filepath.Join(root, "plugin", "dns", "main.go"),
		filepath.Join(root, "plugin", "dns", "doc.go"),
		filepath.Join(root, "apps", "dns", "Makefile"),
	} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("pinned app dns must not generate %s", p)
		}
	}

	// If a duplicated in-tree plugin/dns/main.go exists, sync must fail clearly.
	if err := os.MkdirAll(filepath.Join(root, "plugin", "dns"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "plugin", "dns", "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := sync(root, apps)
	if err == nil || !strings.Contains(err.Error(), "delete duplicated in-tree plugin/dns") {
		t.Fatalf("expected duplicate in-tree plugin error, got %v", err)
	}
}
