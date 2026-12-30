package platform

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/cloud/client"
	projectpeer "hanzo.ai/cloud/client/project"
	sandboxpeer "hanzo.ai/cloud/client/sandbox"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/plane"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

const (
	verbPeakRSSMarker = "__HANZO_PEAK_RSS_KIB="
	maxVerbEnvVars    = 64
	maxVerbCmdBytes   = 4096
	maxVerbArtifacts  = 200
)

var (
	verbDomainRE      = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)
	verbOutputDirs    = []string{"out", "dist", ".next", "build", "target/release", "bin"}
	verbStaticDirs    = []string{"out", "dist", "build", "public"}
	verbBunEntryFiles = []string{"server.ts", "server.js", "index.ts", "index.js", "src/index.ts", "src/server.ts"}
)

// classifyBuildMode decides whether POST /v1/build runs on the warm tenant
// sandbox fast-path (true) or routes to the cluster BuildKit launcher (false).
func classifyBuildMode(req *runnerBuildReq) (bool, error) {
	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	isSandboxKind := false
	isBuildKitKind := false
	switch kind {
	case "":
	case "bun", "site", "static", "native":
		isSandboxKind = true
	case "container", "image", "buildkit":
		isBuildKitKind = true
	default:
		return false, zip.ErrBadRequest("kind must be one of bun, site, static, native, container, image, buildkit")
	}

	hasBuildKitFields := len(req.Binaries) > 0 ||
		strings.TrimSpace(req.Image) != "" ||
		strings.TrimSpace(req.Dockerfile) != "" ||
		strings.TrimSpace(req.DockerTarget) != "" ||
		len(req.Platforms) > 0 ||
		len(req.Tags) > 0 ||
		strings.TrimSpace(req.Tag) != ""

	if isSandboxKind && hasBuildKitFields {
		return false, zip.ErrBadRequest("sandbox build kind cannot be combined with dockerfile, image, tag, platforms, or binaries")
	}
	if isBuildKitKind || hasBuildKitFields {
		return false, nil
	}

	hasSandboxFields := isSandboxKind ||
		strings.TrimSpace(req.Lang) != "" ||
		strings.TrimSpace(req.Dir) != "" ||
		strings.TrimSpace(req.Command) != "" ||
		strings.TrimSpace(req.SessionID) != "" ||
		len(req.Env) > 0

	return hasSandboxFields, nil
}

// sandboxCallCtx detaches a sandbox peer context carrying the caller's validated
// org and subject while preserving request cancellation and stripping admin bits.
func sandboxCallCtx(ctx context.Context, org string) (context.Context, func(), error) {
	sub, keyed := principal.SubjectFrom(ctx)
	if !keyed {
		if c, ok := cloud.Request(ctx); ok {
			if u := strings.TrimSpace(c.User()); u != "" && principal.Validated(c) {
				sub = u
				keyed = true
			}
		}
	}
	if !keyed || strings.TrimSpace(sub) == "" {
		return nil, nil, zip.ErrForbidden("sandbox requires a validated subject identity")
	}
	who := zip.Caller{User: strings.TrimSpace(sub)}
	out, cancel := context.WithCancel(cloud.For(zip.WithCaller(context.Background(), who), org))
	stop := context.AfterFunc(ctx, cancel)
	return out, func() { stop(); cancel() }, nil
}

func normalizeVerbLang(raw string, allowStatic bool) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return "", nil
	case "bun", "ts", "tsx", "js", "jsx", "typescript", "javascript":
		return "bun", nil
	case "go", "golang":
		return "go", nil
	case "rust", "rs", "cargo":
		return "rust", nil
	case "python", "py", "uv":
		return "python", nil
	case "static", "html", "site":
		if allowStatic {
			return "static", nil
		}
		return "", zip.ErrBadRequest("lang must be one of bun, go, rust, python")
	default:
		if allowStatic {
			return "", zip.ErrBadRequest("lang must be one of bun, go, rust, python, static")
		}
		return "", zip.ErrBadRequest("lang must be one of bun, go, rust, python")
	}
}

