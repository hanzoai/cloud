package platform

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"hanzo.ai/cloud/client"
	projectpeer "hanzo.ai/cloud/client/project"
	"hanzo.ai/cloud/harness/planetest"
	"hanzo.ai/cloud/harness/sqltest"
	"zap-proto.io/zip"
)

func serveVerbSandboxes(t *testing.T) *planetest.Sandboxes {
	t.Helper()
	t.Setenv("ZIP_RUNTIME_DIR", "")
	return planetest.ServeSandboxes(t)
}

func serveProjectSites(t *testing.T, sites map[string]client.Site) {
	t.Helper()
	app := zip.New(zip.Config{AppName: projectpeer.App, DisableStartupMessage: true})
	app.Post("/sites/resolve-org", func(ctx context.Context, in *client.SiteIn) (*client.Site, error) {
		org := zip.CallerOf(ctx).Org
		if org == "" || org != in.Org {
			return nil, zip.ErrForbidden("org mismatch")
		}
		if s, ok := sites[org+"/"+in.Slug]; ok {
			return &s, nil
		}
		return &client.Site{Found: false}, nil
	}, zip.WithOperationID(client.SitesResolveOrg))
	planetest.Bind(t, projectpeer.App, app)
}

func seedSandboxFile(t *testing.T, sb *planetest.Sandboxes, org, user, sessionID, filePath, content string) string {
	t.Helper()
	if sessionID == "" {
		app := mountApp(t)
		code, body := doAs(t, app, http.MethodPost, "/v1/build", org, user, map[string]any{
			"lang":    "bun",
			"command": "true",
		})
		if code != http.StatusOK {
			t.Fatalf("seed lease failed: %d %s", code, body)
		}
		var resp runnerBuildResp
		if err := json.Unmarshal(body, &resp); err != nil {
			t.Fatalf("decode seed: %v", err)
		}
		sessionID = resp.SessionID
	}
	pod := sb.Pod(sessionID)
	if pod == nil {
		t.Fatalf("missing pod %q", sessionID)
	}
	pod.Files[filePath] = []byte(content)
	return sessionID
}

