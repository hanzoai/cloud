// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package iam

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hanzo.ai/authz"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	iamschema "hanzo.ai/iam/pkg/schema"
	"hanzo.ai/orm"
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
	isApp      bool
	actedBy    string
	headers    map[string]string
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
	if who.isApp {
		req.Header.Set("X-User-IsApp", "true")
	}
	if who.actedBy != "" {
		req.Header.Set(zip.HeaderActedBy, who.actedBy)
	}
	for k, v := range who.headers {
		req.Header.Set(k, v)
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 15 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	if out == nil {
		out = map[string]any{}
	}
	out["_raw"] = string(raw)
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

	// Non-admin member of acme-org cannot squat a root group -> 403!
	if code, _ := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", aliceMember, map[string]any{"slug": "member-group"}); code != http.StatusForbidden {
		t.Fatalf("non-admin member create root group = %d, want 403", code)
	}

	// Alice (group_owner of "acme-group" AND org admin of "acme-org") succeeds!
	if code, _ := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", alice, map[string]any{"slug": "acme-group"}); code != http.StatusCreated {
		t.Fatalf("alice create acme-group = %d, want 201", code)
	}
	// Non-admin member still cannot attach acme-org -> 403!
	if code, _ := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups/acme-group/orgs", aliceMember, map[string]any{"org": "acme-org"}); code != http.StatusForbidden {
		t.Fatalf("non-admin member attach = %d, want 403", code)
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

