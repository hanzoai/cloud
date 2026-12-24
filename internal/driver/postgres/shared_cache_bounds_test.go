package postgres

import (
	"testing"

	"github.com/hanzoai/pgx/v5"
	ormpool "hanzo.ai/orm/pool"
)

func TestBoundConnCaches(t *testing.T) {
	// Nil is a safe no-op.
	boundConnCaches(nil)

	cfg, err := pgx.ParseConfig("postgres://user:pass@127.0.0.1:5432/cloud?sslmode=disable")
	if err != nil {
		t.Fatalf("pgx.ParseConfig: %v", err)
	}
	if cfg.StatementCacheCapacity == 0 {
		t.Fatalf("expected pgx default StatementCacheCapacity > 0, got %d", cfg.StatementCacheCapacity)
	}
	if cfg.DescriptionCacheCapacity <= defaultDescriptionCacheCapacity {
		t.Fatalf("expected pgx default DescriptionCacheCapacity > %d, got %d", defaultDescriptionCacheCapacity, cfg.DescriptionCacheCapacity)
	}

	boundConnCaches(cfg)
	if cfg.StatementCacheCapacity != 0 {
		t.Fatalf("StatementCacheCapacity = %d, want 0", cfg.StatementCacheCapacity)
	}
	if cfg.DescriptionCacheCapacity != 64 {
		t.Fatalf("DescriptionCacheCapacity = %d, want 64", cfg.DescriptionCacheCapacity)
	}
	if cfg.DefaultQueryExecMode != pgx.QueryExecModeDescribeExec {
		t.Fatalf("DefaultQueryExecMode = %v, want QueryExecModeDescribeExec when statement cache disabled", cfg.DefaultQueryExecMode)
	}
}

func TestOpenSharedAndTenantPoolBoundCaches(t *testing.T) {
	dsn := "postgres://user:pass@127.0.0.1:5432/cache_bounds_test?sslmode=disable"
	base, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("pgx.ParseConfig: %v", err)
	}

	const sharedClass = "test-cache-bounds-shared"
	if _, err := openSharedPool(dsn, sharedClass, base, pgx.QueryExecModeDescribeExec); err != nil {
		t.Fatalf("openSharedPool: %v", err)
	}
	sharedKey, err := ormpool.KeyFromDSN(dsn, sharedClass)
	if err != nil {
		t.Fatalf("KeyFromDSN(shared): %v", err)
	}

	sharedCfgsMu.Lock()
	gotShared := sharedCfgs[sharedKey]
	sharedCfgsMu.Unlock()
	if gotShared == nil {
		t.Fatalf("missing registered shared config for %s", sharedKey)
	}
	if gotShared.DefaultQueryExecMode != pgx.QueryExecModeDescribeExec {
		t.Fatalf("shared DefaultQueryExecMode = %v, want QueryExecModeDescribeExec", gotShared.DefaultQueryExecMode)
	}
	if gotShared.StatementCacheCapacity != 0 {
		t.Fatalf("shared StatementCacheCapacity = %d, want 0", gotShared.StatementCacheCapacity)
	}
	if gotShared.DescriptionCacheCapacity != 64 {
		t.Fatalf("shared DescriptionCacheCapacity = %d, want 64", gotShared.DescriptionCacheCapacity)
	}

	if _, err := openTenantPool(dsn, "cache-bounds-app"); err != nil {
		t.Fatalf("openTenantPool: %v", err)
	}
	tenantKey, err := ormpool.KeyFromDSN(dsn, "tenant:cache-bounds-app")
	if err != nil {
		t.Fatalf("KeyFromDSN(tenant): %v", err)
	}

	sharedCfgsMu.Lock()
	gotTenant := sharedCfgs[tenantKey]
	sharedCfgsMu.Unlock()
	if gotTenant == nil {
		t.Fatalf("missing registered tenant config for %s", tenantKey)
	}
	if gotTenant.DefaultQueryExecMode != pgx.QueryExecModeDescribeExec {
		t.Fatalf("tenant DefaultQueryExecMode = %v, want QueryExecModeDescribeExec", gotTenant.DefaultQueryExecMode)
	}
	if gotTenant.StatementCacheCapacity != 0 {
		t.Fatalf("tenant StatementCacheCapacity = %d, want 0", gotTenant.StatementCacheCapacity)
	}
	if gotTenant.DescriptionCacheCapacity != 64 {
		t.Fatalf("tenant DescriptionCacheCapacity = %d, want 64", gotTenant.DescriptionCacheCapacity)
	}
}
