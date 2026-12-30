package exec

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/cloud/client"
	sandboxpeer "hanzo.ai/cloud/client/sandbox"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

const (
	peakRSSMarker   = "__HANZO_PEAK_RSS_KIB="
	maxTestArgs     = 64
	maxTestArgBytes = 1024
	maxTestEnvVars  = 64
)

var (
	gitRefRE     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,254}$`)
	relDirRE     = regexp.MustCompile(`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$`)
	envKeyRE     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	bunPassRE    = regexp.MustCompile(`(?m)^\s*(\d+)\s+pass\b`)
	bunFailRE    = regexp.MustCompile(`(?m)^\s*(\d+)\s+fail\b`)
	bunSkipRE    = regexp.MustCompile(`(?m)^\s*(\d+)\s+skip\b`)
	cargoSumRE   = regexp.MustCompile(`test result:\s+\S+\.\s+(\d+)\s+passed;\s+(\d+)\s+failed;\s+(\d+)\s+ignored`)
	pytestPassRE = regexp.MustCompile(`(\d+)\s+passed\b`)
	pytestFailRE = regexp.MustCompile(`(\d+)\s+(?:failed|error|errors)\b`)
	pytestSkipRE = regexp.MustCompile(`(\d+)\s+skipped\b`)
)

// TestRun is the request body for POST /v1/test. Every field carries `url:"-"`
// so query parameters can never override the JSON body.
type TestRun struct {
	// Lang selects the test toolchain: bun (or ts, js, tsx, jsx), go, rust (or rs),
	// or python (or py). Omitting lang auto-detects from workspace files
	// (bun.lock/bun.lockb/package.json -> bun test, go.mod -> go test -json ./...,
	// Cargo.toml -> cargo test, pyproject.toml -> uv run pytest).
	Lang string `json:"lang,omitempty" url:"-"`
	// Repo is an optional HTTPS git repository URL cloned into the sandbox before
	// running tests. Must use https with no embedded credentials or shell
	// metacharacters.
	Repo string `json:"repo,omitempty" url:"-"`
	// Ref is an optional git branch, tag, or commit SHA checked out when Repo is set.
	Ref string `json:"ref,omitempty" url:"-"`
	// Dir is an optional relative subdirectory within the repository or sandbox
	// workspace in which to execute tests. Must not be absolute or contain '..'.
	Dir string `json:"dir,omitempty" url:"-"`
	// Filter narrows executed tests: test pattern for bun test, -run for go test,
	// name filter for cargo test, or -k for pytest. Leading '-' and shell
	// metacharacters are rejected.
	Filter string `json:"filter,omitempty" url:"-"`
	// Args are additional arguments appended verbatim to the test runner's argv.
	Args []string `json:"args,omitempty" url:"-"`
	// SessionID resumes an existing tenant sandbox instead of leasing a fresh one,
	// keeping dependencies and build outputs warm across runs.
	SessionID string `json:"session_id,omitempty" url:"-"`
	// Env sets extra environment variables for the test process. Keys must match
	// ^[A-Za-z_][A-Za-z0-9_]*$.
	Env map[string]string `json:"env,omitempty" url:"-"`
}

// TestResult is the structured outcome of POST /v1/test. A failing test suite
// exits non-zero and still answers HTTP 200 with ok=false so callers distinguish
// test failures from infrastructure errors.
type TestResult struct {
	// Ok is true when the test runner exited with status 0.
	Ok bool `json:"ok"`
	// ExitCode is the test runner's process exit status (0 on pass).
	ExitCode int `json:"exit_code"`
	// Lang is the canonical toolchain that ran: bun, go, rust, or python.
	Lang string `json:"lang"`
	// Runner is the test command executed (for example "bun test",
	// "go test -json ./...", "cargo test", or "uv run pytest").
	Runner string `json:"runner"`
	// Passed is the count of passing tests parsed from runner output.
	Passed int `json:"passed"`
	// Failed is the count of failing tests parsed from runner output.
	Failed int `json:"failed"`
	// Skipped is the count of skipped or ignored tests parsed from runner output.
	Skipped int `json:"skipped"`
	// DurationMS is the wall-clock duration of the test run in milliseconds.
	DurationMS int64 `json:"duration_ms"`
	// PeakRSSKiB is the peak resident set size of the test process in KiB when
	// measurable inside the sandbox.
	PeakRSSKiB int64 `json:"peak_rss_kib,omitempty"`
	// Stdout is the standard output captured from the test runner.
	Stdout string `json:"stdout"`
	// Stderr is the standard error captured from the test runner.
	Stderr string `json:"stderr"`
	// SessionID is the tenant sandbox session id that executed the tests.
	SessionID string `json:"session_id"`
}

// runTest runs a project test suite inside the caller's warm tenant sandbox.
//
// When `lang` is omitted, the workspace is inspected for canonical manifest files:
// `bun.lock`/`bun.lockb`/`package.json` runs `bun test`, `go.mod` runs
// `go test -json ./...`, `Cargo.toml` runs `cargo test`, and `pyproject.toml`
// runs `uv run pytest`.
//
// Every user-supplied argument (`dir`, `filter`, `args`, `env`, `repo`, `ref`) is
// strictly validated and passed via positional argv with zero shell interpolation.
// A test suite that fails exits non-zero and answers HTTP 200 with `ok: false`,
// `exit_code`, parsed counts (`passed`, `failed`, `skipped`), `duration_ms`, and
// `peak_rss_kib` when measurable.
//
// Requires a validated IAM principal; the sandbox is leased strictly for the
// caller's validated org and subject.
func runTest(ctx context.Context, in *TestRun) (*TestResult, error) {
	org, err := tenantOf(ctx)
	if err != nil {
		return nil, err
	}
	if in == nil {
		in = &TestRun{}
	}
	lang, err := normalizeTestLang(in.Lang)
	if err != nil {
		return nil, err
	}
	repo, err := validateTestRepo(in.Repo)
	if err != nil {
		return nil, err
	}
	ref, err := validateTestRef(in.Ref)
	if err != nil {
		return nil, err
	}
	dir, err := validateTestDir(in.Dir)
	if err != nil {
		return nil, err
	}
	filter, err := validateTestFilter(in.Filter)
	if err != nil {
		return nil, err
	}
	if err := validateTestArgs(in.Args); err != nil {
		return nil, err
	}
	envPairs, err := validateTestEnv(in.Env)
	if err != nil {
		return nil, err
	}

	ch, err := afford(ctx)
	if err != nil {
		return nil, cloud.Denied(err)
	}
	defer ch.Release()

	sctx, done, err := callCtx(ctx, org)
	if err != nil {
		return nil, err
	}
	defer done()

	sb, err := lease(sctx, strings.TrimSpace(in.SessionID))
	if err != nil {
		return nil, err
	}

	if repo != "" {
		if err := cloneInSandbox(sctx, sb.ID, repo, ref); err != nil {
			return nil, err
		}
	}

	if lang == "" {
		lang, err = detectTestLang(sctx, sb.ID, dir)
		if err != nil {
			return nil, err
		}
	}

	runnerLabel, cmdArgv := buildTestCommand(lang, filter, in.Args)
	execArgv := wrapSandboxExec(dir, envPairs, cmdArgv)

	start := time.Now()
	ran, err := sandboxpeer.SandboxRun(sctx, &client.RunIn{ID: sb.ID, Argv: execArgv})
	durationMS := time.Since(start).Milliseconds()
	if err != nil {
		return nil, err
	}
	charge(ch)

	cleanStderr, peakRSS := extractPeakRSS(ran.Stderr)
	passed, failed, skipped := parseTestCounts(lang, ran.Stdout, cleanStderr)

	return &TestResult{
		Ok:         ran.ExitCode == 0,
		ExitCode:   ran.ExitCode,
		Lang:       lang,
		Runner:     runnerLabel,
		Passed:     passed,
		Failed:     failed,
		Skipped:    skipped,
		DurationMS: durationMS,
		PeakRSSKiB: peakRSS,
		Stdout:     ran.Stdout,
		Stderr:     cleanStderr,
		SessionID:  sb.ID,
	}, nil
}

func normalizeTestLang(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return "", nil
	case "bun", "js", "jsx", "ts", "tsx", "javascript", "typescript":
		return "bun", nil
	case "go", "golang":
		return "go", nil
	case "rust", "rs", "cargo":
		return "rust", nil
	case "python", "py", "pytest":
		return "python", nil
	default:
		return "", zip.ErrBadRequest("lang must be one of bun, go, rust, python (or omitted for auto-detection)")
	}
}

func validateTestRepo(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if len(s) > 512 || strings.HasPrefix(s, "-") || strings.ContainsAny(s, " \t\r\n;&|$`(){}<>*?[]\\'\"^~#\x00") {
		return "", zip.ErrBadRequest("repo contains disallowed characters")
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return "", zip.ErrBadRequest("repo must be an https URL without embedded credentials")
	}
	return s, nil
}

