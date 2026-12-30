package o11y

import (
	"context"
	"errors"
	"hanzo.ai/cloud/internal/pqtest"
	"net"
	"strings"
	"testing"
	"time"

	datastore "github.com/hanzo-ds/go"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/readiness"
	cloudzt "hanzo.ai/cloud/sdk/zt"
	"hanzo.ai/o11y/pkg/telemetrystore"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

type stubMetricsConn struct {
	pingErr error
	datastore.Conn
}

func (c stubMetricsConn) Ping(context.Context) error { return c.pingErr }
func (stubMetricsConn) Close() error                 { return nil }

type stubMetricsTelemetryStore struct {
	telemetrystore.TelemetryStore
	conn datastore.Conn
}

func (s *stubMetricsTelemetryStore) Datastore() datastore.Conn { return s.conn }

func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen 127.0.0.1:0: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func clearMetricsEnv(t *testing.T) {
	t.Helper()
	t.Setenv("O11Y_METRICS_ZAP_LISTEN", "")
	t.Setenv("O11Y_METRICS_ZAP_REQUIRED", "")
	t.Setenv(cloudzt.RequirePQEnv, "")
	t.Setenv("HANZO_ZAP_TLS_CERT", "")
	t.Setenv("HANZO_ZAP_TLS_KEY", "")
	t.Setenv("HANZO_ZAP_TLS_CA", "")
	// Never let the receiver discover the runner's mounted certificate bundle.
	dir, _, _, _ := pqtest.Bundle(t, "localhost", []string{"localhost"})
	t.Setenv("HANZO_PQ_TLS_DIR", dir)
}

func TestStartNativeMetricsIngestSyncBindAndVitalProbe(t *testing.T) {
	clearMetricsEnv(t)
	stopNativeMetricsIngest()
	t.Cleanup(stopNativeMetricsIngest)

	addr := freeLoopbackAddr(t)
	t.Setenv("O11Y_METRICS_ZAP_LISTEN", addr)

	store := &stubMetricsTelemetryStore{conn: stubMetricsConn{}}
	if err := startNativeMetricsIngest(store, luxlog.New("test")); err != nil {
		t.Fatalf("startNativeMetricsIngest(%q): %v", addr, err)
	}

	// Deterministic synchronous bind: the port is already occupied before return.
	if ln, err := net.Listen("tcp", addr); err == nil {
		_ = ln.Close()
		t.Fatalf("port %s was still unbound after startNativeMetricsIngest returned", addr)
	}

	if reason := readiness.CheckVitalProbe(context.Background(), nativeMetricsProbeName); reason != "" {
		t.Fatalf("vital probe reason = %q, want healthy", reason)
	}
	if unhealthy := readiness.CheckVitalProbes(context.Background()); len(unhealthy) != 0 {
		t.Fatalf("CheckVitalProbes = %v, want empty", unhealthy)
	}

	stopNativeMetricsIngest()
	if unhealthy := readiness.CheckVitalProbes(context.Background()); unhealthy[nativeMetricsProbeName] != "" {
		t.Fatalf("probe still registered after stop: %v", unhealthy)
	}
}

func TestStartNativeMetricsIngestFailureSurfacesOnVitalProbeAndFailsClosed(t *testing.T) {
	clearMetricsEnv(t)
	stopNativeMetricsIngest()
	t.Cleanup(stopNativeMetricsIngest)

	// 1. Busy port must fail synchronously, close buffer, degrade readiness, and fail vital probe.
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("occupy port: %v", err)
	}
	t.Cleanup(func() { _ = occupied.Close() })

	t.Setenv("O11Y_METRICS_ZAP_LISTEN", occupied.Addr().String())
	store := &stubMetricsTelemetryStore{conn: stubMetricsConn{}}
	err = startNativeMetricsIngest(store, luxlog.New("test"))
	if err == nil {
		t.Fatal("startNativeMetricsIngest on busy port succeeded, want bind error")
	}
	if reason := readiness.CheckVitalProbe(context.Background(), nativeMetricsProbeName); !strings.Contains(reason, "bind") {
		t.Fatalf("vital probe reason = %q, want bind failure", reason)
	}
	if deg := readiness.Degradations()[nativeMetricsProbeName]; !strings.Contains(deg, "bind") {
		t.Fatalf("readiness.Degradations[%q] = %q, want bind failure", nativeMetricsProbeName, deg)
	}

	// 2. O11Y_METRICS_ZAP_REQUIRED=true rejects empty O11Y_METRICS_ZAP_LISTEN synchronously.
	stopNativeMetricsIngest()
	t.Setenv("O11Y_METRICS_ZAP_LISTEN", "")
	t.Setenv("O11Y_METRICS_ZAP_REQUIRED", "true")
	if err := startNativeMetricsIngest(store, luxlog.New("test")); err == nil || !strings.Contains(err.Error(), "O11Y_METRICS_ZAP_LISTEN") {
		t.Fatalf("required empty listen err = %v, want missing O11Y_METRICS_ZAP_LISTEN", err)
	}
	if reason := readiness.CheckVitalProbe(context.Background(), nativeMetricsProbeName); reason == "" {
		t.Fatal("required missing listen left vital probe healthy")
	}

	// 3. RequirePQ with configured TCP listen fails closed synchronously without PQ mTLS certs.
	stopNativeMetricsIngest()
	t.Setenv("O11Y_METRICS_ZAP_REQUIRED", "")
	t.Setenv(cloudzt.RequirePQEnv, "true")
	t.Setenv("HANZO_PQ_TLS_DIR", t.TempDir())
	t.Setenv("O11Y_METRICS_ZAP_LISTEN", freeLoopbackAddr(t))
	if !nativeMetricsIngestRequired(occupied.Addr().String()) {
		t.Fatal("nativeMetricsIngestRequired under RequirePQ = false, want true")
	}
	if err := startNativeMetricsIngest(store, luxlog.New("test")); err == nil || !strings.Contains(err.Error(), "pq-mtls") {
		t.Fatalf("RequirePQ without certs err = %v, want pq-mtls config failure", err)
	}
}

