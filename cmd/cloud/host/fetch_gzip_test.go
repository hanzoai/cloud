package host

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	s3driver "hanzo.ai/cloud/internal/driver/s3"
	"hanzo.ai/cloud/sdk/egress"
	cloudzt "hanzo.ai/cloud/sdk/zt"
)

func gzipBytes(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestGzipFetchTransportDecompressesAndVerifiesSHA256(t *testing.T) {
	raw := bytes.Repeat([]byte("hanzo-cloud-ext-binary-payload-0123456789abcdef\n"), 4096)
	wantSum := sha256Hex(raw)
	gz := gzipBytes(t, raw)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ext-linux-arm64.gz" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/gzip")
		w.Header().Set("Content-Length", strconv.Itoa(len(gz)))
		_, _ = w.Write(gz)
	}))
	defer srv.Close()

	tmpDir := t.TempDir()
	tr := newGzipFetchTransport(srv.Client().Transport)
	tr.tempDir = tmpDir
	tr.retryBaseDelay = time.Millisecond
	client := &http.Client{Transport: tr}

	resp, err := client.Get(srv.URL + "/ext-linux-arm64.gz")
	if err != nil {
		t.Fatalf("GET .gz: %v", err)
	}
	if resp.ContentLength != -1 {
		t.Fatalf("ContentLength = %d, want -1", resp.ContentLength)
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if gotSum := sha256Hex(got); gotSum != wantSum {
		t.Fatalf("decompressed sha256 = %s, want %s", gotSum, wantSum)
	}
	if !bytes.Equal(got, raw) {
		t.Fatalf("decompressed payload mismatch (len %d vs %d)", len(got), len(raw))
	}

	// Staging temp file must be removed once Body.Close finishes.
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("leaked temp files in %s: %d", tmpDir, len(entries))
	}
}

func TestGzipFetchTransportPassesThroughNonGzUntouched(t *testing.T) {
	payload := []byte("plain-uncompressed-response")
	var gotPaths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPaths = append(gotPaths, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	tr := newGzipFetchTransport(srv.Client().Transport)
	tr.tempDir = t.TempDir()
	client := &http.Client{Transport: tr}

	// Non-.gz GET passes straight through with Content-Length preserved.
	resp, err := client.Get(srv.URL + "/v1/health")
	if err != nil {
		t.Fatalf("GET /v1/health: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(body, payload) {
		t.Fatalf("body = %q, want %q", body, payload)
	}
	if resp.ContentLength != int64(len(payload)) {
		t.Fatalf("ContentLength = %d, want %d", resp.ContentLength, len(payload))
	}

	// Non-GET to .gz path also passes straight through.
	resp2, err := client.Post(srv.URL+"/upload.gz", "application/octet-stream", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("POST /upload.gz: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if !bytes.Equal(body2, payload) {
		t.Fatalf("POST body = %q, want %q", body2, payload)
	}
	if len(gotPaths) != 2 || gotPaths[0] != "GET /v1/health" || gotPaths[1] != "POST /upload.gz" {
		t.Fatalf("unexpected requests: %v", gotPaths)
	}
}

type mockFlakyRangeTransport struct {
	gz       []byte
	attempts atomic.Int32
	sawRange atomic.Bool
}

type failingReader struct {
	data []byte
	read bool
}

func (r *failingReader) Read(p []byte) (int, error) {
	if !r.read {
		r.read = true
		n := copy(p, r.data)
		return n, nil
	}
	return 0, errors.New("stream error: stream ID 1; INTERNAL_ERROR")
}

func (m *mockFlakyRangeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	n := m.attempts.Add(1)
	switch n {
	case 1:
		// Attempt 1: transient 503.
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Status:     "503 Service Unavailable",
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader("try again")),
			Request:    req,
		}, nil
	case 2:
		// Attempt 2: returns first half then simulates HTTP/2 stream INTERNAL_ERROR.
		half := len(m.gz) / 2
		h := http.Header{}
		h.Set("Content-Length", strconv.Itoa(len(m.gz)))
		return &http.Response{
			StatusCode:    http.StatusOK,
			Status:        "200 OK",
			Header:        h,
			ContentLength: int64(len(m.gz)),
			Body:          io.NopCloser(&failingReader{data: m.gz[:half]}),
			Request:       req,
		}, nil
	default:
		// Attempt 3: resumes cleanly via Range header with 206 Partial Content.
		rng := req.Header.Get("Range")
		if !strings.HasPrefix(rng, "bytes=") {
			return nil, fmt.Errorf("expected Range header on retry, got %q", rng)
		}
		m.sawRange.Store(true)
		startStr := strings.TrimSuffix(strings.TrimPrefix(rng, "bytes="), "-")
		start, err := strconv.Atoi(startStr)
		if err != nil || start <= 0 || start >= len(m.gz) {
			return nil, fmt.Errorf("invalid Range offset %q", rng)
		}
		rest := m.gz[start:]
		h := http.Header{}
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(m.gz)-1, len(m.gz)))
		h.Set("Content-Length", strconv.Itoa(len(rest)))
		return &http.Response{
			StatusCode:    http.StatusPartialContent,
			Status:        "206 Partial Content",
			Header:        h,
			ContentLength: int64(len(rest)),
			Body:          io.NopCloser(bytes.NewReader(rest)),
			Request:       req,
		}, nil
	}
}

