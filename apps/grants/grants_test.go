// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package grants

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk"
	_ "hanzo.ai/cloud/sdk/kit/master"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

type testHarness struct {
	app   *zip.App
	svc   *service
	mu    sync.Mutex
	clock time.Time
}

type emptyReq struct{}
type okResp struct {
	OK        bool   `json:"ok"`
	GrantID   string `json:"grant_id,omitempty"`
	Remaining int64  `json:"remaining,omitempty"`
}

func newHarness(t *testing.T) *testHarness {
	t.Helper()
	st, err := openStore(t.TempDir())
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	h := &testHarness{
		clock: time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC),
	}
	h.svc = &service{
		store: st,
		log:   luxlog.New("test"),
		now: func() time.Time {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.clock
		},
	}
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Use(cloud.Bridge())
	routes(app, h.svc)

	// Mount representative protected routes behind EnforceMiddleware to verify
	// real end-to-end enforcement for research writes and gpu-jobs submissions.
	enforced := EnforceMiddleware(st, func(c *zip.Ctx) int64 {
		if c.Method() == http.MethodPost {
			return 10
		}
		return 1
	}, h.svc.now)

	researchGrp := app.Group("/v1/research", enforced)
	researchGrp.Post("/runs", func(ctx context.Context, _ *emptyReq) (*okResp, error) {
		g, ok := FromContext(ctx)
		if !ok {
			return nil, zip.Errorf(http.StatusUnauthorized, "missing grant")
		}
		return &okResp{OK: true, GrantID: g.ID, Remaining: g.BudgetRemaining}, nil
	}, zip.WithStatus(http.StatusCreated))
	researchGrp.Get("/runs", func(ctx context.Context, _ *emptyReq) (*okResp, error) {
		g, _ := FromContext(ctx)
		return &okResp{OK: true, GrantID: g.ID}, nil
	})
	researchGrp.Post("/grants", func(ctx context.Context, _ *emptyReq) (*okResp, error) {
		return &okResp{OK: true}, nil
	})

	wfGrp := app.Group("/v1/workflow/namespaces", enforced)
	wfGrp.Post("/gpu-jobs/workflows", func(ctx context.Context, _ *emptyReq) (*okResp, error) {
		g, _ := FromContext(ctx)
		return &okResp{OK: true, GrantID: g.ID, Remaining: g.BudgetRemaining}, nil
	}, zip.WithStatus(http.StatusCreated))
	wfGrp.Post("/default/workflows", func(ctx context.Context, _ *emptyReq) (*okResp, error) {
		return &okResp{OK: true}, nil
	})

	h.app = app
	return h
}

func (h *testHarness) advance(d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.clock = h.clock.Add(d)
}

