package secret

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
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/iam"
	cloudzt "hanzo.ai/cloud/sdk/zt"
	zaplib "lux.network/zap"
	"zap-proto.io/go/transport"
)

type pqTestBundle struct {
	dir        string
	caPath     string
	certPath   string
	keyPath    string
	srvPair    tls.Certificate
	caPool     *x509.CertPool
	serverName string
}

func makePQTestBundle(t *testing.T, serverName string) pqTestBundle {
	t.Helper()
	dir := t.TempDir()
	now := time.Now()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-secret-test-ca"},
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
	caPath := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		t.Fatal(err)
	}

	makePair := func(cn string, serial int64, ext []x509.ExtKeyUsage, certName, keyName string) (tls.Certificate, string, string) {
		k, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			DNSNames:     []string{cn, "localhost"},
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
		cPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		kPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kDER})
		cp := filepath.Join(dir, certName)
		kp := filepath.Join(dir, keyName)
		if err := os.WriteFile(cp, cPEM, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(kp, kPEM, 0o600); err != nil {
			t.Fatal(err)
		}
		pair, err := tls.X509KeyPair(cPEM, kPEM)
		if err != nil {
			t.Fatal(err)
		}
		return pair, cp, kp
	}

	srvPair, _, _ := makePair(serverName, 2, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, "srv.crt", "srv.key")
	_, cliCert, cliKey := makePair(serverName, 3, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, "tls.crt", "tls.key")
	return pqTestBundle{
		dir:        dir,
		caPath:     caPath,
		certPath:   cliCert,
		keyPath:    cliKey,
		srvPair:    srvPair,
		caPool:     caPool,
		serverName: serverName,
	}
}

func startPurePQZAPDouble(t *testing.T, b pqTestBundle, fn func(op cloudzt.OpRequest) cloudzt.OpResponse) string {
	t.Helper()
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srvTLS := transport.PurePQTLSConfig(&tls.Config{
		Certificates:           []tls.Certificate{b.srvPair},
		ClientCAs:              b.caPool,
		ClientAuth:             tls.RequireAndVerifyClientCert,
		SessionTicketsDisabled: true,
	})
	pqLn := transport.WrapPurePQListener(rawLn, srvTLS)
	t.Cleanup(func() {
		_ = pqLn.Close()
		_ = secretPQZAP.Close()
	})

	go func() {
		for {
			c, err := pqLn.Accept()
			if err != nil {
				return
			}
			go func(nc net.Conn) {
				defer nc.Close()
				if tc, ok := nc.(*tls.Conn); ok {
					if err := tc.Handshake(); err != nil {
						return
					}
				}
				br := bufio.NewReader(nc)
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
					op, err := cloudzt.ReadOpRequest(msg)
					if err != nil {
						return
					}
					resp := fn(op)
					wbuf, err = cloudzt.WriteZapFrame(nc, wbuf, cloudzt.BuildOpResponseBytes(resp))
					if err != nil {
						return
					}
				}
			}(c)
		}
	}()
	return rawLn.Addr().String()
}

func TestDefaultKMSHostIsPurePQZAP(t *testing.T) {
	if !strings.HasPrefix(kmsHost, "zap+pq://") {
		t.Fatalf("kmsHost = %q, want zap+pq:// default (never plaintext http://)", kmsHost)
	}
	t.Setenv(kmsVar, "")
	t.Setenv(devVar, "")
	t.Setenv(cloudzt.RequirePQEnv, "true")
	got, err := resolveEndpoint(kmsVar, kmsHost)
	if err != nil {
		t.Fatalf("resolveEndpoint default kmsHost failed under HANZO_ZAP_REQUIRE_PQ=true: %v", err)
	}
	if got != kmsHost {
		t.Fatalf("resolveEndpoint = %q, want %q", got, kmsHost)
	}
}

