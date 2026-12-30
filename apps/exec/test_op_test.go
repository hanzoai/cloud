package exec

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk/principal"
)

func TestExecUsesBunForJSAndTS(t *testing.T) {
	p := servePeer(t)
	p.Run = func(string, []string) (string, string, int, map[string][]byte) { return "ok\n", "", 0, nil }
	app := mount(t)

	for _, tc := range []struct {
		lang string
		file string
		want string
	}{
		{"js", "main.js", `bun run main.js "$@"`},
		{"jsx", "main.jsx", `bun run main.jsx "$@"`},
		{"ts", "main.ts", `bun run main.ts "$@"`},
		{"tsx", "main.tsx", `bun run main.tsx "$@"`},
	} {
		resp := post(t, app, Path, CodeRun{Lang: tc.lang, Code: "console.log('ok')"})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("lang %s: status = %d, want 200", tc.lang, resp.StatusCode)
		}
		res := decode[CodeResult](t, resp)
		pod := p.Pod(res.SessionID)
		if pod == nil || string(pod.Files[tc.file]) != "console.log('ok')" {
			t.Fatalf("lang %s: file %s not written to sandbox", tc.lang, tc.file)
		}
		lines := p.Lines()
		found := false
		for _, line := range lines {
			if strings.Contains(line, tc.want) {
				found = true
			}
			if strings.Contains(line, "node main.") || strings.Contains(line, "deno run") {
				t.Errorf("lang %s: unexpected legacy runtime in %q", tc.lang, line)
			}
		}
		if !found {
			t.Errorf("lang %s: no sandbox line contained %q (got %v)", tc.lang, tc.want, lines)
		}
	}
}

func TestV1TestAutoDetectAllLanguages(t *testing.T) {
	cases := []struct {
		name       string
		manifest   string
		wantLang   string
		wantRunner string
		wantArgv   []string
		stdout     string
		stderr     string
		exitCode   int
		wantPass   int
		wantFail   int
		wantSkip   int
		wantRSS    int64
	}{
		{
			name:       "bun lockfile",
			manifest:   "bun.lock",
			wantLang:   "bun",
			wantRunner: "bun test",
			wantArgv:   []string{"bun", "test"},
			stdout:     " 4 pass\n 1 fail\n 2 skip\nRan 7 tests across 2 files.\n",
			stderr:     "__HANZO_PEAK_RSS_KIB=42100\n",
			exitCode:   1,
			wantPass:   4,
			wantFail:   1,
			wantSkip:   2,
			wantRSS:    42100,
		},
		{
			name:       "package.json bun fallback",
			manifest:   "package.json",
			wantLang:   "bun",
			wantRunner: "bun test",
			wantArgv:   []string{"bun", "test"},
			stdout:     " 12 pass\n 0 fail\n",
			exitCode:   0,
			wantPass:   12,
		},
		{
			name:       "go module",
			manifest:   "go.mod",
			wantLang:   "go",
			wantRunner: "go test -json ./...",
			wantArgv:   []string{"go", "test", "-json", "./..."},
			stdout: strings.Join([]string{
				`{"Action":"pass","Package":"example/a","Test":"TestOne"}`,
				`{"Action":"pass","Package":"example/a","Test":"TestTwo"}`,
				`{"Action":"skip","Package":"example/a","Test":"TestThree"}`,
				`{"Action":"pass","Package":"example/a"}`,
			}, "\n") + "\n",
			stderr:   "__HANZO_PEAK_RSS_KIB=65536\n",
			exitCode: 0,
			wantPass: 2,
			wantSkip: 1,
			wantRSS:  65536,
		},
		{
			name:       "rust cargo",
			manifest:   "Cargo.toml",
			wantLang:   "rust",
			wantRunner: "cargo test",
			wantArgv:   []string{"cargo", "test"},
			stdout:     "test result: ok. 5 passed; 0 failed; 1 ignored; 0 measured\ntest result: ok. 3 passed; 0 failed; 0 ignored; 0 measured\n",
			exitCode:   0,
			wantPass:   8,
			wantSkip:   1,
		},
		{
			name:       "python pyproject",
			manifest:   "pyproject.toml",
			wantLang:   "python",
			wantRunner: "uv run pytest",
			wantArgv:   []string{"uv", "run", "pytest"},
			stdout:     "======= 7 passed, 1 failed, 2 skipped in 0.42s =======\n",
			exitCode:   1,
			wantPass:   7,
			wantFail:   1,
			wantSkip:   2,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := servePeer(t)
			app := mount(t)

			// Upload manifest to seed a warm tenant sandbox session.
			up := decode[uploaded](t, uploadFile(t, app, "", tc.manifest, "seed"))

			var gotArgv []string
			p.Other = func(id string, argv []string) client.Ran {
				gotArgv = slices.Clone(argv)
				return client.Ran{ExitCode: tc.exitCode, Stdout: tc.stdout, Stderr: tc.stderr}
			}

			resp := post(t, app, TestPath, TestRun{SessionID: up.SessionID})
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}
			res := decode[TestResult](t, resp)
			if res.Ok != (tc.exitCode == 0) || res.ExitCode != tc.exitCode {
				t.Errorf("ok/exit = %v/%d, want %v/%d", res.Ok, res.ExitCode, tc.exitCode == 0, tc.exitCode)
			}
			if res.Lang != tc.wantLang || res.Runner != tc.wantRunner {
				t.Errorf("lang/runner = %q/%q, want %q/%q", res.Lang, res.Runner, tc.wantLang, tc.wantRunner)
			}
			if res.Passed != tc.wantPass || res.Failed != tc.wantFail || res.Skipped != tc.wantSkip {
				t.Errorf("counts = %d/%d/%d, want %d/%d/%d", res.Passed, res.Failed, res.Skipped, tc.wantPass, tc.wantFail, tc.wantSkip)
			}
			if res.PeakRSSKiB != tc.wantRSS {
				t.Errorf("peak_rss_kib = %d, want %d", res.PeakRSSKiB, tc.wantRSS)
			}
			if strings.Contains(res.Stderr, peakRSSMarker) {
				t.Errorf("peak RSS marker leaked into stderr: %q", res.Stderr)
			}
			if res.SessionID != up.SessionID {
				t.Errorf("session_id = %q, want %q", res.SessionID, up.SessionID)
			}
			if len(gotArgv) < 5+len(tc.wantArgv) {
				t.Fatalf("sandbox argv too short: %v", gotArgv)
			}
			tail := gotArgv[len(gotArgv)-len(tc.wantArgv):]
			if !slices.Equal(tail, tc.wantArgv) {
				t.Errorf("runner argv = %v, want %v", tail, tc.wantArgv)
			}
		})
	}
}

