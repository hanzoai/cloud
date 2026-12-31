// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package billing

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"hanzo.ai/authz"
	"hanzo.ai/cloud/finance"
	credit "hanzo.ai/cloud/money"
	"hanzo.ai/cloud/sdk"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// seedBillingGroupBenchTree populates a realistic 4-level nested tree of 16 orgs:
//
//	L0 (1): corp-root (kind="group", payer configured)
//	L1 (3): dept-ai, dept-infra, dept-labs (kind="group")
//	L2 (6): team-01..team-06 (kind="org")
//	L3 (6): svc-01..svc-06 (kind="org", monthlyCapCents=5000)
func seedBillingGroupBenchTree(b *testing.B, db *sql.DB) []string {
	b.Helper()
	now := time.Now().UTC().Format(time.RFC3339)

	type row struct {
		slug, kind, parent, display, payer, pm string
		shared, cap                            int64
	}
	nodes := []row{
		{"corp-root", BillingKindGroup, "", "Corp Root", "acct_corp_master", "pm_corp_master", 500000, 100000},
		{"dept-ai", BillingKindGroup, "corp-root", "AI Dept", "", "", 0, 40000},
		{"dept-infra", BillingKindGroup, "corp-root", "Infra Dept", "", "", 0, 40000},
		{"dept-labs", BillingKindGroup, "corp-root", "Labs Dept", "", "", 0, 40000},
		{"team-01", BillingKindOrg, "dept-ai", "Team 01", "", "", 0, 15000},
		{"team-02", BillingKindOrg, "dept-ai", "Team 02", "", "", 0, 15000},
		{"team-03", BillingKindOrg, "dept-infra", "Team 03", "", "", 0, 15000},
		{"team-04", BillingKindOrg, "dept-infra", "Team 04", "", "", 0, 15000},
		{"team-05", BillingKindOrg, "dept-labs", "Team 05", "", "", 0, 15000},
		{"team-06", BillingKindOrg, "dept-labs", "Team 06", "", "", 0, 15000},
		{"svc-01", BillingKindOrg, "team-01", "Service 01", "", "", 0, 5000},
		{"svc-02", BillingKindOrg, "team-02", "Service 02", "", "", 0, 5000},
		{"svc-03", BillingKindOrg, "team-03", "Service 03", "", "", 0, 5000},
		{"svc-04", BillingKindOrg, "team-04", "Service 04", "", "", 0, 5000},
		{"svc-05", BillingKindOrg, "team-05", "Service 05", "", "", 0, 5000},
		{"svc-06", BillingKindOrg, "team-06", "Service 06", "", "", 0, 5000},
	}

	tx, err := db.Begin()
	if err != nil {
		b.Fatalf("begin seed tx: %v", err)
	}
	var billableOrgs []string
	for _, n := range nodes {
		if _, err := tx.Exec(`
INSERT INTO billing_groups (
	group_slug, kind, parent_org, display_name, payer_account_id,
	payment_method_ref, shared_credit_cents, monthly_cap_cents, owner_subject, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'corp/owner', ?)`,
			n.slug, n.kind, n.parent, n.display, n.payer, n.pm, n.shared, n.cap, now,
		); err != nil {
			_ = tx.Rollback()
			b.Fatalf("insert %s: %v", n.slug, err)
		}
		if n.kind != BillingKindGroup {
			billableOrgs = append(billableOrgs, n.slug)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatalf("commit seed tx: %v", err)
	}
	return billableOrgs
}

func BenchmarkBillingGroupSubtreeSummary(b *testing.B) {
	dataDir := b.TempDir()
	finDir := b.TempDir()
	b.Setenv("CLOUD_DATA_DIR", dataDir)
	b.Cleanup(closeAllBillingGroupStores)

	fin := finance.New(finance.Local(finDir, testMaster))
	finance.Publish(fin)
	b.Cleanup(func() { finance.Publish(nil) })

	app := zip.New(zip.Config{Logger: luxlog.Noop(), DisableStartupMessage: true})
	app.Use(cloud.Bridge())
	if err := Use(app, cloud.Deps{}); err != nil {
		b.Fatalf("Use billing: %v", err)
	}

	billingGroupStoresMu.Lock()
	st := billingGroupStores[len(billingGroupStores)-1]
	billingGroupStoresMu.Unlock()
	db, err := st.open()
	if err != nil {
		b.Fatalf("open billing group store: %v", err)
	}

	billableOrgs := seedBillingGroupBenchTree(b, db)
	ctx := context.Background()
	for _, org := range billableOrgs {
		if _, err := fin.Deposit(ctx, credit.DepositInput{
			Org: org, Subject: org, Amount: credit.FromCents(100000), Currency: "usd", Ref: "seed-" + org,
		}); err != nil {
			b.Fatalf("deposit %s: %v", org, err)
		}
		for i := 0; i < 3; i++ {
			if err := fin.RecordUsage(ctx, credit.UsageInput{
				Org: org, Subject: org, Amount: credit.FromCents(125), Currency: "usd",
				Ref: fmt.Sprintf("u-%s-%d", org, i),
			}); err != nil {
				b.Fatalf("record usage %s/%d: %v", org, i, err)
			}
		}
	}

	// Sub-benchmark 1: Full HTTP GET /v1/billing/groups/corp-root/summary across 16-org 4-level tree.
	b.Run("RootHTTP16Orgs", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			req := httptest.NewRequest(http.MethodGet, "/v1/billing/groups/corp-root/summary", nil)
			req.Header.Set("X-User-Id", "admin/z")
			req.Header.Set("X-Org-Id", authz.AdminOrg)
			req.Header.Set("X-User-IsAdmin", "true")
			resp, err := app.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
			if err != nil {
				b.Fatalf("app.Test: %v", err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				b.Fatalf("status = %d, want 200", resp.StatusCode)
			}
		}
	})

	// Sub-benchmark 2: Depth-3 leaf summary as non-super owner (walks UP 4 levels for auth + payer).
	b.Run("LeafPayerWalk4Levels", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			req := httptest.NewRequest(http.MethodGet, "/v1/billing/groups/svc-06/summary", nil)
			req.Header.Set("X-User-Id", "corp/owner")
			req.Header.Set("X-Org-Id", "svc-06")
			resp, err := app.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
			if err != nil {
				b.Fatalf("app.Test: %v", err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				b.Fatalf("status = %d, want 200", resp.StatusCode)
			}
		}
	})

	// Sub-benchmark 3: Pure SQLite subtree traversal + effective payer walk on 16-org 4-level tree.
	b.Run("SQLiteSubtreeAndPayer16Orgs", func(b *testing.B) {
		actor := billingActor{sub: "corp/owner", org: "corp-root"}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
			if err != nil {
				b.Fatalf("BeginTx: %v", err)
			}
			rootNode, exists, err := loadBillingNodeTx(ctx, tx, "corp-root")
			if err != nil || !exists {
				_ = tx.Rollback()
				b.Fatalf("loadBillingNodeTx: exists=%v err=%v", exists, err)
			}
			ok, err := canReadBillingGroupTx(ctx, tx, "corp-root", actor)
			if err != nil || !ok {
				_ = tx.Rollback()
				b.Fatalf("canReadBillingGroupTx: ok=%v err=%v", ok, err)
			}
			subtree, _, err := collectBillingSubtreeTx(ctx, tx, rootNode)
			if err != nil || len(subtree) != 16 {
				_ = tx.Rollback()
				b.Fatalf("collectBillingSubtreeTx: len=%d err=%v", len(subtree), err)
			}
			payerOrg, _, _, _, err := resolveEffectivePayerTx(ctx, tx, "svc-06")
			if err != nil || payerOrg != "corp-root" {
				_ = tx.Rollback()
				b.Fatalf("resolveEffectivePayerTx: payerOrg=%q err=%v", payerOrg, err)
			}
			_ = tx.Rollback()
		}
	})

	// Sub-benchmark 4: Fallback ReceiptLog rollup across 16-org subtree when finance is absent.
	b.Run("ReceiptLogFallback16Orgs", func(b *testing.B) {
		sk, err := GenerateReceiptSignerKey()
		if err != nil {
			b.Fatalf("GenerateReceiptSignerKey: %v", err)
		}
		rlog := NewReceiptLog(nil)
		now := time.Now().UTC()
		startUnix := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).Unix()
		var fence uint64 = 1
		for _, org := range billableOrgs {
			for j := 0; j < 3; j++ {
				env := ReceiptEnvelopeV1{
					ProtocolVersion:    ReceiptProtocolVersionV1,
					ServiceKind:        ServiceCompute,
					NetworkID:          "hanzo-mainnet",
					OrgID:              org,
					ProviderID:         "provider-dgx",
					JobID:              fmt.Sprintf("job-%s-%d", org, j),
					LeaseKey:           fmt.Sprintf("/hanzo/ha/compute/%s/%d", org, j),
					FencingToken:       fence,
					InputCommitment:    SHA3Commitment([]byte(fmt.Sprintf("in-%s-%d", org, j))),
					OutputCommitment:   SHA3Commitment([]byte(fmt.Sprintf("out-%s-%d", org, j))),
					WorkloadCommitment: SHA3Commitment([]byte("wl-compute")),
					Outcome:            OutcomeSucceeded,
					Pricing:            ReceiptPricing{Currency: "usd", AmountDecimal: "1.25", PayerAccount: org},
					Finality:           FinalityRecorded,
					IssuedAt:           now,
				}
				if err := env.SignMLDSA65(sk, "bench-key"); err != nil {
					b.Fatalf("SignMLDSA65: %v", err)
				}
				if _, err := rlog.Ingest(ctx, env, ReceiptIngestOptions{RequireSignature: true, TrustedPublicKey: sk.PublicKey()}); err != nil {
					b.Fatalf("Ingest: %v", err)
				}
				fence++
			}
		}

		prevFin := finance.Current()
		finance.Publish(nil)
		b.Cleanup(func() { finance.Publish(prevFin) })

		o := ops{s: &cloud.Service[state]{State: state{groups: st, receipts: rlog}}}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			var total credit.Amount
			var cnt int
			for _, org := range billableOrgs {
				amt, n, err := o.readOrgUsageTotals(ctx, org, startUnix)
				if err != nil {
					b.Fatalf("readOrgUsageTotals(%s): %v", org, err)
				}
				total = total.Add(amt)
				cnt += n
			}
			if cnt != len(billableOrgs)*3 || total.Cents() != int64(len(billableOrgs)*3*125) {
				b.Fatalf("unexpected totals: cnt=%d cents=%d", cnt, total.Cents())
			}
		}
	})
}
