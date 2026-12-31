package platform

import (
	"bufio"
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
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
	zaplib "lux.network/zap"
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
		Argv:    []string{runnerBinPath, "oci-push"},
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
		Argv:       []string{runnerBinPath, "oci-push"},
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
		Argv:     []string{runnerBinPath, "oci-push"},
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
	t.Setenv("HANZOD_ZAP_ENDPOINTS", "")
	t.Setenv("HANZOD_URL", "")
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	if got := discoverHanzodEndpoint(); got != defaultLocalHanzodURL {
		t.Fatalf("local endpoint = %q, want %q", got, defaultLocalHanzodURL)
	}
	if defaultLocalHanzodURL != "zap+pq://127.0.0.1:9182" {
		t.Fatalf("defaultLocalHanzodURL = %q, want zap+pq://127.0.0.1:9182", defaultLocalHanzodURL)
	}

	t.Setenv("KUBERNETES_SERVICE_HOST", "10.43.0.1")
	if got := discoverHanzodEndpoint(); got != defaultClusterHanzodURL {
		t.Fatalf("cluster endpoint = %q, want %q", got, defaultClusterHanzodURL)
	}
	if defaultClusterHanzodURL != "zap+pq://hanzod.zt:9182" {
		t.Fatalf("defaultClusterHanzodURL = %q, want zap+pq://hanzod.zt:9182", defaultClusterHanzodURL)
	}

	t.Setenv("HANZOD_URL", "zap+pq://custom-hanzod.zt:9182/")
	if got := discoverHanzodEndpoint(); got != "zap+pq://custom-hanzod.zt:9182" {
		t.Fatalf("explicit endpoint = %q, want trimmed custom Pure-PQ ZAP URL", got)
	}

	t.Setenv("HANZOD_ZAP_ENDPOINTS", " dgx.zt:9182 , evo.zt:9182 , van.zt:9182 ")
	if got := discoverHanzodEndpoint(); got != "dgx.zt:9182,evo.zt:9182,van.zt:9182" {
		t.Fatalf("multi-node endpoints = %q, want normalized CSV", got)
	}
	eps, err := parseSandboxEndpoints(discoverHanzodEndpoint())
	if err != nil {
		t.Fatalf("parseSandboxEndpoints multi-node: %v", err)
	}
	wantEps := []string{"zap+pq://dgx.zt:9182", "zap+pq://evo.zt:9182", "zap+pq://van.zt:9182"}
	if len(eps) != len(wantEps) || eps[0] != wantEps[0] || eps[1] != wantEps[1] || eps[2] != wantEps[2] {
		t.Fatalf("parsed endpoints = %v, want %v", eps, wantEps)
	}

	// Internal HTTP, HTTPS, plain ZAP, and ZAP-HTTP schemes must be rejected fail-closed.
	for _, forbidden := range []string{
		"http://hanzod.zt:3690",
		"https://hanzod.zt:3690",
		"http://127.0.0.1:3690",
		"zap://hanzod.zt:9182",
		"zap-http://hanzod.zt:9182",
		"zt://hanzod",
	} {
		if err := validateSandboxEndpoint(forbidden); !errors.Is(err, cloudzt.ErrPQRequired) {
			t.Fatalf("validateSandboxEndpoint(%q) = %v, want cloudzt.ErrPQRequired", forbidden, err)
		}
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

func generateSandboxTestPQPKI(t *testing.T) (srvTLS, cliTLS *tls.Config) {
	t.Helper()
	now := time.Now()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-sandbox-test-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.PublicKey(), caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	caPool := x509.NewCertPool()
	caPool.AddCert(caCert)

	makePair := func(cn string, serial int64, ext []x509.ExtKeyUsage, dnsNames []string) tls.Certificate {
		k, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			DNSNames:     dnsNames,
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
			NotBefore:    now.Add(-time.Hour),
			NotAfter:     now.Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  ext,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, k.PublicKey(), caKey)
		if err != nil {
			t.Fatal(err)
		}
		kDER, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			t.Fatal(err)
		}
		pair, err := tls.X509KeyPair(
			pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kDER}),
		)
		if err != nil {
			t.Fatal(err)
		}
		pair.Leaf, err = x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return pair
	}

	dnsNames := []string{
		"localhost",
		"hanzod.zt",
		"dgx.zt",
		"evo.zt",
		"van.zt",
		"custom-hanzod.zt",
		cloudzt.MeshInternalSNI,
	}
	srvPair := makePair("hanzod.zt", 2, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, dnsNames)
	cliPair := makePair("hanzo-cloud", 3, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, dnsNames)

	srvTLS = cloudzt.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{srvPair},
		ClientCAs:    caPool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	})
	cliTLS = cloudzt.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{cliPair},
		RootCAs:      caPool,
		ServerName:   "hanzod.zt",
	})
	return srvTLS, cliTLS
}