func TestV1TestFilterEnvDirAndRepoPassing(t *testing.T) {
	p := servePeer(t)
	app := mount(t)

	var calls [][]string
	p.Other = func(id string, argv []string) client.Ran {
		calls = append(calls, slices.Clone(argv))
		return client.Ran{ExitCode: 0, Stdout: " 2 pass\n 0 fail\n"}
	}

	resp := post(t, app, TestPath, TestRun{
		Lang:   "ts",
		Repo:   "https://github.com/hanzoai/cloud",
		Ref:    "main",
		Dir:    "packages/sdk",
		Filter: "auth",
		Args:   []string{"--bail"},
		Env:    map[string]string{"CI": "true", "NODE_ENV": "test"},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	res := decode[TestResult](t, resp)
	if !res.Ok || res.Lang != "bun" || res.Passed != 2 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if len(calls) != 2 {
		t.Fatalf("expected clone + test calls (2), got %d: %v", len(calls), calls)
	}
	// Clone call passes repo & ref strictly as positional argv.
	if calls[0][4] != "https://github.com/hanzoai/cloud" || calls[0][5] != "main" {
		t.Errorf("clone positional args = %v", calls[0][4:])
	}
	// Test call passes dir, env, runner, filter, args strictly as positional argv.
	wantTail := []string{"packages/sdk", "env", "CI=true", "NODE_ENV=test", "bun", "test", "auth", "--bail"}
	if got := calls[1][4:]; !slices.Equal(got, wantTail) {
		t.Errorf("test positional args = %v, want %v", got, wantTail)
	}
}

func TestV1TestRejectsMaliciousInputs(t *testing.T) {
	p := servePeer(t)
	var called int
	p.Other = func(string, []string) client.Ran {
		called++
		return client.Ran{}
	}
	app := mount(t)

	bad := []struct {
		name string
		req  TestRun
	}{
		{"filter semicolon", TestRun{Lang: "bun", Filter: "foo; rm -rf /"}},
		{"filter subshell", TestRun{Lang: "bun", Filter: "$(id)"}},
		{"filter backtick", TestRun{Lang: "go", Filter: "`whoami`"}},
		{"filter pipe", TestRun{Lang: "go", Filter: "TestA | cat /etc/passwd"}},
		{"filter leading dash", TestRun{Lang: "go", Filter: "-exec=evil"}},
		{"dir traversal", TestRun{Lang: "bun", Dir: "../../etc"}},
		{"dir absolute", TestRun{Lang: "bun", Dir: "/etc/passwd"}},
		{"dir injection", TestRun{Lang: "bun", Dir: "sub;id"}},
		{"ref injection", TestRun{Lang: "bun", Repo: "https://github.com/hanzoai/cloud", Ref: "main;id"}},
		{"ref leading dash", TestRun{Lang: "bun", Repo: "https://github.com/hanzoai/cloud", Ref: "--upload-pack=evil"}},
		{"ref traversal", TestRun{Lang: "bun", Repo: "https://github.com/hanzoai/cloud", Ref: "a..b"}},
		{"repo http", TestRun{Lang: "bun", Repo: "http://github.com/hanzoai/cloud"}},
		{"repo file scheme", TestRun{Lang: "bun", Repo: "file:///etc/passwd"}},
		{"repo creds", TestRun{Lang: "bun", Repo: "https://user:pass@github.com/hanzoai/cloud"}},
		{"repo injection", TestRun{Lang: "bun", Repo: "https://github.com/hanzoai/cloud;id"}},
		{"env bad key", TestRun{Lang: "bun", Env: map[string]string{"BAD-KEY": "1"}}},
		{"env injection key", TestRun{Lang: "bun", Env: map[string]string{"A=1;id": "2"}}},
		{"args newline", TestRun{Lang: "bun", Args: []string{"ok\nid"}}},
		{"unknown lang", TestRun{Lang: "cobol"}},
	}

	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			resp := post(t, app, TestPath, tc.req)
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("%s: status = %d, want 400", tc.name, resp.StatusCode)
			}
		})
	}
	if called != 0 {
		t.Fatalf("sandbox executed %d times on malicious inputs, want 0", called)
	}
}