func validateVerbEnv(m map[string]string) ([]string, error) {
	if len(m) == 0 {
		return nil, nil
	}
	if len(m) > maxVerbEnvVars {
		return nil, zip.ErrBadRequest(fmt.Sprintf("at most %d env vars allowed", maxVerbEnvVars))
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

func cloneVerbRepo(ctx context.Context, sbID, repo, ref string) error {
	const script = `git clone --depth 1 -- "$1" . && if [ -n "$2" ]; then git fetch --depth 1 origin "$2" && git checkout -q FETCH_HEAD; fi`
	ran, err := sandboxpeer.SandboxRun(ctx, &client.RunIn{
		ID:   sbID,
		Argv: []string{"sh", "-c", script, "sh", repo, ref},
	})
	if err != nil {
		return err
	}
	if ran.ExitCode != 0 {
		return zip.Errorf(http.StatusBadRequest, "git clone failed (exit %d): %s", ran.ExitCode, strings.TrimSpace(ran.Stderr))
	}
	return nil
}

func listSandboxEntries(ctx context.Context, sbID, dir string) []string {
	if b, err := sandboxpeer.SandboxRead(ctx, &client.PathIn{ID: sbID, Path: dir}); err == nil && b != nil && b.Dir {
		return b.Entries
	}
	if dir != "" {
		if b, err := sandboxpeer.SandboxRead(ctx, &client.PathIn{ID: sbID, Path: ""}); err == nil && b != nil && b.Dir {
			prefix := strings.TrimSuffix(dir, "/") + "/"
			var sub []string
			for _, e := range b.Entries {
				if strings.HasPrefix(e, prefix) {
					sub = append(sub, strings.TrimPrefix(e, prefix))
				}
			}
			if len(sub) > 0 {
				return sub
			}
		}
	}
	ran, err := sandboxpeer.SandboxRun(ctx, &client.RunIn{
		ID:   sbID,
		Argv: []string{"sh", "-c", `if [ -n "$1" ]; then cd -- "$1" || exit 0; fi; ls -1A`, "sh", dir},
	})
	if err == nil && ran.ExitCode == 0 {
		var out []string
		for line := range strings.SplitSeq(ran.Stdout, "\n") {
			if s := strings.TrimSpace(line); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func detectVerbLangFromEntries(entries []string) string {
	top := map[string]bool{}
	for _, e := range entries {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		if head, _, ok := strings.Cut(e, "/"); ok {
			top[head] = true
			continue
		}
		top[e] = true
	}
	switch {
	case top["bun.lock"], top["bun.lockb"], top["package.json"]:
		return "bun"
	case top["go.mod"]:
		return "go"
	case top["Cargo.toml"]:
		return "rust"
	case top["pyproject.toml"], top["setup.py"], top["requirements.txt"]:
		return "python"
	default:
		return ""
	}
}

func detectVerbOutputDir(ctx context.Context, sbID, dir string) (string, []string) {
	entries := listSandboxEntries(ctx, sbID, dir)
	if len(entries) == 0 {
		return "", nil
	}
	for _, cand := range verbOutputDirs {
		prefix := cand + "/"
		var arts []string
		foundDir := false
		for _, e := range entries {
			if e == cand {
				foundDir = true
			} else if strings.HasPrefix(e, prefix) {
				foundDir = true
				if len(arts) < maxVerbArtifacts {
					arts = append(arts, strings.TrimPrefix(e, prefix))
				}
			}
		}
		if !foundDir {
			continue
		}
		if len(arts) == 0 {
			subPath := cand
			if dir != "" {
				subPath = dir + "/" + cand
			}
			if b, err := sandboxpeer.SandboxRead(ctx, &client.PathIn{ID: sbID, Path: subPath}); err == nil && b != nil && b.Dir {
				for _, f := range b.Entries {
					if len(arts) >= maxVerbArtifacts {
						break
					}
					arts = append(arts, f)
				}
			}
		}
		slices.Sort(arts)
		if dir != "" {
			return dir + "/" + cand, arts
		}
		return cand, arts
	}
	return "", nil
}

func extractVerbPeakRSS(stderr string) (string, int64) {
	if !strings.Contains(stderr, verbPeakRSSMarker) {
		return stderr, 0
	}
	lines := strings.Split(stderr, "\n")
	kept := make([]string, 0, len(lines))
	var peak int64
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, verbPeakRSSMarker) {
			if n, err := strconv.ParseInt(strings.TrimPrefix(trimmed, verbPeakRSSMarker), 10, 64); err == nil && n > peak {
				peak = n
			}
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimRight(strings.Join(kept, "\n"), "\n"), peak
}

func defaultBuildCommand(lang string) string {
	switch lang {
	case "bun":
		return "bun install --frozen-lockfile && bun run build"
	case "go":
		return "go build ./..."
	case "rust":
		return "cargo build --release"
	case "python":
		return "uv build"
	default:
		return ""
	}
}

// sandboxNativeBuild runs a language-agnostic native project build inside the
// caller's warm tenant sandbox (bypassing BuildKit) and returns timing, memory,
// output directory, and artifact metadata synchronously.
func (o ops) sandboxNativeBuild(ctx context.Context, req *runnerBuildReq) (*runnerBuildResp, error) {
	_, org, err := o.caller(ctx)
	if err != nil {
		return nil, err
	}

	var repo string
	if strings.TrimSpace(req.Repo) != "" {
		repo, err = validateRepoURL(req.Repo)
		if err != nil {
			return nil, zip.ErrBadRequest(err.Error())
		}
	}
	ref := cmp.Or(strings.TrimSpace(req.SHA), strings.TrimSpace(req.Ref), strings.TrimSpace(req.Branch))
	if ref != "" {
		if _, err := validateBuildRef(ref); err != nil {
			return nil, zip.ErrBadRequest(err.Error())
		}
	}
	dir, err := validateContextDir(cmp.Or(strings.TrimSpace(req.Dir), strings.TrimSpace(req.Context)))
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}
	lang, err := normalizeVerbLang(req.Lang, false)
	if err != nil {
		return nil, err
	}
	cmd := strings.TrimSpace(req.Command)
	if len(cmd) > maxVerbCmdBytes || strings.ContainsRune(cmd, 0) {
		return nil, zip.ErrBadRequest("command exceeds length limit or contains NUL bytes")
	}
	envPairs, err := validateVerbEnv(req.Env)
	if err != nil {
		return nil, err
	}

	sctx, done, err := sandboxCallCtx(ctx, org)
	if err != nil {
		return nil, err
	}
	defer done()

	sb, err := sandboxpeer.SandboxLease(sctx, &client.LeaseIn{
		ID:    strings.TrimSpace(req.SessionID),
		Class: "exec",
	})
	if err != nil {
		return nil, err
	}

	if repo != "" {
		if err := cloneVerbRepo(sctx, sb.ID, repo, ref); err != nil {
			return nil, err
		}
	}

	if lang == "" {
		if strings.EqualFold(strings.TrimSpace(req.Kind), "bun") {
			lang = "bun"
		} else {
			lang = detectVerbLangFromEntries(listSandboxEntries(sctx, sb.ID, dir))
		}
	}
	if cmd == "" {
		if lang == "" {
			return nil, zip.ErrBadRequest("could not detect project language; specify lang (bun, go, rust, python) or command")
		}
		cmd = defaultBuildCommand(lang)
	}

	const wrapper = `if [ -n "$1" ]; then cd -- "$1" || exit $?; fi; shift
if [ -x /usr/bin/time ]; then
  /usr/bin/time -f "__HANZO_PEAK_RSS_KIB=%M" -o /tmp/.hanzo-rss -- "$@"
  rc=$?
  if [ -f /tmp/.hanzo-rss ]; then cat /tmp/.hanzo-rss >&2; rm -f /tmp/.hanzo-rss; fi
  exit $rc
fi
exec "$@"`

	argv := make([]string, 0, 8+len(envPairs))
	argv = append(argv, "sh", "-c", wrapper, "sh", dir)
	if len(envPairs) > 0 {
		argv = append(argv, "env")
		argv = append(argv, envPairs...)
	}
	argv = append(argv, "sh", "-c", cmd)

	start := time.Now()
	ran, err := sandboxpeer.SandboxRun(sctx, &client.RunIn{ID: sb.ID, Argv: argv})
	durationMS := time.Since(start).Milliseconds()
	if err != nil {
		return nil, err
	}

	cleanStderr, peakRSS := extractVerbPeakRSS(ran.Stderr)
	ok := ran.ExitCode == 0
	exitCode := ran.ExitCode
	status := "succeeded"
	if !ok {
		status = "failed"
	}

	var outputDir string
	var artifacts []string
	if ok {
		outputDir, artifacts = detectVerbOutputDir(sctx, sb.ID, dir)
	}

	return &runnerBuildResp{
		Ok:         &ok,
		Mode:       "sandbox",
		Status:     status,
		RunnerPool: "sandbox",
		Lang:       lang,
		ExitCode:   &exitCode,
		DurationMS: durationMS,
		PeakRSSKiB: peakRSS,
		OutputDir:  outputDir,
		Artifacts:  artifacts,
		Stdout:     ran.Stdout,
		Stderr:     cleanStderr,
		SessionID:  sb.ID,
		statusCode: http.StatusOK,
	}, nil
}

// ── POST /v1/serve ───────────────────────────────────────────────────────────

// serveReq is the request body for POST /v1/serve. Every field carries `url:"-"`
// so query parameters cannot override the JSON body.
type serveReq struct {
	// Repo is an optional HTTPS git repository URL cloned into the tenant sandbox
	// before serving. Must target an allowlisted git host with no credentials.
	Repo string `json:"repo,omitempty" url:"-"`
	// Ref is an optional git branch, tag, or commit SHA checked out when Repo is set.
	Ref string `json:"ref,omitempty" url:"-"`
	// Dir is an optional relative subdirectory inside the repository or sandbox
	// workspace to serve from (for example "out", "dist", or a package folder).
	Dir string `json:"dir,omitempty" url:"-"`
	// Lang selects the runtime toolchain: bun (or ts, js, tsx, jsx), go, rust (or
	// rs), python (or py), or static. Empty auto-detects from the workspace.
	Lang string `json:"lang,omitempty" url:"-"`
	// Entrypoint is an optional relative file or package path to execute (for
	// example "server.ts", "index.ts", or "./cmd/api"). Defaults per language.
	Entrypoint string `json:"entrypoint,omitempty" url:"-"`
	// Domain is an optional site slug or hostname (for example "docs" or
	// "docs.hanzo.app") used for static edge site lookup and preview URLs.
	Domain string `json:"domain,omitempty" url:"-"`
	// Mode selects how the workload is served: "static" (zero-compute edge serve
	// via apps/sites) or "sandbox" (warm tenant sandbox runtime via bun/go/cargo).
	// Empty auto-selects static when a published site or static output directory
	// exists with no dynamic entrypoint, else sandbox.
	Mode string `json:"mode,omitempty" url:"-"`
	// Port is the TCP listening port inside the sandbox (1-65535). Defaults to
	// 3000 for Bun and 8080 for Go, Rust, and Python.
	Port int `json:"port,omitempty" url:"-"`
	// Env supplies additional environment variables to the runtime process. Keys
	// must match ^[A-Za-z_][A-Za-z0-9_]*$.
	Env map[string]string `json:"env,omitempty" url:"-"`
	// SessionID resumes an existing warm tenant sandbox (such as one returned by
	// POST /v1/build) instead of leasing a new one.
	SessionID string `json:"session_id,omitempty" url:"-"`
}

// serveResp is the answer from POST /v1/serve.
type serveResp struct {
	// Ok is true when the static site or runtime server is serving cleanly.
	Ok bool `json:"ok"`
	// Mode is the serving lane used: "static" (edge sites) or "sandbox" (warm runtime).
	Mode string `json:"mode"`
	// Lang is the canonical runtime language: static, bun, go, rust, or python.
	Lang string `json:"lang"`
	// URL is the live HTTPS address for the served site or runtime preview.
	URL string `json:"url"`
	// SessionID is the warm tenant sandbox session id hosting the runtime (empty
	// for pure edge-only static site resolution).
	SessionID string `json:"session_id,omitempty"`
	// Status is the current serving state: "serving" or "failed".
	Status string `json:"status"`
	// Port is the listening port for sandbox runtime mode.
	Port int `json:"port,omitempty"`
	// Stdout is startup standard output captured from the runtime process, if any.
	Stdout string `json:"stdout,omitempty"`
	// Stderr is startup standard error captured from the runtime process, if any.
	Stderr string `json:"stderr,omitempty"`
}

// serve serves a static site or runtime application in the caller's tenant.
//
// In `static` mode (or when a published org site / static `out/` directory is
// resolved with no dynamic entrypoint), it composes over `apps/sites` via the
// tenant-pinned site resolver for zero-compute edge serving.
//
// In `sandbox` mode, it launches the workload inside the caller's warm tenant
// sandbox (`bun run` / `Bun.serve()` for TS/JS, `go run .`, `cargo run`, or
// `uv run`) using strictly positional argv with zero shell interpolation.
//
// Requires a validated IAM principal; every site lookup and sandbox lease is
// strictly scoped to the caller's validated organization.
func (o ops) serve(ctx context.Context, req *serveReq) (*serveResp, error) {
	_, org, err := o.caller(ctx)
	if err != nil {
		return nil, err
	}
	if req == nil {
		req = &serveReq{}
	}

	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	switch mode {
	case "":
	case "static", "site":
		mode = "static"
	case "sandbox", "runtime":
		mode = "sandbox"
	default:
		return nil, zip.ErrBadRequest("mode must be one of static, sandbox")
	}

	lang, err := normalizeVerbLang(req.Lang, true)
	if err != nil {
		return nil, err
	}
	if lang == "static" && mode == "" {
		mode = "static"
	}

	var repo string
	if strings.TrimSpace(req.Repo) != "" {
		repo, err = validateRepoURL(req.Repo)
		if err != nil {
			return nil, zip.ErrBadRequest(err.Error())
		}
	}
	ref := strings.TrimSpace(req.Ref)
	if ref != "" {
		if _, err := validateBuildRef(ref); err != nil {
			return nil, zip.ErrBadRequest(err.Error())
		}
	}
	dir, err := validateContextDir(req.Dir)
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}
	entrypoint, err := validateContextDir(req.Entrypoint)
	if err != nil {
		return nil, zip.ErrBadRequest("entrypoint must be a safe relative path inside the workspace")
	}
	domain, slug, err := parseServeDomain(o.s, req.Domain)
	if err != nil {
		return nil, err
	}
	if req.Port < 0 || req.Port > 65535 {
		return nil, zip.ErrBadRequest("port must be between 1 and 65535")
	}
	envPairs, err := validateVerbEnv(req.Env)
	if err != nil {
		return nil, err
	}

	// Zero-compute static edge lookup via apps/sites (pinned strictly to caller's org).
	if (mode == "static" || (mode == "" && entrypoint == "" && slug != "" && req.SessionID == "" && repo == "")) && slug != "" {
		pctx, pcancel := context.WithTimeout(plane.For(ctx, org), siteCall)
		site, sErr := projectpeer.SitesResolveOrg(pctx, &client.SiteIn{Slug: slug, Org: org})
		pcancel()
		if sErr == nil && site != nil && site.Found {
			host := domain
			if host == "" {
				host = defaultHost(o.s, site.Slug)
			}
			return &serveResp{
				Ok:     true,
				Mode:   "static",
				Lang:   "static",
				URL:    "https://" + host,
				Status: "serving",
			}, nil
		}
		if mode == "static" && req.SessionID == "" && repo == "" {
			if errors.Is(sErr, plane.ErrNoPeer) {
				return nil, zip.Errorf(http.StatusServiceUnavailable, "sites service unavailable")
			}
			if sErr != nil {
				return nil, zip.Errorf(http.StatusBadGateway, "resolve site: %v", sErr)
			}
			return nil, zip.ErrNotFound("static site not found for this organization")
		}
	}

	// Lease or resume the caller's warm tenant sandbox.
	sctx, done, err := sandboxCallCtx(ctx, org)
	if err != nil {
		return nil, err
	}
	defer done()

	sb, err := sandboxpeer.SandboxLease(sctx, &client.LeaseIn{
		ID:    strings.TrimSpace(req.SessionID),
		Class: "exec",
	})
	if err != nil {
		return nil, err
	}

	if repo != "" {
		if err := cloneVerbRepo(sctx, sb.ID, repo, ref); err != nil {
			return nil, err
		}
	}

	entries := listSandboxEntries(sctx, sb.ID, dir)
	if lang == "" {
		lang = detectVerbLangFromEntries(entries)
	}

	// Auto-select static mode if requested or if a static output dir exists with
	// no dynamic entrypoint.
	staticDir := findStaticDir(entries, dir)
	if mode == "static" || (mode == "" && lang == "" && entrypoint == "" && staticDir != "") {
		if staticDir == "" {
			return nil, zip.ErrBadRequest("no static output directory (out/, dist/, build/) found in workspace")
		}
		// If a domain slug is given and the sites edge already serves it, prefer edge.
		if slug != "" {
			pctx, pcancel := context.WithTimeout(plane.For(ctx, org), siteCall)
			site, sErr := projectpeer.SitesResolveOrg(pctx, &client.SiteIn{Slug: slug, Org: org})
			pcancel()
			if sErr == nil && site != nil && site.Found {
				host := cmp.Or(domain, defaultHost(o.s, site.Slug))
				return &serveResp{
					Ok:        true,
					Mode:      "static",
					Lang:      "static",
					URL:       "https://" + host,
					SessionID: sb.ID,
					Status:    "serving",
				}, nil
			}
		}
		port := req.Port
		if port == 0 {
			port = 3000
		}
		staticScript := `const root = process.argv[1] || "."; const port = Number(process.env.PORT || 3000); Bun.serve({ port, fetch(req) { const p = new URL(req.url).pathname; const rel = p === "/" ? "/index.html" : p; const f = Bun.file(root + rel); return new Response(f); } });`
		launchArgv := []string{"bun", "-e", staticScript, staticDir}
		ran, err := launchSandboxServer(sctx, sb.ID, "", port, envPairs, launchArgv)
		if err != nil {
			return nil, err
		}
		host := cmp.Or(domain, defaultHost(o.s, normalizeSlug("", sb.ID)))
		status := "serving"
		if ran.ExitCode != 0 {
			status = "failed"
		}
		return &serveResp{
			Ok:        ran.ExitCode == 0,
			Mode:      "static",
			Lang:      "static",
			URL:       "https://" + host,
			SessionID: sb.ID,
			Status:    status,
			Port:      port,
			Stdout:    ran.Stdout,
			Stderr:    ran.Stderr,
		}, nil
	}

	if lang == "" {
		return nil, zip.ErrBadRequest("could not detect runtime language; specify lang (bun, go, rust, python, static)")
	}
	port := req.Port
	if port == 0 {
		if lang == "bun" {
			port = 3000
		} else {
			port = 8080
		}
	}

	launchArgv := buildServeCommand(lang, entrypoint, entries, port)
	ran, err := launchSandboxServer(sctx, sb.ID, dir, port, envPairs, launchArgv)
	if err != nil {
		return nil, err
	}

	host := cmp.Or(domain, defaultHost(o.s, normalizeSlug("", sb.ID)))
	status := "serving"
	if ran.ExitCode != 0 {
		status = "failed"
	}
	return &serveResp{
		Ok:        ran.ExitCode == 0,
		Mode:      "sandbox",
		Lang:      lang,
		URL:       "https://" + host,
		SessionID: sb.ID,
		Status:    status,
		Port:      port,
		Stdout:    ran.Stdout,
		Stderr:    ran.Stderr,
	}, nil
}

func parseServeDomain(s *cloud.Service[state], raw string) (host, slug string, err error) {
	d := strings.ToLower(strings.TrimSpace(raw))
	if d == "" {
		return "", "", nil
	}
	if !verbDomainRE.MatchString(d) {
		return "", "", zip.ErrBadRequest("domain must be a valid DNS label or hostname")
	}
	apex := ""
	if s != nil {
		apex = strings.ToLower(strings.TrimSpace(s.State.sitesHost))
	}
	if !strings.Contains(d, ".") {
		if !slugRE.MatchString(d) {
			return "", "", zip.ErrBadRequest("domain slug must match ^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$")
		}
		if apex != "" {
			return d + "." + apex, d, nil
		}
		return d, d, nil
	}
	if apex != "" && strings.HasSuffix(d, "."+apex) {
		lbl := strings.TrimSuffix(d, "."+apex)
		if slugRE.MatchString(lbl) {
			return d, lbl, nil
		}
	}
	first, _, _ := strings.Cut(d, ".")
	return d, first, nil
}

func findStaticDir(entries []string, dir string) string {
	for _, cand := range verbStaticDirs {
		prefix := cand + "/"
		for _, e := range entries {
			if e == cand || strings.HasPrefix(e, prefix) {
				if dir != "" {
					return dir + "/" + cand
				}
				return cand
			}
		}
	}
	for _, e := range entries {
		if e == "index.html" {
			return cmp.Or(dir, ".")
		}
	}
	return ""
}

func buildServeCommand(lang, entrypoint string, entries []string, port int) []string {
	switch lang {
	case "bun":
		if entrypoint != "" {
			return []string{"bun", "run", entrypoint}
		}
		for _, cand := range verbBunEntryFiles {
			if slices.Contains(entries, cand) {
				return []string{"bun", "run", cand}
			}
		}
		return []string{"bun", "run", "start"}
	case "go":
		target := cmp.Or(entrypoint, ".")
		return []string{"go", "run", target}
	case "rust":
		if entrypoint != "" {
			return []string{"cargo", "run", "--bin", entrypoint}
		}
		return []string{"cargo", "run"}
	case "python":
		if entrypoint != "" {
			return []string{"uv", "run", entrypoint}
		}
		return []string{"uv", "run", "python", "-m", "http.server", strconv.Itoa(port)}
	default:
		return nil
	}
}

// launchSandboxServer starts the runtime process inside the warm tenant sandbox
// using strictly positional argv (zero shell interpolation) and verifies that it
// stays alive past startup.
func launchSandboxServer(ctx context.Context, sbID, dir string, port int, envPairs, cmdArgv []string) (*client.Ran, error) {
	const script = `if [ -n "$1" ]; then cd -- "$1" || exit $?; fi; shift
nohup "$@" >/tmp/.hanzo-serve.log 2>&1 </dev/null &
pid=$!
sleep 0.1
if kill -0 "$pid" 2>/dev/null; then
  printf "%s\n" "$pid"
  exit 0
fi
cat /tmp/.hanzo-serve.log >&2 2>/dev/null || true
exit 1`
	argv := make([]string, 0, 7+len(envPairs)+len(cmdArgv))
	argv = append(argv, "sh", "-c", script, "sh", dir, "env", "PORT="+strconv.Itoa(port))
	argv = append(argv, envPairs...)
	argv = append(argv, cmdArgv...)
	return sandboxpeer.SandboxRun(ctx, &client.RunIn{ID: sbID, Argv: argv})
}