func TestGzipFetchTransportRetriesAndRangeResumes(t *testing.T) {
	raw := bytes.Repeat([]byte("resumable-ext-binary-chunk-"), 2048)
	wantSum := sha256Hex(raw)
	gz := gzipBytes(t, raw)

	mock := &mockFlakyRangeTransport{gz: gz}
	tr := newGzipFetchTransport(mock)
	tr.tempDir = t.TempDir()
	tr.retryBaseDelay = time.Millisecond
	client := &http.Client{Transport: tr}

	resp, err := client.Get("https://pkg.hanzo.ai/v1/packages/hanzoai/generic/cloud/1.801.613/ext-linux-arm64.gz")
	if err != nil {
		t.Fatalf("GET after transient failure: %v", err)
	}
	got, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if sha256Hex(got) != wantSum {
		t.Fatalf("sha256 mismatch after Range resume: got %s want %s", sha256Hex(got), wantSum)
	}
	if !mock.sawRange.Load() {
		t.Fatal("expected Range resume request after mid-stream failure")
	}
	if gotAttempts := mock.attempts.Load(); gotAttempts != 3 {
		t.Fatalf("attempts = %d, want 3", gotAttempts)
	}
}

func TestGzipFetchTransportDoesNotRetry404(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.NotFound(w, r)
	}))
	defer srv.Close()

	tr := newGzipFetchTransport(srv.Client().Transport)
	tr.tempDir = t.TempDir()
	tr.retryBaseDelay = time.Millisecond
	client := &http.Client{Transport: tr}

	resp, err := client.Get(srv.URL + "/missing.gz")
	if err != nil {
		t.Fatalf("GET 404: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1 (must not retry 404)", hits.Load())
	}
}

func TestGzipFetchTransportSingleflightsConcurrentRequests(t *testing.T) {
	raw := bytes.Repeat([]byte("shared-ext-binary-for-legal-and-captable\n"), 2048)
	wantSum := sha256Hex(raw)
	gz := gzipBytes(t, raw)

	var hits atomic.Int32
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			started <- struct{}{}
			<-release
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(gz)))
		_, _ = w.Write(gz)
	}))
	defer srv.Close()

	tmpDir := t.TempDir()
	tr := newGzipFetchTransport(srv.Client().Transport)
	tr.tempDir = tmpDir
	tr.retryBaseDelay = time.Millisecond
	client := &http.Client{Transport: tr}

	const concurrency = 8
	var wg sync.WaitGroup
	errs := make(chan error, concurrency)
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := client.Get(srv.URL + "/ext-linux-arm64.gz")
			if err != nil {
				errs <- err
				return
			}
			got, rerr := io.ReadAll(resp.Body)
			cerr := resp.Body.Close()
			if rerr != nil {
				errs <- rerr
				return
			}
			if cerr != nil {
				errs <- cerr
				return
			}
			if sha256Hex(got) != wantSum {
				errs <- fmt.Errorf("sha256 mismatch: got %s want %s", sha256Hex(got), wantSum)
			}
		}()
	}

	// Wait for the single upstream request to start, give peers time to join
	// singleflight, then release the response.
	<-started
	time.Sleep(40 * time.Millisecond)
	close(release)
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Fatalf("concurrent fetch error: %v", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("upstream requests = %d, want 1 (singleflight dedup failed)", got)
	}
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("leaked temp files after all concurrent readers closed: %d", len(entries))
	}
}

