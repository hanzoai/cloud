package o11y

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	sdkzt "github.com/hanzozt/sdk-golang/zt"
	"github.com/hanzozt/sdk-golang/zt/edge"
	"hanzo.ai/cloud/internal/pqtest"
	cloud "hanzo.ai/cloud/sdk"
	cloudzt "hanzo.ai/cloud/sdk/zt"
	"hanzo.ai/fabric"
	"hanzo.ai/o11y/pkg/zapmetricreceiver"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// newHandler must forward the request path verbatim to the upstream and return
// its response — the behavior that turns the o11y 503 stub into real telemetry.
func TestNewHandlerProxiesPathVerbatim(t *testing.T) {
	var gotPath, gotHost string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotHost = r.Host
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok"}`)
	}))
	defer upstream.Close()

	h, err := newHandler(upstream.URL)
	if err != nil {
		t.Fatalf("newHandler: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "http://api.hanzo.ai/v1/o11y/v3/query_range", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	// Path forwarded VERBATIM — the o11y runtime registers routes at their exact
	// public path (/v1/o11y/*). No /api/, no rewrite.
	if gotPath != "/v1/o11y/v3/query_range" {
		t.Fatalf("upstream path = %q, want /v1/o11y/v3/query_range (verbatim, no rewrite)", gotPath)
	}
	if gotHost == "api.hanzo.ai" {
		t.Fatalf("upstream Host = %q, want the upstream vhost (not the edge host)", gotHost)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content-type = %q, want application/json", ct)
	}
}

func TestNewHandlerRejectsBadURL(t *testing.T) {
	if _, err := newHandler("://nope"); err == nil {
		t.Fatal("expected error for malformed upstream URL")
	}
}

func TestUpstreamDefault(t *testing.T) {
	t.Setenv("O11Y_UPSTREAM", "")
	if got := upstream(); got != defaultUpstream {
		t.Fatalf("upstream() = %q, want default %q", got, defaultUpstream)
	}
	t.Setenv("O11Y_UPSTREAM", "http://example:9000")
	if got := upstream(); got != "http://example:9000" {
		t.Fatalf("upstream() = %q, want override", got)
	}
}

// TestNewHandlerNamesAnUnreachableUpstream pins the ONE thing an operator reads
// when the fallback's Deployment is gone.
//
// httputil.ReverseProxy's default ErrorHandler answers 502 with an EMPTY body, so
// a retired upstream produced `{"detail":"","status":502}` on every /v1/o11y/*
// request AND on every Sentry envelope, which apps/event relays here. A fleet
// whose error ingest is down while saying nothing about why is the one failure
// that also conceals every other failure — measured in production, where the
// blank 502 had been answering every page load of the chat surface.
//
// The upstream is dialled and refused rather than mocked: an ErrorHandler is
// reachable only through a real transport failure, so a fake would assert the
// test's own arrangement instead of the proxy's behaviour.
func TestNewHandlerNamesAnUnreachableUpstream(t *testing.T) {
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	addr := dead.URL
	dead.Close() // nothing listens on addr now, so the dial is refused

	h, err := newHandler(addr)
	if err != nil {
		t.Fatalf("newHandler: %v", err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://api.hanzo.ai/v1/o11y/health", nil))

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	body := rec.Body.String()
	if body == "" {
		t.Fatal("an unreachable upstream answered with an EMPTY body — that is the default " +
			"ErrorHandler, and it is what made this outage unreadable")
	}
	if !strings.Contains(body, `"detail":"the o11y runtime is not reachable"`) {
		t.Errorf("body = %s, want a detail naming the condition", body)
	}
	// The internal address stays out of the answer; it belongs in the log.
	if host := strings.TrimPrefix(addr, "http://"); strings.Contains(body, host) {
		t.Errorf("the answer names the internal upstream %q — that is topology, not a fact "+
			"the caller can act on", host)
	}
}

type ztProxyEdgeConn struct {
	edge.Conn
	nc net.Conn
}

func (c ztProxyEdgeConn) Read(b []byte) (int, error)         { return c.nc.Read(b) }
func (c ztProxyEdgeConn) Write(b []byte) (int, error)        { return c.nc.Write(b) }
func (c ztProxyEdgeConn) Close() error                       { return c.nc.Close() }
func (c ztProxyEdgeConn) LocalAddr() net.Addr                { return c.nc.LocalAddr() }
func (c ztProxyEdgeConn) RemoteAddr() net.Addr               { return c.nc.RemoteAddr() }
func (c ztProxyEdgeConn) SetDeadline(t time.Time) error      { return c.nc.SetDeadline(t) }
func (c ztProxyEdgeConn) SetReadDeadline(t time.Time) error  { return c.nc.SetReadDeadline(t) }
func (c ztProxyEdgeConn) SetWriteDeadline(t time.Time) error { return c.nc.SetWriteDeadline(t) }

type singlePipeListener struct {
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newSinglePipeListener() *singlePipeListener {
	return &singlePipeListener{
		ch:     make(chan net.Conn, 4),
		closed: make(chan struct{}),
	}
}

func (l *singlePipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *singlePipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *singlePipeListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 80}
}

type fakeO11yProxyZTX struct {
	sdkzt.Context
	ln        *singlePipeListener
	dialNames []string
	mu        sync.Mutex
}

func (f *fakeO11yProxyZTX) Authenticate() error { return nil }
func (f *fakeO11yProxyZTX) Close()              {}
func (f *fakeO11yProxyZTX) DialWithOptions(serviceName string, _ *sdkzt.DialOptions) (edge.Conn, error) {
	return f.Dial(serviceName)
}
func (f *fakeO11yProxyZTX) Dial(serviceName string) (edge.Conn, error) {
	f.mu.Lock()
	f.dialNames = append(f.dialNames, serviceName)
	f.mu.Unlock()
	c1, c2 := net.Pipe()
	f.ln.ch <- c2
	return ztProxyEdgeConn{nc: c1}, nil
}

func TestNewHandlerRoutesZTAndFailsClosedUnderRequirePQ(t *testing.T) {
	ln := newSinglePipeListener()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true,"host":"`+r.Host+`","path":"`+r.URL.Path+`"}`)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = ln.Close()
		_ = srv.Close()
	})

	ztx := &fakeO11yProxyZTX{ln: ln}
	t.Cleanup(fabric.SetOpenerForTest(func() (sdkzt.Context, error) { return ztx, nil }))
	t.Cleanup(fabric.Reset)

	t.Setenv(cloudzt.RequirePQEnv, "true")

	// Plaintext non-ZT upstreams must fail closed when Pure-PQ is required.
	for _, bad := range []string{
		"http://o11y.hanzo.svc:80",
		"http://127.0.0.1:8080",
		"://bad",
		"ftp://o11y.zt",
		"http://",
		"",
	} {
		if _, err := newHandler(bad); err == nil {
			t.Fatalf("newHandler(%q) under RequirePQ succeeded, want error", bad)
		}
	}
	if _, err := newHandler("http://o11y.hanzo.svc:80"); !errors.Is(err, cloudzt.ErrPQRequired) {
		t.Fatalf("non-ZT plaintext err = %v, want cloudzt.ErrPQRequired", err)
	}

	// Both http://o11y.zt:80 and zt://o11y must route through sdk/zt fabric transport.
	for _, target := range []string{"http://o11y.zt:80", "zt://o11y"} {
		h, err := newHandler(target)
		if err != nil {
			t.Fatalf("newHandler(%q) under RequirePQ = %v, want nil", target, err)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://api.hanzo.ai/v1/o11y/readyz", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET via %q status = %d, want 200 (%s)", target, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"path":"/v1/o11y/readyz"`) {
			t.Fatalf("GET via %q body = %s, want path preserved", target, rec.Body.String())
		}
	}

	ztx.mu.Lock()
	defer ztx.mu.Unlock()
	if len(ztx.dialNames) != 2 || ztx.dialNames[0] != "o11y" || ztx.dialNames[1] != "o11y" {
		t.Fatalf("ZT dial service names = %v, want [o11y o11y]", ztx.dialNames)
	}
	_ = context.Background()
}