func TestIAMGroupsRed4AdversarialRegressions(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(closeAllGroupStores)

	// Mount a real IAM store so live org existence checks are exercised.
	db := rolesStore(t)
	victimOrg := orm.New[iamschema.Organization](db)
	victimOrg.Owner, victimOrg.Name = authz.AdminOrg, "victim-iam"
	victimOrg.SetId(authz.AdminOrg + "/victim-iam")
	if err := victimOrg.CreateCtx(context.Background()); err != nil {
		t.Fatalf("seed victim-iam org: %v", err)
	}

	app := mountGroupsTestApp(t, dir)

	super := groupCaller{sub: "admin/z", org: authz.AdminOrg, isSuper: true, isOrgAdmin: true}
	unassumedSuper := groupCaller{sub: "admin/z", org: "acme-org", isSuper: true, isOrgAdmin: false}
	impersonatedSuper := groupCaller{sub: "admin/z", org: authz.AdminOrg, isSuper: true, isOrgAdmin: true, actedBy: "admin/op"}
	mallory := groupCaller{sub: "evil/mallory", org: "evil-org", isOrgAdmin: true}
	alice := groupCaller{sub: "acme/alice", org: "acme-org", isOrgAdmin: true}
	aliceMember := groupCaller{sub: "acme/member", org: "acme-org", isOrgAdmin: false}
	hanzoAdmin := groupCaller{sub: "hanzo/bob", org: "hanzo", isOrgAdmin: true}
	hanzoMember := groupCaller{sub: "hanzo/carol", org: "hanzo", isOrgAdmin: false}
	appCaller := groupCaller{sub: "app:acme/bot", org: "acme-org", isOrgAdmin: true, isApp: true}

	// --- Finding #2: Reserved/held/signup org protection, admin reparenting, live IAM org squatting ---
	if code, _ := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", super, map[string]any{"slug": "hanzo"}); code != http.StatusCreated {
		t.Fatalf("super create hanzo = %d, want 201", code)
	}
	// Reserved admin org MUST NEVER be reparented even by SuperAdmin -> 409.
	if code, r := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", super, map[string]any{
		"slug":      authz.AdminOrg,
		"parentOrg": "hanzo",
	}); code != http.StatusConflict {
		t.Fatalf("super reparent admin via POST /groups = %d %v, want 409", code, r)
	}
	if code, r := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups/hanzo/orgs", super, map[string]any{
		"org":  authz.AdminOrg,
		"kind": "org",
	}); code != http.StatusConflict {
		t.Fatalf("super attach admin via POST /groups/:g/orgs = %d %v, want 409", code, r)
	}
	// Non-SuperAdmin cannot create reserved/held/signup slugs -> 403.
	for _, reserved := range []string{authz.AdminOrg, "lux", "hanzo"} {
		if code, r := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", mallory, map[string]any{"slug": reserved}); code != http.StatusForbidden {
			t.Fatalf("mallory create reserved %q = %d %v, want 403", reserved, code, r)
		}
	}
	// Mallory cannot squat existing live IAM org "victim-iam" as group OR org -> 403.
	if code, r := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", mallory, map[string]any{"slug": "victim-iam", "kind": "group"}); code != http.StatusForbidden {
		t.Fatalf("mallory squat live IAM org as group = %d %v, want 403", code, r)
	}
	if code, r := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", mallory, map[string]any{"slug": "victim-iam", "kind": "org"}); code != http.StatusForbidden {
		t.Fatalf("mallory squat live IAM org as org = %d %v, want 403", code, r)
	}
	// Mallory creates evil-group, then tries attaching victim-iam or reserved "lux" with kind="group" -> 403!
	if code, r := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", mallory, map[string]any{"slug": "evil-group"}); code != http.StatusCreated {
		t.Fatalf("mallory create evil-group = %d %v, want 201", code, r)
	}
	if code, r := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups/evil-group/orgs", mallory, map[string]any{"org": "victim-iam", "kind": "group"}); code != http.StatusForbidden {
		t.Fatalf("mallory attach live IAM org as kind=group = %d %v, want 403", code, r)
	}
	if code, r := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups/evil-group/orgs", mallory, map[string]any{"org": "lux", "kind": "group"}); code != http.StatusForbidden {
		t.Fatalf("mallory attach held slug lux as kind=group = %d %v, want 403", code, r)
	}
	// Existing kind="group" owned by alice cannot be stolen by mallory -> 403.
	if code, r := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", alice, map[string]any{"slug": "alice-grp"}); code != http.StatusCreated {
		t.Fatalf("alice create alice-grp = %d %v, want 201", code, r)
	}
	if code, r := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups/evil-group/orgs", mallory, map[string]any{"org": "alice-grp", "kind": "group"}); code != http.StatusForbidden {
		t.Fatalf("mallory hijack alice-grp = %d %v, want 403", code, r)
	}

	// --- Finding #3: Info disclosure in canReadGroupTx & listGroups ---
	if code, r := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", super, map[string]any{"slug": "acme-org", "kind": "org"}); code != http.StatusCreated {
		t.Fatalf("super create acme-org = %d %v, want 201", code, r)
	}
	// Plain member of acme-org cannot read acme-org (403) and does not see it in GET /groups.
	if code, _ := doGroupReq(t, app, http.MethodGet, "/v1/iam/groups/acme-org", aliceMember, nil); code != http.StatusForbidden {
		t.Fatalf("plain member GET /groups/acme-org = %d, want 403", code)
	}
	if code, list := doGroupReq(t, app, http.MethodGet, "/v1/iam/groups", aliceMember, nil); code != http.StatusOK || list["count"] != float64(0) {
		t.Fatalf("plain member GET /groups = %d %v, want count=0", code, list)
	}
	// Signup org ("hanzo") member and admin cannot read "hanzo" (403) and do not see it in GET /groups.
	for name, caller := range map[string]groupCaller{"hanzo-member": hanzoMember, "hanzo-admin": hanzoAdmin} {
		if code, _ := doGroupReq(t, app, http.MethodGet, "/v1/iam/groups/hanzo", caller, nil); code != http.StatusForbidden {
			t.Fatalf("%s GET /groups/hanzo = %d, want 403", name, code)
		}
		if code, list := doGroupReq(t, app, http.MethodGet, "/v1/iam/groups", caller, nil); code != http.StatusOK || list["count"] != float64(0) {
			t.Fatalf("%s GET /groups = %d %v, want count=0", name, code, list)
		}
	}
	// Verified non-signup org admin CAN read their own non-group org node.
	if code, _ := doGroupReq(t, app, http.MethodGet, "/v1/iam/groups/acme-org", alice, nil); code != http.StatusOK {
		t.Fatalf("alice org-admin GET /groups/acme-org = %d, want 200", code)
	}

	// --- Finding #4: HIP-0527 §2, OAuth app tokens, signup org elevation, missing request ctx, unstable subject ---
	if code, _ := doGroupReq(t, app, http.MethodGet, "/v1/iam/groups", appCaller, nil); code != http.StatusForbidden {
		t.Fatalf("app token GET /groups = %d, want 403", code)
	}
	if code, _ := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", appCaller, map[string]any{"slug": "app-grp"}); code != http.StatusForbidden {
		t.Fatalf("app token POST /groups = %d, want 403", code)
	}
	if code, _ := doGroupReq(t, app, http.MethodGet, "/v1/iam/groups", unassumedSuper, nil); code != http.StatusForbidden {
		t.Fatalf("un-assumed superadmin GET /groups = %d, want 403", code)
	}
	if code, _ := doGroupReq(t, app, http.MethodGet, "/v1/iam/groups", impersonatedSuper, nil); code != http.StatusForbidden {
		t.Fatalf("impersonated superadmin GET /groups = %d, want 403", code)
	}
	if code, _ := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", hanzoAdmin, map[string]any{"slug": "hanzo-squat"}); code != http.StatusForbidden {
		t.Fatalf("signup org admin create root group = %d, want 403", code)
	}
	// Direct call without HTTP request context (unsafe cloud.Who fallback) must fail closed 401.
	noReqCtx := zip.WithCaller(context.Background(), zip.Caller{User: "admin/z", Org: authz.AdminOrg, Admin: true, OrgAdmin: true})
	if _, err := resolveIAMActor(noReqCtx); err == nil {
		t.Fatal("resolveIAMActor without cloud.Request succeeded, want 401")
	}
	// Unstable minted subject must fail closed 401.
	unstableApp := zip.New(zip.Config{Logger: luxlog.New("test"), DisableStartupMessage: true})
	unstableApp.Use(zip.Handler(func(c *zip.Ctx) error {
		principal.Mint(c, principal.Principal{Org: "acme-org", User: "display-name-only", Stable: false, Kind: principal.Person})
		return c.Continue()
	}))
	unstableApp.Use(cloud.Bridge())
	mountGroups(unstableApp, dir)
	if code, _ := doGroupReq(t, unstableApp, http.MethodGet, "/v1/iam/groups", alice, nil); code != http.StatusUnauthorized {
		t.Fatalf("unstable subject GET /groups = %d, want 401", code)
	}

	// --- Finding #5: Ambient-cookie CSRF rejection on ALL 4 mutating handlers ---
	csrfHeaders := map[string]string{
		"Cookie":         "hanzo_session=ambient-secret",
		"Sec-Fetch-Site": "cross-site",
	}
	csrfSuper := super
	csrfSuper.headers = csrfHeaders
	for _, tc := range []struct {
		name, method, path string
		body               any
	}{
		{"createGroup", http.MethodPost, "/v1/iam/groups", map[string]any{"slug": "csrf-grp"}},
		{"attachGroupOrg", http.MethodPost, "/v1/iam/groups/hanzo/orgs", map[string]any{"org": "csrf-child"}},
		{"detachGroupOrg", http.MethodDelete, "/v1/iam/groups/hanzo/orgs/csrf-child", nil},
		{"updateBillingPolicy", http.MethodPut, "/v1/iam/groups/hanzo/billing-policy", map[string]any{"billingAccountId": "acct_csrf"}},
	} {
		code, out := doGroupReq(t, app, tc.method, tc.path, csrfSuper, tc.body)
		if code != http.StatusForbidden || !strings.Contains(fmt.Sprint(out["_raw"]), cloud.Unasked) {
			t.Fatalf("CSRF %s = %d %v, want 403 containing %q", tc.name, code, out["_raw"], cloud.Unasked)
		}
	}

	// --- Finding #6: Restrict ssoPolicyJson modification & bound string lengths ---
	if code, _ := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", super, map[string]any{"slug": "policy-grp"}); code != http.StatusCreated {
		t.Fatalf("create policy-grp = %d, want 201", code)
	}
	// Seed a billing_admin and a security_admin on policy-grp via app's live store handle.
	groupStoresMu.Lock()
	liveStore := groupStores[0]
	groupStoresMu.Unlock()
	sqlDB, err := liveStore.open()
	if err != nil {
		t.Fatalf("open group store: %v", err)
	}
	if _, err := sqlDB.Exec(`INSERT INTO org_group_admins (group_slug, subject, role) VALUES ('policy-grp', 'acme/billadmin', ?), ('policy-grp', 'acme/secadmin', ?)`,
		GroupRoleBillingAdmin, GroupRoleSecurityAdmin); err != nil {
		t.Fatalf("seed roles: %v", err)
	}
	billAdmin := groupCaller{sub: "acme/billadmin", org: "acme-org", isOrgAdmin: false}
	secAdmin := groupCaller{sub: "acme/secadmin", org: "acme-org", isOrgAdmin: false}

	if code, r := doGroupReq(t, app, http.MethodPut, "/v1/iam/groups/policy-grp/billing-policy", billAdmin, map[string]any{
		"billingAccountId": "acct_ok",
	}); code != http.StatusOK {
		t.Fatalf("billing_admin update billingAccountId = %d %v, want 200", code, r)
	}
	if code, r := doGroupReq(t, app, http.MethodPut, "/v1/iam/groups/policy-grp/billing-policy", billAdmin, map[string]any{
		"ssoPolicyJson": `{"requireSso":true}`,
	}); code != http.StatusForbidden {
		t.Fatalf("billing_admin update ssoPolicyJson = %d %v, want 403", code, r)
	}
	if code, r := doGroupReq(t, app, http.MethodPut, "/v1/iam/groups/policy-grp/billing-policy", secAdmin, map[string]any{
		"ssoPolicyJson": `{"requireSso":true}`,
	}); code != http.StatusOK {
		t.Fatalf("security_admin update ssoPolicyJson = %d %v, want 200", code, r)
	}
	if code, r := doGroupReq(t, app, http.MethodPut, "/v1/iam/groups/policy-grp/billing-policy", secAdmin, map[string]any{
		"billingAccountId": "acct_nope",
	}); code != http.StatusForbidden {
		t.Fatalf("security_admin update billingAccountId = %d %v, want 403", code, r)
	}
	// String length bounds.
	if code, _ := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", super, map[string]any{
		"slug":        "len-test",
		"displayName": strings.Repeat("a", maxGroupDisplayNameLen+1),
	}); code != http.StatusBadRequest {
		t.Fatalf("overlong displayName = %d, want 400", code)
	}
	if code, _ := doGroupReq(t, app, http.MethodPut, "/v1/iam/groups/policy-grp/billing-policy", super, map[string]any{
		"billingAccountId": strings.Repeat("b", maxGroupBillingAccountIDLen+1),
	}); code != http.StatusBadRequest {
		t.Fatalf("overlong billingAccountId = %d, want 400", code)
	}
	if code, _ := doGroupReq(t, app, http.MethodPut, "/v1/iam/groups/policy-grp/billing-policy", super, map[string]any{
		"paymentMethodRef": strings.Repeat("p", maxGroupPaymentMethodRefLen+1),
	}); code != http.StatusBadRequest {
		t.Fatalf("overlong paymentMethodRef = %d, want 400", code)
	}
	if code, _ := doGroupReq(t, app, http.MethodPut, "/v1/iam/groups/policy-grp/billing-policy", super, map[string]any{
		"ssoPolicyJson": `{"x":"` + strings.Repeat("s", maxGroupSSOPolicyJSONLen) + `"}`,
	}); code != http.StatusBadRequest {
		t.Fatalf("overlong ssoPolicyJson = %d, want 400", code)
	}

	// --- Finding #7: Immutable kind across group <-> org/mirror ---
	if code, r := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups/hanzo/orgs", super, map[string]any{
		"org":  "acme-org",
		"kind": "group",
	}); code != http.StatusConflict {
		t.Fatalf("flip existing org to group = %d %v, want 409", code, r)
	}
	if code, r := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups/hanzo/orgs", super, map[string]any{
		"org":  "policy-grp",
		"kind": "org",
	}); code != http.StatusConflict {
		t.Fatalf("flip existing group to org = %d %v, want 409", code, r)
	}

	// --- Finding #9: Reject untrimmed whitespace in slugs ---
	if code, _ := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", super, map[string]any{"slug": " ws-grp "}); code != http.StatusBadRequest {
		t.Fatalf("untrimmed slug on create = %d, want 400", code)
	}
	if code, _ := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups", super, map[string]any{"slug": "ws-child", "parentOrg": " hanzo "}); code != http.StatusBadRequest {
		t.Fatalf("untrimmed parentOrg on create = %d, want 400", code)
	}
	if code, _ := doGroupReq(t, app, http.MethodGet, "/v1/iam/groups/%20hanzo%20", super, nil); code != http.StatusBadRequest {
		t.Fatalf("untrimmed slug on get = %d, want 400", code)
	}
	if code, _ := doGroupReq(t, app, http.MethodPost, "/v1/iam/groups/hanzo/orgs", super, map[string]any{"org": " ws-org "}); code != http.StatusBadRequest {
		t.Fatalf("untrimmed org on attach = %d, want 400", code)
	}
	if code, _ := doGroupReq(t, app, http.MethodDelete, "/v1/iam/groups/hanzo/orgs/%20acme-org%20", super, nil); code != http.StatusBadRequest {
		t.Fatalf("untrimmed org on detach = %d, want 400", code)
	}
	if code, _ := doGroupReq(t, app, http.MethodPut, "/v1/iam/groups/%20hanzo%20/billing-policy", super, map[string]any{"billingAccountId": "acct_1"}); code != http.StatusBadRequest {
		t.Fatalf("untrimmed slug on billing-policy = %d, want 400", code)
	}
}