func validateTestRef(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if !gitRefRE.MatchString(s) || strings.Contains(s, "..") {
		return "", zip.ErrBadRequest("ref must be a valid git branch, tag, or commit SHA")
	}
	return s, nil
}

func validateTestDir(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if strings.ContainsAny(s, " \t\r\n;&|$`(){}<>*?[]\\'\"^~#\x00") || strings.HasPrefix(s, "/") || strings.HasPrefix(s, "-") {
		return "", zip.ErrBadRequest("dir must be a safe relative path")
	}
	s = path.Clean(s)
	if s == "." {
		return "", nil
	}
	if !relDirRE.MatchString(s) || slices.Contains(strings.Split(s, "/"), "..") {
		return "", zip.ErrBadRequest("dir must be a relative path inside the workspace")
	}
	return s, nil
}

func validateTestFilter(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if len(s) > 256 {
		return "", zip.ErrBadRequest("filter exceeds maximum length")
	}
	if strings.HasPrefix(s, "-") {
		return "", zip.ErrBadRequest("filter must not start with '-'")
	}
	if strings.ContainsAny(s, "\x00\r\n\t;&|$`(){}<>\\'\"") {
		return "", zip.ErrBadRequest("filter contains disallowed characters")
	}
	return s, nil
}

func validateTestArgs(args []string) error {
	if len(args) > maxTestArgs {
		return zip.ErrBadRequest(fmt.Sprintf("at most %d args allowed", maxTestArgs))
	}
	for _, a := range args {
		if len(a) > maxTestArgBytes || strings.ContainsAny(a, "\x00\r\n") {
			return zip.ErrBadRequest("args contain invalid control characters or exceed length limit")
		}
	}
	return nil
}

