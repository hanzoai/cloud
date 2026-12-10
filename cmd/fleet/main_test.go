package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSelectAppsCoreAndExtPartitionAllSpawned(t *testing.T) {
	rows, err := parseManifest(filepath.Join("..", "..", "manifest", "apps.go"))
	if err != nil {
		t.Fatalf("parseManifest: %v", err)
	}
	core, err := selectApps(rows, "core", "", "")
	if err != nil {
		t.Fatalf("selectApps core: %v", err)
	}
	ext, err := selectApps(rows, "ext", "", "")
	if err != nil {
		t.Fatalf("selectApps ext: %v", err)
	}
	all, err := selectApps(rows, "all", "", "")
	if err != nil {
		t.Fatalf("selectApps all: %v", err)
	}
	if len(core) == 0 || len(ext) == 0 {
		t.Fatalf("expected non-empty core (%d) and ext (%d)", len(core), len(ext))
	}
	for _, r := range rows {
		if r.coresident || r.embedded {
			if slices.Contains(all, r.name) {
				t.Errorf("coresident/embedded app %q should not be in all", r.name)
			}
			continue
		}
		if r.eager && !slices.Contains(core, r.name) {
			t.Errorf("eager app %q missing from core group", r.name)
		}
	}
	for _, embedded := range []string{"commerce", "dns", "skills"} {
		if slices.Contains(core, embedded) || slices.Contains(ext, embedded) || slices.Contains(all, embedded) {
			t.Errorf("embedded %s must not be in default spawned core/ext/all packs", embedded)
		}
	}
	explicitEmbedded, err := selectApps(rows, "core", "commerce,dns,skills", "")
	if err != nil || !slices.Equal(explicitEmbedded, []string{"commerce", "dns", "skills"}) {
		t.Errorf("explicit -apps commerce,dns,skills should remain buildable for distributed nodes, got %v err=%v", explicitEmbedded, err)
	}
	combined := append(append([]string(nil), core...), ext...)
	slices.Sort(combined)
	if !slices.Equal(combined, all) {
		t.Fatalf("core (%d) + ext (%d) != all (%d)", len(core), len(ext), len(all))
	}
	for _, c := range core {
		if slices.Contains(ext, c) {
			t.Errorf("app %q appears in both core and ext", c)
		}
	}
	for _, required := range []string{"agent", "sandbox"} {
		if !slices.Contains(core, required) {
			t.Errorf("agentic coding runtime app %q must be in core group", required)
		}
	}
}

func TestGenerateRewritesPackageAndMain(t *testing.T) {
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.com/test\n\ngo 1.27\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	appDir := filepath.Join(repo, "plugin", "alpha")
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(repo, ".stage")
	if err := generate(repo, stage, "example.com/test", []string{"alpha"}); err != nil {
		t.Fatalf("generate: %v", err)
	}
	pkgBytes, err := os.ReadFile(filepath.Join(stage, "p_alpha", "main.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(pkgBytes), "package p_alpha") || !strings.Contains(string(pkgBytes), "func Main()") {
		t.Fatalf("unexpected rewritten plugin:\n%s", pkgBytes)
	}
	mainBytes, err := os.ReadFile(filepath.Join(stage, "main.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(mainBytes), `CLOUD_PLUGIN`) ||
		!strings.Contains(string(mainBytes), `"alpha": p_alpha.Main`) ||
		!strings.Contains(string(mainBytes), `runtime.GC()`) ||
		!strings.Contains(string(mainBytes), `debug.FreeOSMemory()`) {
		t.Fatalf("unexpected dispatcher:\n%s", mainBytes)
	}
}

func TestWriteLinksAlwaysUsesBasenameTarget(t *testing.T) {
	root := t.TempDir()
	out := filepath.Join(root, "core-layer", "core")
	linksDir := filepath.Join(root, "links-layer")
	if err := writeLinks(linksDir, out, []string{"iam", "ai"}); err != nil {
		t.Fatalf("writeLinks: %v", err)
	}
	for _, app := range []string{"iam", "ai"} {
		got, err := os.Readlink(filepath.Join(linksDir, app))
		if err != nil {
			t.Fatalf("Readlink(%s): %v", app, err)
		}
		if got != filepath.Base(out) {
			t.Fatalf("symlink %s target = %q, want %q", app, got, filepath.Base(out))
		}
	}
}
