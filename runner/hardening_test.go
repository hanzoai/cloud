package runner

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The /v1 control surface is loopback + reachability-is-auth. These tests pin
// the two browser-bypass defenses localGuard adds on top of the loopback bind.

func TestLocalGuard_RejectsNonLocalHost(t *testing.T) {
	d := newTestDaemon(t)
	mux := http.NewServeMux()
	d.registerV1(mux)
	// A DNS-rebinding attack presents the attacker's Host, not 127.0.0.1.
	req := httptest.NewRequest(http.MethodGet, "http://evil.example.com/v1/status", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-local host: code=%d want 403", rec.Code)
	}
}

func TestLocalGuard_RejectsCrossOriginPost(t *testing.T) {
	d := newTestDaemon(t)
	mux := http.NewServeMux()
	d.registerV1(mux)
	// Loopback host but a cross-site Origin => CSRF from a page the operator
	// visits. Must be refused AND must not flip state.
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/v1/pause", nil)
	req.Header.Set("Origin", "http://evil.example.com")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin pause: code=%d want 403", rec.Code)
	}
	if d.state.IsPaused() {
		t.Fatal("cross-origin request must not pause the daemon")
	}
}

func TestLocalGuard_AllowsLocalOrigin(t *testing.T) {
	d := newTestDaemon(t)
	mux := http.NewServeMux()
	d.registerV1(mux)
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/v1/pause", nil)
	req.Header.Set("Origin", "http://localhost:7777")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("local-origin pause: code=%d want 200", rec.Code)
	}
	if !d.state.IsPaused() {
		t.Fatal("local-origin pause should flip state")
	}
}

// The child actions-runner runs untrusted workflow code; the daemon must use a
// strict allowlist so host secrets never leak, while preserving toolchain vars.

func TestSanitizedEnv_StrictAllowlistDropsSecrets(t *testing.T) {
	t.Setenv("PATH", "/usr/bin")
	t.Setenv("HOME", "/home/x")
	t.Setenv("USER", "runner")
	t.Setenv("LANG", "C.UTF-8")
	t.Setenv("LC_ALL", "C.UTF-8")
	t.Setenv("TMPDIR", "/tmp")
	t.Setenv("GOPATH", "/home/x/go")
	t.Setenv("CARGO_HOME", "/home/x/.cargo")
	t.Setenv("RUSTUP_HOME", "/home/x/.rustup")
	t.Setenv("BUN_INSTALL", "/home/x/.bun")

	// Sensitive and arbitrary non-allowlisted variables must all be stripped.
	t.Setenv("SQL_ADMIN_DSN", "postgres://admin:pw@db/prod")
	t.Setenv("KMS_MASTER_KEY", "master-key-hex")
	t.Setenv("KMS_SERVICE_TOKEN", "kms-tok")
	t.Setenv("STUDIO_WORKER_TOKEN", "worker-tok")
	t.Setenv("KUBECONFIG", "/root/.kube/config")
	t.Setenv("GITHUB_TOKEN", "ghp_secret")
	t.Setenv("MY_API_KEY", "sk-secret")
	t.Setenv("HANZO_API_KEY", "secret")
	t.Setenv("DATABASE_URL", "postgres://u:p@h/d")
	t.Setenv("UNLISTED_VAR", "should-not-leak")

	env := sanitizedEnv()
	has := func(prefix string) bool {
		for _, kv := range env {
			if strings.HasPrefix(kv, prefix) {
				return true
			}
		}
		return false
	}
	for _, keep := range []string{"PATH=", "HOME=", "USER=", "LANG=", "LC_ALL=", "TMPDIR=", "GOPATH=", "CARGO_HOME=", "RUSTUP_HOME=", "BUN_INSTALL="} {
		if !has(keep) {
			t.Errorf("sanitizedEnv must keep allowlisted %s", keep)
		}
	}
	for _, drop := range []string{
		"SQL_ADMIN_DSN=", "KMS_MASTER_KEY=", "KMS_SERVICE_TOKEN=",
		"STUDIO_WORKER_TOKEN=", "KUBECONFIG=", "GITHUB_TOKEN=",
		"MY_API_KEY=", "HANZO_API_KEY=", "DATABASE_URL=", "UNLISTED_VAR=",
	} {
		if has(drop) {
			t.Errorf("sanitizedEnv must strip non-allowlisted %s", drop)
		}
	}
}

func TestBuildRunnerCommand_NoRawJITConfigOnArgv(t *testing.T) {
	const rawJIT = "eyJjb25maWciOiJzZWNyZXQtaml0LXRva2VuIn0="
	cmd := buildRunnerCommand(t.Context(), "/opt/runner/run.sh", "/opt/runner", rawJIT)
	for _, arg := range cmd.Args {
		if arg == "--jitconfig" || strings.Contains(arg, rawJIT) {
			t.Fatalf("JIT config must never be passed on argv (leaks via /proc/pid/cmdline): args=%v", cmd.Args)
		}
	}
	var hasRunnerJIT, hasActionsJIT bool
	for _, kv := range cmd.Env {
		if kv == "RUNNER_JITCONFIG="+rawJIT {
			hasRunnerJIT = true
		}
		if kv == "ACTIONS_RUNNER_INPUT_JITCONFIG="+rawJIT {
			hasActionsJIT = true
		}
	}
	if !hasRunnerJIT || !hasActionsJIT {
		t.Fatalf("JIT config must be passed via env, got env=%v", cmd.Env)
	}
}

// Forks carry untrusted contributor code; the default poll must skip them.
func TestAllowForks_DefaultsOff(t *testing.T) {
	var c Config
	if c.AllowForks {
		t.Fatal("AllowForks must default to false (forks skipped)")
	}
}