func validateTestEnv(m map[string]string) ([]string, error) {
	if len(m) == 0 {
		return nil, nil
	}
	if len(m) > maxTestEnvVars {
		return nil, zip.ErrBadRequest(fmt.Sprintf("at most %d env vars allowed", maxTestEnvVars))
	}
	keys := make([]string, 0, len(m))
	for k, v := range m {
		if !envKeyRE.MatchString(k) {
			return nil, zip.ErrBadRequest("env key must match ^[A-Za-z_][A-Za-z0-9_]*$")
		}
		if strings.ContainsRune(v, 0) {
			return nil, zip.ErrBadRequest("env value must not contain NUL bytes")
		}
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+m[k])
	}
	return out, nil
}

// cloneInSandbox clones repo (and optionally checks out ref) using strictly
// positional argv so neither repo nor ref is ever shell-interpolated.
func cloneInSandbox(ctx context.Context, sbID, repo, ref string) error {
	const script = `git clone --depth 1 -- "$1" . && if [ -n "$2" ]; then git fetch --depth 1 origin "$2" && git checkout -q FETCH_HEAD; fi`
	ran, err := sandboxpeer.SandboxRun(ctx, &client.RunIn{
		ID:   sbID,
		Argv: []string{"sh", "-c", script, "sh", repo, ref},
	})
	if err != nil {
		return err
	}
	if ran.ExitCode != 0 {
		return zip.Errorf(400, "git clone failed (exit %d): %s", ran.ExitCode, strings.TrimSpace(ran.Stderr))
	}
	return nil
}