func TestResolveEndpointFailClosedPolicy(t *testing.T) {
	t.Run("accepts zap+pq, zap+native+pq, and https", func(t *testing.T) {
		t.Setenv(devVar, "")
		t.Setenv(cloudzt.RequirePQEnv, "true")
		for _, raw := range []string{
			"zap+pq://cloud.zt:9653",
			"zap+native+pq://cloud.zt:9653",
			"zap+pq+zt://kms.zt:9653",
			"zap+native+pq+zt://cloud.zt:9653",
			"https://hanzo.ai",
			"http://127.0.0.1:8010",
			"http://localhost:8010",
			"http://[::1]:8010",
		} {
			t.Setenv(kmsVar, raw)
			got, err := resolveEndpoint(kmsVar, kmsHost)
			if err != nil {
				t.Errorf("resolveEndpoint(%q) unexpected error: %v", raw, err)
			}
			if got != raw {
				t.Errorf("resolveEndpoint(%q) = %q", raw, got)
			}
		}
	})

	t.Run("refuses non-loopback plaintext http by default", func(t *testing.T) {
		t.Setenv(devVar, "")
		t.Setenv(cloudzt.RequirePQEnv, "")
		for _, bad := range []string{
			"http://kms.hanzo.svc:8010",
			"http://cloud.hanzo.svc:8000",
			"http://kms.zt:8010",
			"http://10.0.0.5:8010",
		} {
			t.Setenv(kmsVar, bad)
			if _, err := resolveEndpoint(kmsVar, kmsHost); !errors.Is(err, ErrInsecureEndpoint) {
				t.Errorf("resolveEndpoint(%q) err = %v, want ErrInsecureEndpoint", bad, err)
			}
		}
	})

	t.Run("allows non-loopback plaintext http with HANZO_DEV=1 unless HANZO_ZAP_REQUIRE_PQ=true", func(t *testing.T) {
		t.Setenv(kmsVar, "http://kms.dev.local:8010")
		t.Setenv(devVar, "1")
		t.Setenv(cloudzt.RequirePQEnv, "")
		if _, err := resolveEndpoint(kmsVar, kmsHost); err != nil {
			t.Fatalf("HANZO_DEV=1 should allow dev http endpoint: %v", err)
		}

		t.Setenv(cloudzt.RequirePQEnv, "true")
		_, err := resolveEndpoint(kmsVar, kmsHost)
		if !errors.Is(err, cloudzt.ErrPQRequired) || !errors.Is(err, ErrInsecureEndpoint) {
			t.Fatalf("HANZO_ZAP_REQUIRE_PQ=true err = %v, want ErrPQRequired + ErrInsecureEndpoint", err)
		}
	})

	t.Run("refuses legacy zap-http and plaintext/classical zap schemes", func(t *testing.T) {
		t.Setenv(devVar, "1")
		t.Setenv(cloudzt.RequirePQEnv, "")
		for _, bad := range []string{
			"zap-http://cloud.zt:9653",
			"zap+http://cloud.zt:9653",
			"zaphttp://cloud.zt:9653",
			"zap+plain://cloud.zt:9653",
			"zap+insecure://cloud.zt:9653",
			"zap+tls://cloud.zt:9653",
			"ftp://cloud.zt:21",
		} {
			t.Setenv(kmsVar, bad)
			if _, err := resolveEndpoint(kmsVar, kmsHost); !errors.Is(err, ErrInsecureEndpoint) {
				t.Errorf("resolveEndpoint(%q) err = %v, want ErrInsecureEndpoint", bad, err)
			}
		}
	})
}