type fakeHanzodServer struct {
	mu           sync.Mutex
	ln           net.Listener
	srvTLS       *tls.Config
	cliTLS       *tls.Config
	zapTransport *cloudzt.PurePQZAPTransport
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
	sawMLKEM1024 atomic.Bool
}

func (f *fakeHanzodServer) URL() string {
	return "zap+pq://" + f.ln.Addr().String()
}

func (f *fakeHanzodServer) Client() *http.Client {
	return &http.Client{
		Timeout:   10 * time.Second,
		Transport: f.zapTransport,
	}
}

func (f *fakeHanzodServer) serveConn(rawConn net.Conn) {
	defer rawConn.Close()
	tc, ok := rawConn.(*tls.Conn)
	if !ok {
		tc = tls.Server(rawConn, f.srvTLS)
	}
	if err := tc.Handshake(); err != nil {
		return
	}
	cs := tc.ConnectionState()
	if err := cloudzt.VerifyPurePQTLSState(cs); err != nil {
		return
	}
	if cs.CurveID == tls.MLKEM1024 {
		f.sawMLKEM1024.Store(true)
	}

	br := bufio.NewReader(tc)
	var rbuf, wbuf []byte
	for {
		var err error
		rbuf, err = cloudzt.ReadZapFrameInto(br, rbuf, cloudzt.DefaultMaxZAPFrameSize)
		if err != nil {
			return
		}
		msg, err := zaplib.Parse(rbuf)
		if err != nil {
			return
		}
		opReq, err := cloudzt.ReadOpRequest(msg)
		if err != nil {
			return
		}
		opResp := f.handleOp(opReq)
		rawResp := cloudzt.BuildOpResponseBytes(opResp)
		wbuf, err = cloudzt.WriteZapFrame(tc, wbuf, rawResp)
		if err != nil {
			return
		}
	}
}