func detectTestLang(ctx context.Context, sbID, dir string) (string, error) {
	if b, err := sandboxpeer.SandboxRead(ctx, &client.PathIn{ID: sbID, Path: dir}); err == nil && b != nil && b.Dir {
		if lang := detectLangFromEntries(b.Entries, ""); lang != "" {
			return lang, nil
		}
	}
	if dir != "" {
		if b, err := sandboxpeer.SandboxRead(ctx, &client.PathIn{ID: sbID, Path: ""}); err == nil && b != nil && b.Dir {
			if lang := detectLangFromEntries(b.Entries, dir); lang != "" {
				return lang, nil
			}
		}
	}
	ran, err := sandboxpeer.SandboxRun(ctx, &client.RunIn{
		ID:   sbID,
		Argv: []string{"sh", "-c", `if [ -n "$1" ]; then cd -- "$1" || exit 0; fi; ls -1A`, "sh", dir},
	})
	if err == nil && ran.ExitCode == 0 {
		if lang := detectLangFromEntries(strings.Split(ran.Stdout, "\n"), ""); lang != "" {
			return lang, nil
		}
	}
	return "", zip.ErrBadRequest("could not detect project language; specify lang (bun, go, rust, python)")
}

func detectLangFromEntries(entries []string, dir string) string {
	has := map[string]bool{}
	prefix := ""
	if dir != "" {
		prefix = strings.TrimSuffix(dir, "/") + "/"
	}
	for _, raw := range entries {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if prefix != "" {
			if !strings.HasPrefix(name, prefix) {
				continue
			}
			name = strings.TrimPrefix(name, prefix)
		}
		if strings.Contains(name, "/") {
			continue
		}
		has[name] = true
	}
	switch {
	case has["bun.lock"], has["bun.lockb"], has["package.json"]:
		return "bun"
	case has["go.mod"]:
		return "go"
	case has["Cargo.toml"]:
		return "rust"
	case has["pyproject.toml"], has["pytest.ini"], has["setup.py"], has["requirements.txt"]:
		return "python"
	default:
		return ""
	}
}

func buildTestCommand(lang, filter string, extra []string) (string, []string) {
	var runner string
	var argv []string
	switch lang {
	case "bun":
		runner = "bun test"
		argv = []string{"bun", "test"}
		if filter != "" {
			argv = append(argv, filter)
		}
	case "go":
		runner = "go test -json ./..."
		argv = []string{"go", "test", "-json", "./..."}
		if filter != "" {
			argv = append(argv, "-run", filter)
		}
	case "rust":
		runner = "cargo test"
		argv = []string{"cargo", "test"}
		if filter != "" {
			argv = append(argv, filter)
		}
	case "python":
		runner = "uv run pytest"
		argv = []string{"uv", "run", "pytest"}
		if filter != "" {
			argv = append(argv, "-k", filter)
		}
	}
	if len(extra) > 0 {
		argv = append(argv, extra...)
	}
	return runner, argv
}

