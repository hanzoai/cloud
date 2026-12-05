package iam

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	luxlog "github.com/luxfi/log"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/readiness"
	"hanzo.ai/orm"
	"zap-proto.io/zip"
)

func TestIAMHealthFailsClosedWithoutStore(t *testing.T) {
	notADir := filepath.Join(t.TempDir(), "occupied")
	if err := os.WriteFile(notADir, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	app := zip.New(zip.Config{Logger: luxlog.New("test"), DisableStartupMessage: true})
	t.Setenv("CLOUD_DATA_DIR", notADir)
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