func (f *fakeHanzodServer) handleOp(opReq cloudzt.OpRequest) cloudzt.OpResponse {
	method, path, _ := strings.Cut(strings.TrimSpace(opReq.OpID), " ")
	var auth string
	for _, kv := range opReq.Headers {
		if strings.EqualFold(kv.Key, "Authorization") {
			auth = kv.Value
			break
		}
	}

	f.mu.Lock()
	f.authHeaders = append(f.authHeaders, auth)
	wantAuth := "Bearer " + f.expectedTok
	f.mu.Unlock()

	jsonResp := func(status int, payload []byte) cloudzt.OpResponse {
		return cloudzt.OpResponse{
			Status:  uint32(status),
			Headers: []cloudzt.HeaderPair{{Key: "Content-Type", Value: "application/json"}},
			Payload: payload,
		}
	}

	if auth != wantAuth {
		return jsonResp(http.StatusUnauthorized, []byte(`{"error":"unauthorized"}`))
	}

	switch {
	case method == http.MethodPost && path == "/v1/sandbox/create":
		var body map[string]any
		if err := json.Unmarshal(opReq.Payload, &body); err != nil {
			return jsonResp(http.StatusBadRequest, []byte(`{"error":"invalid JSON"}`))
		}
		f.mu.Lock()
		f.createBody = body
		st := f.createStatus
		if id, _ := body["id"].(string); id != "" && st >= 200 && st < 300 {
			f.createdIDs = append(f.createdIDs, id)
		}
		f.mu.Unlock()
		if st < 200 || st >= 300 {
			return jsonResp(st, []byte(`{"error":"host memory admission denied"}`))
		}
		return jsonResp(st, []byte(`{"ok":true,"sandbox":{"id":"`+body["id"].(string)+`","state":"running","runtime":"hanzo-vm","zt":true}}`))

	case method == http.MethodPost && strings.HasPrefix(path, "/v1/sandbox/") && strings.HasSuffix(path, "/exec"):
		var body map[string]any
		_ = json.Unmarshal(opReq.Payload, &body)
		f.mu.Lock()
		f.execBody = body
		st, code, out, errOut := f.execStatus, f.execExitCode, f.execStdout, f.execStderr
		f.mu.Unlock()
		if st < 200 || st >= 300 {
			return jsonResp(st, []byte(`{"error":"sandbox exec timed out"}`))
		}
		b, _ := json.Marshal(map[string]any{
			"ok":        true,
			"id":        strings.TrimSuffix(strings.TrimPrefix(path, "/v1/sandbox/"), "/exec"),
			"transport": "zap",
			"exec_ms":   42.5,
			"result": map[string]any{
				"exit_code": code,
				"stdout":    out,
				"stderr":    errOut,
			},
		})
		return jsonResp(st, b)

	case method == http.MethodDelete && strings.HasPrefix(path, "/v1/sandbox/"):
		id := strings.TrimPrefix(path, "/v1/sandbox/")
		f.mu.Lock()
		f.deletedIDs = append(f.deletedIDs, id)
		f.mu.Unlock()
		return jsonResp(http.StatusOK, []byte(`{"ok":true,"id":"`+id+`","deleted":true}`))

	case method == http.MethodGet && strings.HasPrefix(path, "/v1/sandbox/"):
		id := strings.TrimPrefix(path, "/v1/sandbox/")
		f.mu.Lock()
		st := f.getState
		f.mu.Unlock()
		return jsonResp(http.StatusOK, []byte(`{"ok":true,"sandbox":{"id":"`+id+`","state":"`+st+`"}}`))

	default:
		return jsonResp(http.StatusNotFound, []byte(`{"error":"not found"}`))
	}
}

func newFakeHanzodWithPKI(t *testing.T, expectedTok string, srvTLS, cliTLS *tls.Config) *fakeHanzodServer {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", srvTLS)
	if err != nil {
		t.Fatalf("listen Pure-PQ ZAP test server: %v", err)
	}
	f := &fakeHanzodServer{
		ln:           ln,
		srvTLS:       srvTLS,
		cliTLS:       cliTLS,
		zapTransport: cloudzt.NewPurePQZAPTransportWithOptions(cloudzt.PurePQZAPOptions{TLSConfig: cliTLS}),
		expectedTok:  expectedTok,
		createStatus: http.StatusCreated,
		execStatus:   http.StatusOK,
		execExitCode: 0,
		getState:     "running",
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serveConn(c)
		}
	}()
	t.Cleanup(func() {
		f.zapTransport.Close()
		_ = ln.Close()
	})
	return f
}

