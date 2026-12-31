package dns

import (
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk"
	luxlog "lux.network/log"
	"zap-proto.io/go/rpc"
	zaptransport "zap-proto.io/go/transport"
	"zap-proto.io/zip"
)

func encodeTestZAPControlResp(ct, loc string, body []byte) []byte {
	n := 1 + 2 + len(ct) + 2 + len(loc) + 4 + len(body)
	buf := make([]byte, n)
	buf[0] = zapControlWireVersion
	off := 1
	off = zapPutStr16(buf, off, ct)
	off = zapPutStr16(buf, off, loc)
	binary.LittleEndian.PutUint32(buf[off:off+4], uint32(len(body)))
	copy(buf[off+4:], body)
	return buf
}

func decodeTestZAPControlReq(raw []byte) (method, path, query, org, ct string, body []byte, ok bool) {
	if len(raw) < 1+2+2+2+2+2+4 || raw[0] != zapControlWireVersion {
		return "", "", "", "", "", nil, false
	}
	var err error
	off := 1
	if method, off, err = zapGetStr16(raw, off); err != nil {
		return "", "", "", "", "", nil, false
	}
	if path, off, err = zapGetStr16(raw, off); err != nil {
		return "", "", "", "", "", nil, false
	}
	if query, off, err = zapGetStr16(raw, off); err != nil {
		return "", "", "", "", "", nil, false
	}
	if org, off, err = zapGetStr16(raw, off); err != nil {
		return "", "", "", "", "", nil, false
	}
	if ct, off, err = zapGetStr16(raw, off); err != nil {
		return "", "", "", "", "", nil, false
	}
	if off+4 > len(raw) {
		return "", "", "", "", "", nil, false
	}
	blen := int(binary.LittleEndian.Uint32(raw[off : off+4]))
	off += 4
	if off+blen != len(raw) {
		return "", "", "", "", "", nil, false
	}
	return method, path, query, org, ct, raw[off : off+blen], true
}

func writeTestPQBundle(t *testing.T) (dir string, srvTLS *tls.Config) {
	t.Helper()
	caPriv, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa.GenerateKey(CA): %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "dns-zap-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caPriv.Public(), caPriv)
	if err != nil {
		t.Fatalf("CreateCertificate(CA): %v", err)
	}
	caParsed, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("ParseCertificate(CA): %v", err)
	}
	caPool := x509.NewCertPool()
	caPool.AddCert(caParsed)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	issue := func(serial int64, cn string, eku x509.ExtKeyUsage) (tls.Certificate, []byte, []byte) {
		priv, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatalf("mldsa.GenerateKey(%s): %v", cn, err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{eku},
			DNSNames:     []string{"localhost", "internal.hanzo.zt"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caParsed, priv.Public(), caPriv)
		if err != nil {
			t.Fatalf("CreateCertificate(%s): %v", cn, err)
		}
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatalf("ParseCertificate(%s): %v", cn, err)
		}
		keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
		if err != nil {
			t.Fatalf("MarshalPKCS8PrivateKey(%s): %v", cn, err)
		}
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv, Leaf: parsed},
			pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	}

	srvCert, _, _ := issue(2, "hanzo-dns", x509.ExtKeyUsageServerAuth)
	_, cliCertPEM, cliKeyPEM := issue(3, "hanzo-cloud", x509.ExtKeyUsageClientAuth)

	dir = t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "ca.crt"), caPEM, 0o600)
	_ = os.WriteFile(filepath.Join(dir, "tls.crt"), cliCertPEM, 0o600)
	_ = os.WriteFile(filepath.Join(dir, "tls.key"), cliKeyPEM, 0o600)

	return dir, zaptransport.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{srvCert},
		ClientCAs:    caPool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		MinVersion:   tls.VersionTLS13,
		MaxVersion:   tls.VersionTLS13,
	})
}

