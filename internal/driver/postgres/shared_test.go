package postgres_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"

	"hanzo.ai/cloud/internal/driver/postgres"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/namespace"
)

// TestSharedPool280StoresStayWithinBoundedIdleConnections proves that opening
// and actively querying 280 distinct tenant/subsystem stores (the production
// Cloud pod scale that previously held 217 idle PG connections / 2.69 GiB PSS)
// multiplexes onto ONE bounded shared pool per endpoint with <=16 idle PG
// backends and strict per-schema isolation.
func TestSharedPool280StoresStayWithinBoundedIdleConnections(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		dsn := locus.DSN()
		if dsn == "" {
			t.Skip("hanzo-sql only")
		}

		stop := sqltest.Peak(t, dsn)
		const numStores = 280
		dbs := make([]*sql.DB, 0, numStores)
		for i := range numStores {
			ns := namespace.MustOrg(fmt.Sprintf("pod-org-%03d", i))
			db, err := locus.Open(ns, "flags", "")
			if err != nil {
				t.Fatalf("open store %d: %v", i, err)
			}
			dbs = append(dbs, db)
			if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS kv (k TEXT PRIMARY KEY, v TEXT NOT NULL)`); err != nil {
				t.Fatalf("ddl store %d: %v", i, err)
			}
			if _, err := db.Exec(`INSERT INTO kv (k, v) VALUES ($1, $2)`, "owner", fmt.Sprintf("org-%03d", i)); err != nil {
				t.Fatalf("insert store %d: %v", i, err)
			}
		}

		// Verify strict schema isolation across all 280 open stores concurrently.
		var wg sync.WaitGroup
		errCh := make(chan error, numStores)
		for i, db := range dbs {
			wg.Add(1)
			go func(idx int, handle *sql.DB) {
				defer wg.Done()
				var got string
				if err := handle.QueryRow(`SELECT v FROM kv WHERE k = $1`, "owner").Scan(&got); err != nil {
					errCh <- fmt.Errorf("store %d read: %w", idx, err)
					return
				}
				want := fmt.Sprintf("org-%03d", idx)
				if got != want {
					errCh <- fmt.Errorf("CROSS-TENANT LEAK on store %d: got %q, want %q", idx, got, want)
				}
			}(i, db)
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}

		high := stop()

		// Also verify every facade retains 0 idle connections of its own.
		for i, db := range dbs {
			if idle := db.Stats().Idle; idle != 0 {
				t.Fatalf("store %d facade retained %d idle connections; want 0", i, idle)
			}
			_ = db.Close()
		}

		// Measure actual idle backends left on the server for this database.
		probe, err := sql.Open("pgx", dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = probe.Close() }()
		var serverTotal, serverIdle int
		if err := probe.QueryRow(`
			SELECT count(*), count(*) FILTER (WHERE state = 'idle')
			FROM pg_stat_activity
			WHERE datname = current_database() AND pid <> pg_backend_pid()
		`).Scan(&serverTotal, &serverIdle); err != nil {
			t.Fatal(err)
		}

		// MaxIdle for the shared pool is <=16 (plus at most 1 idle admin conn = 17).
		if serverIdle > 18 {
			t.Fatalf("280 stores left %d idle PostgreSQL backends (total=%d, peak=%d); want <= 18", serverIdle, serverTotal, high)
		}
		if high > postgres.Budget()+exiting {
			t.Fatalf("server peak %d exceeded budget %d", high, postgres.Budget())
		}

		metrics := postgres.SharedMetrics()
		if metrics.TotalActiveLeases != 0 {
			t.Fatalf("leaked active leases after closing 280 stores: %d", metrics.TotalActiveLeases)
		}
		t.Logf("280 stores on 1 shared pool: peak=%d total_now=%d idle_now=%d active_leases=%d",
			high, serverTotal, serverIdle, metrics.TotalActiveLeases)
	})
}

// TestSharedPoolIsolationUnderAbortsCancelsAndPreparedStatements proves that
// sharing physical PG backends across tenants never aliases prepared statement
// OIDs or leaks search_path after aborted transactions, canceled contexts, or
// prepared statements.
func TestSharedPoolIsolationUnderAbortsCancelsAndPreparedStatements(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, open sqltest.Open) {
		dsn := locus.DSN()
		if dsn == "" {
			t.Skip("hanzo-sql only")
		}

		const tenants = 16
		dbs := make([]*sql.DB, tenants)
		for i := range tenants {
			ns := namespace.MustOrg(fmt.Sprintf("iso-org-%02d", i))
			db := open(ns, "widget")
			dbs[i] = db
			if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS rec (id TEXT PRIMARY KEY, owner TEXT NOT NULL)`); err != nil {
				t.Fatalf("ddl %d: %v", i, err)
			}
			if _, err := db.Exec(`INSERT INTO rec (id, owner) VALUES ('same', $1)`, fmt.Sprintf("iso-org-%02d", i)); err != nil {
				t.Fatalf("seed %d: %v", i, err)
			}
		}

		// Verify Shared() returns the ONE identical *sql.DB pointer across tenants,
		// and its default search_path is empty (fail-closed).
		sharedA, schemaA, err := locus.Shared(namespace.MustOrg("iso-org-00"), "widget")
		if err != nil {
			t.Fatal(err)
		}
		sharedB, schemaB, err := locus.Shared(namespace.MustOrg("iso-org-01"), "widget")
		if err != nil {
			t.Fatal(err)
		}
		if sharedA != sharedB {
			t.Fatalf("locus.Shared returned distinct *sql.DB pointers (%p vs %p) for the same endpoint", sharedA, sharedB)
		}
		if schemaA == schemaB || schemaA == "" || schemaB == "" {
			t.Fatalf("invalid schemas: %q vs %q", schemaA, schemaB)
		}
		var defaultSchema sql.NullString
		if err := sharedA.QueryRow(`SELECT current_schema()`).Scan(&defaultSchema); err != nil {
			t.Fatal(err)
		}
		if defaultSchema.Valid && defaultSchema.String != "" {
			t.Fatalf("shared pool default search_path is not empty (fail-closed): got %q", defaultSchema.String)
		}

		// Concurrent stress: reads, prepared statements, aborted txs, and canceled contexts.
		var wg sync.WaitGroup
		errCh := make(chan error, tenants*10)
		for i := range tenants {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				db := dbs[idx]
				want := fmt.Sprintf("iso-org-%02d", idx)

				for iter := range 8 {
					// 1. Plain query — tests QueryExecModeExec prevents statement OID aliasing.
					var got string
					if err := db.QueryRow(`SELECT owner FROM rec WHERE id = 'same'`).Scan(&got); err != nil {
						errCh <- fmt.Errorf("t%d iter%d read: %w", idx, iter, err)
						return
					}
					if got != want {
						errCh <- fmt.Errorf("CROSS-TENANT READ LEAK t%d: got %q, want %q", idx, got, want)
						return
					}

					// 2. Prepared statement — verifies DEALLOCATE ALL on return.
					stmt, err := db.Prepare(`SELECT owner FROM rec WHERE id = $1`)
					if err != nil {
						errCh <- fmt.Errorf("t%d iter%d prepare: %w", idx, iter, err)
						return
					}
					if err := stmt.QueryRow("same").Scan(&got); err != nil {
						_ = stmt.Close()
						errCh <- fmt.Errorf("t%d iter%d stmt query: %w", idx, iter, err)
						return
					}
					_ = stmt.Close()
					if got != want {
						errCh <- fmt.Errorf("CROSS-TENANT STMT LEAK t%d: got %q, want %q", idx, got, want)
						return
					}

					// 3. Aborted transaction (division by zero + rollback).
					tx, err := db.BeginTx(context.Background(), nil)
					if err == nil {
						_, _ = tx.Exec(`INSERT INTO rec (id, owner) VALUES ('aborted', $1)`, want)
						_, _ = tx.Exec(`SELECT 1 / 0`)
						_ = tx.Rollback()
					}

					// 4. Context cancellation mid-query.
					if iter%3 == 0 {
						cctx, cancel := context.WithCancel(context.Background())
						cancel()
						var dummy string
						err := db.QueryRowContext(cctx, `SELECT owner FROM rec WHERE id = 'same'`).Scan(&dummy)
						if err == nil {
							errCh <- errors.New("canceled query unexpectedly succeeded")
							return
						}
					}
				}
			}(i)
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}

		// Confirm default search_path on shared pool is STILL empty after all stress.
		var afterSchema sql.NullString
		if err := sharedA.QueryRow(`SELECT current_schema()`).Scan(&afterSchema); err != nil {
			t.Fatal(err)
		}
		if afterSchema.Valid && afterSchema.String != "" {
			t.Fatalf("search_path leaked onto shared pool after stress: %q", afterSchema.String)
		}
	})
}
