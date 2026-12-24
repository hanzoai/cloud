package dialect

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync/atomic"
	"testing"
)

type fakePGDriver struct {
	begins *atomic.Int32
}

func (d fakePGDriver) Open(string) (driver.Conn, error) {
	return &fakePGConn{begins: d.begins}, nil
}

type fakePGConnector struct {
	drv fakePGDriver
}

func (c fakePGConnector) Connect(context.Context) (driver.Conn, error) {
	return &fakePGConn{begins: c.drv.begins}, nil
}
func (c fakePGConnector) Driver() driver.Driver { return c.drv }

type fakePGConn struct {
	begins *atomic.Int32
}

func (c *fakePGConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unsupported") }
func (c *fakePGConn) Close() error                        { return nil }
func (c *fakePGConn) Begin() (driver.Tx, error) {
	c.begins.Add(1)
	return fakePGTx{}, nil
}
func (c *fakePGConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(0), nil
}

type fakePGTx struct{}

func (fakePGTx) Commit() error   { return nil }
func (fakePGTx) Rollback() error { return nil }

func TestMigrateSkipsRepeatDDLAcrossReopenedSchemaFacades(t *testing.T) {
	var begins atomic.Int32
	drv := fakePGDriver{begins: &begins}
	Server(drv)

	poolA := new(int)
	poolB := new(int)
	openFacade := func(pool any, schema string) *sql.DB {
		db := sql.OpenDB(fakePGConnector{drv: drv})
		RegisterMigrationScope(db, pool, schema)
		t.Cleanup(func() { _ = db.Close() })
		return db
	}

	var ran atomic.Int32
	migrateFn := func(tx *sql.Tx) error {
		ran.Add(1)
		return nil
	}

	ctx := context.Background()
	db1 := openFacade(poolA, "s_tenant_1")
	if err := Of(db1).Migrate(ctx, db1, migrateFn); err != nil {
		t.Fatalf("first migrate: %v", err)
	}
	if ran.Load() != 1 || begins.Load() != 1 {
		t.Fatalf("after first migrate: ran=%d begins=%d, want 1/1", ran.Load(), begins.Load())
	}

	// Simulate OrgStore eviction and reopen: brand-new *sql.DB facade bound to
	// the same (poolA, s_tenant_1) must skip BeginTx, advisory lock, and fn.
	db2 := openFacade(poolA, "s_tenant_1")
	if err := Of(db2).Migrate(ctx, db2, migrateFn); err != nil {
		t.Fatalf("reopened migrate: %v", err)
	}
	if ran.Load() != 1 || begins.Load() != 1 {
		t.Fatalf("reopened facade re-ran migration: ran=%d begins=%d, want 1/1", ran.Load(), begins.Load())
	}

	// Different schema on the same pool MUST migrate.
	dbOtherSchema := openFacade(poolA, "s_tenant_2")
	if err := Of(dbOtherSchema).Migrate(ctx, dbOtherSchema, migrateFn); err != nil {
		t.Fatalf("other schema migrate: %v", err)
	}
	if ran.Load() != 2 || begins.Load() != 2 {
		t.Fatalf("other schema: ran=%d begins=%d, want 2/2", ran.Load(), begins.Load())
	}

	// Same schema on a different pool (e.g. separate test Postgres) MUST migrate.
	dbOtherPool := openFacade(poolB, "s_tenant_1")
	if err := Of(dbOtherPool).Migrate(ctx, dbOtherPool, migrateFn); err != nil {
		t.Fatalf("other pool migrate: %v", err)
	}
	if ran.Load() != 3 || begins.Load() != 3 {
		t.Fatalf("other pool: ran=%d begins=%d, want 3/3", ran.Load(), begins.Load())
	}

	// Failed migration MUST NOT be cached.
	var failCalls atomic.Int32
	failingFn := func(tx *sql.Tx) error {
		if failCalls.Add(1) == 1 {
			return errors.New("boom")
		}
		return nil
	}
	if err := Of(db1).Migrate(ctx, db1, failingFn); err == nil {
		t.Fatal("expected first failingFn call to return error")
	}
	if err := Of(db1).Migrate(ctx, db1, failingFn); err != nil {
		t.Fatalf("retry after failed migration should run and succeed: %v", err)
	}
	if failCalls.Load() != 2 {
		t.Fatalf("failCalls=%d, want 2", failCalls.Load())
	}
	// Third call now hits cache.
	if err := Of(db1).Migrate(ctx, db1, failingFn); err != nil {
		t.Fatalf("cached call after success: %v", err)
	}
	if failCalls.Load() != 2 {
		t.Fatalf("failCalls after cache hit=%d, want 2", failCalls.Load())
	}
}