// wrapSandboxExec wraps a command with optional chdir, env pairs, and peak RSS
// measurement. Every variable argument is passed strictly as positional argv,
// never interpolated into shell source.
func wrapSandboxExec(dir string, envPairs, cmdArgv []string) []string {
	const script = `if [ -n "$1" ]; then cd -- "$1" || exit $?; fi; shift
if [ -x /usr/bin/time ]; then
  /usr/bin/time -f "__HANZO_PEAK_RSS_KIB=%M" -o /tmp/.hanzo-rss -- "$@"
  rc=$?
  if [ -f /tmp/.hanzo-rss ]; then cat /tmp/.hanzo-rss >&2; rm -f /tmp/.hanzo-rss; fi
  exit $rc
fi
exec "$@"`
	out := make([]string, 0, 5+len(envPairs)+len(cmdArgv)+1)
	out = append(out, "sh", "-c", script, "sh", dir)
	if len(envPairs) > 0 {
		out = append(out, "env")
		out = append(out, envPairs...)
	}
	out = append(out, cmdArgv...)
	return out
}

func extractPeakRSS(stderr string) (string, int64) {
	if !strings.Contains(stderr, peakRSSMarker) {
		return stderr, 0
	}
	lines := strings.Split(stderr, "\n")
	kept := make([]string, 0, len(lines))
	var peak int64
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, peakRSSMarker) {
			if n, err := strconv.ParseInt(strings.TrimPrefix(trimmed, peakRSSMarker), 10, 64); err == nil && n > peak {
				peak = n
			}
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimRight(strings.Join(kept, "\n"), "\n"), peak
}

func parseTestCounts(lang, stdout, stderr string) (passed, failed, skipped int) {
	switch lang {
	case "go":
		var pkgPass, pkgFail, pkgSkip int
		for line := range strings.SplitSeq(stdout, "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "{") {
				continue
			}
			var ev struct {
				Action string `json:"Action"`
				Test   string `json:"Test"`
			}
			if json.Unmarshal([]byte(line), &ev) != nil {
				continue
			}
			if ev.Test != "" {
				switch ev.Action {
				case "pass":
					passed++
				case "fail":
					failed++
				case "skip":
					skipped++
				}
			} else {
				switch ev.Action {
				case "pass":
					pkgPass++
				case "fail":
					pkgFail++
				case "skip":
					pkgSkip++
				}
			}
		}
		if passed == 0 && failed == 0 && skipped == 0 {
			return pkgPass, pkgFail, pkgSkip
		}
		return passed, failed, skipped

	case "bun":
		combined := stdout + "\n" + stderr
		if m := bunPassRE.FindStringSubmatch(combined); len(m) == 2 {
			passed, _ = strconv.Atoi(m[1])
		}
		if m := bunFailRE.FindStringSubmatch(combined); len(m) == 2 {
			failed, _ = strconv.Atoi(m[1])
		}
		if m := bunSkipRE.FindStringSubmatch(combined); len(m) == 2 {
			skipped, _ = strconv.Atoi(m[1])
		}
		return passed, failed, skipped

	case "rust":
		combined := stdout + "\n" + stderr
		for _, m := range cargoSumRE.FindAllStringSubmatch(combined, -1) {
			if len(m) == 4 {
				p, _ := strconv.Atoi(m[1])
				f, _ := strconv.Atoi(m[2])
				s, _ := strconv.Atoi(m[3])
				passed += p
				failed += f
				skipped += s
			}
		}
		return passed, failed, skipped

	case "python":
		combined := stdout + "\n" + stderr
		if m := pytestPassRE.FindStringSubmatch(combined); len(m) == 2 {
			passed, _ = strconv.Atoi(m[1])
		}
		for _, m := range pytestFailRE.FindAllStringSubmatch(combined, -1) {
			if len(m) == 2 {
				n, _ := strconv.Atoi(m[1])
				failed += n
			}
		}
		if m := pytestSkipRE.FindStringSubmatch(combined); len(m) == 2 {
			skipped, _ = strconv.Atoi(m[1])
		}
		return passed, failed, skipped
	}
	return 0, 0, 0
}
