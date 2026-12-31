// Command fleet compiles a set of per-app plugin/<app> entrypoints into a
// single multi-call binary (BusyBox/k3s style) while preserving 100% HIP-0106
// process isolation: the light host (/cloud) still fork/execs each app as its
// own OS process via relative symlinks (/<app> -> core) or via CLOUD_PLUGIN
// when invoked from a digest-cached remote download (plugins.lock).
//
// Because every plugin/<app>/*.go is transformed in-place into a temporary
// subpackage inside the module (package main -> package p_<app>, func main ->
// func Main), there is zero duplication and zero drift from plugin/<app>.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"

	"hanzo.ai/cloud/sdk/pin"
)

// defaultCoreApps are the non-eager subsystems included alongside every
// Eager: true app in `-group core` so local dev (IAM, AI, Base, Flags, Events,
// Audit, Flow, Knowledge, Sandbox, Search, Code, Billing, Account, Team) boots
// 100% offline with zero network fetch after pulling the slim image.
// Embedded subsystems (e.g. commerce) live natively inside /cloud and need no
// child pack binary in the default deployment.
var defaultCoreApps = []string{
	"account",
	"agent",
	"ai",
	"audit",
	"base",
	"billing",
	"code",
	"devices",
	"event",
	"flag",
	"flow",
	"iam",
	"knowledge",
	"sandbox",
	"search",
	"team",
}

type manifestRow struct {
	name       string
	eager      bool
	coresident bool
	embedded   bool
}

var (
	reRowName  = regexp.MustCompile(`\{Name:\s*"([^"]+)"`)
	reEager    = regexp.MustCompile(`\bEager:\s*true\b`)
	reCores    = regexp.MustCompile(`\bCoresident:\s*true\b`)
	reEmbedded = regexp.MustCompile(`\bEmbedded:\s*true\b`)
)

func parseManifest(path string) ([]manifestRow, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var rows []manifestRow
	seen := map[string]bool{}
	for _, line := range strings.Split(string(b), "\n") {
		m := reRowName.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		name := m[1]
		if seen[name] {
			continue
		}
		seen[name] = true
		rows = append(rows, manifestRow{
			name:       name,
			eager:      reEager.MatchString(line),
			coresident: reCores.MatchString(line),
			embedded:   reEmbedded.MatchString(line),
		})
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("no manifest rows found in %s", path)
	}
	return rows, nil
}

func readLockedApps(lockPath string) (map[string]bool, error) {
	f, err := os.Open(lockPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	parsed, err := pin.Parse(f)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(parsed.Entries))
	for _, e := range parsed.Entries {
		out[e.Name] = true
	}
	return out, nil
}

func selectApps(rows []manifestRow, group, explicit, exclude string, locked map[string]bool) ([]string, error) {
	// buildable includes all non-coresident rows (including Embedded and locked
	// apps if an operator explicitly requests `-apps <name>`).
	// all/core/ext only include in-tree spawned child processes, excluding Embedded
	// apps (compiled into /cloud) and locked apps (built in their own service repos).
	buildable := map[string]manifestRow{}
	spawned := map[string]manifestRow{}
	var all []string
	for _, r := range rows {
		if r.coresident {
			continue
		}
		buildable[r.name] = r
		if r.embedded || locked[r.name] {
			continue
		}
		spawned[r.name] = r
		all = append(all, r.name)
	}
	sort.Strings(all)

	coreSet := map[string]bool{}
	for _, r := range rows {
		if !r.coresident && !r.embedded && !locked[r.name] && r.eager {
			coreSet[r.name] = true
		}
	}
	for _, n := range defaultCoreApps {
		if _, ok := spawned[n]; ok {
			coreSet[n] = true
		}
	}

	var picked []string
	if strings.TrimSpace(explicit) != "" {
		for _, n := range strings.FieldsFunc(explicit, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' }) {
			if _, ok := buildable[n]; !ok {
				return nil, fmt.Errorf("unknown or coresident app %q", n)
			}
			picked = append(picked, n)
		}
	} else {
		switch group {
		case "all":
			picked = append(picked, all...)
		case "core":
			for _, n := range all {
				if coreSet[n] {
					picked = append(picked, n)
				}
			}
		case "ext":
			for _, n := range all {
				if !coreSet[n] {
					picked = append(picked, n)
				}
			}
		default:
			return nil, fmt.Errorf("unknown -group %q (want core, ext, or all)", group)
		}
	}

	if strings.TrimSpace(exclude) != "" {
		drop := map[string]bool{}
		for _, n := range strings.FieldsFunc(exclude, func(r rune) bool { return r == ',' || r == ' ' }) {
			drop[n] = true
		}
		var kept []string
		for _, n := range picked {
			if !drop[n] {
				kept = append(kept, n)
			}
		}
		picked = kept
	}
	sort.Strings(picked)
	picked = slices.Compact(picked)
	return picked, nil
}