func TestV1BuildSandboxFastPathByLanguage(t *testing.T) {
	cases := []struct {
		name      string
		manifest  string
		artifact  string
		wantOut   string
		wantLang  string
		wantCmd   string
		req       map[string]any
		exitCode  int
		peakRSS   int64
		wantFiles []string
	}{
		{
			name:      "bun auto-detect from lockfile",
			manifest:  "bun.lock",
			artifact:  "dist/index.js",
			wantOut:   "dist",
			wantLang:  "bun",
			wantCmd:   "bun install --frozen-lockfile && bun run build",
			req:       map[string]any{"kind": "native"},
			exitCode:  0,
			peakRSS:   128400,
			wantFiles: []string{"index.js"},
		},
		{
			name:      "bun explicit kind bypasses buildkit",
			manifest:  "package.json",
			artifact:  "out/index.html",
			wantOut:   "out",
			wantLang:  "bun",
			wantCmd:   "bun install --frozen-lockfile && bun run build",
			req:       map[string]any{"kind": "bun"},
			exitCode:  0,
			peakRSS:   98200,
			wantFiles: []string{"index.html"},
		},
		{
			name:      "go auto-detect",
			manifest:  "go.mod",
			artifact:  "bin/server",
			wantOut:   "bin",
			wantLang:  "go",
			wantCmd:   "go build ./...",
			req:       map[string]any{"kind": "native"},
			exitCode:  0,
			wantFiles: []string{"server"},
		},
		{
			name:      "rust auto-detect",
			manifest:  "Cargo.toml",
			artifact:  "target/release/app",
			wantOut:   "target/release",
			wantLang:  "rust",
			wantCmd:   "cargo build --release",
			req:       map[string]any{"kind": "native"},
			exitCode:  0,
			wantFiles: []string{"app"},
		},
		{
			name:      "python auto-detect",
			manifest:  "pyproject.toml",
			artifact:  "dist/pkg-0.1.0.whl",
			wantOut:   "dist",
			wantLang:  "python",
			wantCmd:   "uv build",
			req:       map[string]any{"kind": "native"},
			exitCode:  0,
			wantFiles: []string{"pkg-0.1.0.whl"},
		},
		{
			name:     "failed sandbox build answers 200 with ok=false",
			manifest: "bun.lock",
			wantLang: "bun",
			wantCmd:  "bun install --frozen-lockfile && bun run build",
			req:      map[string]any{"kind": "site"},
			exitCode: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sb := serveVerbSandboxes(t)
			app := mountApp(t)
			sid := seedSandboxFile(t, sb, "acme", "u-acme", "", tc.manifest, "manifest")

			var gotArgv []string
			sb.Other = func(id string, argv []string) client.Ran {
				gotArgv = slices.Clone(argv)
				if tc.exitCode == 0 && tc.artifact != "" {
					if pod := sb.Pod(id); pod != nil {
						pod.Files[tc.artifact] = []byte("built")
					}
				}
				stderr := ""
				if tc.peakRSS > 0 {
					stderr = "__HANZO_PEAK_RSS_KIB=128400\n"
					if tc.peakRSS == 98200 {
						stderr = "__HANZO_PEAK_RSS_KIB=98200\n"
					}
				}
				return client.Ran{ExitCode: tc.exitCode, Stdout: "built ok\n", Stderr: stderr}
			}

			body := map[string]any{"session_id": sid}
			for k, v := range tc.req {
				body[k] = v
			}
			code, raw := doAs(t, app, http.MethodPost, "/v1/build", "acme", "u-acme", body)
			if code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (%s)", code, raw)
			}
			var resp runnerBuildResp
			if err := json.Unmarshal(raw, &resp); err != nil {
				t.Fatalf("decode: %v (%s)", err, raw)
			}
			if resp.Mode != "sandbox" {
				t.Errorf("mode = %q, want sandbox", resp.Mode)
			}
			if resp.Ok == nil || *resp.Ok != (tc.exitCode == 0) {
				t.Errorf("ok = %v, want %v", resp.Ok, tc.exitCode == 0)
			}
			if resp.Lang != tc.wantLang {
				t.Errorf("lang = %q, want %q", resp.Lang, tc.wantLang)
			}
			if resp.SessionID != sid {
				t.Errorf("session_id = %q, want %q", resp.SessionID, sid)
			}
			if resp.PeakRSSKiB != tc.peakRSS {
				t.Errorf("peak_rss_kib = %d, want %d", resp.PeakRSSKiB, tc.peakRSS)
			}
			if strings.Contains(resp.Stderr, verbPeakRSSMarker) {
				t.Errorf("stderr leaked peak RSS marker: %q", resp.Stderr)
			}
			if resp.OutputDir != tc.wantOut {
				t.Errorf("output_dir = %q, want %q", resp.OutputDir, tc.wantOut)
			}
			if !slices.Equal(resp.Artifacts, tc.wantFiles) {
				t.Errorf("artifacts = %v, want %v", resp.Artifacts, tc.wantFiles)
			}
			if len(gotArgv) == 0 || gotArgv[len(gotArgv)-1] != tc.wantCmd {
				t.Errorf("build cmd = %v, want trailing %q", gotArgv, tc.wantCmd)
			}
		})
	}
}

