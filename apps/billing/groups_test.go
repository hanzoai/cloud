// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package billing

import (
	"crypto/mldsa"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"hanzo.ai/authz"
	"hanzo.ai/cloud/finance"
	credit "hanzo.ai/cloud/money"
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

	// 2. Non-SuperAdmin can create their own billing group and attach their OWN org as org admin,
	//    but CANNOT hijack another org, attach multiple distinct orgs, or let a non-admin attach.
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/acme-grp", memberTok, "acme-org", `{"orgs":[{"org":"acme-org"}]}`); code != http.StatusForbidden {
		t.Fatalf("plain member attach = %d, want 403", code)
	}
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/acme-grp", aliceTok, "acme-org", `{"orgs":[{"org":"victim-org"}]}`); code != http.StatusForbidden {
		t.Fatalf("cross-tenant org attach = %d, want 403", code)
	}
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/acme-grp", aliceTok, "acme-org", `{"orgs":[{"org":"acme-org"},{"org":"other-org"}]}`); code != http.StatusForbidden {
		t.Fatalf("multi-org attach by non-super = %d, want 403", code)
	}
	if code, r := send(t, app, http.MethodPut, "/v1/billing/groups/acme-grp", aliceTok, "acme-org", `{"payerAccountId":"acct_acme","orgs":[{"org":"acme-org"}]}`); code != http.StatusOK {
		t.Fatalf("alice own-org billing group = %d %v, want 200", code, r)
	}

	// Mallory cannot read or overwrite alice's billing group -> 403.
	if code, _ := send(t, app, http.MethodGet, "/v1/billing/groups/acme-grp/summary", malloryTok, "evil-org", ""); code != http.StatusForbidden {
		t.Fatalf("mallory GET alice summary = %d, want 403", code)
	}
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/acme-grp", malloryTok, "evil-org", `{"payerAccountId":"stolen"}`); code != http.StatusForbidden {
		t.Fatalf("mallory PUT alice group = %d, want 403", code)
	}

	// Stealing an org already bound to another group -> 409 Conflict.
	if code, _ := send(t, app, http.MethodPut, "/v1/billing/groups/other-grp", superTok, authz.AdminOrg, `{"orgs":[{"org":"acme-org"}]}`); code != http.StatusConflict {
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
