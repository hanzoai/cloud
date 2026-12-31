// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package iam

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

func mountGroupsTestApp(t *testing.T, dir string) *zip.App {
	t.Helper()
	app := zip.New(zip.Config{Logger: luxlog.New("test"), DisableStartupMessage: true})
	app.Use(cloud.Bridge())
	mountGroups(app, dir)
	return app
}

type groupCaller struct {
	sub        string
	org        string
	isSuper    bool
	isOrgAdmin bool
}

func doGroupReq(t *testing.T, app *zip.App, method, path string, who groupCaller, body any) (int, map[string]any) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rd = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rd)
	req.Header.Set("Content-Type", "application/json")
	if who.sub != "" {
		req.Header.Set("X-User-Id", who.sub)
	}
	if who.org != "" {
		req.Header.Set("X-Org-Id", who.org)
	}
	if who.isSuper {
		req.Header.Set("X-User-IsAdmin", "true")
	}
	if who.isOrgAdmin {
		req.Header.Set("X-User-IsOrgAdmin", "true")
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 15 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out
}

func TestIAMGroupsNestedTreeLifecycleAndColdRestart(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(closeAllGroupStores)
	app := mountGroupsTestApp(t, dir)

	super := groupCaller{sub: "admin/z", org: "admin", isSuper: true, isOrgAdmin: true}
	alice := groupCaller{sub: "hanzo/alice", org: "hanzo-inc", isOrgAdmin: true}
	stranger := groupCaller{sub: "other/bob", org: "other-org", isOrgAdmin: true}

	// 1. Unauthenticated callers fail closed with 401.
	if code, _ := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", groupCaller{}, map[string]any{"slug": "hanzo"}); code != http.StatusUnauthorized {
		t.Fatalf("unauth POST /v1/iam/groups = %d, want 401", code)
	}
	if code, _ := doGroupReq(t, app, http.MethodGet, "/v1/iam/groups", groupCaller{}, nil); code != http.StatusUnauthorized {
		t.Fatalf("unauth GET /v1/iam/groups = %d, want 401", code)
	}

	// 2. Create root umbrella group "hanzo" (kind defaults to "group", allowsRepos=false).
	code, resp := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", super, map[string]any{
		"slug":              "hanzo",
		"displayName":       "Hanzo Umbrella",
		"billingAccountId":  "acct_hanzo_root",
		"paymentMethodRef":  "pm_card_hanzo",
		"sharedCreditCents": 100000,
	})
	if code != http.StatusCreated {
		t.Fatalf("create hanzo = %d %v, want 201", code, resp)
	}
	if resp["kind"] != GroupKindGroup || resp["allowsRepos"] != false {
		t.Fatalf("hanzo kind/allowsRepos = %v/%v, want group/false", resp["kind"], resp["allowsRepos"])
	}
	if resp["effectiveBillingOrg"] != "hanzo" || resp["effectiveBillingAccountId"] != "acct_hanzo_root" {
		t.Fatalf("hanzo effective billing = %v/%v", resp["effectiveBillingOrg"], resp["effectiveBillingAccountId"])
	}

	// Duplicate slug rejected 409.
	if code, _ := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", super, map[string]any{"slug": "hanzo"}); code != http.StatusConflict {
		t.Fatalf("duplicate create hanzo = %d, want 409", code)
	}

	// 3. Create nested department group "hanzo-research" under "hanzo".
	// Non-owner cannot create child under hanzo -> 403.
	if code, _ := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", alice, map[string]any{
		"slug":      "hanzo-research",
		"parentOrg": "hanzo",
	}); code != http.StatusForbidden {
		t.Fatalf("non-owner nested group create = %d, want 403", code)
	}
	code, resp = doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", super, map[string]any{
		"slug":            "hanzo-research",
		"parentOrg":       "hanzo",
		"displayName":     "Hanzo Research",
		"monthlyCapCents": 50000,
	})
	if code != http.StatusCreated {
		t.Fatalf("create hanzo-research = %d %v, want 201", code, resp)
	}
	if resp["parentOrg"] != "hanzo" || resp["allowsRepos"] != false || resp["depth"] != float64(1) {
		t.Fatalf("hanzo-research metadata = %v", resp)
	}
	// Effective billing inherits UP parent_org to "hanzo".
	if resp["effectiveBillingOrg"] != "hanzo" || resp["effectiveBillingAccountId"] != "acct_hanzo_root" {
		t.Fatalf("hanzo-research inherited billing = %v/%v, want hanzo/acct_hanzo_root", resp["effectiveBillingOrg"], resp["effectiveBillingAccountId"])
	}

	// 4. Attach canonical org "zenlm" under "hanzo-research", agent sub-org "zen-agents-eval" under "zenlm", and sibling "hanzo-inc" under "hanzo".
	if code, r := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups/hanzo-research/orgs", super, map[string]any{
		"org":             "zenlm",
		"role":            "canonical",
		"monthlyCapCents": 30000,
	}); code != http.StatusOK {
		t.Fatalf("attach zenlm = %d %v, want 200", code, r)
	}
	if code, r := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups/zenlm/orgs", super, map[string]any{
		"org":             "zen-agents-eval",
		"kind":            "org",
		"monthlyCapCents": 10000,
	}); code != http.StatusOK {
		t.Fatalf("attach zen-agents-eval = %d %v, want 200", code, r)
	}
	if code, r := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups/hanzo/orgs", super, map[string]any{
		"org":             "hanzo-inc",
		"role":            "canonical",
		"monthlyCapCents": 40000,
	}); code != http.StatusOK {
		t.Fatalf("attach hanzo-inc = %d %v, want 200", code, r)
	}

	// 5. Inspect GET /v1/iam/groups/hanzo: full 4-level descendant tree!
	code, hanzoDetail := doGroupReq(t, app, http.MethodGet, "/v1/iam/groups/hanzo", super, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/iam/groups/hanzo = %d %v, want 200", code, hanzoDetail)
	}
	descs, _ := hanzoDetail["descendants"].([]any)
	if len(descs) != 4 {
		t.Fatalf("hanzo descendants count = %d (%v), want 4 (hanzo-inc, hanzo-research, zenlm, zen-agents-eval)", len(descs), descs)
	}
	descBySlug := map[string]map[string]any{}
	for _, raw := range descs {
		m := raw.(map[string]any)
		descBySlug[m["slug"].(string)] = m
	}
	if descBySlug["hanzo-research"]["depth"] != float64(1) || descBySlug["hanzo-research"]["allowsRepos"] != false {
		t.Fatalf("hanzo-research descendant = %v", descBySlug["hanzo-research"])
	}
	if descBySlug["hanzo-inc"]["depth"] != float64(1) || descBySlug["hanzo-inc"]["allowsRepos"] != true {
		t.Fatalf("hanzo-inc descendant = %v", descBySlug["hanzo-inc"])
	}
	if descBySlug["zenlm"]["parentOrg"] != "hanzo-research" || descBySlug["zenlm"]["depth"] != float64(2) || descBySlug["zenlm"]["allowsRepos"] != true {
		t.Fatalf("zenlm descendant = %v", descBySlug["zenlm"])
	}
	if descBySlug["zen-agents-eval"]["parentOrg"] != "zenlm" || descBySlug["zen-agents-eval"]["depth"] != float64(3) || descBySlug["zen-agents-eval"]["allowsRepos"] != true {
		t.Fatalf("zen-agents-eval descendant = %v", descBySlug["zen-agents-eval"])
	}

	// Deep leaf inherits effective billing all the way up to root "hanzo".
	code, evalDetail := doGroupReq(t, app, http.MethodGet, "/v1/iam/groups/zen-agents-eval", super, nil)
	if code != http.StatusOK || evalDetail["effectiveBillingOrg"] != "hanzo" || evalDetail["effectiveBillingAccountId"] != "acct_hanzo_root" {
		t.Fatalf("zen-agents-eval effective billing = %d %v", code, evalDetail)
	}

	// 6. Override billing policy on department "hanzo-research" and verify descendants inherit the local override.
	code, _ = doGroupReq(t, app, http.MethodPut, "/v1/iam/groups/hanzo-research/billing-policy", stranger, map[string]any{
		"billingAccountId": "acct_hijack",
	})
	if code != http.StatusForbidden {
		t.Fatalf("stranger PUT billing-policy = %d, want 403", code)
	}
	code, resp = doGroupReq(t, app, http.MethodPut, "/v1/iam/groups/hanzo-research/billing-policy", super, map[string]any{
		"billingAccountId": "acct_research_grant",
		"orgCaps":          map[string]int64{"zen-agents-eval": 15000},
	})
	if code != http.StatusOK {
		t.Fatalf("super PUT billing-policy = %d %v, want 200", code, resp)
	}
	code, evalDetail = doGroupReq(t, app, http.MethodGet, "/v1/iam/groups/zen-agents-eval", super, nil)
	if code != http.StatusOK || evalDetail["effectiveBillingOrg"] != "hanzo-research" || evalDetail["effectiveBillingAccountId"] != "acct_research_grant" || evalDetail["monthlyCapCents"] != float64(15000) {
		t.Fatalf("zen-agents-eval after dept override = %d %v", code, evalDetail)
	}

	// 7. Non-member / non-admin read refused 403; missing group returns 404.
	if code, _ := doGroupReq(t, app, http.MethodGet, "/v1/iam/groups/hanzo", stranger, nil); code != http.StatusForbidden {
		t.Fatalf("stranger GET /v1/iam/groups/hanzo = %d, want 403", code)
	}
	if code, _ := doGroupReq(t, app, http.MethodGet, "/v1/iam/groups/does-not-exist", super, nil); code != http.StatusNotFound {
		t.Fatalf("missing GET = %d, want 404", code)
	}

	// 8. Cold SQLite restart: close handles and mount fresh app on same dir.
	closeAllGroupStores()
	app2 := mountGroupsTestApp(t, dir)
	code, reloaded := doGroupReq(t, app2, http.MethodGet, "/v1/iam/groups/hanzo", super, nil)
	if code != http.StatusOK {
		t.Fatalf("cold restart GET /v1/iam/groups/hanzo = %d %v, want 200", code, reloaded)
	}
	if descs2, _ := reloaded["descendants"].([]any); len(descs2) != 4 {
		t.Fatalf("cold restart descendants = %d, want 4", len(descs2))
	}
	code, listResp := doGroupReq(t, app2, http.MethodGet, "/v1/iam/groups", super, nil)
	if code != http.StatusOK || listResp["count"] != float64(5) {
		t.Fatalf("cold restart super GET /v1/iam/groups = %d %v, want count=5", code, listResp)
	}
}