func TestO11yUseFailsClosedWhenRequiredMetricsIngestCannotBind(t *testing.T) {
	clearMetricsEnv(t)
	stopNativeMetricsIngest()
	t.Cleanup(func() { _ = ShutdownO11y(context.Background()) })

	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Setenv("O11Y_UPSTREAM", "http://127.0.0.1:1")
	t.Setenv("O11Y_DATASTORE_DSN", "")
	t.Setenv("O11Y_PROBES", "false")
	t.Setenv("O11Y_METRICS_ZAP_LISTEN", "")
	t.Setenv("O11Y_METRICS_ZAP_REQUIRED", "true")

	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Use(cloud.Bridge())
	err := Use(app, cloud.Deps{})
	if err == nil || !strings.Contains(err.Error(), "O11Y_METRICS_ZAP_LISTEN") {
		t.Fatalf("Use with O11Y_METRICS_ZAP_REQUIRED=true err = %v, want fail-closed error", err)
	}
}

func TestNativeMetricsRequiresResponsiveWriter(t *testing.T) {
	clearMetricsEnv(t)
	stopNativeMetricsIngest()
	t.Cleanup(stopNativeMetricsIngest)
	t.Setenv("O11Y_METRICS_ZAP_LISTEN", freeLoopbackAddr(t))
	t.Setenv("O11Y_DATASTORE_DSN", "tcp://127.0.0.1:9440")
	log := luxlog.New("test")
	if err := startNativeMetricsIngest(nil, log); err != nil {
		t.Fatal(err)
	}
	if reason := readiness.CheckVitalProbe(t.Context(), nativeMetricsProbeName); !strings.Contains(reason, "writer not ready") {
		t.Fatalf("listener without writer returned %q", reason)
	}
	failure := errors.New("remote error: tls: handshake failure")
	markNativeMetricsStoreUnavailable(failure)
	if err := checkNativeMetricsIngest(t.Context()); !errors.Is(err, failure) {
		t.Fatalf("init failure = %v", err)
	}
	store := &stubMetricsTelemetryStore{conn: stubMetricsConn{pingErr: failure}}
	if err := startNativeMetricsIngest(store, log); err != nil {
		t.Fatal(err)
	}
	if err := checkNativeMetricsIngest(t.Context()); !errors.Is(err, failure) {
		t.Fatalf("failed datastore ping = %v", err)
	}
	store.conn = stubMetricsConn{}
	if err := startNativeMetricsIngest(store, log); err != nil {
		t.Fatal(err)
	}
	if err := checkNativeMetricsIngest(t.Context()); err != nil {
		t.Fatal(err)
	}
}

