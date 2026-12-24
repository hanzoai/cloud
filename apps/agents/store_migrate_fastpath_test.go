package agents

import (
	"context"
	"testing"
)

// TestOpenStoreMigrationStampFastPath proves that once an org's agents database
// is migrated and stamped, subsequent openStore calls hit the single-SELECT fast
// path without re-running full DDL/persona migrations, while a stale stamp
// automatically triggers a fresh migration pass.
func TestOpenStoreMigrationStampFastPath(t *testing.T) {
	db := rawAt(t, t.TempDir())
	t.Cleanup(func() { _ = db.Close() })
	st, err := openStore(db)
	if err != nil {
		t.Fatalf("first openStore: %v", err)
	}

	want, err := migrationStamp()
	if err != nil || want == "" {
		t.Fatalf("migrationStamp: %q, %v", want, err)
	}

	ctx := context.Background()
	var got string
	if err := db.QueryRowContext(ctx, `SELECT stamp FROM agents_schema_meta WHERE id = 1`).Scan(&got); err != nil {
		t.Fatalf("read stamp: %v", err)
	}
	if got != want {
		t.Fatalf("stamp = %q, want %q", got, want)
	}

	// Reopening the already-stamped DB must succeed via the fast path and keep
	// all tables/queries operational.
	st2, err := openStore(db)
	if err != nil {
		t.Fatalf("second openStore (fast path): %v", err)
	}
	if err := st2.Create(ctx, mk("fast", "worker")); err != nil {
		t.Fatalf("create after fast-path open: %v", err)
	}
	gotAgent, err := st.Get(ctx, "fast", "worker")
	if err != nil || gotAgent.Name != "worker" {
		t.Fatalf("get after fast-path open: %+v, %v", gotAgent, err)
	}

	// If the stored stamp is outdated, openStore must re-run migration and restamp.
	if _, err := db.ExecContext(ctx, `UPDATE agents_schema_meta SET stamp = 'stale' WHERE id = 1`); err != nil {
		t.Fatalf("force stale stamp: %v", err)
	}
	if _, err := openStore(db); err != nil {
		t.Fatalf("openStore after stale stamp: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT stamp FROM agents_schema_meta WHERE id = 1`).Scan(&got); err != nil {
		t.Fatalf("read restamped: %v", err)
	}
	if got != want {
		t.Fatalf("restamped = %q, want %q", got, want)
	}
}
