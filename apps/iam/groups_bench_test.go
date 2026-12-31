// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package iam

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// seedIAMGroupBenchTree populates a realistic 4-level nested tree of 16 orgs:
//
//	L0 (1): corp-root (kind="group", billingAccountId="acct_corp_root")
//	L1 (3): dept-ai, dept-infra, dept-labs (kind="group")
//	L2 (6): team-01..team-06 (kind="org")
//	L3 (6): svc-01..svc-06 (kind="org")
func seedIAMGroupBenchTree(b *testing.B, db *sql.DB) {
	b.Helper()
	now := time.Now().UTC().Format(time.RFC3339)

	type row struct {
		slug, kind, parent, display, acct, pm, role string
		shared, cap                                 int64
	}
	nodes := []row{
		{"corp-root", GroupKindGroup, "", "Corp Root", "acct_corp_root", "pm_corp", "", 500000, 100000},
		{"dept-ai", GroupKindGroup, "corp-root", "AI Dept", "", "", MembershipRoleGroup, 0, 40000},
		{"dept-infra", GroupKindGroup, "corp-root", "Infra Dept", "", "", MembershipRoleGroup, 0, 40000},
		{"dept-labs", GroupKindGroup, "corp-root", "Labs Dept", "", "", MembershipRoleGroup, 0, 40000},
		{"team-01", GroupKindOrg, "dept-ai", "Team 01", "", "", MembershipRoleCanonical, 0, 15000},
		{"team-02", GroupKindOrg, "dept-ai", "Team 02", "", "", MembershipRoleCanonical, 0, 15000},
		{"team-03", GroupKindOrg, "dept-infra", "Team 03", "", "", MembershipRoleCanonical, 0, 15000},
		{"team-04", GroupKindOrg, "dept-infra", "Team 04", "", "", MembershipRoleCanonical, 0, 15000},
		{"team-05", GroupKindOrg, "dept-labs", "Team 05", "", "", MembershipRoleCanonical, 0, 15000},
		{"team-06", GroupKindOrg, "dept-labs", "Team 06", "", "", MembershipRoleCanonical, 0, 15000},
		{"svc-01", GroupKindOrg, "team-01", "Service 01", "", "", MembershipRoleCanonical, 0, 5000},
		{"svc-02", GroupKindOrg, "team-02", "Service 02", "", "", MembershipRoleCanonical, 0, 5000},
		{"svc-03", GroupKindOrg, "team-03", "Service 03", "", "", MembershipRoleCanonical, 0, 5000},
		{"svc-04", GroupKindOrg, "team-04", "Service 04", "", "", MembershipRoleCanonical, 0, 5000},
		{"svc-05", GroupKindOrg, "team-05", "Service 05", "", "", MembershipRoleCanonical, 0, 5000},
		{"svc-06", GroupKindOrg, "team-06", "Service 06", "", "", MembershipRoleCanonical, 0, 5000},
	}

	tx, err := db.Begin()
	if err != nil {
		b.Fatalf("begin seed tx: %v", err)
	}
	for _, n := range nodes {
		allows := 0
		if n.kind != GroupKindGroup {
			allows = 1
		}
		if _, err := tx.Exec(`
INSERT INTO org_groups (
	slug, kind, allows_repos, parent_org, display_name,
	billing_account_id, payment_method_ref, shared_credit_cents,
	monthly_cap_cents, sso_policy_json, created_by, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, '{}', 'corp/owner', ?, ?)`,
			n.slug, n.kind, allows, n.parent, n.display, n.acct, n.pm, n.shared, n.cap, now, now,
		); err != nil {
			_ = tx.Rollback()
			b.Fatalf("insert %s: %v", n.slug, err)
		}
		if n.parent != "" {
			if _, err := tx.Exec(`
INSERT INTO org_group_memberships (org_slug, group_slug, role, monthly_cap_cents, attached_by, attached_at)
VALUES (?, ?, ?, ?, 'corp/owner', ?)`,
				n.slug, n.parent, n.role, n.cap, now,
			); err != nil {
				_ = tx.Rollback()
				b.Fatalf("insert membership %s: %v", n.slug, err)
			}
		}
	}
	if _, err := tx.Exec(`INSERT INTO org_group_admins (group_slug, subject, role) VALUES ('corp-root', 'corp/owner', ?)`, GroupRoleOwner); err != nil {
		_ = tx.Rollback()
		b.Fatalf("insert admin: %v", err)
	}
	if err := tx.Commit(); err != nil {
		b.Fatalf("commit seed tx: %v", err)
	}
}

