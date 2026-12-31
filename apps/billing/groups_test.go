// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package billing

import (
	"context"
	"crypto/mldsa"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"hanzo.ai/authz"
	"hanzo.ai/cloud/finance"
	credit "hanzo.ai/cloud/money"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

func (is *issuer) superAdmin(name string) string {
	c := authz.Claims{
		Owner:             authz.AdminOrg,
		Organization:      authz.AdminOrg,
		PreferredUsername: name,
		Orgs:              []authz.Membership{{Org: authz.AdminOrg, Role: authz.Admin}},
	}
	c.Subject = authz.AdminOrg + "/" + name
	c.Audience = jwt.ClaimStrings{"hanzo-console"}
	return is.sign(c)
}

func (is *issuer) memberOf(name, org string) string {
	c := authz.Claims{
		Owner:             org,
		Organization:      org,
		PreferredUsername: name,
		Orgs:              []authz.Membership{{Org: org, Role: authz.Member}},
	}
	c.Subject = org + "/" + name
	c.Audience = jwt.ClaimStrings{"hanzo-console"}
	return is.sign(c)
}

func settleSignedReceiptHTTP(t *testing.T, app *zip.App, is *issuer, sk *mldsa.PrivateKey, org, jobID, amountUSD string, fence uint64) {
	t.Helper()
	tok := is.application("compute-meter", org)
	env := makeOrgSignedReceipt(
		t, sk, org, ServiceCompute, jobID, amountUSD,
		fmt.Sprintf("/hanzo/ha/compute/orgs/%s/jobs/%s", org, jobID), fence, FinalityRecorded,
	)
	raw, err := json.Marshal(map[string]any{
		"id":      jobID,
		"org":     org,
		"amount":  map[string]any{"currency": "usd", "decimal": amountUSD},
		"service": "compute",
		"model":   "nvidia-gb10",
		"receipt": env,
	})
	if err != nil {
		t.Fatalf("marshal receipt: %v", err)
	}
	// Submit twice to verify exact-once deduplication inside the rollup.
	for attempt := 0; attempt < 2; attempt++ {
		code, resp := send(t, app, http.MethodPost, "/v1/billing/usage", tok, org, string(raw))
		if code != http.StatusOK || resp["receipt_id"] != env.ReceiptID {
			t.Fatalf("settle %s/%s attempt %d = %d %v, want 200", org, jobID, attempt, code, resp)
		}
	}
}

func TestBillingGroupLuxConsolidatedRollupAndColdRestart(t *testing.T) {
	dataDir := t.TempDir()
	finDir := t.TempDir()
	t.Setenv("CLOUD_DATA_DIR", dataDir)
	t.Cleanup(closeAllBillingGroupStores)

	sk, err := GenerateReceiptSignerKey()
	if err != nil {
		t.Fatalf("GenerateReceiptSignerKey: %v", err)
	}
	t.Setenv("HANZO_BILLING_RECEIPT_TRUSTED_PUBKEY", hex.EncodeToString(sk.PublicKey().Bytes()))

	fin := finance.New(finance.Local(finDir, testMaster))
	finance.Publish(fin)
	t.Cleanup(func() { finance.Publish(nil) })

	for _, org := range []string{"luxdao", "lux-cpp", "lux-private"} {
		fund(t, fin, org, 5000)
	}

	is := newIssuer(t)
	app := recordApp(t, is)
	superTok := is.superAdmin("z")

	// Configure group=lux covering luxdao, lux-cpp, and lux-private.
	body, _ := json.Marshal(map[string]any{
		"displayName":       "Lux Ecosystem",
		"payerAccountId":    "acct_lux_master",
		"paymentMethodRef":  "pm_lux_corp",
		"sharedCreditCents": 2000,
		"orgs": []map[string]any{
			{"org": "luxdao", "kind": "org", "monthlyCapCents": 500},
			{"org": "lux-cpp", "kind": "org", "monthlyCapCents": 300},
			{"org": "lux-private", "kind": "org", "monthlyCapCents": 1000},
		},
	})
	code, resp := send(t, app, http.MethodPut, "/v1/billing/groups/lux", superTok, authz.AdminOrg, string(body))
	if code != http.StatusOK {
		t.Fatalf("PUT /v1/billing/groups/lux = %d %v, want 200", code, resp)
	}

	// Settle real ML-DSA-65 exact-once receipts (each submitted twice!).
	settleSignedReceiptHTTP(t, app, is, sk, "luxdao", "job-luxdao-1", "6.00", 1)       // 600c > 500c cap!
	settleSignedReceiptHTTP(t, app, is, sk, "lux-cpp", "job-luxcpp-1", "2.50", 2)      // 250c <= 300c cap
	settleSignedReceiptHTTP(t, app, is, sk, "lux-private", "job-luxpriv-1", "1.25", 3) // 125c <= 1000c cap

	verifySummary := func(targetApp *zip.App, label string) {
		t.Helper()
		code, sum := send(t, targetApp, http.MethodGet, "/v1/billing/groups/lux/summary", superTok, authz.AdminOrg, "")
		if code != http.StatusOK {
			t.Fatalf("%s GET summary = %d %v, want 200", label, code, sum)
		}
		if sum["totalSpendCents"] != float64(975) {
			t.Fatalf("%s totalSpendCents = %v, want 975", label, sum["totalSpendCents"])
		}
		if sum["totalReceiptCount"] != float64(3) {
			t.Fatalf("%s totalReceiptCount = %v, want 3", label, sum["totalReceiptCount"])
		}
		if sum["sharedCreditCents"] != float64(2000) || sum["remainingCreditCents"] != float64(1025) {
			t.Fatalf("%s credits = %v/%v, want 2000/1025", label, sum["sharedCreditCents"], sum["remainingCreditCents"])
		}
		if sum["payerAccountId"] != "acct_lux_master" || sum["effectivePayerOrg"] != "lux" {
			t.Fatalf("%s payer = %v/%v", label, sum["payerAccountId"], sum["effectivePayerOrg"])
		}
		if sum["anyCapExceeded"] != true {
			t.Fatalf("%s anyCapExceeded = %v, want true", label, sum["anyCapExceeded"])
		}
		orgsList, _ := sum["orgs"].([]any)
		byOrg := map[string]map[string]any{}
		for _, raw := range orgsList {
			m := raw.(map[string]any)
			byOrg[m["org"].(string)] = m
		}
		if byOrg["luxdao"]["spendCents"] != float64(600) || byOrg["luxdao"]["capExceeded"] != true || byOrg["luxdao"]["receiptCount"] != float64(1) {
			t.Fatalf("%s luxdao row = %v", label, byOrg["luxdao"])
		}
		if byOrg["lux-cpp"]["spendCents"] != float64(250) || byOrg["lux-cpp"]["capExceeded"] != false || byOrg["lux-cpp"]["receiptCount"] != float64(1) {
			t.Fatalf("%s lux-cpp row = %v", label, byOrg["lux-cpp"])
		}
		if byOrg["lux-private"]["spendCents"] != float64(125) || byOrg["lux-private"]["capExceeded"] != false || byOrg["lux-private"]["receiptCount"] != float64(1) {
			t.Fatalf("%s lux-private row = %v", label, byOrg["lux-private"])
		}
	}

	verifySummary(app, "live")

	// Cold SQLite DB restart: close open SQLite handles (flushing envelopes/WAL
	// to disk), then mount fresh finance handle + fresh billing app on same dirs!
	closeAllBillingGroupStores()
	if err := fin.Close(); err != nil {
		t.Fatalf("close finance before cold restart: %v", err)
	}
	fin2 := finance.New(finance.Local(finDir, testMaster))
	finance.Publish(fin2)
	t.Cleanup(func() { _ = fin2.Close() })
	app2 := recordApp(t, is)
	verifySummary(app2, "cold-restart")
}

func TestBillingGroupNestedMultiLevelTreePayerInheritanceAndCaps(t *testing.T) {
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Cleanup(closeAllBillingGroupStores)

	sk, err := GenerateReceiptSignerKey()
	if err != nil {
		t.Fatalf("GenerateReceiptSignerKey: %v", err)
	}
	t.Setenv("HANZO_BILLING_RECEIPT_TRUSTED_PUBKEY", hex.EncodeToString(sk.PublicKey().Bytes()))

	fin := books(t)
	for _, org := range []string{"zenlm", "zen-agents-eval", "hanzo-inc"} {
		fund(t, fin, org, 5000)
	}

	is := newIssuer(t)
	app := recordApp(t, is)
	superTok := is.superAdmin("z")

	// 4-level tree:
	//   hanzo (root group, payer="acct_hanzo_root", sharedCredit=5000)
	//   ├── hanzo-research (dept group, cap=400, no local payer)
	//   │   └── zenlm (org, cap=500)
	//   │       └── zen-agents-eval (agent sub-org, cap=200)
	//   └── hanzo-inc (org, cap=1000)
	mustPut := func(group string, payload map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(payload)
		code, resp := send(t, app, http.MethodPut, "/v1/billing/groups/"+group, superTok, authz.AdminOrg, string(raw))
		if code != http.StatusOK {
			t.Fatalf("PUT %s = %d %v, want 200", group, code, resp)
		}
	}

	mustPut("hanzo", map[string]any{
		"kind":              "group",
		"displayName":       "Hanzo Umbrella",
		"payerAccountId":    "acct_hanzo_root",
		"paymentMethodRef":  "pm_hanzo_root",
		"sharedCreditCents": 5000,
		"orgs": []map[string]any{
			{"org": "hanzo-inc", "kind": "org", "monthlyCapCents": 1000},
		},
	})
	mustPut("hanzo-research", map[string]any{
		"kind":            "group",
		"parentOrg":       "hanzo",
		"displayName":     "Hanzo Research Dept",
		"monthlyCapCents": 400,
	})
	mustPut("zenlm", map[string]any{
		"kind":            "org",
		"parentOrg":       "hanzo-research",
		"monthlyCapCents": 500,
	})
	mustPut("zen-agents-eval", map[string]any{
		"kind":            "org",
		"parentOrg":       "zenlm",
		"monthlyCapCents": 200,
	})

	// Settle real signed receipts across depths 1, 2, and 3.
	settleSignedReceiptHTTP(t, app, is, sk, "zen-agents-eval", "job-eval-1", "2.50", 10) // 250c > 200c cap!
	settleSignedReceiptHTTP(t, app, is, sk, "zenlm", "job-zenlm-1", "2.00", 11)          // 200c self, 450c subtree <= 500c; dept=450c > 400c cap!
	settleSignedReceiptHTTP(t, app, is, sk, "hanzo-inc", "job-inc-1", "3.00", 12)        // 300c <= 1000c

	// 1. Root rollup ("hanzo") sums ALL descendants with zero double-counting: 250 + 200 + 300 = 750c.
	code, rootSum := send(t, app, http.MethodGet, "/v1/billing/groups/hanzo/summary", superTok, authz.AdminOrg, "")
	if code != http.StatusOK {
		t.Fatalf("GET hanzo summary = %d %v", code, rootSum)
	}
	if rootSum["totalSpendCents"] != float64(750) || rootSum["totalReceiptCount"] != float64(3) {
		t.Fatalf("root rollup = spend %v receipts %v, want 750 / 3", rootSum["totalSpendCents"], rootSum["totalReceiptCount"])
	}
	if rootSum["effectivePayerOrg"] != "hanzo" || rootSum["effectivePayerAccountId"] != "acct_hanzo_root" || rootSum["remainingCreditCents"] != float64(4250) {
		t.Fatalf("root payer/credit = %v", rootSum)
	}
	if rootSum["anyCapExceeded"] != true {
		t.Fatalf("root anyCapExceeded = %v, want true", rootSum["anyCapExceeded"])
	}
	rootByOrg := map[string]map[string]any{}
	for _, raw := range rootSum["orgs"].([]any) {
		m := raw.(map[string]any)
		rootByOrg[m["org"].(string)] = m
	}
	if rootByOrg["hanzo-research"]["spendCents"] != float64(450) || rootByOrg["hanzo-research"]["capExceeded"] != true {
		t.Fatalf("hanzo-research node in root summary = %v, want spend=450 capExceeded=true", rootByOrg["hanzo-research"])
	}
	if rootByOrg["zenlm"]["spendCents"] != float64(450) || rootByOrg["zenlm"]["capExceeded"] != false {
		t.Fatalf("zenlm node in root summary = %v, want spend=450 capExceeded=false", rootByOrg["zenlm"])
	}
	if rootByOrg["zen-agents-eval"]["spendCents"] != float64(250) || rootByOrg["zen-agents-eval"]["capExceeded"] != true {
		t.Fatalf("zen-agents-eval node in root summary = %v, want spend=250 capExceeded=true", rootByOrg["zen-agents-eval"])
	}
	if rootByOrg["hanzo-inc"]["spendCents"] != float64(300) || rootByOrg["hanzo-inc"]["capExceeded"] != false {
		t.Fatalf("hanzo-inc node in root summary = %v, want spend=300 capExceeded=false", rootByOrg["hanzo-inc"])
	}

	// 2. Department rollup ("hanzo-research") sums ONLY its subtree (450c, 2 receipts) and inherits payer UP to "hanzo"!
	code, deptSum := send(t, app, http.MethodGet, "/v1/billing/groups/hanzo-research/summary", superTok, authz.AdminOrg, "")
	if code != http.StatusOK {
		t.Fatalf("GET hanzo-research summary = %d %v", code, deptSum)
	}
	if deptSum["totalSpendCents"] != float64(450) || deptSum["totalReceiptCount"] != float64(2) {
		t.Fatalf("dept rollup = spend %v receipts %v, want 450 / 2", deptSum["totalSpendCents"], deptSum["totalReceiptCount"])
	}
	if deptSum["capExceeded"] != true {
		t.Fatalf("dept capExceeded = %v, want true (450 > 400)", deptSum["capExceeded"])
	}
	if deptSum["effectivePayerOrg"] != "hanzo" || deptSum["effectivePayerAccountId"] != "acct_hanzo_root" {
		t.Fatalf("dept inherited payer = %v/%v, want hanzo/acct_hanzo_root", deptSum["effectivePayerOrg"], deptSum["effectivePayerAccountId"])
	}

	// 3. Local department payer override is respected by both department and its leaf descendants!
	mustPut("hanzo-research", map[string]any{
		"kind":              "group",
		"parentOrg":         "hanzo",
		"payerAccountId":    "acct_research_grant",
		"sharedCreditCents": 1000,
		"monthlyCapCents":   400,
	})
	code, evalSum := send(t, app, http.MethodGet, "/v1/billing/groups/zen-agents-eval/summary", superTok, authz.AdminOrg, "")
	if code != http.StatusOK {
		t.Fatalf("GET zen-agents-eval summary = %d %v", code, evalSum)
	}
	if evalSum["effectivePayerOrg"] != "hanzo-research" || evalSum["effectivePayerAccountId"] != "acct_research_grant" {
		t.Fatalf("leaf effective payer after dept override = %v/%v, want hanzo-research/acct_research_grant", evalSum["effectivePayerOrg"], evalSum["effectivePayerAccountId"])
	}
	if evalSum["totalSpendCents"] != float64(250) || evalSum["capExceeded"] != true {
		t.Fatalf("leaf summary = %v", evalSum)
	}
}

func TestBillingGroupSecurityCycleDepthAndSingleOrgCompat(t *testing.T) {
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Cleanup(closeAllBillingGroupStores)
	fin := books(t)
	fund(t, fin, "solo-org", 1000)

	is := newIssuer(t)
	app := recordApp(t, is)
	superTok := is.superAdmin("z")
	aliceTok := is.person("alice", "acme-org")
	malloryTok := is.person("mallory", "evil-org")
	memberTok := is.memberOf("bob", "acme-org")

	// 1. Unauthenticated -> 401.
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/acme-grp", "", "", `{"displayName":"x"}`); code != http.StatusUnauthorized {
		t.Fatalf("unauth PUT = %d, want 401", code)
	}
	if code, _ := send(t, app, http.MethodGet, "/v1/billing/groups/acme-grp/summary", "", "", ""); code != http.StatusUnauthorized {
		t.Fatalf("unauth GET summary = %d, want 401", code)
	}

	// 2. Non-SuperAdmin can configure ONLY their own org's billing node as org admin,
	//    NEVER squat arbitrary top-level group slugs, hijack other orgs, attach multiple
	//    distinct orgs, or let a plain member configure billing groups.
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/acme-grp", memberTok, "acme-org", `{"orgs":[{"org":"acme-org"}]}`); code != http.StatusForbidden {
		t.Fatalf("plain member attach = %d, want 403", code)
	}
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/acme-grp", aliceTok, "acme-org", `{"payerAccountId":"acct_acme","orgs":[{"org":"acme-org"}]}`); code != http.StatusForbidden {
		t.Fatalf("non-super arbitrary umbrella group creation = %d, want 403", code)
	}
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/acme-org", aliceTok, "acme-org", `{"kind":"org","orgs":[{"org":"victim-org"}]}`); code != http.StatusForbidden {
		t.Fatalf("cross-tenant org attach = %d, want 403", code)
	}
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/acme-org", aliceTok, "acme-org", `{"kind":"org","orgs":[{"org":"other-org-a"},{"org":"other-org-b"}]}`); code != http.StatusForbidden {
		t.Fatalf("multi-org attach by non-super = %d, want 403", code)
	}
	if code, r := send(t, app, http.MethodPut, "/v1/billing/groups/acme-org", aliceTok, "acme-org", `{"kind":"org","payerAccountId":"acct_acme"}`); code != http.StatusOK {
		t.Fatalf("alice own-org billing node = %d %v, want 200", code, r)
	}

	// Mallory cannot read or overwrite alice's billing node -> 403.
	if code, _ := send(t, app, http.MethodGet, "/v1/billing/groups/acme-org/summary", malloryTok, "evil-org", ""); code != http.StatusForbidden {
		t.Fatalf("mallory GET alice summary = %d, want 403", code)
	}
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/acme-org", malloryTok, "evil-org", `{"kind":"org","payerAccountId":"stolen"}`); code != http.StatusForbidden {
		t.Fatalf("mallory PUT alice node = %d, want 403", code)
	}

	// Bind acme-org under acme-grp via SuperAdmin, then stealing it into other-grp -> 409 Conflict.
	if code, r := send(t, app, http.MethodPut, "/v1/billing/groups/acme-grp", superTok, authz.AdminOrg, `{"orgs":[{"org":"acme-org","kind":"org"}]}`); code != http.StatusOK {
		t.Fatalf("super bind acme-org under acme-grp = %d %v, want 200", code, r)
	}
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/other-grp", superTok, authz.AdminOrg, `{"orgs":[{"org":"acme-org","kind":"org"}]}`); code != http.StatusConflict {
		t.Fatalf("stealing bound org = %d, want 409", code)
	}

	// Bare group as its own child -> 409 Conflict.
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/self-grp", superTok, authz.AdminOrg, `{"orgs":[{"org":"self-grp"}]}`); code != http.StatusConflict {
		t.Fatalf("bare group as own child = %d, want 409", code)
	}

	// 3. Cycle rejection: A -> B -> C -> A rejected 409.
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/bcyc-a", superTok, authz.AdminOrg, `{}`); code != http.StatusOK {
		t.Fatalf("put bcyc-a = %d", code)
	}
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/bcyc-b", superTok, authz.AdminOrg, `{"parentOrg":"bcyc-a"}`); code != http.StatusOK {
		t.Fatalf("put bcyc-b = %d", code)
	}
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/bcyc-c", superTok, authz.AdminOrg, `{"parentOrg":"bcyc-b"}`); code != http.StatusOK {
		t.Fatalf("put bcyc-c = %d", code)
	}
	if code, r := send(t, app, http.MethodPut, "/v1/billing/groups/bcyc-a", superTok, authz.AdminOrg, `{"parentOrg":"bcyc-c"}`); code != http.StatusConflict {
		t.Fatalf("cycle bcyc-a->bcyc-c = %d %v, want 409", code, r)
	}
	if code, r := send(t, app, http.MethodPut, "/v1/billing/groups/bcyc-c", superTok, authz.AdminOrg, `{"orgs":[{"org":"bcyc-a","kind":"group"}]}`); code != http.StatusConflict {
		t.Fatalf("cycle via child orgs = %d %v, want 409", code, r)
	}

	// 4. Max depth (MaxBillingGroupDepth = 8): depth 0..8 allowed, depth 9 rejected 400.
	prev := "bdepth-0"
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/"+prev, superTok, authz.AdminOrg, `{}`); code != http.StatusOK {
		t.Fatalf("put bdepth-0 = %d", code)
	}
	for d := 1; d <= MaxBillingGroupDepth; d++ {
		slug := fmt.Sprintf("bdepth-%d", d)
		if code, r := send(t, app, http.MethodPut, "/v1/billing/groups/"+slug, superTok, authz.AdminOrg, fmt.Sprintf(`{"parentOrg":%q}`, prev)); code != http.StatusOK {
			t.Fatalf("put %s = %d %v, want 200", slug, code, r)
		}
		prev = slug
	}
	if code, r := send(t, app, http.MethodPut, "/v1/billing/groups/bdepth-9", superTok, authz.AdminOrg, fmt.Sprintf(`{"parentOrg":%q}`, prev)); code != http.StatusBadRequest {
		t.Fatalf("put bdepth-9 = %d %v, want 400", code, r)
	}

	// 5. Backwards compatibility: single org NOT in billing_groups still bills identically.
	soloAppTok := is.application("solo-svc", "solo-org")
	code, rec := send(t, app, http.MethodPost, "/v1/billing/usage", soloAppTok, "solo-org", `{"id":"solo-1","org":"solo-org","amount":{"currency":"usd","decimal":"1.50"}}`)
	if code != http.StatusOK {
		t.Fatalf("solo org usage = %d %v, want 200", code, rec)
	}
	if bal := pool(t, fin, "solo-org"); bal != 850 {
		t.Fatalf("solo org balance = %d, want 850", bal)
	}
	if _, err := credit.ParseUSD("1.50"); err != nil {
		t.Fatalf("parse usd: %v", err)
	}
}