type wrappedDefaultRT struct{ base http.RoundTripper }

func (w *wrappedDefaultRT) RoundTrip(r *http.Request) (*http.Response, error) {
	return w.base.RoundTrip(r)
}

func (w *wrappedDefaultRT) Unwrap() http.RoundTripper { return w.base }

// TestUseWithWrappedDefaultTransportAndIdempotentShutdown exercises the real
// o11y.Use mount path when http.DefaultTransport is wrapped (as the Cloud host
// does with *host.gzipFetchTransport) and Datastore mTLS certificates are
// present, then verifies ShutdownO11y and buffer Close are idempotent.
func TestUseWithWrappedDefaultTransportAndIdempotentShutdown(t *testing.T) {
	prevRT := http.DefaultTransport
	t.Cleanup(func() {
		http.DefaultTransport = prevRT
		resetProbeTransportCache()
		_ = ShutdownO11y(context.Background())
	})
	resetProbeTransportCache()

	dir, _, _, _ := pqtest.Bundle(t, "o11y.hanzo.svc", []string{"o11y.hanzo.svc", "datastore.zt"})
	t.Setenv("O11Y_DATASTORE_TLS_DIR", dir)
	t.Setenv("O11Y_DATASTORE_DSN", "")
	t.Setenv("O11Y_TELEMETRYSTORE_DATASTORE_DSN", "")
	t.Setenv("O11Y_UPSTREAM", "")
	t.Setenv("O11Y_PROBES", "true")
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())

	http.DefaultTransport = &wrappedDefaultRT{base: prevRT}

	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Use(cloud.Bridge())
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("o11y.Use under wrapped http.DefaultTransport failed: %v", err)
	}

	// Simulate an active plane sink with open buffers and ensure ShutdownO11y
	// can be called repeatedly without panicking (e.g., after a failed mount).
	rb := newRowBuffer("test-logs", func(context.Context, [][]any) error { return nil }, time.Hour, 10, luxlog.NewNoOpLogger())
	mb := newMetricBuffer(func(context.Context, []*zapmetricreceiver.MetricBatch) error { return nil }, time.Hour, 10, nil)
	prevSink := embeddedPlaneSink
	embeddedPlaneSink = &planeSink{logs: rb}
	t.Cleanup(func() { embeddedPlaneSink = prevSink })

	if err := ShutdownO11y(context.Background()); err != nil {
		t.Fatalf("first ShutdownO11y: %v", err)
	}
	if err := ShutdownO11y(context.Background()); err != nil {
		t.Fatalf("second ShutdownO11y: %v", err)
	}
	rb.Close()
	mb.Close()
	mb.Close()
}