func TestIAMGroupsInvariantsCyclesDepthHijackAndDetach(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(closeAllGroupStores)
	app := mountGroupsTestApp(t, dir)

	super := groupCaller{sub: "admin/z", org: "admin", isSuper: true, isOrgAdmin: true}
	alice := groupCaller{sub: "acme/alice", org: "acme-org", isOrgAdmin: true}
	aliceMember := groupCaller{sub: "acme/member", org: "acme-org", isOrgAdmin: false}
	mallory := groupCaller{sub: "evil/mallory", org: "evil-org", isOrgAdmin: true}

	// 1. Dual-authority hijack protection:
	// Mallory creates her own group "evil-group", then tries to attach "acme-org" -> 403!
	if code, _ := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", mallory, map[string]any{"slug": "evil-group"}); code != http.StatusCreated {
		t.Fatalf("mallory create evil-group = %d, want 201", code)
	}
	if code, _ := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups/evil-group/orgs", mallory, map[string]any{"org": "acme-org"}); code != http.StatusForbidden {
		t.Fatalf("cross-tenant hijack attach = %d, want 403", code)
	}

	// Non-admin member of acme-org creates "member-group" and tries to attach "acme-org" -> 403!
	if code, _ := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", aliceMember, map[string]any{"slug": "member-group"}); code != http.StatusCreated {
		t.Fatalf("member create member-group = %d, want 201", code)
	}
	if code, _ := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups/member-group/orgs", aliceMember, map[string]any{"org": "acme-org"}); code != http.StatusForbidden {
		t.Fatalf("non-admin member attach = %d, want 403", code)
	}

	// Alice (group_owner of "acme-group" AND org admin of "acme-org") succeeds!
	if code, _ := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", alice, map[string]any{"slug": "acme-group"}); code != http.StatusCreated {
		t.Fatalf("alice create acme-group = %d, want 201", code)
	}
	if code, r := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups/acme-group/orgs", alice, map[string]any{"org": "acme-org"}); code != http.StatusOK {
		t.Fatalf("dual-authority attach acme-org = %d %v, want 200", code, r)
	}

	// 2. One-group-per-org uniqueness (409) and detach + re-attach.
	if code, _ := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", super, map[string]any{"slug": "lux"}); code != http.StatusCreated {
		t.Fatalf("create lux = %d, want 201", code)
	}
	if code, _ := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups/lux/orgs", super, map[string]any{"org": "acme-org"}); code != http.StatusConflict {
		t.Fatalf("attach already-bound org to second group = %d, want 409", code)
	}

	// Stranger cannot detach -> 403.
	if code, _ := doGroupReq(t, app, http.MethodDelete, "/v1/iam/groups/acme-group/orgs/acme-org", mallory, nil); code != http.StatusForbidden {
		t.Fatalf("mallory detach = %d, want 403", code)
	}
	// Alice detaches acme-org, then super can attach it to lux.
	if code, _ := doGroupReq(t, app, http.MethodDelete, "/v1/iam/groups/acme-group/orgs/acme-org", alice, nil); code != http.StatusOK {
		t.Fatalf("alice detach = %d, want 200", code)
	}
	if code, _ := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups/lux/orgs", super, map[string]any{"org": "acme-org"}); code != http.StatusOK {
		t.Fatalf("re-attach after detach = %d, want 200", code)
	}

	// 3. Bare-group-as-repo-org & self-parent rejection (409).
	if code, _ := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups/lux/orgs", super, map[string]any{"org": "lux"}); code != http.StatusConflict {
		t.Fatalf("self-parent attach = %d, want 409", code)
	}
	if code, _ := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups/lux/orgs", super, map[string]any{"org": "acme-group"}); code != http.StatusConflict {
		t.Fatalf("attach bare group as repo org = %d, want 409", code)
	}

	// 4. Cycle rejection: A -> B -> C -> A rejected 409.
	if code, _ := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", super, map[string]any{"slug": "cyc-a"}); code != http.StatusCreated {
		t.Fatalf("create cyc-a = %d", code)
	}
	if code, _ := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", super, map[string]any{"slug": "cyc-b", "parentOrg": "cyc-a"}); code != http.StatusCreated {
		t.Fatalf("create cyc-b = %d", code)
	}
	if code, _ := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", super, map[string]any{"slug": "cyc-c", "parentOrg": "cyc-b"}); code != http.StatusCreated {
		t.Fatalf("create cyc-c = %d", code)
	}
	if code, r := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups/cyc-c/orgs", super, map[string]any{"org": "cyc-a", "kind": "group"}); code != http.StatusConflict {
		t.Fatalf("cycle A->B->C->A = %d %v, want 409", code, r)
	}

	// 5. Max depth (MaxGroupDepth = 8) enforcement: depth 0..8 allowed, depth 9 rejected 400.
	prev := "depth-0"
	if code, _ := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", super, map[string]any{"slug": prev}); code != http.StatusCreated {
		t.Fatalf("create depth-0 = %d", code)
	}
	for d := 1; d <= MaxGroupDepth; d++ {
		slug := fmt.Sprintf("depth-%d", d)
		if code, r := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", super, map[string]any{
			"slug":      slug,
			"parentOrg": prev,
		}); code != http.StatusCreated {
			t.Fatalf("create %s (depth %d) = %d %v, want 201", slug, d, code, r)
		}
		prev = slug
	}
	// Adding depth 9 via POST /groups -> 400.
	if code, r := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", super, map[string]any{
		"slug":      "depth-9",
		"parentOrg": prev,
	}); code != http.StatusBadRequest {
		t.Fatalf("create depth-9 = %d %v, want 400", code, r)
	}
	// Attaching an existing subtree that pushes total depth > 8 -> 400.
	if code, _ := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", super, map[string]any{"slug": "sub-root"}); code != http.StatusCreated {
		t.Fatalf("create sub-root = %d", code)
	}
	if code, _ := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", super, map[string]any{"slug": "sub-leaf", "parentOrg": "sub-root"}); code != http.StatusCreated {
		t.Fatalf("create sub-leaf = %d", code)
	}
	// Attaching sub-root (height 1) under depth-7 makes sub-leaf depth 9 > 8 -> 400!
	if code, r := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups/depth-7/orgs", super, map[string]any{
		"org":  "sub-root",
		"kind": "group",
	}); code != http.StatusBadRequest {
		t.Fatalf("attach subtree pushing depth to 9 = %d %v, want 400", code, r)
	}
}