func TestBillingGroupRed4AdversarialRegressions(t *testing.T) {
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Cleanup(closeAllBillingGroupStores)

	sk, err := GenerateReceiptSignerKey()
	if err != nil {
		t.Fatalf("GenerateReceiptSignerKey: %v", err)
	}
	t.Setenv("HANZO_BILLING_RECEIPT_TRUSTED_PUBKEY", hex.EncodeToString(sk.PublicKey().Bytes()))

	fin := books(t)
	for _, org := range []string{"victim-org", "ghost-grp", "child-org", "subcent-org", "atom-leaf"} {
		fund(t, fin, org, 5000)
	}

	is := newIssuer(t)
	app := recordApp(t, is)
	superTok := is.superAdmin("z")
	aliceTok := is.person("alice", "acme-org")
	malloryTok := is.person("mallory", "evil-org")
	memberTok := is.memberOf("bob", "acme-org")
	hanzoAdminTok := is.person("hanzoadmin", "hanzo")
	appTok := is.application("svc", "acme-org")

	// Un-assumed SuperAdmin targeting a tenant org (no org admin role on victim-org).
	unassumedSuperTok := is.sign(authz.Claims{
		RegisteredClaims:  jwt.RegisteredClaims{Subject: "admin/z", Audience: jwt.ClaimStrings{"hanzo-console"}},
		Owner:             authz.AdminOrg,
		Organization:      "acme-org",
		PreferredUsername: "z",
		Orgs:              []authz.Membership{{Org: authz.AdminOrg, Role: authz.Admin}, {Org: "acme-org", Role: authz.Member}},
	})
	// Impersonated SuperAdmin token (act.sub != "", imp: true).
	type billingImpClaims struct {
		authz.Claims
		Imp bool              `json:"imp"`
		Act map[string]string `json:"act"`
	}
	impBase := authz.Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    recordIssuer,
			Subject:   "admin/z",
			Audience:  jwt.ClaimStrings{"hanzo-console"},
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
		Owner:             authz.AdminOrg,
		Organization:      authz.AdminOrg,
		PreferredUsername: "z",
		Orgs:              []authz.Membership{{Org: authz.AdminOrg, Role: authz.Admin}},
	}
	impJWT := jwt.NewWithClaims(authz.SigningMethodMLDSA65, billingImpClaims{
		Claims: impBase,
		Imp:    true,
		Act:    map[string]string{"sub": "admin/operator", "owner": authz.AdminOrg, "name": "operator"},
	})
	impJWT.Header["kid"] = "record-key"
	impersonatedSuperTok, err := impJWT.SignedString(is.key)
	if err != nil {
		t.Fatalf("sign impersonated token: %v", err)
	}

	// --- Finding #1: Cross-tenant exfiltration, org squatting, reserved/held/signup protection ---
	settleSignedReceiptHTTP(t, app, is, sk, "victim-org", "job-victim-1", "7.50", 101)
	// Mallory tries to squat victim-org as kind="group" or kind="org" -> 403!
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/victim-org", malloryTok, "evil-org", `{"kind":"group"}`); code != http.StatusForbidden {
		t.Fatalf("mallory squat victim-org as group = %d, want 403", code)
	}
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/victim-org", malloryTok, "evil-org", `{"kind":"org"}`); code != http.StatusForbidden {
		t.Fatalf("mallory squat victim-org as org = %d, want 403", code)
	}
	// Mallory cannot create her own org as kind="group" -> 403!
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/evil-org", malloryTok, "evil-org", `{"kind":"group"}`); code != http.StatusForbidden {
		t.Fatalf("mallory create evil-org as kind=group = %d, want 403", code)
	}
	// Mallory configures evil-org (kind="org"), then tries to attach victim-org as unbound kind="group" -> 403!
	if code, r := send(t, app, http.MethodPut, "/v1/billing/groups/evil-org", malloryTok, "evil-org", `{"kind":"org"}`); code != http.StatusOK {
		t.Fatalf("mallory configure own evil-org = %d %v, want 200", code, r)
	}
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/evil-org", malloryTok, "evil-org", `{"kind":"org","orgs":[{"org":"victim-org","kind":"group"}]}`); code != http.StatusForbidden {
		t.Fatalf("mallory attach unbound kind=group child victim-org = %d, want 403", code)
	}
	// Non-SuperAdmin cannot touch reserved/held/signup slugs -> 403!
	for _, reserved := range []string{authz.AdminOrg, "lux", "hanzo"} {
		if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/"+reserved, malloryTok, "evil-org", `{"kind":"org"}`); code != http.StatusForbidden {
			t.Fatalf("mallory put reserved %q = %d, want 403", reserved, code)
		}
	}
	// SuperAdmin cannot reparent reserved admin org -> 409!
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/lux", superTok, authz.AdminOrg, `{"kind":"group"}`); code != http.StatusOK {
		t.Fatalf("super put lux = %d, want 200", code)
	}
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/admin", superTok, authz.AdminOrg, `{"parentOrg":"lux"}`); code != http.StatusConflict {
		t.Fatalf("super reparent admin via parentOrg = %d, want 409", code)
	}
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/lux", superTok, authz.AdminOrg, `{"orgs":[{"org":"admin","kind":"org"}]}`); code != http.StatusConflict {
		t.Fatalf("super attach admin as child = %d, want 409", code)
	}
	// Summary ledger isolation: kind="group" node MUST NEVER call readOrgUsageTotals on its own slug!
	settleSignedReceiptHTTP(t, app, is, sk, "ghost-grp", "job-ghost-1", "9.99", 102)
	settleSignedReceiptHTTP(t, app, is, sk, "child-org", "job-child-1", "1.25", 103)
	if code, r := send(t, app, http.MethodPut, "/v1/billing/groups/ghost-grp", superTok, authz.AdminOrg, `{
		"kind":"group",
		"orgs":[{"org":"child-org","kind":"org"}]
	}`); code != http.StatusOK {
		t.Fatalf("super put ghost-grp = %d %v, want 200", code, r)
	}
	code, ghostSum := send(t, app, http.MethodGet, "/v1/billing/groups/ghost-grp/summary", superTok, authz.AdminOrg, "")
	if code != http.StatusOK || ghostSum["totalSpendCents"] != float64(125) || ghostSum["totalReceiptCount"] != float64(1) {
		t.Fatalf("ghost-grp summary leaked group-slug ledger: %d %v, want spend=125 receipts=1", code, ghostSum)
	}
	// canReadBillingGroupTx: plain member and signup-org admin cannot read; verified org admin CAN read own org node.
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/acme-org", superTok, authz.AdminOrg, `{"kind":"org"}`); code != http.StatusOK {
		t.Fatalf("super put acme-org = %d, want 200", code)
	}
	if code, _ := send(t, app, http.MethodGet, "/v1/billing/groups/acme-org/summary", memberTok, "acme-org", ""); code != http.StatusForbidden {
		t.Fatalf("plain member GET acme-org summary = %d, want 403", code)
	}
	if code, _ := send(t, app, http.MethodGet, "/v1/billing/groups/acme-org/summary", aliceTok, "acme-org", ""); code != http.StatusOK {
		t.Fatalf("verified org admin GET own acme-org summary = %d, want 200", code)
	}

	// --- Finding #4: HIP-0527 §2, OAuth app tokens, signup org admin, missing request ctx, unstable sub ---
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/acme-org", appTok, "acme-org", `{"kind":"org"}`); code != http.StatusForbidden {
		t.Fatalf("OAuth app token PUT billing group = %d, want 403", code)
	}
	if code, _ := send(t, app, http.MethodGet, "/v1/billing/groups/acme-org/summary", appTok, "acme-org", ""); code != http.StatusForbidden {
		t.Fatalf("OAuth app token GET billing summary = %d, want 403", code)
	}
	if code, _ := send(t, app, http.MethodGet, "/v1/billing/groups/lux/summary", unassumedSuperTok, "acme-org", ""); code != http.StatusForbidden {
		t.Fatalf("un-assumed superadmin GET summary = %d, want 403", code)
	}
	if code, _ := send(t, app, http.MethodGet, "/v1/billing/groups/lux/summary", impersonatedSuperTok, authz.AdminOrg, ""); code != http.StatusUnauthorized && code != http.StatusForbidden {
		t.Fatalf("impersonated superadmin JWT GET summary = %d, want 401 or 403", code)
	}
	// Defense-in-depth: even if an impersonated SuperAdmin reaches resolveBillingActor directly with ActedBy, refuse 403.
	impApp := zip.New(zip.Config{Logger: luxlog.New("test"), DisableStartupMessage: true})
	impApp.Use(zip.Handler(func(c *zip.Ctx) error {
		c.Fiber().Request().Header.Set("X-User-Id", "admin/z")
		c.Fiber().Request().Header.Set("X-Org-Id", authz.AdminOrg)
		c.Fiber().Request().Header.Set("X-User-IsAdmin", "true")
		c.Fiber().Request().Header.Set(zip.HeaderActedBy, "admin/operator")
		return c.Continue()
	}))
	impApp.Use(cloud.Bridge())
	if err := Use(impApp, cloud.Deps{}); err != nil {
		t.Fatalf("Use impApp: %v", err)
	}
	if code, out := send(t, impApp, http.MethodGet, "/v1/billing/groups/lux/summary", "", "", ""); code != http.StatusForbidden {
		t.Fatalf("impersonated superadmin via ActedBy GET summary = %d %v, want 403", code, out)
	}
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/hanzo", hanzoAdminTok, "hanzo", `{"kind":"org"}`); code != http.StatusForbidden {
		t.Fatalf("signup-org admin PUT hanzo = %d, want 403", code)
	}
	noReqCtx := zip.WithCaller(context.Background(), zip.Caller{User: "admin/z", Org: authz.AdminOrg, Admin: true, OrgAdmin: true})
	if _, err := resolveBillingActor(noReqCtx); err == nil {
		t.Fatal("resolveBillingActor without cloud.Request succeeded, want 401")
	}
	// Unstable minted subject -> 401.
	unstableApp := zip.New(zip.Config{Logger: luxlog.New("test"), DisableStartupMessage: true})
	unstableApp.Use(zip.Handler(func(c *zip.Ctx) error {
		c.Fiber().Request().Header.Set("X-User-Id", "display-only")
		c.Fiber().Request().Header.Set("X-Org-Id", "acme-org")
		principal.Mint(c, principal.Principal{Org: "acme-org", User: "display-only", Stable: false, Kind: principal.Person})
		return c.Continue()
	}))
	unstableApp.Use(cloud.Bridge())
	if err := Use(unstableApp, cloud.Deps{}); err != nil {
		t.Fatalf("Use unstableApp: %v", err)
	}
	if code, _ := send(t, unstableApp, http.MethodGet, "/v1/billing/groups/acme-org/summary", "", "", ""); code != http.StatusUnauthorized {
		t.Fatalf("unstable subject GET billing summary = %d, want 401", code)
	}

	// --- Finding #7: Immutable kind across group <-> org/mirror ---
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/lux", superTok, authz.AdminOrg, `{"kind":"org"}`); code != http.StatusConflict {
		t.Fatalf("flip group->org = %d, want 409", code)
	}
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/acme-org", superTok, authz.AdminOrg, `{"kind":"group"}`); code != http.StatusConflict {
		t.Fatalf("flip org->group = %d, want 409", code)
	}
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/lux", superTok, authz.AdminOrg, `{"orgs":[{"org":"acme-org","kind":"group"}]}`); code != http.StatusConflict {
		t.Fatalf("flip child org->group = %d, want 409", code)
	}

	// --- Finding #8: Exact cap comparison, atomic payer inheritance, safe remainingCreditCents, month-bounded rollup, shutdown ---
	// Exact cap comparison: $5.0049 vs $5.00 (500c) cap MUST report capExceeded=true!
	settleSignedReceiptHTTP(t, app, is, sk, "subcent-org", "job-subcent-1", "5.0049", 104)
	if code, r := send(t, app, http.MethodPut, "/v1/billing/groups/subcent-org", superTok, authz.AdminOrg, `{
		"kind":"org",
		"monthlyCapCents":500,
		"sharedCreditCents":2000
	}`); code != http.StatusOK {
		t.Fatalf("put subcent-org = %d %v", code, r)
	}
	code, subSum := send(t, app, http.MethodGet, "/v1/billing/groups/subcent-org/summary", superTok, authz.AdminOrg, "")
	if code != http.StatusOK {
		t.Fatalf("GET subcent-org summary = %d %v", code, subSum)
	}
	if subSum["capExceeded"] != true || subSum["anyCapExceeded"] != true {
		t.Fatalf("exact cap comparison failed for $5.0049 vs 500c cap: %v", subSum)
	}
	// Remaining credit conservatively floors $20.00 - $5.0049 = $14.9951 -> 1499c (never overstated 1500c).
	if subSum["remainingCreditCents"] != float64(1499) {
		t.Fatalf("remainingCreditCents = %v, want 1499", subSum["remainingCreditCents"])
	}

	// Atomic nearest-ancestor payer inheritance: mid-tier override must NOT mix root's paymentMethodRef or sharedCreditCents!
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/atom-root", superTok, authz.AdminOrg, `{
		"kind":"group",
		"payerAccountId":"acct_root",
		"paymentMethodRef":"pm_root",
		"sharedCreditCents":5000
	}`); code != http.StatusOK {
		t.Fatalf("put atom-root = %d", code)
	}
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/atom-dept", superTok, authz.AdminOrg, `{
		"kind":"group",
		"parentOrg":"atom-root",
		"payerAccountId":"acct_dept"
	}`); code != http.StatusOK {
		t.Fatalf("put atom-dept = %d", code)
	}
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/atom-leaf", superTok, authz.AdminOrg, `{
		"kind":"org",
		"parentOrg":"atom-dept"
	}`); code != http.StatusOK {
		t.Fatalf("put atom-leaf = %d", code)
	}
	code, atomSum := send(t, app, http.MethodGet, "/v1/billing/groups/atom-leaf/summary", superTok, authz.AdminOrg, "")
	if code != http.StatusOK {
		t.Fatalf("GET atom-leaf summary = %d %v", code, atomSum)
	}
	if atomSum["effectivePayerOrg"] != "atom-dept" ||
		atomSum["payerAccountId"] != "acct_dept" ||
		(atomSum["paymentMethodRef"] != nil && atomSum["paymentMethodRef"] != "") ||
		atomSum["sharedCreditCents"] != float64(0) {
		t.Fatalf("atomic payer inheritance leaked ancestor fields: %v", atomSum)
	}

	// Month-bounded fallback ReceiptLog read: receipts from prior months are excluded.
	now := time.Now().UTC()
	startOfMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	prevMonthEnv := makeOrgSignedReceipt(t, sk, "month-org", ServiceCompute, "job-old", "9.00", "/hanzo/ha/compute/orgs/month-org/jobs/job-old", 1, FinalityRecorded)
	prevMonthEnv.IssuedAt = startOfMonth.Add(-48 * time.Hour)
	curMonthEnv := makeOrgSignedReceipt(t, sk, "month-org", ServiceCompute, "job-cur", "1.50", "/hanzo/ha/compute/orgs/month-org/jobs/job-cur", 2, FinalityRecorded)
	rlog := NewReceiptLog(nil)
	rlog.mu.Lock()
	rlog.byID[prevMonthEnv.ReceiptID] = storedReceipt{env: prevMonthEnv}
	rlog.byID[curMonthEnv.ReceiptID] = storedReceipt{env: curMonthEnv}
	rlog.ordered = append(rlog.ordered, prevMonthEnv, curMonthEnv)
	rlog.mu.Unlock()
	prevFin := finance.Current()
	finance.Publish(nil)
	o := ops{s: &cloud.Service[state]{State: state{receipts: rlog}}}
	amt, cnt, rerr := o.readOrgUsageTotals(context.Background(), "month-org", startOfMonth.Unix())
	finance.Publish(prevFin)
	if rerr != nil || cnt != 1 || amt.Cents() != 150 {
		t.Fatalf("month-bounded readOrgUsageTotals = %v (%d), err=%v; want 150c (1 receipt)", amt, cnt, rerr)
	}

	// --- Finding #9: Reject raw untrimmed whitespace in slugs ---
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/%20lux%20", superTok, authz.AdminOrg, `{}`); code != http.StatusBadRequest {
		t.Fatalf("untrimmed group slug on PUT = %d, want 400", code)
	}
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/ws-node", superTok, authz.AdminOrg, `{"parentOrg":" lux "}`); code != http.StatusBadRequest {
		t.Fatalf("untrimmed parentOrg on PUT = %d, want 400", code)
	}
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/lux", superTok, authz.AdminOrg, `{"orgs":[{"org":" acme-org "}]}`); code != http.StatusBadRequest {
		t.Fatalf("untrimmed child org on PUT = %d, want 400", code)
	}
	if code, _ := send(t, app, http.MethodGet, "/v1/billing/groups/%20lux%20/summary", superTok, authz.AdminOrg, ""); code != http.StatusBadRequest {
		t.Fatalf("untrimmed group slug on GET summary = %d, want 400", code)
	}

	// Overlong displayName rejected 400.
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/lux", superTok, authz.AdminOrg,
		fmt.Sprintf(`{"displayName":%q}`, strings.Repeat("d", maxBillingGroupDisplayNameLen+1))); code != http.StatusBadRequest {
		t.Fatalf("overlong displayName = %d, want 400", code)
	}

	// Shutdown hook closes billing group stores cleanly.
	if err := app.Shutdown(); err != nil {
		t.Fatalf("app.Shutdown: %v", err)
	}
	billingGroupStoresMu.Lock()
	remainingStores := len(billingGroupStores)
	billingGroupStoresMu.Unlock()
	if remainingStores != 0 {
		t.Fatalf("billingGroupStores after app.Shutdown = %d, want 0", remainingStores)
	}
}
