package iam

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/readiness"
	"hanzo.ai/iam/pkg/model"
	"hanzo.ai/orm"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

func TestIAMHealthFailsClosedWithoutStore(t *testing.T) {
	notADir := filepath.Join(t.TempDir(), "occupied")
	if err := os.WriteFile(notADir, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	app := zip.New(zip.Config{Logger: luxlog.New("test"), DisableStartupMessage: true})
	t.Setenv("CLOUD_DATA_DIR", notADir)
	t.Cleanup(func() { _ = Shutdown() })
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("Use: %v", err)
	}

	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/v1/iam/health", nil), zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("GET /v1/iam/health: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("GET /v1/iam/health = %d, want 503", resp.StatusCode)
	}
	var body iamHealthOut
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Ready || body.Code != "iam_no_store" || body.Error == "" {
		t.Fatalf("unexpected degraded health payload: %+v", body)
	}
	if d := readiness.Degradations()["iam"]; d == "" {
		t.Fatal("readiness.Degradations()[\"iam\"] must be populated when IAM boots without a store")
	}
}

func TestOpenSharedRetriesTransientSQLFailure(t *testing.T) {
	dir := t.TempDir()
	shared := copyTestStore(t)

	wasOpen := openSQL
	wasDelays := openSQLRetryDelays
	openSQLRetryDelays = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond, time.Millisecond}
	t.Cleanup(func() {
		openSQL = wasOpen
		openSQLRetryDelays = wasDelays
	})

	attempts := 0
	openSQL = func(string, string) (orm.DB, error) {
		attempts++
		if attempts < 4 {
			return nil, errors.New("dial tcp sql.hanzo.svc.cluster.local:9651: connection refused")
		}
		return noClose{shared}, nil
	}

	db, err := openShared(context.Background(), "sql", dir)
	if err != nil {
		t.Fatalf("openShared failed despite succeeding on attempt 4: %v", err)
	}
	if db == nil || attempts != 4 {
		t.Fatalf("got db=%v attempts=%d, want non-nil db after 4 attempts", db != nil, attempts)
	}
}

func TestOpenSharedExhaustedRetriesFailHonest(t *testing.T) {
	dir := t.TempDir()
	wasOpen := openSQL
	wasDelays := openSQLRetryDelays
	openSQLRetryDelays = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() {
		openSQL = wasOpen
		openSQLRetryDelays = wasDelays
	})

	attempts := 0
	openSQL = func(string, string) (orm.DB, error) {
		attempts++
		return nil, errors.New("connection refused")
	}

	_, err := openShared(context.Background(), "sql", dir)
	if err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("want honest connection refused error, got %v", err)
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3 (1 initial + 2 retries)", attempts)
	}
}

type flakyProbeDB struct {
	orm.DB
	broken atomic.Bool
}

func (f *flakyProbeDB) Get(ctx context.Context, key orm.Key, dst any) error {
	if f.broken.Load() {
		return errors.New("dial postgres://iam:secretpass@sql:5432/iam: connection refused")
	}
	return f.DB.Get(ctx, key, dst)
}

