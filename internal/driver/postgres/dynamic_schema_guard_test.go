// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package postgres_test

import (
	"database/sql"
	"errors"
	"testing"

	"hanzo.ai/cloud/harness/sqltest"
	"hanzo.ai/cloud/internal/driver/postgres"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/namespace"
)

func TestDynamicTenantSchemaGuardBlocksNewAllowsExistingAndSystem(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		dsn := locus.DSN()
		if dsn == "" {
			t.Skip("hanzo-sql only")
		}

		// Seed one pre-existing tenant schema while creation is allowed (dev/test).
		existingNS := namespace.MustOrg("preexisting")
		t.Setenv(locus.DenyDynamicSchemasEnv, "false")
		seedDB, err := locus.Open(existingNS, "flags", "")
		if err != nil {
			t.Fatalf("seed existing tenant schema: %v", err)
		}
		if _, err := seedDB.Exec(`CREATE TABLE IF NOT EXISTS keep_me (id TEXT PRIMARY KEY)`); err != nil {
			t.Fatalf("seed table: %v", err)
		}
		_ = seedDB.Close()

		// Now enable the production/stateless dynamic schema guard.
		t.Setenv(locus.DenyDynamicSchemasEnv, "true")

		// 1. Existing registered s_<hash> schema MUST remain readable/accessible,
		// including from a fresh server entry whose in-process s.made map is cold.
		t.Setenv(locus.Env, dsn+"&application_name=guard-reopen")
		reopened, err := locus.Open(existingNS, "flags", "")
		if err != nil {
			t.Fatalf("reopen existing tenant schema under guard: %v", err)
		}
		var n int
		if err := reopened.QueryRow(`SELECT COUNT(*) FROM keep_me`).Scan(&n); err != nil {
			t.Fatalf("query existing tenant schema under guard: %v", err)
		}
		_ = reopened.Close()

		// 2. Brand-new per-tenant s_<hash> schema MUST be refused across all entry points.
		newNS := namespace.MustOrg("brandnew")
		if _, err := locus.Open(newNS, "flags", ""); !errors.Is(err, locus.ErrDynamicTenantSchemaForbidden) {
			t.Fatalf("locus.Open(new org) = %v, want ErrDynamicTenantSchemaForbidden", err)
		}
		if _, _, err := locus.Shared(newNS, "commerce"); !errors.Is(err, locus.ErrDynamicTenantSchemaForbidden) {
			t.Fatalf("locus.Shared(new org) = %v, want ErrDynamicTenantSchemaForbidden", err)
		}
		if _, err := locus.Described(newNS, "base"); !errors.Is(err, locus.ErrDynamicTenantSchemaForbidden) {
			t.Fatalf("locus.Described(new org) = %v, want ErrDynamicTenantSchemaForbidden", err)
		}

		// Verify pg_namespace was never polluted for the refused tenant.
		refusedSchema, err := postgres.Schema(newNS, "flags")
		if err != nil {
			t.Fatal(err)
		}
		raw, err := sql.Open("pgx", dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = raw.Close() }()
		var exists bool
		if err := raw.QueryRow(`SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname = $1)`, refusedSchema).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if exists {
			t.Fatalf("refused dynamic schema %q was created in pg_namespace", refusedSchema)
		}

		// 3. OpenExisting on an absent org schema returns (nil, false, nil) cleanly.
		gotDB, ok, err := locus.OpenExisting(newNS, "flags", "")
		if err != nil || ok || gotDB != nil {
			t.Fatalf("OpenExisting(absent) = (%v, %v, %v), want (nil, false, nil)", gotDB, ok, err)
		}

		// 4. Platform singleton (namespace.System()) remains allowed.
		sysDB, err := locus.Open(namespace.System(), "gateway", "")
		if err != nil {
			t.Fatalf("locus.Open(System) = %v, want nil", err)
		}
		_ = sysDB.Close()
	})
}
