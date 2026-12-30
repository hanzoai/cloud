// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package crm

import (
	"testing"
	"time"
)

func TestComputeRFM_Tiers(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	score, tier, days := ComputeRFM(now, time.Time{}, 0, 0)
	if score != "" || tier != "prospect" || days != -1 {
		t.Fatalf("zero orders = (%q, %q, %d), want (\"\", \"prospect\", -1)", score, tier, days)
	}

	score, tier, days = ComputeRFM(now, now.AddDate(0, 0, -3), 8, 150_000)
	if score != "545" || tier != "champions" || days != 3 {
		t.Fatalf("champion = (%q, %q, %d), want (\"545\", \"champions\", 3)", score, tier, days)
	}

	score, tier, _ = ComputeRFM(now, now.AddDate(0, 0, -5), 1, 2_500)
	if score != "511" || tier != "recent" {
		t.Fatalf("recent = (%q, %q), want (\"511\", \"recent\")", score, tier)
	}

	score, tier, _ = ComputeRFM(now, now.AddDate(0, 0, -140), 6, 200_000)
	if score != "245" || tier != "cant_lose" {
		t.Fatalf("cant_lose = (%q, %q), want (\"245\", \"cant_lose\")", score, tier)
	}

	score, tier, _ = ComputeRFM(now, now.AddDate(0, 0, -240), 1, 1_000)
	if score != "111" || tier != "lost" {
		t.Fatalf("lost = (%q, %q), want (\"111\", \"lost\")", score, tier)
	}
}