func TestIAMVitalProbeRegistersAndDetectsStoreFailure(t *testing.T) {
	t.Cleanup(func() {
		_ = Shutdown()
		readiness.UnregisterVitalProbe("iam")
	})

	app := zip.New(zip.Config{Logger: luxlog.New("test"), DisableStartupMessage: true})
	t.Setenv("CLOUD_DATA_DIR", dataDirWithStore(t))
	t.Setenv("IAM_ISSUER", "https://hanzo.ai")
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("Use: %v", err)
	}

	// Live probe registered by Use() passes against the mounted store.
	if unhealthy := readiness.CheckVitalProbes(context.Background()); len(unhealthy) != 0 {
		t.Fatalf("CheckVitalProbes after healthy Use = %v, want empty", unhealthy)
	}
	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/v1/iam/health", nil), zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("GET /v1/iam/health: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/iam/health = %d, want 200", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// Replace the probe with a short-TTL probe backed by a flaky DB wrapper to
	// simulate mid-flight DB loss and recovery without waiting 2s.
	flaky := &flakyProbeDB{DB: DB()}
	readiness.RegisterVitalProbe("iam", 15*time.Millisecond, func(ctx context.Context) error {
		return probeIAMStore(ctx, flaky)
	})

	if unhealthy := readiness.CheckVitalProbes(context.Background()); len(unhealthy) != 0 {
		t.Fatalf("healthy flaky DB probe = %v, want empty", unhealthy)
	}

	flaky.broken.Store(true)
	time.Sleep(25 * time.Millisecond)

	unhealthy := readiness.CheckVitalProbes(context.Background())
	if len(unhealthy) != 1 || !strings.Contains(unhealthy["iam"], "connection refused") {
		t.Fatalf("broken flaky DB probe = %v, want iam connection refused", unhealthy)
	}
	if strings.Contains(unhealthy["iam"], "secretpass") {
		t.Fatalf("IAM probe leaked DB password: %q", unhealthy["iam"])
	}

	// /v1/iam/health also reflects the live store failure (503 iam_store_unhealthy).
	resp, err = app.Test(httptest.NewRequest(http.MethodGet, "/v1/iam/health", nil), zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("GET /v1/iam/health broken: %v", err)
	}
	var out iamHealthOut
	_ = json.NewDecoder(resp.Body).Decode(&out)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || out.Ready || out.Code != "iam_store_unhealthy" {
		t.Fatalf("broken /v1/iam/health = %d %+v, want 503 iam_store_unhealthy", resp.StatusCode, out)
	}

	// Recovery automatically restores both CheckVitalProbes and /v1/iam/health.
	flaky.broken.Store(false)
	time.Sleep(25 * time.Millisecond)

	if unhealthy := readiness.CheckVitalProbes(context.Background()); len(unhealthy) != 0 {
		t.Fatalf("recovered flaky DB probe = %v, want empty", unhealthy)
	}
	resp, err = app.Test(httptest.NewRequest(http.MethodGet, "/v1/iam/health", nil), zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("GET /v1/iam/health recovered: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("recovered /v1/iam/health = %d, want 200", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// Shutdown unregisters the vital probe cleanly.
	if err := Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if reason := readiness.CheckVitalProbe(context.Background(), "iam"); reason != "" {
		t.Fatalf("probe still active after Shutdown: %q", reason)
	}
}

type countingQueryDB struct {
	orm.DB
	queries atomic.Int64
}

func (c *countingQueryDB) Query(kind string) orm.Query {
	c.queries.Add(1)
	return c.DB.Query(kind)
}

func TestVerifySigningFastCollapsesSQLQueries(t *testing.T) {
	dir := storeWithSigningCert(t, "cert-fast-verify")
	mountSigningKey(t, "cert-fast-verify")

	db, conn, err := openFile(dir)
	if err != nil {
		t.Fatalf("openFile: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	// Add 15 reserved-owner applications referencing the signing cert; uncached
	// RequireSigning executes 35+ queries, while verifySigningFast must execute
	// exactly 2 queries (1 certs + 1 admin applications).
	ctx := context.Background()
	for i := range 15 {
		a := orm.New[model.Application](db)
		a.Owner = "admin"
		a.Name = fmt.Sprintf("fast-app-%d", i)
		a.ClientId = fmt.Sprintf("fast-client-%d", i)
		a.Cert = "cert-fast-verify"
		a.SetId("admin/" + a.Name)
		if err := a.CreateCtx(ctx); err != nil {
			t.Fatalf("create app %d: %v", i, err)
		}
	}

	counted := &countingQueryDB{DB: db}
	if err := verifySigningFast(ctx, counted); err != nil {
		t.Fatalf("verifySigningFast: %v", err)
	}
	if got := counted.queries.Load(); got != 2 {
		t.Fatalf("verifySigningFast executed %d queries, want exactly 2", got)
	}
}

func TestIAMSelfHealsAfterTransientSigningTimeout(t *testing.T) {
	origVerify := signingVerify
	origInitial := recoveryInitial
	origMax := recoveryMax
	recoveryInitial = 15 * time.Millisecond
	recoveryMax = 30 * time.Millisecond
	t.Cleanup(func() {
		_ = Shutdown()
		signingVerify = origVerify
		recoveryInitial = origInitial
		recoveryMax = origMax
		readiness.UnregisterVitalProbe("iam")
	})

	var failBoot atomic.Bool
	failBoot.Store(true)
	signingVerify = func(ctx context.Context, db orm.DB) error {
		if failBoot.Load() {
			return fmt.Errorf("signing key: %w", context.DeadlineExceeded)
		}
		return verifySigningFast(ctx, db)
	}

	dir := storeWithSigningCert(t, "cert-self-heal")
	mountSigningKey(t, "cert-self-heal")
	t.Setenv("CLOUD_DATA_DIR", dir)
	t.Setenv("initDataFile", filepath.Join(dir, "absent.json"))
	t.Setenv("IAM_ISSUER", "https://hanzo.ai")

	app := zip.New(zip.Config{Logger: luxlog.New("test"), DisableStartupMessage: true})
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("Use: %v", err)
	}

	// Initially fails closed (503) on both JWKS and health.
	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/v1/iam/.well-known/jwks", nil), zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("initial jwks: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("initial /v1/iam/.well-known/jwks = %d, want 503", resp.StatusCode)
	}
	if DB() != nil {
		t.Fatal("DB() must be nil while IAM is degraded")
	}
	if readiness.CheckVitalProbes(context.Background())["iam"] == "" {
		t.Fatal("host readiness must reject a replica waiting for signing keys")
	}

	// Clear the transient timeout; background recovery must self-heal the pod
	// without a restart.
	failBoot.Store(false)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if DB() != nil && readiness.CheckVitalProbe(context.Background(), "iam") == "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if DB() == nil {
		t.Fatal("IAM did not self-heal after transient signing timeout cleared")
	}
	if reason := readiness.CheckVitalProbe(context.Background(), "iam"); reason != "" {
		t.Fatalf("activation left host readiness degraded: %s", reason)
	}

	resp, err = app.Test(httptest.NewRequest(http.MethodGet, "/v1/iam/.well-known/jwks", nil), zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("recovered jwks: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("recovered /v1/iam/.well-known/jwks = %d, want 200", resp.StatusCode)
	}

	resp, err = app.Test(httptest.NewRequest(http.MethodGet, "/v1/iam/health", nil), zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("recovered health: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("recovered /v1/iam/health = %d, want 200", resp.StatusCode)
	}
	if d := readiness.Degradations()["iam"]; d != "" {
		t.Fatalf("readiness.Degradations()[\"iam\"] = %q after self-heal, want empty", d)
	}
}