func TestV1TestRequiresValidatedTenantAuth(t *testing.T) {
	p := servePeer(t)
	var called int
	p.Other = func(string, []string) client.Ran {
		called++
		return client.Ran{}
	}
	app := mount(t)

	// No principal at all.
	resp := raw(t, app, http.MethodPost, TestPath, `{"lang":"bun"}`, map[string]string{"Content-Type": "application/json"})
	if resp.StatusCode == http.StatusOK {
		t.Fatal("POST /v1/test without principal succeeded")
	}
	// Bare org header with no validated user.
	resp = raw(t, app, http.MethodPost, TestPath, `{"lang":"bun"}`, map[string]string{
		"Content-Type": "application/json",
		"X-Org-Id":     "victim-corp",
	})
	if resp.StatusCode == http.StatusOK {
		t.Fatal("POST /v1/test with bare X-Org-Id succeeded")
	}
	// Direct MCP/op-plane invocation without principal.
	if _, err := runTest(t.Context(), &TestRun{Lang: "bun"}); err == nil {
		t.Fatal("direct runTest without principal succeeded")
	}
	if called != 0 {
		t.Fatalf("sandbox ran %d times without auth", called)
	}
	// Direct invocation WITH validated acting org succeeds.
	if _, err := runTest(principal.WithActing(t.Context(), "hanzo"), &TestRun{Lang: "bun"}); err != nil {
		t.Fatalf("direct runTest with acting org failed: %v", err)
	}
}

func TestV1TestQueryCannotOutrankBody(t *testing.T) {
	p := servePeer(t)
	var gotArgv []string
	p.Other = func(string, []string) client.Ran {
		return client.Ran{ExitCode: 0, Stdout: " 1 pass\n"}
	}
	p.Other = func(_ string, argv []string) client.Ran {
		gotArgv = slices.Clone(argv)
		return client.Ran{ExitCode: 0, Stdout: " 1 pass\n"}
	}
	app := mount(t)

	resp := call(t, app, http.MethodPost, TestPath+"?lang=go&filter=evil;id", "application/json",
		strings.NewReader(`{"lang":"bun"}`))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 — query must not override body", resp.StatusCode)
	}
	if !slices.Contains(gotArgv, "bun") {
		t.Errorf("argv = %v, want bun from JSON body", gotArgv)
	}
}