func TestBootAndExecOverPurePQZAP(t *testing.T) {
	b := makePQTestBundle(t, cloudzt.MeshInternalSNI)
	// Exercise fallback cert-dir discovery (/certs/hanzo-pq-zap path) when
	// canonical /etc/hanzo/pq-zap-tls is absent.
	origDefault, origAlt := pqTLSDefaultDir, pqTLSAltDir
	pqTLSDefaultDir = filepath.Join(t.TempDir(), "absent-default")
	pqTLSAltDir = b.dir
	t.Cleanup(func() {
		pqTLSDefaultDir = origDefault
		pqTLSAltDir = origAlt
		_ = secretPQZAP.Close()
	})
	t.Setenv("HANZO_PQ_TLS_DIR", "")
	t.Setenv("HANZO_ZAP_TLS_CERT", "")
	t.Setenv("HANZO_ZAP_TLS_KEY", "")
	t.Setenv("HANZO_ZAP_TLS_CA", "")
	t.Setenv("ZAP_TLS_SERVER_NAME", b.serverName)
	t.Setenv("HANZO_ZAP_TLS_SERVER_NAME", "")
	t.Setenv(cloudzt.RequirePQEnv, "true")

	logins := 0
	addr := startPurePQZAPDouble(t, b, func(op cloudzt.OpRequest) cloudzt.OpResponse {
		method, rawURI, _ := strings.Cut(op.OpID, " ")
		u, err := url.Parse(rawURI)
		if err != nil {
			return cloudzt.OpResponse{Status: http.StatusBadRequest}
		}
		if method == http.MethodPost && u.Path == tokenRoute {
			logins++
			vals, _ := url.ParseQuery(string(op.Payload))
			if vals.Get("grant_type") != bearerGrant || vals.Get("assertion") != "pq.assertion.jwt" || vals.Get("scope") != iam.MachineScope {
				return cloudzt.OpResponse{Status: http.StatusUnauthorized}
			}
			body, _ := json.Marshal(map[string]any{
				"access_token": "pq-bearer",
				"expires_in":   3600,
				"scope":        iam.MachineScope,
			})
			return cloudzt.OpResponse{Status: http.StatusOK, Payload: body}
		}
		if method == http.MethodGet && strings.HasPrefix(u.Path, "/v1/kms/secrets/") {
			auth := ""
			for _, h := range op.Headers {
				if strings.EqualFold(h.Key, "Authorization") {
					auth = h.Value
				}
			}
			if auth != "Bearer pq-bearer" {
				return cloudzt.OpResponse{Status: http.StatusUnauthorized}
			}
			rel := strings.TrimPrefix(u.Path, "/v1/kms/secrets/")
			body, _ := json.Marshal(map[string]string{"value": "pq-val:" + rel})
			return cloudzt.OpResponse{Status: http.StatusOK, Payload: body}
		}
		return cloudzt.OpResponse{Status: http.StatusNotFound}
	})

	tokFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokFile, []byte("pq.assertion.jwt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(tokenVar, tokFile)
	t.Setenv(envVar, "prod")
	t.Setenv(devVar, "")

	// 1. Boot with zap+pq:// for IAM and zap+native+pq:// for KMS.
	t.Setenv(iamVar, "zap+pq://"+addr)
	t.Setenv(kmsVar, "zap+native+pq://"+addr)

	got, err := Boot(context.Background(), "cloud/prod", "DB_URL", "API_KEY")
	if err != nil {
		t.Fatalf("Boot over Pure-PQ ZAP: %v", err)
	}
	if got["DB_URL"] != "pq-val:cloud/prod/DB_URL" || got["API_KEY"] != "pq-val:cloud/prod/API_KEY" {
		t.Fatalf("Boot values = %v", got)
	}
	if logins != 1 {
		t.Fatalf("logins = %d, want 1", logins)
	}

	// 2. cloud secret exec over Pure-PQ ZAP with multi-path --path + --ref,
	//    key rename, env override deduplication, and single IAM login.
	logins = 0
	t.Setenv("DB_URL", "stale-env-value")

	var gotBin string
	var gotArgv []string
	var gotEnv []string
	origLook, origExec := execLookPath, execProcess
	execLookPath = func(file string) (string, error) { return "/usr/local/bin/" + file, nil }
	execProcess = func(argv0 string, argv []string, envv []string) error {
		gotBin = argv0
		gotArgv = slices.Clone(argv)
		gotEnv = slices.Clone(envv)
		return nil
	}
	t.Cleanup(func() {
		execLookPath = origLook
		execProcess = origExec
	})

	err = Run(context.Background(), []string{
		"exec",
		"--path", "cloud/prod",
		"--key", "DB_URL",
		"--key", "SIGNING_KEY=APP_SIGNING_KEY",
		"--path", "auth/prod",
		"--key", "JWT_KEY",
		"--ref", "billing/prod:WEBHOOK_SECRET=STRIPE_WHSEC",
		"--",
		"myapp", "--port", "8080",
	})
	if err != nil {
		t.Fatalf("Run(exec) over Pure-PQ ZAP: %v", err)
	}
	if logins != 1 {
		t.Fatalf("exec logins = %d, want 1 across all paths", logins)
	}
	if gotBin != "/usr/local/bin/myapp" {
		t.Fatalf("exec binary = %q, want /usr/local/bin/myapp", gotBin)
	}
	if wantArgv := []string{"myapp", "--port", "8080"}; !slices.Equal(gotArgv, wantArgv) {
		t.Fatalf("exec argv = %v, want %v", gotArgv, wantArgv)
	}

	envMap := make(map[string][]string)
	for _, kv := range gotEnv {
		k, v, ok := strings.Cut(kv, "=")
		if ok {
			envMap[k] = append(envMap[k], v)
		}
	}
	wantInjected := map[string]string{
		"DB_URL":          "pq-val:cloud/prod/DB_URL",
		"APP_SIGNING_KEY": "pq-val:cloud/prod/SIGNING_KEY",
		"JWT_KEY":         "pq-val:auth/prod/JWT_KEY",
		"STRIPE_WHSEC":    "pq-val:billing/prod/WEBHOOK_SECRET",
	}
	for k, want := range wantInjected {
		vals := envMap[k]
		if len(vals) != 1 || vals[0] != want {
			t.Errorf("env %s = %v, want single value [%q]", k, vals, want)
		}
	}
}

func TestExecFlagParsingAndValidation(t *testing.T) {
	t.Run("accepts single --path after --key", func(t *testing.T) {
		plan, err := parseExecArgs([]string{"--key", "DB_URL", "--path", "/cloud/prod/", "--", "app"})
		if err != nil {
			t.Fatalf("parseExecArgs: %v", err)
		}
		if len(plan.bindings) != 1 || plan.bindings[0].path != "cloud/prod" || plan.bindings[0].env != "DB_URL" {
			t.Fatalf("plan = %+v", plan)
		}
	})

	cases := map[string][]string{
		"no command":           {"--path", "p", "--key", "K"},
		"empty command":        {"--path", "p", "--key", "K", "--"},
		"no keys":              {"--path", "p", "--", "app"},
		"missing path":         {"--key", "K", "--", "app"},
		"key before multi-path": {"--key", "K1", "--path", "p1", "--path", "p2", "--key", "K2", "--", "app"},
		"invalid key subpath":  {"--path", "p", "--key", "a/b", "--", "app"},
		"invalid key dotdot":   {"--path", "p", "--key", "..", "--", "app"},
		"invalid env name":     {"--path", "p", "--key", "K=BAD=ENV", "--", "app"},
		"empty env name":       {"--path", "p", "--key", "K=", "--", "app"},
		"bad ref syntax":       {"--ref", "no-colon", "--", "app"},
		"duplicate target env": {"--path", "p", "--key", "K1=SAME", "--key", "K2=SAME", "--", "app"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := parseExecArgs(args); err == nil {
				t.Fatalf("parseExecArgs(%v) succeeded, want error", args)
			}
		})
	}
}

func TestExecDevFallbackAndRealSyscallExec(t *testing.T) {
	if os.Getenv("HANZO_SECRET_EXEC_SUBPROCESS") == "1" {
		err := Run(context.Background(), []string{
			"exec",
			"--path", "cloud/dev",
			"--key", "DEV_KEY=INJECTED_KEY",
			"--",
			"/usr/bin/env",
		})
		if err != nil {
			t.Fatalf("subprocess exec: %v", err)
		}
		return
	}

	// Re-invoke this test in a child process to exercise real syscall.Exec
	// with HANZO_DEV=1 fallback and zero files on disk.
	cmd := exec.Command(os.Args[0], "-test.run=^TestExecDevFallbackAndRealSyscallExec$")
	cmd.Env = append(os.Environ(),
		"HANZO_SECRET_EXEC_SUBPROCESS=1",
		tokenVar+"="+filepath.Join(t.TempDir(), "absent-token"),
		devVar+"=1",
		"DEV_KEY=ram-only-value",
	)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("real syscall.Exec subprocess failed: %v", err)
	}
	if !strings.Contains(string(out), "INJECTED_KEY=ram-only-value\n") {
		t.Fatalf("child /usr/bin/env output missing injected secret")
	}
}
