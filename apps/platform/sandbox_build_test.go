package platform

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdkzt "github.com/hanzozt/sdk-golang/zt"
	"github.com/hanzozt/sdk-golang/zt/edge"
	cloudzt "hanzo.ai/cloud/sdk/zt"
	"hanzo.ai/fabric"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestSandboxIDForBuild(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"bld_1234567890", "sb-bld-1234567890"},
		{"BLD__Upper--Case!!", "sb-bld-upper-case"},
		{"", "sb-build"},
		{"---", "sb-build"},
		{strings.Repeat("a", 80), "sb-" + strings.Repeat("a", 45)},
	}
	for _, tc := range cases {
		got := sandboxIDForBuild(tc.in)
		if got != tc.want {
			t.Errorf("sandboxIDForBuild(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if len(got) < 3 || len(got) > 48 {
			t.Errorf("sandboxIDForBuild(%q) length %d outside [3,48]", tc.in, len(got))
		}
		if strings.HasPrefix(got, "-") || strings.HasSuffix(got, "-") {
			t.Errorf("sandboxIDForBuild(%q) = %q has leading/trailing dash", tc.in, got)
		}
	}
}

func TestBuildSandboxCreatePayload_DefaultsAndCaps(t *testing.T) {
	// Free tier defaults: dark-network --zt (allow_net=false, persistent=false).
	p, timeout, err := buildSandboxCreatePayload(sandboxBuildRequest{
		BuildID: "bld_free01",
		Org:     "acme",
		Tier:    tierFree,
		Argv:    []string{"buildctl-daemonless.sh", "build"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.ID != "sb-bld-free01" || p.TenantID != "acme" {
		t.Fatalf("unexpected identity: %+v", p)
	}
	if p.Persistent || p.AllowNet {
		t.Fatalf("customer sandbox must default to ephemeral dark-network --zt: %+v", p)
	}
	if p.CPUs != 2 || p.MemoryMB != 2048 || p.DiskMB != 8192 || timeout != 300 {
		t.Fatalf("unexpected free tier resources: cpus=%d mem=%d disk=%d timeout=%d", p.CPUs, p.MemoryMB, p.DiskMB, timeout)
	}

	// Over-ceiling and under-floor values are clamped to hanzod hard bounds.
	p2, timeout2, err := buildSandboxCreatePayload(sandboxBuildRequest{
		BuildID:    "bld_clamp01",
		Org:        "acme",
		Tier:       tierPaid,
		Argv:       []string{"buildctl-daemonless.sh", "build"},
		CPUs:       99,
		MemoryMB:   999999,
		DiskMB:     999999,
		TimeoutSec: 3600,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p2.CPUs != sandboxHardMaxCPUs || p2.MemoryMB != sandboxHardMaxMemoryMB ||
		p2.DiskMB != sandboxHardMaxDiskMB || timeout2 != sandboxMaxExecTimeoutSecs {
		t.Fatalf("caps not clamped: %+v timeout=%d", p2, timeout2)
	}

	p3, _, err := buildSandboxCreatePayload(sandboxBuildRequest{
		BuildID:  "bld_floor01",
		Org:      "acme",
		Argv:     []string{"buildctl-daemonless.sh", "build"},
		MemoryMB: 16,
		DiskMB:   32,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p3.MemoryMB != sandboxMinMemoryMB || p3.DiskMB != sandboxMinDiskMB {
		t.Fatalf("floors not clamped: %+v", p3)
	}
}

func TestBuildSandboxCreatePayload_ValidationErrors(t *testing.T) {
	bad := []sandboxBuildRequest{
		{BuildID: "bld_1", Org: "", Argv: []string{"x"}},
		{BuildID: "bld_1", Org: "acme\nbad", Argv: []string{"x"}},
		{BuildID: "", Org: "acme", Argv: []string{"x"}},
		{BuildID: "bld_1", Org: "acme", Argv: nil},
		{BuildID: "bld_1", Org: "acme", Argv: []string{"x"}, AllowNet: false, AllowHosts: []string{"github.com"}},
		{BuildID: "bld_1", Org: "acme", Argv: []string{"x"}, ZTServices: make([]string, sandboxMaxZTServices+1)},
		{BuildID: "bld_1", Org: "acme", Argv: []string{"x"}, AllowNet: true, AllowHosts: make([]string, sandboxMaxAllowHosts+1)},
	}
	for i, req := range bad {
		if _, _, err := buildSandboxCreatePayload(req); err == nil {
			t.Errorf("case %d: expected validation error, got nil", i)
		}
	}
}

func TestDiscoverHanzodEndpointAndToken(t *testing.T) {
	t.Setenv("HANZOD_URL", "")
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	if got := discoverHanzodEndpoint(); got != defaultLocalHanzodURL {
		t.Fatalf("local endpoint = %q, want %q", got, defaultLocalHanzodURL)
	}

	t.Setenv("KUBERNETES_SERVICE_HOST", "10.43.0.1")
	if got := discoverHanzodEndpoint(); got != defaultClusterHanzodURL {
		t.Fatalf("cluster endpoint = %q, want %q", got, defaultClusterHanzodURL)
	}

	t.Setenv("HANZOD_URL", "http://custom-hanzod.zt:3690/")
	if got := discoverHanzodEndpoint(); got != "http://custom-hanzod.zt:3690" {
		t.Fatalf("explicit endpoint = %q, want trimmed custom URL", got)
	}

	tokFile := filepath.Join(t.TempDir(), "sandbox.token")
	if err := os.WriteFile(tokFile, []byte("  svc-token-xyz \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HANZO_SANDBOX_TOKEN_FILE", tokFile)
	t.Setenv("HANZO_SANDBOX_TOKEN", "")
	tok, err := defaultSandboxToken(context.Background())
	if err != nil || tok != "svc-token-xyz" {
		t.Fatalf("token from file = (%q, %v), want (svc-token-xyz, nil)", tok, err)
	}

	t.Setenv("HANZO_SANDBOX_TOKEN_FILE", "")
	t.Setenv("HANZO_SANDBOX_TOKEN", "env-token-abc")
	tok, err = defaultSandboxToken(context.Background())
	if err != nil || tok != "env-token-abc" {
		t.Fatalf("token from env = (%q, %v), want (env-token-abc, nil)", tok, err)
	}
}

type fakeHanzodServer struct {
	mu           sync.Mutex
	server       *httptest.Server
	expectedTok  string
	createStatus int
	execStatus   int
	execExitCode int
	execStdout   string
	execStderr   string
	createBody   map[string]any
	execBody     map[string]any
	createdIDs   []string
	deletedIDs   []string
	authHeaders  []string
	getState     string
}

func newFakeHanzod(t *testing.T, expectedTok string) *fakeHanzodServer {
	t.Helper()
	f := &fakeHanzodServer{
		expectedTok:  expectedTok,
		createStatus: http.StatusOK,
		execStatus:   http.StatusOK,
		execExitCode: 0,
		getState:     "running",
	}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		auth := r.Header.Get("Authorization")
		f.authHeaders = append(f.authHeaders, auth)
		wantAuth := "Bearer " + f.expectedTok
		f.mu.Unlock()

		if auth != wantAuth {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sandbox/create":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			f.mu.Lock()
			f.createBody = body
			st := f.createStatus
			if id, _ := body["id"].(string); id != "" && st == http.StatusOK {
				f.createdIDs = append(f.createdIDs, id)
			}
			f.mu.Unlock()
			w.WriteHeader(st)
			if st != http.StatusOK {
				_, _ = w.Write([]byte(`{"error":"host memory admission denied"}`))
				return
			}
			_, _ = w.Write([]byte(`{"ok":true,"sandbox":{"id":"` + body["id"].(string) + `","state":"running","runtime":"hanzo-vm","zt":true}}`))

		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/sandbox/") && strings.HasSuffix(r.URL.Path, "/exec"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.mu.Lock()
			f.execBody = body
			st, code, out, errOut := f.execStatus, f.execExitCode, f.execStdout, f.execStderr
			f.mu.Unlock()
			w.WriteHeader(st)
			if st != http.StatusOK {
				_, _ = w.Write([]byte(`{"error":"sandbox exec timed out"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":        true,
				"id":        strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/sandbox/"), "/exec"),
				"transport": "zap",
				"exec_ms":   42.5,
				"result": map[string]any{
					"exit_code": code,
					"stdout":    out,
					"stderr":    errOut,
				},
			})

		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1/sandbox/"):
			id := strings.TrimPrefix(r.URL.Path, "/v1/sandbox/")
			f.mu.Lock()
			f.deletedIDs = append(f.deletedIDs, id)
			f.mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true,"id":"` + id + `","deleted":true}`))

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/sandbox/"):
			id := strings.TrimPrefix(r.URL.Path, "/v1/sandbox/")
			f.mu.Lock()
			st := f.getState
			f.mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true,"sandbox":{"id":"` + id + `","state":"` + st + `"}}`))

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}

func waitSandboxDone(t *testing.T, sb *sandboxBuilder, jobName string) {
	t.Helper()
	sb.mu.RLock()
	rec := sb.byJob[jobName]
	sb.mu.RUnlock()
	if rec == nil {
		t.Fatalf("missing sandbox record %q", jobName)
	}
	select {
	case <-rec.finished:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for sandbox build %q to finish", jobName)
	}
}

func TestSandboxBuilder_SuccessLifecycleAndCleanup(t *testing.T) {
	wantDigest := "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	fake := newFakeHanzod(t, "cloud-machine-token")
	fake.execExitCode = 0
	fake.execStdout = "building image...\n#12 exporting manifest " + wantDigest + " done\n"
	fake.execStderr = "done\n"

	sb := newSandboxBuilderWith(fake.server.URL, fake.server.Client(), func(context.Context) (string, error) {
		return "cloud-machine-token", nil
	})
	jobName, err := sb.Launch(context.Background(), sandboxBuildRequest{
		BuildID: "bld_ok001",
		Org:     "tenant-acme",
		Tier:    tierPaid,
		Image:   "ghcr.io/hanzoai/apps:tenant-acme-web-v1",
		Argv:    []string{"buildctl-daemonless.sh", "build", "--frontend", "dockerfile.v0"},
	})
	if err != nil {
		t.Fatalf("Launch failed: %v", err)
	}
	if !isSandboxBuild(jobName) {
		t.Fatalf("jobName %q missing %q prefix", jobName, sandboxBuildPrefix)
	}

	waitSandboxDone(t, sb, jobName)

	done, ok, err := sb.Result(context.Background(), jobName)
	if err != nil || !done || !ok {
		t.Fatalf("Result = (done=%v, ok=%v, err=%v), want (true, true, nil)", done, ok, err)
	}
	if got := sb.Digest(jobName); got != wantDigest {
		t.Fatalf("Digest = %q, want %q", got, wantDigest)
	}
	if got, hasLogs := sb.Logs(jobName); !hasLogs || !strings.Contains(got, "building image") {
		t.Fatalf("Logs = (%q, %v), want captured stdout/stderr", got, hasLogs)
	}
	if reason := sb.Reason(jobName); reason != "" {
		t.Fatalf("Reason = %q, want empty on success", reason)
	}
	if waiting, started, has := sb.Started("bld_ok001"); !has || waiting || started.IsZero() {
		t.Fatalf("Started = (waiting=%v, started=%v, has=%v)", waiting, started, has)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.deletedIDs) != 1 || fake.deletedIDs[0] != jobName {
		t.Fatalf("deletedIDs = %v, want [%s]", fake.deletedIDs, jobName)
	}
	if fake.createBody["allow_net"] != false || fake.createBody["persistent"] != false {
		t.Fatalf("createBody must enforce dark-network ephemeral VM: %+v", fake.createBody)
	}
	if len(fake.authHeaders) < 3 {
		t.Fatalf("expected auth forwarded on create+exec+delete, got %d calls", len(fake.authHeaders))
	}
}

func TestSandboxBuilder_FailurePathsAndGuaranteedDelete(t *testing.T) {
	t.Run("non-zero exit cleans up sandbox and records reason", func(t *testing.T) {
		fake := newFakeHanzod(t, "tok")
		fake.execExitCode = 1
		fake.execStderr = "error: failed to solve: Dockerfile syntax error\n"
		sb := newSandboxBuilderWith(fake.server.URL, fake.server.Client(), func(context.Context) (string, error) {
			return "tok", nil
		})
		jobName, err := sb.Launch(context.Background(), sandboxBuildRequest{
			BuildID: "bld_fail01",
			Org:     "acme",
			Argv:    []string{"buildctl-daemonless.sh", "build"},
		})
		if err != nil {
			t.Fatalf("Launch failed: %v", err)
		}
		waitSandboxDone(t, sb, jobName)
		done, ok, err := sb.Result(context.Background(), jobName)
		if err != nil || !done || ok {
			t.Fatalf("Result = (%v, %v, %v), want (true, false, nil)", done, ok, err)
		}
		if reason := sb.Reason(jobName); !strings.Contains(reason, "Dockerfile syntax error") {
			t.Fatalf("Reason = %q, want Dockerfile syntax error", reason)
		}
		fake.mu.Lock()
		deleted := append([]string(nil), fake.deletedIDs...)
		fake.mu.Unlock()
		if len(deleted) != 1 || deleted[0] != jobName {
			t.Fatalf("sandbox not cleaned up on build failure: deleted=%v", deleted)
		}
	})

	t.Run("create admission failure returns error synchronously", func(t *testing.T) {
		fake := newFakeHanzod(t, "tok")
		fake.createStatus = http.StatusServiceUnavailable
		sb := newSandboxBuilderWith(fake.server.URL, fake.server.Client(), func(context.Context) (string, error) {
			return "tok", nil
		})
		_, err := sb.Launch(context.Background(), sandboxBuildRequest{
			BuildID: "bld_503",
			Org:     "acme",
			Argv:    []string{"buildctl-daemonless.sh", "build"},
		})
		if err == nil || !strings.Contains(err.Error(), "HTTP 503") {
			t.Fatalf("expected HTTP 503 admission error, got %v", err)
		}
	})

	t.Run("auth failure rejects before HTTP call", func(t *testing.T) {
		fake := newFakeHanzod(t, "tok")
		sb := newSandboxBuilderWith(fake.server.URL, fake.server.Client(), func(context.Context) (string, error) {
			return "", errors.New("no token")
		})
		if _, err := sb.Launch(context.Background(), sandboxBuildRequest{
			BuildID: "bld_noauth",
			Org:     "acme",
			Argv:    []string{"buildctl-daemonless.sh", "build"},
		}); err == nil || !strings.Contains(err.Error(), "sandbox auth") {
			t.Fatalf("expected sandbox auth error, got %v", err)
		}
	})

	t.Run("unauthorized token rejected with 401", func(t *testing.T) {
		fake := newFakeHanzod(t, "right-token")
		sb := newSandboxBuilderWith(fake.server.URL, fake.server.Client(), func(context.Context) (string, error) {
			return "wrong-token", nil
		})
		if _, err := sb.Launch(context.Background(), sandboxBuildRequest{
			BuildID: "bld_401",
			Org:     "acme",
			Argv:    []string{"buildctl-daemonless.sh", "build"},
		}); err == nil || !strings.Contains(err.Error(), "HTTP 401") {
			t.Fatalf("expected HTTP 401, got %v", err)
		}
	})
}

func TestK8sClient_RoutesCustomerBuildsToL1KVMSandbox(t *testing.T) {
	fake := newFakeHanzod(t, "m2m-tok")
	wantDigest := "sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	fake.execStdout = "#14 exporting manifest " + wantDigest + " done\n"

	k := fakeK8s()
	k.sandbox = newSandboxBuilderWith(fake.server.URL, fake.server.Client(), func(context.Context) (string, error) {
		return "m2m-tok", nil
	})

	// 1. Customer build via launchDirectBuild routes to hanzod /v1/sandbox and creates ZERO k8s Jobs.
	jobName, err := k.launchDirectBuild(context.Background(), customer, "acme", "", "https://github.com/acme/web", "main",
		k.buildImageRef("acme", "web", "v1"), "Dockerfile", "", "", "bld_cust01", nil, nil)
	if err != nil {
		t.Fatalf("customer launchDirectBuild failed: %v", err)
	}
	if !isSandboxBuild(jobName) {
		t.Fatalf("customer build returned %q, want sb- sandbox ID", jobName)
	}
	waitSandboxDone(t, k.sandbox, jobName)

	jobs, err := k.dyn.Resource(jobsGVR).Namespace(k.buildNS).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list jobs: %v", err)
	}
	if len(jobs.Items) != 0 {
		t.Fatalf("customer build created %d k8s Jobs in %s; want 0 (L1 KVM sandbox only)", len(jobs.Items), k.buildNS)
	}

	done, ok, err := k.jobResult(context.Background(), jobName)
	if err != nil || !done || !ok {
		t.Fatalf("k.jobResult(%q) = (%v, %v, %v), want (true, true, nil)", jobName, done, ok, err)
	}
	if got := k.jobDigest(context.Background(), jobName); got != wantDigest {
		t.Fatalf("k.jobDigest(%q) = %q, want %q", jobName, got, wantDigest)
	}

	// 2. Customer app build via launchBuildJobForTier also routes to L1 KVM sandbox.
	app := Application{Slug: "api", RepoURL: "https://github.com/acme/api", RepoBranch: "main", Dockerfile: "Dockerfile"}
	appJob, err := k.launchBuildJobForTier(context.Background(), customer, tierFree, "acme", app,
		k.buildImageRef("acme", "api", "v2"), "main", "bld_cust02")
	if err != nil {
		t.Fatalf("customer launchBuildJobForTier failed: %v", err)
	}
	if !isSandboxBuild(appJob) {
		t.Fatalf("customer app build returned %q, want sb- sandbox ID", appJob)
	}
	waitSandboxDone(t, k.sandbox, appJob)

	jobs, _ = k.dyn.Resource(jobsGVR).Namespace(k.buildNS).List(context.Background(), metav1.ListOptions{})
	if len(jobs.Items) != 0 {
		t.Fatalf("customer app build created %d k8s Jobs; want 0", len(jobs.Items))
	}

	// 3. Remote GET fallback when sandbox is not in local replica memory.
	done, ok, err = k.sandbox.Result(context.Background(), "sb-remote-running")
	if err != nil || done || ok {
		t.Fatalf("remote running probe = (%v, %v, %v), want (false, false, nil)", done, ok, err)
	}
}

func TestDefaultSandboxTokenIAMM2MAndWorkloadFallback(t *testing.T) {
	// Ensure empty env + absent token fails cleanly.
	t.Setenv("HANZO_SANDBOX_TOKEN_FILE", "")
	t.Setenv("HANZO_SANDBOX_TOKEN", "")
	t.Setenv("HANZO_SA_TOKEN", filepath.Join(t.TempDir(), "missing-sa-token"))
	t.Setenv("IAM_CLIENT_ID", "")
	t.Setenv("IAM_CLIENT_SECRET", "")
	t.Setenv("IAM_SIGNING_KEYS", "")
	t.Setenv("HANZO_IAM_URL", "")
	t.Setenv("IAM_URL", "")
	t.Setenv("IAM_ISSUER", "")
	t.Setenv("HANZO_SANDBOX_IAM_AUDIENCE", "")

	// Skip unconfigured assertion check only if /etc/hanzo/sandbox/token exists on host.
	if _, statErr := os.Stat(defaultSandboxTokenFile); statErr != nil {
		if _, err := defaultSandboxToken(context.Background()); err == nil {
			t.Fatal("defaultSandboxToken without any credential succeeded, want error")
		}
	}

	// 1. Workload assertion fallback (HANZO_SA_TOKEN -> RFC 7523 jwt-bearer with resource=hanzo-cloud).
	var workloadHits atomic.Int32
	iamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/iam/oauth/token", "/oauth/token", "/api/login/oauth/access_token":
		default:
			http.NotFound(w, r)
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Form.Get("grant_type") {
		case "urn:ietf:params:oauth:grant-type:jwt-bearer":
			workloadHits.Add(1)
			if r.Form.Get("assertion") != "sa-assertion-jwt" {
				http.Error(w, "unexpected assertion", http.StatusBadRequest)
				return
			}
			if r.Form.Get("scope") != "openid" || r.Form.Get("resource") != "hanzo-cloud" {
				http.Error(w, "unexpected scope/resource", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"workload-m2m-jwt","expires_in":300,"scope":"openid"}`))
		case "client_credentials":
			if r.Form.Get("resource") != "hanzo-cloud" {
				http.Error(w, "unexpected resource", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"iam-client-cred-jwt","token_type":"Bearer","expires_in":300,"scope":"openid"}`))
		default:
			http.Error(w, "unexpected grant_type "+r.Form.Get("grant_type"), http.StatusBadRequest)
		}
	}))
	defer iamSrv.Close()

	saToken := filepath.Join(t.TempDir(), "sa.jwt")
	if err := os.WriteFile(saToken, []byte("sa-assertion-jwt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HANZO_SA_TOKEN", saToken)
	t.Setenv("HANZO_IAM_URL", iamSrv.URL)
	t.Setenv("IAM_URL", iamSrv.URL)

	if _, statErr := os.Stat(defaultSandboxTokenFile); statErr != nil {
		tok, err := defaultSandboxToken(context.Background())
		if err != nil || tok != "workload-m2m-jwt" {
			t.Fatalf("workload fallback = (%q, %v), want (workload-m2m-jwt, nil)", tok, err)
		}
		tok2, err := defaultSandboxToken(context.Background())
		if err != nil || tok2 != "workload-m2m-jwt" {
			t.Fatalf("cached workload fallback = (%q, %v), want (workload-m2m-jwt, nil)", tok2, err)
		}
		if workloadHits.Load() != 1 {
			t.Fatalf("workload endpoint hits = %d, want 1 (cached in memory)", workloadHits.Load())
		}
	}

	// 2. IAM client_credentials M2M fallback when no projected workload token is mounted.
	t.Setenv("HANZO_SA_TOKEN", filepath.Join(t.TempDir(), "absent.jwt"))
	t.Setenv("IAM_CLIENT_ID", "hanzo-cloud")
	t.Setenv("IAM_CLIENT_SECRET", "m2m-secret")
	if _, statErr := os.Stat(defaultSandboxTokenFile); statErr != nil {
		tok, err := defaultSandboxToken(context.Background())
		if err != nil || tok != "iam-client-cred-jwt" {
			t.Fatalf("IAM M2M fallback = (%q, %v), want (iam-client-cred-jwt, nil)", tok, err)
		}
	}
}

type ztSandboxEdgeConn struct {
	edge.Conn
	nc net.Conn
}

func (c ztSandboxEdgeConn) Read(b []byte) (int, error)         { return c.nc.Read(b) }
func (c ztSandboxEdgeConn) Write(b []byte) (int, error)        { return c.nc.Write(b) }
func (c ztSandboxEdgeConn) Close() error                       { return c.nc.Close() }
func (c ztSandboxEdgeConn) LocalAddr() net.Addr                { return c.nc.LocalAddr() }
func (c ztSandboxEdgeConn) RemoteAddr() net.Addr               { return c.nc.RemoteAddr() }
func (c ztSandboxEdgeConn) SetDeadline(t time.Time) error      { return c.nc.SetDeadline(t) }
func (c ztSandboxEdgeConn) SetReadDeadline(t time.Time) error  { return c.nc.SetReadDeadline(t) }
func (c ztSandboxEdgeConn) SetWriteDeadline(t time.Time) error { return c.nc.SetWriteDeadline(t) }

type singleSandboxPipeListener struct {
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (l *singleSandboxPipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *singleSandboxPipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *singleSandboxPipeListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 3690}
}

type fakeHanzodZTX struct {
	sdkzt.Context
	ln        *singleSandboxPipeListener
	dialNames []string
	mu        sync.Mutex
}

func (f *fakeHanzodZTX) Authenticate() error { return nil }
func (f *fakeHanzodZTX) Close()              {}
func (f *fakeHanzodZTX) DialWithOptions(serviceName string, _ *sdkzt.DialOptions) (edge.Conn, error) {
	return f.Dial(serviceName)
}
func (f *fakeHanzodZTX) Dial(serviceName string) (edge.Conn, error) {
	f.mu.Lock()
	f.dialNames = append(f.dialNames, serviceName)
	f.mu.Unlock()
	c1, c2 := net.Pipe()
	f.ln.ch <- c2
	return ztSandboxEdgeConn{nc: c1}, nil
}

func TestSandboxBuilderRoutesZTAndFailsClosedUnderRequirePQ(t *testing.T) {
	ln := &singleSandboxPipeListener{
		ch:     make(chan net.Conn, 4),
		closed: make(chan struct{}),
	}
	var gotHost atomic.Value
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost.Store(r.Host)
		if r.Header.Get("Authorization") != "Bearer m2m-zt-token" {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"sandbox":{"state":"running"}}`))
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = ln.Close()
		_ = srv.Close()
	})

	ztx := &fakeHanzodZTX{ln: ln}
	t.Cleanup(fabric.SetOpenerForTest(func() (sdkzt.Context, error) { return ztx, nil }))
	t.Cleanup(fabric.Reset)

	def := newSandboxBuilder()
	if def.client == nil || def.client.Transport == nil {
		t.Fatal("newSandboxBuilder() must install cloudzt HTTPTransport")
	}

	t.Setenv(cloudzt.RequirePQEnv, "true")

	// Plaintext non-ZT endpoint must fail closed under RequirePQ.
	nonZT := newSandboxBuilderWith("http://127.0.0.1:3690", nil, func(context.Context) (string, error) {
		return "m2m-zt-token", nil
	})
	if _, _, err := nonZT.Result(context.Background(), "sb-plain"); !errors.Is(err, cloudzt.ErrPQRequired) {
		t.Fatalf("non-ZT plaintext hanzod under RequirePQ err = %v, want cloudzt.ErrPQRequired", err)
	}

	// ZT endpoint routes over sdk/zt fabric transport even under RequirePQ.
	ztBuilder := newSandboxBuilderWith(defaultClusterHanzodURL, nil, func(context.Context) (string, error) {
		return "m2m-zt-token", nil
	})
	done, ok, err := ztBuilder.Result(context.Background(), "sb-remote")
	if err != nil || done || ok {
		t.Fatalf("ZT Result = (%v, %v, %v), want (false, false, nil)", done, ok, err)
	}
	ztx.mu.Lock()
	dialed := append([]string(nil), ztx.dialNames...)
	ztx.mu.Unlock()
	if len(dialed) != 1 || dialed[0] != "hanzod" {
		t.Fatalf("hanzod ZT dial services = %v, want [hanzod]", dialed)
	}
	if host, _ := gotHost.Load().(string); host != "127.0.0.1:3690" {
		t.Fatalf("ZT request Host = %q, want loopback 127.0.0.1:3690 for hanzod HTTP loopback guard", host)
	}

	// Non-hanzod.zt hosts must preserve their own Host header untouched.
	customZT := newSandboxBuilderWith("http://custom-hanzod.zt:3690", nil, func(context.Context) (string, error) {
		return "m2m-zt-token", nil
	})
	if done, ok, err := customZT.Result(context.Background(), "sb-custom"); err != nil || done || ok {
		t.Fatalf("custom ZT Result = (%v, %v, %v), want (false, false, nil)", done, ok, err)
	}
	if host, _ := gotHost.Load().(string); host != "custom-hanzod.zt:3690" {
		t.Fatalf("custom ZT Host = %q, want custom-hanzod.zt:3690 (unchanged)", host)
	}
}

func TestSandboxBuilder_UnavailableMapsTo503(t *testing.T) {
	fake := newFakeHanzod(t, "tok")
	fake.createStatus = http.StatusServiceUnavailable
	sb := newSandboxBuilderWith(fake.server.URL, fake.server.Client(), func(context.Context) (string, error) {
		return "tok", nil
	})
	_, err := sb.Launch(context.Background(), sandboxBuildRequest{
		BuildID: "bld_unavail_503",
		Org:     "acme",
		Argv:    []string{"buildctl-daemonless.sh", "build"},
	})
	if err == nil || !errors.Is(err, errSandboxUnavailable) {
		t.Fatalf("503 create err = %v, want errSandboxUnavailable", err)
	}
	if got := deployErrStatus(err); got != http.StatusServiceUnavailable {
		t.Fatalf("deployErrStatus(503) = %d, want 503", got)
	}

	// Transport/dial failure also maps cleanly to 503 Service Unavailable.
	dead := newSandboxBuilderWith("http://127.0.0.1:1", &http.Client{Timeout: 200 * time.Millisecond}, func(context.Context) (string, error) {
		return "tok", nil
	})
	_, err = dead.Launch(context.Background(), sandboxBuildRequest{
		BuildID: "bld_unavail_dial",
		Org:     "acme",
		Argv:    []string{"buildctl-daemonless.sh", "build"},
	})
	if err == nil || !errors.Is(err, errSandboxUnavailable) {
		t.Fatalf("dial err = %v, want errSandboxUnavailable", err)
	}
	if got := deployErrStatus(err); got != http.StatusServiceUnavailable {
		t.Fatalf("deployErrStatus(dial) = %d, want 503", got)
	}
}