// filterLocalApps drops any locked app whose plugin/<name> directory is absent
// on disk because it is externalized to its own service repo. Non-locked apps
// missing plugin/<name> are kept so generate fails with an explicit error.
func filterLocalApps(root string, apps []string, locked map[string]bool) []string {
	out := make([]string, 0, len(apps))
	for _, app := range apps {
		if locked[app] {
			if _, err := os.Stat(filepath.Join(root, "plugin", app)); os.IsNotExist(err) {
				continue
			}
		}
		out = append(out, app)
	}
	return out
}

func readModulePath(goModPath string) (string, error) {
	b, err := os.ReadFile(goModPath)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "module ") {
			return strings.TrimSpace(strings.TrimPrefix(line, "module ")), nil
		}
	}
	return "", fmt.Errorf("module directive not found in %s", goModPath)
}

func generate(repo, stageDir, modPath string, apps []string) error {
	if err := os.RemoveAll(stageDir); err != nil {
		return err
	}
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		return err
	}
	var imports, entries []string
	for _, app := range apps {
		srcDir := filepath.Join(repo, "plugin", app)
		dirEntries, err := os.ReadDir(srcDir)
		if err != nil {
			return fmt.Errorf("read plugin/%s: %w", app, err)
		}
		pkgName := "p_" + strings.ReplaceAll(app, "-", "_")
		dstDir := filepath.Join(stageDir, pkgName)
		if err := os.MkdirAll(dstDir, 0o755); err != nil {
			return err
		}
		hasMain := false
		for _, de := range dirEntries {
			if de.IsDir() || !strings.HasSuffix(de.Name(), ".go") || strings.HasSuffix(de.Name(), "_test.go") {
				continue
			}
			srcFile := filepath.Join(srcDir, de.Name())
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, srcFile, nil, parser.ParseComments)
			if err != nil {
				return fmt.Errorf("parse %s: %w", srcFile, err)
			}
			f.Name.Name = pkgName
			for _, decl := range f.Decls {
				if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == "main" {
					fn.Name.Name = "Main"
					hasMain = true
				}
			}
			var buf strings.Builder
			if err := format.Node(&buf, fset, f); err != nil {
				return fmt.Errorf("format %s: %w", srcFile, err)
			}
			if err := os.WriteFile(filepath.Join(dstDir, de.Name()), []byte(buf.String()), 0o644); err != nil {
				return err
			}
		}
		if !hasMain {
			return fmt.Errorf("plugin/%s has no func main()", app)
		}
		rel, err := filepath.Rel(repo, dstDir)
		if err != nil {
			return err
		}
		imports = append(imports, fmt.Sprintf("\t%s %q", pkgName, modPath+"/"+filepath.ToSlash(rel)))
		entries = append(entries, fmt.Sprintf("\t%q: %s.Main,", app, pkgName))
	}

	mainSrc := fmt.Sprintf(`// Code generated by cmd/fleet; DO NOT EDIT.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"

%s
)

var dispatch = map[string]func(){
%s
}

func main() {
	name := filepath.Base(os.Args[0])
	fn, ok := dispatch[name]
	if !ok {
		if env := os.Getenv("CLOUD_PLUGIN"); env != "" {
			fn, ok = dispatch[env]
		}
	}
	if !ok {
		fmt.Fprintf(os.Stderr, "fleet: unknown plugin %%q (CLOUD_PLUGIN=%%q)\n", name, os.Getenv("CLOUD_PLUGIN"))
		os.Exit(2)
	}
	runtime.GC()
	debug.FreeOSMemory()
	fn()
}
`, strings.Join(imports, "\n"), strings.Join(entries, "\n"))

	return os.WriteFile(filepath.Join(stageDir, "main.go"), []byte(mainSrc), 0o644)
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func main() {
	var (
		repo     = flag.String("repo", ".", "repository root containing go.mod, manifest/apps.go, and plugin/")
		group    = flag.String("group", "core", "app group to build: core, ext, or all")
		appsFlag = flag.String("apps", "", "explicit comma- or space-separated app list (overrides -group)")
		exclude  = flag.String("exclude", "", "comma- or space-separated apps to omit")
		listOnly = flag.Bool("list", false, "print selected app names (one per line) and exit without building")
		outBin   = flag.String("o", "", "output multi-call binary path")
		linksDir = flag.String("links", "", "directory to create relative symlinks <app> -> basename(-o)")
		tags     = flag.String("tags", "sqlite_fts5 sqlite_math_functions", "go build -tags")
		ldflags  = flag.String("ldflags", "-s -w", "go build -ldflags")
		goos     = flag.String("goos", "", "target GOOS (defaults to host/env)")
		goarch   = flag.String("goarch", "", "target GOARCH (defaults to host/env)")
		cgo      = flag.String("cgo", "", "CGO_ENABLED override (0 or 1; defaults to env)")
		buildvcs = flag.Bool("buildvcs", false, "pass -buildvcs to go build (default false for deterministic layers)")
	)
	flag.Parse()

	root, err := filepath.Abs(*repo)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fleet: %v\n", err)
		os.Exit(1)
	}
	rows, err := parseManifest(filepath.Join(root, "manifest", "apps.go"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "fleet: %v\n", err)
		os.Exit(1)
	}
	locked, err := readLockedApps(filepath.Join(root, "sdk", "pin", "plugins.lock"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "fleet: plugins.lock: %v\n", err)
		os.Exit(1)
	}
	apps, err := selectApps(rows, *group, *appsFlag, *exclude, locked)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fleet: %v\n", err)
		os.Exit(1)
	}
	apps = filterLocalApps(root, apps, locked)
	if *listOnly {
		for _, a := range apps {
			fmt.Println(a)
		}
		return
	}
	if *outBin == "" {
		fmt.Fprintln(os.Stderr, "fleet: -o <output-binary> is required (or pass -list)")
		os.Exit(2)
	}
	if len(apps) == 0 {
		fmt.Fprintln(os.Stderr, "fleet: zero apps selected")
		os.Exit(1)
	}

	modPath, err := readModulePath(filepath.Join(root, "go.mod"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "fleet: %v\n", err)
		os.Exit(1)
	}
	outAbs, err := filepath.Abs(*outBin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fleet: %v\n", err)
		os.Exit(1)
	}
	if err := os.MkdirAll(filepath.Dir(outAbs), 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "fleet: %v\n", err)
		os.Exit(1)
	}

	stageDir, err := os.MkdirTemp(root, ".fleet-stage-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "fleet: %v\n", err)
		os.Exit(1)
	}
	defer os.RemoveAll(stageDir)

	if err := generate(root, stageDir, modPath, apps); err != nil {
		fmt.Fprintf(os.Stderr, "fleet: %v\n", err)
		os.Exit(1)
	}

	relStage, err := filepath.Rel(root, stageDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fleet: %v\n", err)
		os.Exit(1)
	}

	args := []string{"build", "-trimpath"}
	if !*buildvcs {
		args = append(args, "-buildvcs=false")
	}
	if strings.TrimSpace(*tags) != "" {
		args = append(args, "-tags", *tags)
	}
	if strings.TrimSpace(*ldflags) != "" {
		args = append(args, "-ldflags", *ldflags)
	}
	args = append(args, "-o", outAbs, "./"+filepath.ToSlash(relStage))

	cmd := exec.Command("go", args...)
	cmd.Dir = root
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	env := append(os.Environ(), "GOWORK=off")
	if *goos != "" {
		env = append(env, "GOOS="+*goos)
	}
	if *goarch != "" {
		env = append(env, "GOARCH="+*goarch)
	}
	if *cgo != "" {
		env = append(env, "CGO_ENABLED="+*cgo)
	}
	cmd.Env = env
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "fleet: go build failed: %v\n", err)
		os.Exit(1)
	}

	if *linksDir != "" {
		if err := writeLinks(*linksDir, outAbs, apps); err != nil {
			fmt.Fprintf(os.Stderr, "fleet: %v\n", err)
			os.Exit(1)
		}
	}

	sum, err := sha256File(outAbs)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fleet: sha256: %v\n", err)
		os.Exit(1)
	}
	fi, _ := os.Stat(outAbs)
	platOS := *goos
	if platOS == "" {
		platOS = runtime.GOOS
	}
	platArch := *goarch
	if platArch == "" {
		platArch = runtime.GOARCH
	}
	fmt.Fprintf(os.Stderr, ">> fleet(%s): %d apps -> %s (%s/%s, %.1f MiB, sha256:%s)\n",
		*group, len(apps), outAbs, platOS, platArch, float64(fi.Size())/1048576, sum)
}

// writeLinks writes sibling symlinks <app> -> filepath.Base(outBin) inside
// linksDir. It deliberately uses the basename even when linksDir !=
// filepath.Dir(outBin) because OCI layer staging puts binaries and symlinks
// into separate build directories that are later overlaid together at "/".
func writeLinks(linksDir, outBin string, apps []string) error {
	ld, err := filepath.Abs(linksDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(ld, 0o755); err != nil {
		return err
	}
	target := filepath.Base(outBin)
	for _, app := range apps {
		linkPath := filepath.Join(ld, app)
		_ = os.Remove(linkPath)
		if err := os.Symlink(target, linkPath); err != nil {
			return fmt.Errorf("symlink %s -> %s: %w", linkPath, target, err)
		}
	}
	return nil
}