func TestDefaultHTTPTransportUnwrapsGzipWrapper(t *testing.T) {
	orig := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = orig })

	base := orig.(*http.Transport).Clone()
	base.MaxIdleConns = 123
	http.DefaultTransport = newGzipFetchTransport(base)

	tr := defaultHTTPTransport()
	if tr == nil {
		t.Fatal("defaultHTTPTransport returned nil")
	}
	if tr != base {
		t.Fatal("defaultHTTPTransport did not unwrap underlying *http.Transport")
	}

	cloned := egress.CloneTransport()
	if cloned == nil || cloned == base || cloned.MaxIdleConns != 123 {
		t.Fatalf("egress.CloneTransport under gzipFetchTransport = %+v, want cloned base with MaxIdleConns=123", cloned)
	}

	ztTr := cloudzt.HTTPTransport(nil)
	if ztTr == nil || ztTr.DialContext == nil || ztTr.MaxIdleConns != 123 {
		t.Fatalf("cloudzt.HTTPTransport(nil) under gzipFetchTransport = %+v, want ZT transport cloning base", ztTr)
	}
}

func TestGzipFetchTransport_ForcesHTTP11ALPNOverH2Server(t *testing.T) {
	payload := []byte("alpn-http11-verified-payload")
	var gzBuf bytes.Buffer
	gw := gzip.NewWriter(&gzBuf)
	_, _ = gw.Write(payload)
	_ = gw.Close()
	gzBytes := gzBuf.Bytes()

	var gotProto string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotProto = r.Proto
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write(gzBytes)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	// Simulate an http.DefaultTransport whose TLSClientConfig already advertises h2.
	base := srv.Client().Transport.(*http.Transport).Clone()
	base.TLSClientConfig = base.TLSClientConfig.Clone()
	base.TLSClientConfig.NextProtos = []string{"h2", "http/1.1"}
	base.ForceAttemptHTTP2 = true

	rt := newGzipFetchTransport(base)
	rt.tempDir = t.TempDir()
	client := &http.Client{Transport: rt}

	resp, err := client.Get(srv.URL + "/ext-linux-arm64.gz")
	if err != nil {
		t.Fatalf("GET .gz over h2-capable TLS server failed: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if !bytes.Equal(body, payload) {
		t.Fatalf("body = %q, want %q", body, payload)
	}
	if gotProto != "HTTP/1.1" {
		t.Fatalf("negotiated proto = %q, want HTTP/1.1", gotProto)
	}
}

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGzipFetchTransport_RoutesExternalVsInternalHosts(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	srv.TLS = &tls.Config{
		MinVersion:       tls.VersionTLS13,
		MaxVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519},
	}
	srv.StartTLS()
	defer srv.Close()

	plain := srv.Client().Transport.(*http.Transport).Clone()
	pqWrapped := s3driver.WrapHTTPTransport(plain.Clone())

	// Confirm the wrapped PQ transport itself rejects a classical-only TLS peer.
	if resp, err := (&http.Client{Transport: pqWrapped}).Get(srv.URL + "/repos/hanzoai/runner/installation"); err == nil {
		_ = resp.Body.Close()
		t.Fatal("expected PQ-only wrapped transport to fail TLS handshake against classical X25519 peer")
	}

	rt := newGzipFetchTransportWithInternal(plain, pqWrapped)
	resp, err := (&http.Client{Transport: rt}).Get(srv.URL + "/repos/hanzoai/runner/installation")
	if err != nil {
		t.Fatalf("external GET through gzipFetchTransport failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	var sawPlain, sawInternal atomic.Int32
	mockRT := newGzipFetchTransportWithInternal(
		rtFunc(func(*http.Request) (*http.Response, error) {
			sawPlain.Add(1)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
		}),
		rtFunc(func(*http.Request) (*http.Response, error) {
			sawInternal.Add(1)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
		}),
	)
	for _, rawURL := range []string{"https://pubsub.zt/v1", "http://s3.zt/b/k", "https://api.hanzo.svc.cluster.local/v1", "zt://s3/b"} {
		r, _ := mockRT.RoundTrip(httptest.NewRequest(http.MethodGet, rawURL, nil))
		_ = r.Body.Close()
	}
	if got := sawInternal.Load(); got != 4 || sawPlain.Load() != 0 {
		t.Fatalf("internal=%d plain=%d, want 4 internal and 0 plain", got, sawPlain.Load())
	}
	r, _ := mockRT.RoundTrip(httptest.NewRequest(http.MethodGet, "https://api.github.com/repos/hanzoai/runner/installation", nil))
	_ = r.Body.Close()
	if sawPlain.Load() != 1 || sawInternal.Load() != 4 {
		t.Fatalf("after external call internal=%d plain=%d, want 4 internal and 1 plain", sawInternal.Load(), sawPlain.Load())
	}
}

func TestParsePrivateHostsAliases(t *testing.T) {
	raw := `
# Kubernetes-managed hosts file
127.0.0.1	localhost hanzo.local
::1	localhost ip6-localhost
10.43.10.193	hanzo.ai hanzo.id # cluster ingress hostAliases
fe80::1	link.local
fd00::10	Mesh.Internal.
8.8.8.8	dns.google
`
	got := parsePrivateHostsAliases(strings.NewReader(raw))
	for _, want := range []string{"hanzo.ai", "hanzo.id", "link.local", "mesh.internal"} {
		if _, ok := got[want]; !ok {
			t.Fatalf("parsePrivateHostsAliases missing %q (got=%v)", want, got)
		}
	}
	for _, skip := range []string{"localhost", "hanzo.local", "ip6-localhost", "dns.google"} {
		if _, ok := got[skip]; ok {
			t.Fatalf("parsePrivateHostsAliases unexpectedly included %q (got=%v)", skip, got)
		}
	}
}

func TestGzipFetchTransport_RoutesPrivateHostsAliasesToInternal(t *testing.T) {
	var baseHits, internalHits atomic.Int32
	baseRT := rtFunc(func(r *http.Request) (*http.Response, error) {
		baseHits.Add(1)
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: r}, nil
	})
	internalRT := rtFunc(func(r *http.Request) (*http.Response, error) {
		internalHits.Add(1)
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: r}, nil
	})

	rt := newGzipFetchTransportWithInternal(baseRT, internalRT)
	rt.hostsAliases = parsePrivateHostsAliases(strings.NewReader("10.43.10.193 hanzo.ai hanzo.id\n127.0.0.1 localhost\n"))

	req, _ := http.NewRequest(http.MethodGet, "https://hanzo.ai/.well-known/openid-configuration", nil)
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip(https://hanzo.ai): %v", err)
	}
	_ = resp.Body.Close()

	extReq, _ := http.NewRequest(http.MethodGet, "https://api.github.com/repos/hanzoai/cloud", nil)
	extResp, err := rt.RoundTrip(extReq)
	if err != nil {
		t.Fatalf("RoundTrip(https://api.github.com): %v", err)
	}
	_ = extResp.Body.Close()

	localReq, _ := http.NewRequest(http.MethodGet, "http://localhost:8080/health", nil)
	localResp, err := rt.RoundTrip(localReq)
	if err != nil {
		t.Fatalf("RoundTrip(http://localhost): %v", err)
	}
	_ = localResp.Body.Close()

	if internalHits.Load() != 1 || baseHits.Load() != 2 {
		t.Fatalf("routing counts = internal=%d base=%d, want internal=1 base=2", internalHits.Load(), baseHits.Load())
	}
}
