// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package team

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"hanzo.ai/cloud/harness/planetest"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/secret"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

type flakyKMS struct {
	fail   atomic.Bool
	calls  atomic.Int32
	values map[string][]byte
}

func (f *flakyKMS) GetSecret(_ context.Context, ref string) ([]byte, error) {
	f.calls.Add(1)
	if f.fail.Load() {
		return nil, errors.New("kms temporarily unavailable")
	}
	v, ok := f.values[ref]
	if !ok {
		return nil, secret.ErrNone
	}
	return v, nil
}

func (f *flakyKMS) PutSecret(_ context.Context, _ string, _ []byte) error { return nil }
func (f *flakyKMS) DeleteSecret(_ context.Context, _ string) error        { return nil }
func (f *flakyKMS) Sign(_ context.Context, _ string, _ []byte) ([]byte, error) {
	return nil, nil
}

// TestTeamLazyKMSResolutionAndRetryOnTransientError verifies that team.Use
// never dials KMS during boot, fails closed (503) while KMS is transiently
// unavailable without latching a sticky degraded=true, self-heals on retry once
// KMS answers, and caches the resolved signing secret thereafter.
func TestTeamLazyKMSResolutionAndRetryOnTransientError(t *testing.T) {
	planetest.ServeIdentity(t)

	const ref = "team/server-secret"
	kms := &flakyKMS{
		values: map[string][]byte{ref: []byte(testSecret)},
	}
	kms.fail.Store(true)
	t.Setenv("SERVER_SECRET_REF", ref)
	t.Setenv("TEAM_IAM_CLIENT_SECRET_REF", "")
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())

	app := zip.New(zip.Config{Logger: luxlog.New("test"), ReadBufferSize: 16 << 10})
	compose(app)
	if err := useWith(app, cloud.Deps{KMS: kms}, newMemVFS()); err != nil {
		t.Fatalf("useWith: %v", err)
	}
	t.Cleanup(func() { _ = Shutdown() })

	// 1. Boot must not dial KMS eagerly.
	if got := kms.calls.Load(); got != 0 {
		t.Fatalf("KMS GetSecret called %d times during team.Use boot, want 0", got)
	}

	headers := map[string]string{"X-Org-Id": "acme", "X-User-Id": "u_acme"}

	// 2. While KMS is down, requests fail closed with 503 (never sticky).
	code, body := call(t, app, http.MethodGet, "/v1/team/account/providers", headers, nil)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("GET /v1/team/account/providers while KMS down = %d (%s), want 503", code, body)
	}
	if got := kms.calls.Load(); got != 1 {
		t.Fatalf("KMS calls after first failed request = %d, want 1", got)
	}

	// 3. Once KMS recovers, the next request retries, succeeds (200), and caches.
	kms.fail.Store(false)
	code, body = call(t, app, http.MethodGet, "/v1/team/account/providers", headers, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/team/account/providers after KMS recovery = %d (%s), want 200", code, body)
	}
	if got := kms.calls.Load(); got != 2 {
		t.Fatalf("KMS calls after recovery request = %d, want 2", got)
	}

	// 4. Subsequent request serves from cache with zero additional KMS calls.
	code, body = call(t, app, http.MethodGet, "/v1/team/account/providers", headers, nil)
	if code != http.StatusOK {
		t.Fatalf("cached GET /v1/team/account/providers = %d (%s), want 200", code, body)
	}
	if got := kms.calls.Load(); got != 2 {
		t.Fatalf("KMS calls after cached request = %d, want 2 (secret must be cached)", got)
	}
}

func TestTeamHierarchyBuildsLazilyOnFirstQuery(t *testing.T) {
	h := newLazyHierarchy(modelJSON)
	if h.kind != nil {
		t.Fatal("newLazyHierarchy parsed modelJSON eagerly; want nil maps until first query")
	}
	eager := buildHierarchy(modelJSON)
	if got, want := h.isDerived(clChatMessage, clDoc), eager.isDerived(clChatMessage, clDoc); got != want {
		t.Fatalf("lazy isDerived(clChatMessage, clDoc) = %v, want %v", got, want)
	}
	if h.kind == nil {
		t.Fatal("hierarchy maps still nil after first query")
	}
}