func TestV1BuildRoutesContainerToBuildKitAndRejectsConflicts(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := runnerApp(t)
		// Image + Dockerfile still routes to BuildKit (202, mode=buildkit).
		code, raw := postRunnerAs(t, app, "u-hanzo", "hanzo", true, false, onePlatform(map[string]any{
			"repo":       "https://github.com/hanzoai/app",
			"sha":        "00971263b1c4e5f60718293a4b5c6d7e8f90a1b2",
			"image":      "ghcr.io/hanzoai/app-web:v1",
			"dockerfile": "Dockerfile",
		}))
		if code != http.StatusAccepted {
			t.Fatalf("buildkit route: want 202, got %d (%s)", code, raw)
		}
		var resp runnerBuildResp
		if err := json.Unmarshal(raw, &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Mode != "buildkit" {
			t.Errorf("mode = %q, want buildkit", resp.Mode)
		}

		// Conflicting sandbox kind + dockerfile is rejected 400.
		code, _ = postRunnerAs(t, app, "u-hanzo", "hanzo", true, false, map[string]any{
			"kind":       "bun",
			"repo":       "https://github.com/hanzoai/app",
			"dockerfile": "Dockerfile",
		})
		if code != http.StatusBadRequest {
			t.Fatalf("conflicting kind+dockerfile: want 400, got %d", code)
		}
	})
}

func TestV1BuildSandboxRejectsBadInputsAndNoAuth(t *testing.T) {
	sb := serveVerbSandboxes(t)
	var runs int
	sb.Other = func(string, []string) client.Ran {
		runs++
		return client.Ran{}
	}
	app := mountApp(t)

	// No validated principal -> 401.
	if code, _ := doAs(t, app, http.MethodPost, "/v1/build", "acme", "", map[string]any{"kind": "bun"}); code != http.StatusUnauthorized {
		t.Fatalf("bare org header on sandbox build: want 401, got %d", code)
	}

	for _, bad := range []map[string]any{
		{"kind": "bun", "dir": "../../etc"},
		{"kind": "bun", "repo": "https://evil.invalid/a/b"},
		{"kind": "bun", "repo": "https://github.com/hanzoai/app", "ref": "main;id"},
		{"kind": "bun", "env": map[string]string{"BAD-KEY": "1"}},
		{"kind": "bogus"},
		{"lang": "cobol"},
	} {
		code, raw := doAs(t, app, http.MethodPost, "/v1/build", "acme", "u-acme", bad)
		if code != http.StatusBadRequest {
			t.Errorf("bad %v: want 400, got %d (%s)", bad, code, raw)
		}
	}
	if runs != 0 {
		t.Fatalf("sandbox executed %d times on invalid inputs", runs)
	}
}

func TestV1ServeStaticSiteViaEdge(t *testing.T) {
	serveVerbSandboxes(t)
	serveProjectSites(t, map[string]client.Site{
		"acme/docs": {Found: true, Org: "acme", Slug: "docs", Status: "live"},
	})
	app := mountApp(t)

	code, raw := doAs(t, app, http.MethodPost, "/v1/serve", "acme", "u-acme", map[string]any{
		"mode":   "static",
		"domain": "docs",
	})
	if code != http.StatusOK {
		t.Fatalf("static edge serve: want 200, got %d (%s)", code, raw)
	}
	var resp serveResp
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !resp.Ok || resp.Mode != "static" || resp.Lang != "static" || resp.Status != "serving" {
		t.Fatalf("unexpected static response: %+v", resp)
	}
	if resp.URL != "https://docs.hanzo.app" {
		t.Errorf("url = %q, want https://docs.hanzo.app", resp.URL)
	}

	// Cross-tenant isolation: another org asking for acme's slug gets 404.
	code, _ = doAs(t, app, http.MethodPost, "/v1/serve", "other", "u-other", map[string]any{
		"mode":   "static",
		"domain": "docs",
	})
	if code != http.StatusNotFound {
		t.Fatalf("cross-tenant static serve: want 404, got %d", code)
	}
}