func newFakeHanzod(t *testing.T, expectedTok string) *fakeHanzodServer {
	t.Helper()
	srvTLS, cliTLS := generateSandboxTestPQPKI(t)
	return newFakeHanzodWithPKI(t, expectedTok, srvTLS, cliTLS)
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

	sb := newSandboxBuilderWith(fake.URL(), fake.Client(), func(context.Context) (string, error) {
		return "cloud-machine-token", nil
	})
	jobName, err := sb.Launch(context.Background(), sandboxBuildRequest{
		BuildID: "bld_ok001",
		Org:     "tenant-acme",
		Tier:    tierPaid,
		Image:   "ghcr.io/hanzoai/apps:tenant-acme-web-v1",
		Argv:    []string{runnerBinPath, "oci-push", "--dockerfile", "Dockerfile"},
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
	if !fake.sawMLKEM1024.Load() {
		t.Fatal("sandbox ZAP connection did not negotiate Pure-PQ ML-KEM-1024")
	}
}

func TestSandboxBuilder_FailurePathsAndGuaranteedDelete(t *testing.T) {
	t.Run("non-zero exit cleans up sandbox and records reason", func(t *testing.T) {
		fake := newFakeHanzod(t, "tok")
		fake.execExitCode = 1
		fake.execStderr = "error: failed to solve: Dockerfile syntax error\n"
		sb := newSandboxBuilderWith(fake.URL(), fake.Client(), func(context.Context) (string, error) {
			return "tok", nil
		})
		jobName, err := sb.Launch(context.Background(), sandboxBuildRequest{
			BuildID: "bld_fail01",
			Org:     "acme",
			Argv:    []string{runnerBinPath, "oci-push"},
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
		sb := newSandboxBuilderWith(fake.URL(), fake.Client(), func(context.Context) (string, error) {
			return "tok", nil
		})
		_, err := sb.Launch(context.Background(), sandboxBuildRequest{
			BuildID: "bld_503",
			Org:     "acme",
			Argv:    []string{runnerBinPath, "oci-push"},
		})
		if err == nil || !strings.Contains(err.Error(), "status 503") {
			t.Fatalf("expected status 503 admission error, got %v", err)
		}
	})

	t.Run("auth failure rejects before ZAP call", func(t *testing.T) {
		fake := newFakeHanzod(t, "tok")
		sb := newSandboxBuilderWith(fake.URL(), fake.Client(), func(context.Context) (string, error) {
			return "", errors.New("no token")
		})
		if _, err := sb.Launch(context.Background(), sandboxBuildRequest{
			BuildID: "bld_noauth",
			Org:     "acme",
			Argv:    []string{runnerBinPath, "oci-push"},
		}); err == nil || !strings.Contains(err.Error(), "sandbox auth") {
			t.Fatalf("expected sandbox auth error, got %v", err)
		}
	})

	t.Run("unauthorized token rejected with 401", func(t *testing.T) {
		fake := newFakeHanzod(t, "right-token")
		sb := newSandboxBuilderWith(fake.URL(), fake.Client(), func(context.Context) (string, error) {
			return "wrong-token", nil
		})
		if _, err := sb.Launch(context.Background(), sandboxBuildRequest{
			BuildID: "bld_401",
			Org:     "acme",
			Argv:    []string{runnerBinPath, "oci-push"},
		}); err == nil || !strings.Contains(err.Error(), "status 401") {
			t.Fatalf("expected status 401, got %v", err)
		}
	})
}

func TestK8sClient_RoutesCustomerBuildsToL1KVMSandbox(t *testing.T) {
	fake := newFakeHanzod(t, "m2m-tok")
	wantDigest := "sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	fake.execStdout = "#14 exporting manifest " + wantDigest + " done\n"

	k := fakeK8s()
	k.sandbox = newSandboxBuilderWith(fake.URL(), fake.Client(), func(context.Context) (string, error) {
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
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9182}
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

func TestSandboxBuilderRoutesZTAndEnforcesPurePQZAP(t *testing.T) {
	srvTLS, cliTLS := generateSandboxTestPQPKI(t)
	ln := &singleSandboxPipeListener{
		ch:     make(chan net.Conn, 4),
		closed: make(chan struct{}),
	}
	fake := &fakeHanzodServer{
		ln:           ln,
		srvTLS:       srvTLS,
		cliTLS:       cliTLS,
		zapTransport: cloudzt.NewPurePQZAPTransportWithOptions(cloudzt.PurePQZAPOptions{TLSConfig: cliTLS}),
		expectedTok:  "m2m-zt-token",
		createStatus: http.StatusCreated,
		execStatus:   http.StatusOK,
		getState:     "running",
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go fake.serveConn(c)
		}
	}()
	t.Cleanup(func() {
		fake.zapTransport.Close()
		_ = ln.Close()
	})

	ztx := &fakeHanzodZTX{ln: ln}
	t.Cleanup(fabric.SetOpenerForTest(func() (sdkzt.Context, error) { return ztx, nil }))
	t.Cleanup(fabric.Reset)

	def := newSandboxBuilder()
	if def.client == nil {
		t.Fatal("newSandboxBuilder() must install Pure-PQ ZAP client")
	}
	if _, ok := def.client.Transport.(*cloudzt.PurePQZAPTransport); !ok {
		t.Fatalf("newSandboxBuilder() transport = %T, want *cloudzt.PurePQZAPTransport", def.client.Transport)
	}

	// Internal HTTP endpoints must fail closed unconditionally (even without HANZO_ZAP_REQUIRE_PQ).
	for _, badEP := range []string{"http://hanzod.zt:3690", "http://127.0.0.1:3690", "https://hanzod.zt:3690"} {
		bad := newSandboxBuilderWith(badEP, fake.Client(), func(context.Context) (string, error) {
			return "m2m-zt-token", nil
		})
		if _, _, err := bad.Result(context.Background(), "sb-plain"); !errors.Is(err, cloudzt.ErrPQRequired) {
			t.Fatalf("internal HTTP endpoint %q err = %v, want cloudzt.ErrPQRequired", badEP, err)
		}
	}

	// Default ZT Pure-PQ ZAP endpoint (zap+pq://hanzod.zt:9182) dials ZT service "hanzod"
	// and completes Pure-PQ mTLS 1.3 (ML-KEM-1024 + ML-DSA-65) binary ZAP 0x82/0x83.
	ztBuilder := newSandboxBuilderWith(defaultClusterHanzodURL, fake.Client(), func(context.Context) (string, error) {
		return "m2m-zt-token", nil
	})
	done, ok, err := ztBuilder.Result(context.Background(), "sb-remote")
	if err != nil || done || ok {
		t.Fatalf("ZT Pure-PQ ZAP Result = (%v, %v, %v), want (false, false, nil)", done, ok, err)
	}
	if !fake.sawMLKEM1024.Load() {
		t.Fatal("ZT Pure-PQ ZAP connection did not negotiate ML-KEM-1024")
	}
	ztx.mu.Lock()
	dialed := append([]string(nil), ztx.dialNames...)
	ztx.mu.Unlock()
	if len(dialed) != 1 || dialed[0] != "hanzod" {
		t.Fatalf("hanzod ZT dial services = %v, want [hanzod]", dialed)
	}
}

func TestSandboxBuilder_MultiEndpointFailoverAndNodePinning(t *testing.T) {
	srvTLS, cliTLS := generateSandboxTestPQPKI(t)
	node1 := newFakeHanzodWithPKI(t, "tok", srvTLS, cliTLS)
	node1.createStatus = http.StatusServiceUnavailable

	node2 := newFakeHanzodWithPKI(t, "tok", srvTLS, cliTLS)
	node2.execExitCode = 0
	node2.execStdout = "built on node2\n"

	sharedClient := &http.Client{
		Timeout:   10 * time.Second,
		Transport: cloudzt.NewPurePQZAPTransportWithOptions(cloudzt.PurePQZAPOptions{TLSConfig: cliTLS}),
	}
	t.Cleanup(func() {
		sharedClient.Transport.(*cloudzt.PurePQZAPTransport).Close()
	})

	sb := newSandboxBuilderWith(node1.URL()+","+node2.URL(), sharedClient, func(context.Context) (string, error) {
		return "tok", nil
	})
	jobName, err := sb.Launch(context.Background(), sandboxBuildRequest{
		BuildID: "bld_failover01",
		Org:     "acme",
		Argv:    []string{runnerBinPath, "oci-push"},
	})
	if err != nil {
		t.Fatalf("Launch with failover failed: %v", err)
	}
	waitSandboxDone(t, sb, jobName)
	done, ok, err := sb.Result(context.Background(), jobName)
	if err != nil || !done || !ok {
		t.Fatalf("Result = (%v, %v, %v), want (true, true, nil)", done, ok, err)
	}

	node2.mu.Lock()
	created2 := append([]string(nil), node2.createdIDs...)
	deleted2 := append([]string(nil), node2.deletedIDs...)
	node2.mu.Unlock()
	if len(created2) != 1 || created2[0] != jobName || len(deleted2) != 1 || deleted2[0] != jobName {
		t.Fatalf("node2 pinned lifecycle mismatch: created=%v deleted=%v want [%s]", created2, deleted2, jobName)
	}
}

func TestSandboxBuilder_UnavailableMapsTo503(t *testing.T) {
	fake := newFakeHanzod(t, "tok")
	fake.createStatus = http.StatusServiceUnavailable
	sb := newSandboxBuilderWith(fake.URL(), fake.Client(), func(context.Context) (string, error) {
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

	// Transport/dial failure over Pure-PQ ZAP also maps cleanly to 503 Service Unavailable.
	dead := newSandboxBuilderWith("zap+pq://127.0.0.1:1", fake.Client(), func(context.Context) (string, error) {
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