func TestRecordTransaction_CumulativeLTVRefundIdempotencyAndB2B(t *testing.T) {
	ctx := open(t)
	if err := Install(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	firstAt := now.AddDate(0, 0, -40)
	secondAt := now.AddDate(0, 0, -2)

	// Open sales opportunity should promote to "customer" once a paid order clears.
	pid := personID("ada@example.com")
	if err := upsert(ctx, "acme", "application", People, "", map[string]any{
		"id":        pid,
		"emails":    email("ada@example.com"),
		"lifecycle": "lead",
		"type":      "prospect",
	}); err != nil {
		t.Fatal(err)
	}
	if err := upsert(ctx, "acme", "application", Opportunities, "", map[string]any{
		"id":       "opp000000000001",
		"name":     "Acme Enterprise",
		"pipeline": "sales",
		"stage":    "proposal",
		"contact":  pid,
	}); err != nil {
		t.Fatal(err)
	}

	exempt := true
	creditLim := int64(5_000_000)
	res1, err := RecordTransaction(ctx, "acme", Transaction{
		Kind:         TxOrder,
		Ref:          "ord_1001",
		OrderNumber:  "#1001",
		Email:        "Ada@Example.com",
		User:         "acme/ada",
		Name:         "Ada Lovelace",
		Phone:        "+14155550199",
		Company:      "Analytical Engines",
		Domain:       "https://analytical.example",
		AmountCents:  60_000,
		Currency:     "usd",
		Plan:         "pro",
		Coupon:       "VIBE20",
		Tags:         []string{"founder", "shopify-import"},
		Metafields:   map[string]any{"cohort": "2026Q4"},
		Consent:      map[string]any{"email": map[string]any{"status": "subscribed"}},
		TaxExempt:    &exempt,
		PaymentTerms: "net_30",
		PriceList:    "enterprise-usd",
		CreditLimit:  &creditLim,
		Items: []TransactionItem{
			{SKU: "ZEN-PRO", Title: "Zen Pro Seat", Quantity: 2, UnitCents: 30_000, AmountCents: 60_000},
		},
	}, firstAt)
	if err != nil {
		t.Fatal(err)
	}
	if res1.Duplicate || res1.Orders != 1 || res1.NetSpent != 60_000 || res1.CompanyID == "" {
		t.Fatalf("unexpected res1: %+v", res1)
	}

	// Idempotent replay with same ref must not double-count LTV or order count.
	replay, err := RecordTransaction(ctx, "acme", Transaction{
		Kind:        TxOrder,
		Ref:         "ord_1001",
		Email:       "ada@example.com",
		AmountCents: 60_000,
	}, firstAt)
	if err != nil {
		t.Fatal(err)
	}
	if !replay.Duplicate || replay.Orders != 1 || replay.NetSpent != 60_000 {
		t.Fatalf("replay mutated counters: %+v", replay)
	}

	// Second purchase promotes repeat buyer and updates net spent, AOV, and RFM.
	res2, err := RecordTransaction(ctx, "acme", Transaction{
		Kind:        TxRenewal,
		Ref:         "inv_1002",
		Email:       "ada@example.com",
		Company:     "Analytical Engines",
		AmountCents: 60_000,
		Currency:    "USD",
		Consent:     map[string]any{"sms": map[string]any{"status": "subscribed"}},
	}, secondAt)
	if err != nil {
		t.Fatal(err)
	}
	if res2.Orders != 2 || res2.NetSpent != 120_000 || res2.RFMTier != "potential_loyalist" {
		t.Fatalf("unexpected res2: %+v", res2)
	}

	// Partial refund deducts net spent without decrementing orders_count.
	res3, err := RecordTransaction(ctx, "acme", Transaction{
		Kind:        TxRefund,
		Ref:         "ref_1003",
		Email:       "ada@example.com",
		Company:     "Analytical Engines",
		AmountCents: 20_000,
		Currency:    "USD",
		Note:        "Seat adjustment refund",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if res3.Orders != 2 || res3.NetSpent != 100_000 {
		t.Fatalf("unexpected res3 after refund: %+v", res3)
	}

	// Store credit grant & redeem + cancellation update fields cleanly.
	if _, err := RecordTransaction(ctx, "acme", Transaction{
		Kind:        TxCreditGranted,
		Ref:         "cred_1",
		Email:       "ada@example.com",
		AmountCents: 5_000,
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := RecordTransaction(ctx, "acme", Transaction{
		Kind:        TxCreditUsed,
		Ref:         "cred_2",
		Email:       "ada@example.com",
		AmountCents: 1_500,
	}, now); err != nil {
		t.Fatal(err)
	}

	p := must(t, ctx, People, pid)
	if int64Val(p["orders_count"]) != 2 ||
		int64Val(p["total_spent_cents"]) != 120_000 ||
		int64Val(p["refunded_cents"]) != 20_000 ||
		int64Val(p["net_spent_cents"]) != 100_000 ||
		int64Val(p["avg_order_cents"]) != 50_000 ||
		int64Val(p["store_credit_cents"]) != 3_500 ||
		p["lifecycle"] != "customer" ||
		p["type"] != "customer" ||
		p["tax_exempt"] != true {
		t.Fatalf("person state mismatch: %+v", p)
	}

	consent, _ := p["consent"].(map[string]any)
	if consent["email"] == nil || consent["sms"] == nil {
		t.Fatalf("expected merged multi-channel consent, got %+v", p["consent"])
	}

	comp := must(t, ctx, Companies, res1.CompanyID)
	if int64Val(comp["orders_count"]) != 2 ||
		int64Val(comp["total_spent_cents"]) != 120_000 ||
		int64Val(comp["net_spent_cents"]) != 100_000 ||
		comp["payment_terms"] != "net_30" ||
		comp["price_list"] != "enterprise-usd" {
		t.Fatalf("company rollup mismatch: %+v", comp)
	}

	opp := must(t, ctx, Opportunities, "opp000000000001")
	if opp["stage"] != "customer" {
		t.Fatalf("expected deal promoted to customer, got %v", opp["stage"])
	}

	if n := count(t, ctx, Activities, `person = "`+pid+`" && kind = "order"`); n != 5 {
		t.Fatalf("order timeline activities = %d, want 5", n)
	}
}

func TestRecordTransaction_AbandonedCheckoutAndBareOrg(t *testing.T) {
	ctx := open(t)
	if err := Install(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	res, err := RecordTransaction(ctx, "acme", Transaction{
		Kind:        TxCheckoutAbandoned,
		Ref:         "chk_99",
		Email:       "lead@example.com",
		AmountCents: 19_900,
		Currency:    "USD",
	}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if res.RFMTier != "prospect" || res.Orders != 0 {
		t.Fatalf("abandoned checkout = %+v, want prospect with 0 orders", res)
	}
	p := must(t, ctx, People, personID("lead@example.com"))
	if p["lifecycle"] != "lead" || p["type"] != "prospect" {
		t.Fatalf("abandoned checkout should remain lead/prospect, got %v / %v", p["lifecycle"], p["type"])
	}

	if _, err := RecordTransaction(ctx, "bare", Transaction{
		Kind:        TxOrder,
		Ref:         "ord_bare",
		Email:       "ada@example.com",
		AmountCents: 1000,
	}, time.Now().UTC()); err == nil {
		t.Fatal("expected bare org without CRM to return error")
	}
}