func TestV1ServeWarmSandboxRuntimes(t *testing.T) {
	cases := []struct {
		name     string
		manifest string
		extra    string
		req      map[string]any
		wantMode string
		wantLang string
		wantPort int
		wantCmd  []string
	}{
		{
			name:     "bun server entrypoint",
			manifest: "bun.lock",
			extra:    "server.ts",
			req:      map[string]any{"mode": "sandbox"},
			wantMode: "sandbox",
			wantLang: "bun",
			wantPort: 3000,
			wantCmd:  []string{"bun", "run", "server.ts"},
		},
		{
			name:     "go run default",
			manifest: "go.mod",
			req:      map[string]any{"mode": "sandbox", "port": 9090},
			wantMode: "sandbox",
			wantLang: "go",
			wantPort: 9090,
			wantCmd:  []string{"go", "run", "."},
		},
		{
			name:     "rust cargo run",
			manifest: "Cargo.toml",
			req:      map[string]any{"mode": "sandbox"},
			wantMode: "sandbox",
			wantLang: "rust",
			wantPort: 8080,
			wantCmd:  []string{"cargo", "run"},
		},
		{
			name:     "static out directory served via Bun.serve",
			manifest: "out/index.html",
			req:      map[string]any{"mode": "static"},
			wantMode: "static",
			wantLang: "static",
			wantPort: 3000,
			wantCmd:  []string{"bun", "-e"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sb := serveVerbSandboxes(t)
			app := mountApp(t)
			sid := seedSandboxFile(t, sb, "acme", "u-acme", "", tc.manifest, "seed")
			if tc.extra != "" {
				sb.Pod(sid).Files[tc.extra] = []byte("export default {}")
			}

			var gotArgv []string
			sb.Other = func(id string, argv []string) client.Ran {
				gotArgv = slices.Clone(argv)
				return client.Ran{ExitCode: 0, Stdout: "12345\n"}
			}

			body := map[string]any{"session_id": sid}
			for k, v := range tc.req {
				body[k] = v
			}
			code, raw := doAs(t, app, http.MethodPost, "/v1/serve", "acme", "u-acme", body)
			if code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (%s)", code, raw)
			}
			var resp serveResp
			if err := json.Unmarshal(raw, &resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if !resp.Ok || resp.Mode != tc.wantMode || resp.Lang != tc.wantLang || resp.Port != tc.wantPort || resp.Status != "serving" {
				t.Fatalf("unexpected resp: %+v", resp)
			}
			if resp.SessionID != sid || !strings.HasPrefix(resp.URL, "https://") {
				t.Errorf("session/url = %q/%q", resp.SessionID, resp.URL)
			}
			for _, tok := range tc.wantCmd {
				if !slices.Contains(gotArgv, tok) {
					t.Errorf("launch argv %v missing %q", gotArgv, tok)
				}
			}
		})
	}
}

func TestV1ServeAuthAndInputValidation(t *testing.T) {
	sb := serveVerbSandboxes(t)
	var runs int
	sb.Other = func(string, []string) client.Ran {
		runs++
		return client.Ran{}
	}
	app := mountApp(t)

	if code, _ := doAs(t, app, http.MethodPost, "/v1/serve", "acme", "", map[string]any{"lang": "bun"}); code != http.StatusUnauthorized {
		t.Fatalf("no principal on /v1/serve: want 401, got %d", code)
	}
	for _, bad := range []map[string]any{
		{"mode": "invalid"},
		{"lang": "fortran"},
		{"port": 70000},
		{"dir": "../escape"},
		{"entrypoint": ";rm -rf /"},
		{"domain": "bad domain;id"},
		{"env": map[string]string{"1BAD": "x"}},
		{"repo": "http://github.com/hanzoai/app"},
	} {
		code, raw := doAs(t, app, http.MethodPost, "/v1/serve", "acme", "u-acme", bad)
		if code != http.StatusBadRequest {
			t.Errorf("bad %v: want 400, got %d (%s)", bad, code, raw)
		}
	}
	if runs != 0 {
		t.Fatalf("sandbox executed %d times on invalid /v1/serve inputs", runs)
	}
}
