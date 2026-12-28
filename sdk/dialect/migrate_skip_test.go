// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package dialect

import (
	"context"
	"database/sql"
	"sync/atomic"
	"testing"

	"hanzo.ai/cloud/sdk/locus"
)

func TestMigrateSkipsPopulatedPostgresWhenBootMigrateDisabled(t *testing.T) {
	orig := bootHooks.Load()
	t.Cleanup(func() { bootHooks.Store(orig) })

	var populated atomic.Bool
	SetBootMigratedHooks(
		func(*sql.DB) bool { return populated.Load() },
		func(*sql.DB) { populated.Store(true) },
	)

	d := Dialect{postgres: true}
	t.Setenv(locus.SkipBootMigrateEnv, "1")

	// When schema is already populated and CLOUD_SKIP_BOOT_MIGRATE=1,
	// Migrate must return nil immediately without touching db or calling fn.
	populated.Store(true)
	called := false
	if err := d.Migrate(context.Background(), nil, func(*sql.Tx) error {
		called = true
		return nil
	}); err != nil {
		t.Fatalf("Migrate(populated): %v", err)
	}
	if called {
		t.Fatal("Migrate invoked fn despite populated schema and CLOUD_SKIP_BOOT_MIGRATE=1")
	}

	// When schema is NOT populated (e.g. a brand-new tenant schema created at
	// runtime), Migrate must NOT skip even with CLOUD_SKIP_BOOT_MIGRATE=1.
	// Passing a nil *sql.DB panics on BeginTx, proving it did not short-circuit.
	populated.Store(false)
	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_ = d.Migrate(context.Background(), nil, func(*sql.Tx) error { return nil })
	}()
	if !panicked {
		t.Fatal("Migrate short-circuited an unpopulated schema; new tenant schemas must still migrate")
	}
}