func TestDNSControlPlaneOverPurePQZAP(t *testing.T) {
	pqDir, srvTLS := writeTestPQBundle(t)

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	pqLn := zaptransport.WrapPurePQListener(rawLn, srvTLS)
	defer pqLn.Close()

	var (
		mu          sync.Mutex
		lastMethod  uint32
		lastPath    string
		lastOrg     string
		lastBearer  string
		lastPayload string
	)
	go func() {
		for {
			nc, err := pqLn.Accept()
			if err != nil {
				return
			}
			_ = zaptransport.NewCallConn(nc, func(call rpc.Call) (uint32, []byte) {
				m, p, _, org, _, body, ok := decodeTestZAPControlReq(call.Payload)
				if !ok {
					return rpc.StatusBadRequest, nil
				}
				mu.Lock()
				lastMethod = call.Method
				lastPath = p
				lastOrg = org
				lastBearer = string(call.Cap)
				lastPayload = string(body)
				mu.Unlock()
				if p == "/v1/dns/health" {
					return http.StatusOK, encodeTestZAPControlResp("application/json", "", []byte(`{"status":"ok","transport":"zap+pq"}`))
				}
				return http.StatusCreated, encodeTestZAPControlResp("application/json", "", []byte(`{"method":"`+m+`","org":"`+org+`"}`))
			})
		}
	}()

	t.Setenv("HANZO_PQ_TLS_DIR", pqDir)
	t.Setenv("ZAP_TLS_SERVER_NAME", "localhost")
	t.Setenv("DNS_URL", "")
	t.Setenv("DNS_ZAP_ADDR", pqLn.Addr().String())
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())

	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("Use: %v", err)
	}

	// 1. Unauthenticated GET /v1/edge/dns/health genuinely probes the Pure-PQ ZAP backend and returns 200 (never 401).
	res, body := do(t, app, httptest.NewRequest(http.MethodGet, "/v1/edge/dns/health", nil))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/edge/dns/health status = %d, want 200 (body=%s)", res.StatusCode, body)
	}
	if !strings.Contains(body, `"transport":"zap+pq"`) {
		t.Fatalf("health body = %q, want zap+pq answer", body)
	}
	mu.Lock()
	if lastMethod != zapMethodControlHealth || lastPath != "/v1/dns/health" || lastOrg != "" || lastBearer != "" {
		t.Fatalf("health call saw method=0x%x path=%q org=%q bearer=%q", lastMethod, lastPath, lastOrg, lastBearer)
	}
	mu.Unlock()

	// 2. Authenticated POST /v1/edge/dns/zones travels over Pure-PQ ZAP with bearer in Cap and org in frame.
	req := as(httptest.NewRequest(http.MethodPost, "/v1/edge/dns/zones", strings.NewReader(`{"zone":"zap.hanzo.ai"}`)), "orgZ", "orgZ/alice", "jwt-zap-tok")
	req.Header.Set("Content-Type", "application/json")
	res, body = do(t, app, req)
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/edge/dns/zones status = %d, want 201 (body=%s)", res.StatusCode, body)
	}
	mu.Lock()
	if lastMethod != zapMethodControlCreateZone || lastOrg != "orgZ" || lastBearer != "jwt-zap-tok" || lastPayload != `{"zone":"zap.hanzo.ai"}` {
		t.Fatalf("create zone saw method=0x%x org=%q bearer=%q body=%q", lastMethod, lastOrg, lastBearer, lastPayload)
	}
	mu.Unlock()
}

// TestHealthProbesBackendInsteadOfMasking502Behind401 proves that an unauthenticated
// GET /v1/edge/dns/health probes the DNS backend and surfaces 502 when unreachable
// rather than failing with 401.
func TestHealthProbesBackendInsteadOfMasking502Behind401(t *testing.T) {
	// Point at a closed local port so the backend is provably unreachable.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := ln.Addr().String()
	_ = ln.Close()

	t.Setenv("DNS_ZAP_ADDR", "")
	app := dnsApp(t, "http://"+closedAddr)

	res, body := do(t, app, httptest.NewRequest(http.MethodGet, "/v1/edge/dns/health", nil))
	if res.StatusCode != http.StatusBadGateway {
		t.Fatalf("unauthenticated GET /v1/edge/dns/health on unreachable backend = %d (body=%s), want 502 (must not mask 502 behind 401)", res.StatusCode, body)
	}
}