type waitingMetricsConn struct {
	datastore.Conn
	started chan struct{}
	release chan struct{}
}

func (c *waitingMetricsConn) Ping(ctx context.Context) error {
	close(c.started)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.release:
		return nil
	}
}

func TestNativeMetricsRejectsStalePing(t *testing.T) {
	clearMetricsEnv(t)
	stopNativeMetricsIngest()
	t.Cleanup(stopNativeMetricsIngest)
	t.Setenv("O11Y_METRICS_ZAP_LISTEN", freeLoopbackAddr(t))
	log := luxlog.New("test")
	waiting := &waitingMetricsConn{started: make(chan struct{}), release: make(chan struct{})}
	if err := startNativeMetricsIngest(&stubMetricsTelemetryStore{conn: waiting}, log); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- checkNativeMetricsIngest(ctx) }()
	select {
	case <-waiting.started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := startNativeMetricsIngest(&stubMetricsTelemetryStore{conn: stubMetricsConn{}}, log); err != nil {
		t.Fatal(err)
	}
	close(waiting.release)
	if err := <-result; err == nil || !strings.Contains(err.Error(), "writer changed") {
		t.Fatalf("stale result returned %v", err)
	}
	if err := checkNativeMetricsIngest(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestNativeMetricsRecoversFromBootUnavailableOnceDatastoreReachable(t *testing.T) {
	clearMetricsEnv(t)
	stopNativeMetricsIngest()
	origDial := openMetricsFallbackSink
	origCooldown := metricsDialCooldown
	t.Cleanup(func() {
		openMetricsFallbackSink = origDial
		metricsDialCooldown = origCooldown
		stopNativeMetricsIngest()
	})
	metricsDialCooldown = time.Millisecond

	t.Setenv("O11Y_METRICS_ZAP_LISTEN", freeLoopbackAddr(t))
	t.Setenv("O11Y_DATASTORE_DSN", "tcp://127.0.0.1:9440")

	var reachable bool
	openMetricsFallbackSink = func(context.Context, string) (*datastoreSink, error) {
		if !reachable {
			return nil, errors.New("connection refused")
		}
		return &datastoreSink{conn: stubMetricsConn{}}, nil
	}

	log := luxlog.New("test")
	if err := startNativeMetricsIngest(nil, log); err != nil {
		t.Fatalf("startNativeMetricsIngest: %v", err)
	}
	// Simulate boot-time o11y runtime failure ("timed out waiting for lock") while
	// datastore was still unreachable.
	bootErr := errors.New("timed out waiting for lock")
	markNativeMetricsStoreUnavailable(bootErr)
	if err := checkNativeMetricsIngest(t.Context()); !errors.Is(err, bootErr) {
		t.Fatalf("checkNativeMetricsIngest while datastore down = %v, want %v", err, bootErr)
	}

	// Once datastore comes up, /readyz vital probe self-heals without a pod restart.
	reachable = true
	time.Sleep(5 * time.Millisecond)
	if err := checkNativeMetricsIngest(t.Context()); err != nil {
		t.Fatalf("checkNativeMetricsIngest after datastore recovery = %v, want nil", err)
	}
	if deg := readiness.Degradations()[nativeMetricsProbeName]; deg != "" {
		t.Fatalf("degradation not cleared after recovery: %q", deg)
	}
}