func (h *testHarness) do(t *testing.T, method, path string, headers map[string]string, body any) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		r = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := h.app.Test(req)
	if err != nil {
		t.Fatalf("app.Test %s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, raw
}

func orgAdminHeaders(org, user string) map[string]string {
	return map[string]string{
		"X-Org-Id":          org,
		"X-User-Id":         user,
		"X-User-IsOrgAdmin": "true",
	}
}

func memberHeaders(org, user string) map[string]string {
	return map[string]string{
		"X-Org-Id":  org,
		"X-User-Id": user,
	}
}

func TestOrgAdminAuthAndCrossOrgIsolation(t *testing.T) {
	h := newHarness(t)
	mintBody := map[string]any{
		"scopes":      []string{ScopeResearchWrite, ScopeWorkflowGPUJobsSub},
		"budget_cap":  100,
		"ttl_seconds": 3600,
		"label":       "open-intelligence-audit",
	}

	// Unauthenticated -> 401.
	if code, _ := h.do(t, http.MethodPost, "/v1/grants", nil, mintBody); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated mint status = %d, want 401", code)
	}

	// Non-admin org member -> 403.
	if code, _ := h.do(t, http.MethodPost, "/v1/grants", memberHeaders("acme", "alice"), mintBody); code != http.StatusForbidden {
		t.Fatalf("non-admin mint status = %d, want 403", code)
	}

	// App/machine credential -> 403 even with org header.
	appHdrs := orgAdminHeaders("acme", "app:acme/bot")
	appHdrs["X-User-IsApp"] = "true"
	if code, _ := h.do(t, http.MethodPost, "/v1/grants", appHdrs, mintBody); code != http.StatusForbidden {
		t.Fatalf("app token mint status = %d, want 403", code)
	}

	// Org admin -> 201 with one-time hsg_ token.
	code, raw := h.do(t, http.MethodPost, "/v1/grants", orgAdminHeaders("acme", "admin-alice"), mintBody)
	if code != http.StatusCreated {
		t.Fatalf("org admin mint status = %d, body=%s", code, raw)
	}
	var minted mintResponse
	if err := json.Unmarshal(raw, &minted); err != nil {
		t.Fatalf("unmarshal minted: %v", err)
	}
	if !strings.HasPrefix(minted.Grant.ID, "grt_") || !strings.HasPrefix(minted.Token, "hsg_") {
		t.Fatalf("unexpected id/token: id=%q token=%q", minted.Grant.ID, minted.Token)
	}
	if minted.Grant.Status != StatusActive || minted.Grant.BudgetRemaining != 100 {
		t.Fatalf("unexpected grant state: %+v", minted.Grant)
	}

	// Cross-org isolation: org beta admin cannot list, get, or revoke acme's grant.
	code, raw = h.do(t, http.MethodGet, "/v1/grants", orgAdminHeaders("beta", "admin-bob"), nil)
	if code != http.StatusOK {
		t.Fatalf("beta list status = %d", code)
	}
	if strings.Contains(string(raw), minted.Grant.ID) {
		t.Fatalf("cross-org leak in beta list: %s", raw)
	}
	if code, _ := h.do(t, http.MethodGet, "/v1/grants/"+minted.Grant.ID, orgAdminHeaders("beta", "admin-bob"), nil); code != http.StatusNotFound {
		t.Fatalf("beta get acme grant status = %d, want 404", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/v1/grants/"+minted.Grant.ID+"/revoke", orgAdminHeaders("beta", "admin-bob"), nil); code != http.StatusNotFound {
		t.Fatalf("beta revoke acme grant status = %d, want 404", code)
	}

	// Listing in acme returns grant metadata but never exposes the raw token secret.
	code, raw = h.do(t, http.MethodGet, "/v1/grants?scope=research:write&status=active", orgAdminHeaders("acme", "admin-alice"), nil)
	if code != http.StatusOK {
		t.Fatalf("acme list status = %d, body=%s", code, raw)
	}
	if !strings.Contains(string(raw), minted.Grant.ID) {
		t.Fatalf("acme list missing grant %s: %s", minted.Grant.ID, raw)
	}
	if strings.Contains(string(raw), minted.Token) {
		t.Fatalf("raw token leaked in GET /v1/grants response")
	}
}

func TestMintValidation(t *testing.T) {
	h := newHarness(t)
	hdrs := orgAdminHeaders("acme", "admin-alice")

	cases := []struct {
		name string
		body map[string]any
	}{
		{"empty scopes", map[string]any{"scopes": []string{}, "budget_cap": 10, "ttl_seconds": 60}},
		{"unknown scope", map[string]any{"scopes": []string{"iam:admin"}, "budget_cap": 10, "ttl_seconds": 60}},
		{"zero budget", map[string]any{"scopes": []string{ScopeResearchWrite}, "budget_cap": 0, "ttl_seconds": 60}},
		{"negative budget", map[string]any{"scopes": []string{ScopeResearchWrite}, "budget_cap": -5, "ttl_seconds": 60}},
		{"missing expiry", map[string]any{"scopes": []string{ScopeResearchWrite}, "budget_cap": 10}},
		{"past expires_at", map[string]any{"scopes": []string{ScopeResearchWrite}, "budget_cap": 10, "expires_at": "2026-12-23T11:59:59Z"}},
		{"ttl too large", map[string]any{"scopes": []string{ScopeResearchWrite}, "budget_cap": 10, "ttl_seconds": maxTTLSeconds + 1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, raw := h.do(t, http.MethodPost, "/v1/grants", hdrs, tc.body)
			if code != http.StatusBadRequest {
				t.Fatalf("%s: status = %d, want 400; body=%s", tc.name, code, raw)
			}
		})
	}
}

func TestScopeEnforcement(t *testing.T) {
	h := newHarness(t)
	hdrs := orgAdminHeaders("acme", "admin-alice")

	// Mint a grant with research:read ONLY.
	code, raw := h.do(t, http.MethodPost, "/v1/grants", hdrs, map[string]any{
		"scopes":      []string{ScopeResearchRead},
		"budget_cap":  100,
		"ttl_seconds": 3600,
	})
	if code != http.StatusCreated {
		t.Fatalf("mint research:read status=%d body=%s", code, raw)
	}
	var readGrant mintResponse
	_ = json.Unmarshal(raw, &readGrant)

	// GET /v1/research/runs allowed; POST /v1/research/runs denied (403).
	authHdr := map[string]string{"Authorization": "Bearer " + readGrant.Token}
	if code, _ := h.do(t, http.MethodGet, "/v1/research/runs", authHdr, nil); code != http.StatusOK {
		t.Fatalf("research:read GET status=%d, want 200", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/v1/research/runs", authHdr, nil); code != http.StatusForbidden {
		t.Fatalf("research:read POST status=%d, want 403", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/v1/workflow/namespaces/gpu-jobs/workflows", authHdr, nil); code != http.StatusForbidden {
		t.Fatalf("research:read gpu-jobs POST status=%d, want 403", code)
	}

	// Mint a grant with research:write + workflow:gpu-jobs:submit.
	code, raw = h.do(t, http.MethodPost, "/v1/grants", hdrs, map[string]any{
		"scopes":      []string{ScopeResearchWrite, ScopeWorkflowGPUJobsSub},
		"budget_cap":  100,
		"ttl_seconds": 3600,
	})
	if code != http.StatusCreated {
		t.Fatalf("mint write+gpu status=%d body=%s", code, raw)
	}
	var rwGrant mintResponse
	_ = json.Unmarshal(raw, &rwGrant)
	rwHdr := map[string]string{"Authorization": "Bearer " + rwGrant.Token}

	// Allowed: POST /v1/research/runs and POST /v1/workflow/namespaces/gpu-jobs/workflows.
	if code, raw := h.do(t, http.MethodPost, "/v1/research/runs", rwHdr, nil); code != http.StatusCreated {
		t.Fatalf("research:write POST status=%d, want 201; body=%s", code, raw)
	}
	if code, raw := h.do(t, http.MethodPost, "/v1/workflow/namespaces/gpu-jobs/workflows", rwHdr, nil); code != http.StatusCreated {
		t.Fatalf("workflow:gpu-jobs:submit POST status=%d, want 201; body=%s", code, raw)
	}

	// Denied: /v1/research/grants (visibility/consent), other workflow namespace, and path traversal.
	if code, _ := h.do(t, http.MethodPost, "/v1/research/grants", rwHdr, nil); code != http.StatusForbidden {
		t.Fatalf("POST /v1/research/grants status=%d, want 403", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/v1/workflow/namespaces/default/workflows", rwHdr, nil); code != http.StatusForbidden {
		t.Fatalf("POST /v1/workflow/namespaces/default/workflows status=%d, want 403", code)
	}
	if ScopeAllows(rwGrant.Grant.Scopes, http.MethodPost, "/v1/research/../iam/users") {
		t.Fatalf("path traversal should be denied")
	}
	if ScopeAllows(rwGrant.Grant.Scopes, http.MethodPost, "/v1/research/actions/act_1/authorize") {
		t.Fatalf("research action authorize should be denied")
	}
}

func TestBudgetExhaustionAndConcurrency(t *testing.T) {
	h := newHarness(t)
	hdrs := orgAdminHeaders("acme", "admin-alice")

	// Mint grant with budget_cap=25. Each POST costs 10 in test middleware.
	code, raw := h.do(t, http.MethodPost, "/v1/grants", hdrs, map[string]any{
		"scopes":      []string{ScopeResearchWrite},
		"budget_cap":  25,
		"ttl_seconds": 3600,
	})
	if code != http.StatusCreated {
		t.Fatalf("mint status=%d body=%s", code, raw)
	}
	var minted mintResponse
	_ = json.Unmarshal(raw, &minted)
	tokHdr := map[string]string{"Authorization": "Bearer " + minted.Token}

	// 1st POST: 10/25 used -> 201.
	if code, _ := h.do(t, http.MethodPost, "/v1/research/runs", tokHdr, nil); code != http.StatusCreated {
		t.Fatalf("1st POST status=%d, want 201", code)
	}
	// 2nd POST: 20/25 used -> 201.
	if code, _ := h.do(t, http.MethodPost, "/v1/research/runs", tokHdr, nil); code != http.StatusCreated {
		t.Fatalf("2nd POST status=%d, want 201", code)
	}
	// 3rd POST needs 10, only 5 left -> 402 Payment Required, budget stays at 20.
	if code, _ := h.do(t, http.MethodPost, "/v1/research/runs", tokHdr, nil); code != http.StatusPaymentRequired {
		t.Fatalf("3rd POST status=%d, want 402", code)
	}

	// Authorize exact remaining cost of 5 -> 200 and status becomes exhausted.
	code, raw = h.do(t, http.MethodPost, "/v1/grants/authorize", tokHdr, map[string]any{
		"method": http.MethodPost,
		"path":   "/v1/research/runs",
		"cost":   5,
	})
	if code != http.StatusOK {
		t.Fatalf("exact final debit status=%d body=%s", code, raw)
	}
	code, raw = h.do(t, http.MethodGet, "/v1/grants/"+minted.Grant.ID, hdrs, nil)
	if code != http.StatusOK {
		t.Fatalf("get grant status=%d", code)
	}
	var got Grant
	_ = json.Unmarshal(raw, &got)
	if got.BudgetUsed != 25 || got.BudgetRemaining != 0 || got.Status != StatusExhausted {
		t.Fatalf("unexpected exhausted grant: %+v", got)
	}

	// Usage audit trail should contain 3 entries totaling 25.
	code, raw = h.do(t, http.MethodGet, "/v1/grants/"+minted.Grant.ID+"/usage", hdrs, nil)
	if code != http.StatusOK {
		t.Fatalf("list usage status=%d body=%s", code, raw)
	}
	var usageResp struct {
		Data  []UsageRecord `json:"data"`
		Count int           `json:"count"`
	}
	_ = json.Unmarshal(raw, &usageResp)
	if usageResp.Count != 3 {
		t.Fatalf("usage count=%d, want 3", usageResp.Count)
	}

	// Concurrency check: 20 goroutines race for a budget of 50 (cost=10 each).
	// Exactly 5 must succeed and 15 must be denied with 402 — zero overspend.
	code, raw = h.do(t, http.MethodPost, "/v1/grants", hdrs, map[string]any{
		"scopes":      []string{ScopeWorkflowGPUJobsSub},
		"budget_cap":  50,
		"ttl_seconds": 3600,
	})
	if code != http.StatusCreated {
		t.Fatalf("mint concurrent grant status=%d", code)
	}
	var conc mintResponse
	_ = json.Unmarshal(raw, &conc)
	concHdr := map[string]string{"Authorization": "Bearer " + conc.Token}

	var okCount, deniedCount atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, _ := h.do(t, http.MethodPost, "/v1/workflow/namespaces/gpu-jobs/workflows", concHdr, nil)
			switch c {
			case http.StatusCreated:
				okCount.Add(1)
			case http.StatusPaymentRequired:
				deniedCount.Add(1)
			}
		}()
	}
	wg.Wait()
	if okCount.Load() != 5 || deniedCount.Load() != 15 {
		t.Fatalf("concurrent metering: ok=%d denied=%d, want ok=5 denied=15", okCount.Load(), deniedCount.Load())
	}
}

func TestExpiryAndRevocation(t *testing.T) {
	h := newHarness(t)
	hdrs := orgAdminHeaders("acme", "admin-alice")

	// Mint grant A (for expiry test) with 60s TTL.
	code, raw := h.do(t, http.MethodPost, "/v1/grants", hdrs, map[string]any{
		"scopes":      []string{ScopeResearchWrite},
		"budget_cap":  100,
		"ttl_seconds": 60,
	})
	if code != http.StatusCreated {
		t.Fatalf("mint A status=%d", code)
	}
	var grantA mintResponse
	_ = json.Unmarshal(raw, &grantA)

	// Mint grant B (for revocation test) with 1h TTL.
	code, raw = h.do(t, http.MethodPost, "/v1/grants", hdrs, map[string]any{
		"scopes":      []string{ScopeWorkflowGPUJobsSub},
		"budget_cap":  100,
		"ttl_seconds": 3600,
	})
	if code != http.StatusCreated {
		t.Fatalf("mint B status=%d", code)
	}
	var grantB mintResponse
	_ = json.Unmarshal(raw, &grantB)

	// Revoke grant B and verify immediate denial (403) + idempotent second revoke.
	code, raw = h.do(t, http.MethodPost, "/v1/grants/"+grantB.Grant.ID+"/revoke", hdrs, nil)
	if code != http.StatusOK {
		t.Fatalf("revoke B status=%d body=%s", code, raw)
	}
	var revoked Grant
	_ = json.Unmarshal(raw, &revoked)
	if revoked.Status != StatusRevoked || revoked.RevokedAt == "" {
		t.Fatalf("expected revoked status, got %+v", revoked)
	}
	if code, _ := h.do(t, http.MethodDelete, "/v1/grants/"+grantB.Grant.ID, hdrs, nil); code != http.StatusOK {
		t.Fatalf("idempotent DELETE revoke status=%d, want 200", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/v1/workflow/namespaces/gpu-jobs/workflows",
		map[string]string{"Authorization": "Bearer " + grantB.Token}, nil); code != http.StatusForbidden {
		t.Fatalf("revoked grant B use status=%d, want 403", code)
	}

	// Advance clock by 60s -> grant A is now expired and denied with 401.
	h.advance(60 * time.Second)
	if code, _ := h.do(t, http.MethodPost, "/v1/research/runs",
		map[string]string{"Authorization": "Bearer " + grantA.Token}, nil); code != http.StatusUnauthorized {
		t.Fatalf("expired grant A use status=%d, want 401", code)
	}

	// GET /v1/grants?status=expired returns grant A; ?status=revoked returns grant B.
	code, raw = h.do(t, http.MethodGet, "/v1/grants?status=expired", hdrs, nil)
	if code != http.StatusOK || !strings.Contains(string(raw), grantA.Grant.ID) || strings.Contains(string(raw), grantB.Grant.ID) {
		t.Fatalf("expired filter mismatch: code=%d body=%s", code, raw)
	}
	code, raw = h.do(t, http.MethodGet, "/v1/grants?status=revoked", hdrs, nil)
	if code != http.StatusOK || !strings.Contains(string(raw), grantB.Grant.ID) || strings.Contains(string(raw), grantA.Grant.ID) {
		t.Fatalf("revoked filter mismatch: code=%d body=%s", code, raw)
	}
}