func BenchmarkIAMGroupDescendantTree(b *testing.B) {
	dir := b.TempDir()
	b.Cleanup(closeAllGroupStores)

	app := zip.New(zip.Config{Logger: luxlog.Noop(), DisableStartupMessage: true})
	app.Use(cloud.Bridge())
	mountGroups(app, dir)

	groupStoresMu.Lock()
	st := groupStores[len(groupStores)-1]
	groupStoresMu.Unlock()
	db, err := st.open()
	if err != nil {
		b.Fatalf("open group store: %v", err)
	}
	seedIAMGroupBenchTree(b, db)
	ctx := context.Background()

	// Sub-benchmark 1: Full HTTP GET /v1/iam/groups/corp-root across 16-org 4-level tree.
	b.Run("RootHTTP16Orgs", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			req := httptest.NewRequest(http.MethodGet, "/v1/iam/groups/corp-root", nil)
			req.Header.Set("X-User-Id", "corp/owner")
			req.Header.Set("X-Org-Id", "team-01")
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

	// Sub-benchmark 2: Depth-3 leaf GET as root owner (walks UP 4 levels for auth, depth, and effective billing).
	b.Run("LeafHTTP4Levels", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			req := httptest.NewRequest(http.MethodGet, "/v1/iam/groups/svc-06", nil)
			req.Header.Set("X-User-Id", "corp/owner")
			req.Header.Set("X-Org-Id", "team-01")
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

	// Sub-benchmark 3: Pure SQLite buildGroupDetailTx on 16-org root.
	b.Run("SQLiteRootBuildDetail16Orgs", func(b *testing.B) {
		actor := iamActor{subject: "corp/owner", org: "team-01"}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
			if err != nil {
				b.Fatalf("BeginTx: %v", err)
			}
			ok, err := canReadGroupTx(ctx, tx, "corp-root", actor)
			if err != nil || !ok {
				_ = tx.Rollback()
				b.Fatalf("canReadGroupTx: ok=%v err=%v", ok, err)
			}
			detail, err := buildGroupDetailTx(ctx, tx, "corp-root")
			if err != nil || len(detail.Descendants) != 15 {
				_ = tx.Rollback()
				b.Fatalf("buildGroupDetailTx: desc=%d err=%v", len(detail.Descendants), err)
			}
			_ = tx.Rollback()
		}
	})

	// Sub-benchmark 4: Pure SQLite leaf auth + buildGroupDetailTx (depth 3 -> walks UP 4 levels).
	b.Run("SQLiteLeafDetail4Levels", func(b *testing.B) {
		actor := iamActor{subject: "corp/owner", org: "team-01"}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
			if err != nil {
				b.Fatalf("BeginTx: %v", err)
			}
			ok, err := canReadGroupTx(ctx, tx, "svc-06", actor)
			if err != nil || !ok {
				_ = tx.Rollback()
				b.Fatalf("canReadGroupTx: ok=%v err=%v", ok, err)
			}
			detail, err := buildGroupDetailTx(ctx, tx, "svc-06")
			if err != nil || detail.Depth != 3 || detail.EffectiveBillingOrg != "corp-root" {
				_ = tx.Rollback()
				b.Fatalf("buildGroupDetailTx leaf: detail=%+v err=%v", detail, err)
			}
			_ = tx.Rollback()
		}
	})
}
