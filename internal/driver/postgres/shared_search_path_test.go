package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ormpool "hanzo.ai/orm/pool"
)

// fakeSharedPGServer simulates a pooled PostgreSQL backend implementing
// sharedBackend so search_path caching, fail-closed direct Shared() resets,
// prepared-statement DEALLOCATE ALL, dirty discards, and benchmarks can run
// deterministically under -race without a live Postgres server.
type fakeSharedPGServer struct {
	setOps         atomic.Int64
	resetOps       atomic.Int64
	deallocOps     atomic.Int64
	queryOps       atomic.Int64
	dials          atomic.Int64
	closes         atomic.Int64
	failNextReset  atomic.Int64
	execOverhead   time.Duration
}

func (s *fakeSharedPGServer) Connect(context.Context) (driver.Conn, error) {
	s.dials.Add(1)
	return &fakeSharedBackend{srv: s}, nil
}

func (s *fakeSharedPGServer) Driver() driver.Driver { return fakeSharedDriver{s} }

type fakeSharedDriver struct{ srv *fakeSharedPGServer }

func (d fakeSharedDriver) Open(string) (driver.Conn, error) {
	return d.srv.Connect(context.Background())
}

type fakeSharedBackend struct {
	srv *fakeSharedPGServer

	mu            sync.Mutex
	closed        bool
	inTx          bool
	sharedSchema  string // tracked driver-side (mirrors slotConn.sharedSchema)
	serverSchema  string // actual search_path on simulated PG session
}

var _ sharedBackend = (*fakeSharedBackend)(nil)

func (b *fakeSharedBackend) isBackendHealthy() bool {
	b.mu.Lock()
	ok := !b.closed && !b.inTx
	b.mu.Unlock()
	return ok
}

func (b *fakeSharedBackend) currentSharedSchema() string {
	b.mu.Lock()
	s := b.sharedSchema
	b.mu.Unlock()
	return s
}

func (b *fakeSharedBackend) setSharedSchema(quoted string) {
	b.mu.Lock()
	b.sharedSchema = quoted
	b.mu.Unlock()
}

func (b *fakeSharedBackend) execInternal(ctx context.Context, query string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.srv.execOverhead > 0 {
		time.Sleep(b.srv.execOverhead)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return driver.ErrBadConn
	}
	switch {
	case query == "SET search_path = ''":
		if b.srv.failNextReset.Load() > 0 && b.srv.failNextReset.Add(-1) >= 0 {
			return errors.New("simulated reset failure")
		}
		b.srv.resetOps.Add(1)
		b.serverSchema = ""
	case strings.HasPrefix(query, "SET search_path = "):
		b.srv.setOps.Add(1)
		b.serverSchema = strings.TrimPrefix(query, "SET search_path = ")
	case query == "DEALLOCATE ALL":
		b.srv.deallocOps.Add(1)
	default:
		return fmt.Errorf("unexpected internal sql: %q", query)
	}
	return nil
}

func (b *fakeSharedBackend) IsValid() bool {
	return b.isBackendHealthy()
}

// ResetSession mirrors slotConn.ResetSession: direct Shared() checkouts lazily
// reset search_path = '' (failing closed with driver.ErrBadConn on error), while
// multiplexed schemaConnector checkouts keep the cached search_path.
func (b *fakeSharedBackend) ResetSession(ctx context.Context) error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return driver.ErrBadConn
	}
	needReset := b.sharedSchema != "" && !isSchemaCheckout(ctx)
	b.mu.Unlock()
	if needReset {
		if !b.isBackendHealthy() {
			return driver.ErrBadConn
		}
		if err := b.execInternal(ctx, "SET search_path = ''"); err != nil || !b.isBackendHealthy() {
			return driver.ErrBadConn
		}
		b.setSharedSchema("")
	}
	return nil
}

func (b *fakeSharedBackend) Close() error {
	b.mu.Lock()
	if !b.closed {
		b.closed = true
		b.srv.closes.Add(1)
	}
	b.mu.Unlock()
	return nil
}

func (b *fakeSharedBackend) Prepare(q string) (driver.Stmt, error) {
	return b.PrepareContext(context.Background(), q)
}

func (b *fakeSharedBackend) PrepareContext(ctx context.Context, _ string) (driver.Stmt, error) {
	if !b.isBackendHealthy() {
		return nil, driver.ErrBadConn
	}
	return &fakeSharedStmt{b: b}, nil
}

func (b *fakeSharedBackend) Begin() (driver.Tx, error) {
	return b.BeginTx(context.Background(), driver.TxOptions{})
}

func (b *fakeSharedBackend) BeginTx(ctx context.Context, _ driver.TxOptions) (driver.Tx, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, driver.ErrBadConn
	}
	b.inTx = true
	return &fakeSharedTx{b: b}, nil
}

func (b *fakeSharedBackend) Ping(ctx context.Context) error {
	if !b.isBackendHealthy() {
		return driver.ErrBadConn
	}
	return nil
}

func (b *fakeSharedBackend) CheckNamedValue(*driver.NamedValue) error { return nil }

func (b *fakeSharedBackend) ExecContext(ctx context.Context, _ string, _ []driver.NamedValue) (driver.Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.srv.queryOps.Add(1)
	return driver.RowsAffected(1), nil
}

func (b *fakeSharedBackend) QueryContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.srv.queryOps.Add(1)
	b.mu.Lock()
	cur := b.serverSchema
	b.mu.Unlock()
	return &fakeSchemaRows{schema: cur}, nil
}

type fakeSharedStmt struct{ b *fakeSharedBackend }

func (s *fakeSharedStmt) Close() error  { return nil }
func (s *fakeSharedStmt) NumInput() int { return 0 }
func (s *fakeSharedStmt) Exec([]driver.Value) (driver.Result, error) {
	s.b.srv.queryOps.Add(1)
	return driver.RowsAffected(1), nil
}
func (s *fakeSharedStmt) Query([]driver.Value) (driver.Rows, error) {
	s.b.srv.queryOps.Add(1)
	s.b.mu.Lock()
	cur := s.b.serverSchema
	s.b.mu.Unlock()
	return &fakeSchemaRows{schema: cur}, nil
}

type fakeSharedTx struct{ b *fakeSharedBackend }

func (t *fakeSharedTx) Commit() error {
	t.b.mu.Lock()
	t.b.inTx = false
	t.b.mu.Unlock()
	return nil
}

func (t *fakeSharedTx) Rollback() error {
	t.b.mu.Lock()
	t.b.inTx = false
	t.b.mu.Unlock()
	return nil
}

type fakeSchemaRows struct {
	schema string
	done   bool
}

func (r *fakeSchemaRows) Columns() []string { return []string{"current_schema"} }
func (r *fakeSchemaRows) Close() error      { return nil }
func (r *fakeSchemaRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = r.schema
	return nil
}

func newFakeSharedManagedPool(t testing.TB, srv *fakeSharedPGServer, maxOpen, maxIdle int) (*ormpool.Registry, *ormpool.ManagedPool) {
	t.Helper()
	reg, err := ormpool.NewRegistry(ormpool.Config{
		MaxOpenConns:      maxOpen,
		MaxIdleConns:      maxIdle,
		ConnMaxIdleTime:   time.Minute,
		ConnMaxLifetime:   5 * time.Minute,
		AcquireTimeout:    time.Second,
		MaxWaiters:        64,
		MaxConnsPerTenant: maxOpen,
		IdlePoolTTL:       -1,
		Open: func(ormpool.Key) (*sql.DB, error) {
			return sql.OpenDB(srv), nil
		},
	})
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	key, err := ormpool.KeyFromDSN("postgres://cloud:test@127.0.0.1:5435/cloud?sslmode=disable", "shared-cache-test")
	if err != nil {
		t.Fatalf("key from dsn: %v", err)
	}
	mp, err := reg.Get(key)
	if err != nil {
		t.Fatalf("registry get: %v", err)
	}
	return reg, mp
}

func TestSchemaConnCachesSearchPathAcrossSameSchemaBurst(t *testing.T) {
	srv := &fakeSharedPGServer{}
	reg, mp := newFakeSharedManagedPool(t, srv, 4, 2)
	dbA := multiplexedPool(mp, "s_alpha")
	defer dbA.Close()

	const n = 50
	for i := range n {
		var got string
		if err := dbA.QueryRow(`SELECT current_schema()`).Scan(&got); err != nil {
			t.Fatalf("query %d: %v", i, err)
		}
		if got != `"s_alpha"` {
			t.Fatalf("query %d: schema = %q, want %q", i, got, `"s_alpha"`)
		}
	}

	if sets := srv.setOps.Load(); sets != 1 {
		t.Fatalf("SET search_path count = %d for %d same-schema queries, want 1", sets, n)
	}
	if resets := srv.resetOps.Load(); resets != 0 {
		t.Fatalf("RESET search_path count = %d on multiplexed Close(), want 0", resets)
	}
	if active := reg.Metrics().TotalActiveLeases; active != 0 {
		t.Fatalf("leaked active leases = %d, want 0", active)
	}
}

func TestSchemaConnSwitchesSchemaWithoutResetRoundTrip(t *testing.T) {
	srv := &fakeSharedPGServer{}
	_, mp := newFakeSharedManagedPool(t, srv, 1, 1)
	dbA := multiplexedPool(mp, "s_alpha")
	defer dbA.Close()
	dbB := multiplexedPool(mp, "s_beta")
	defer dbB.Close()

	for i := range 10 {
		var gotA, gotB string
		if err := dbA.QueryRow(`SELECT current_schema()`).Scan(&gotA); err != nil {
			t.Fatalf("iter %d A: %v", i, err)
		}
		if gotA != `"s_alpha"` {
			t.Fatalf("iter %d A: got %q", i, gotA)
		}
		if err := dbB.QueryRow(`SELECT current_schema()`).Scan(&gotB); err != nil {
			t.Fatalf("iter %d B: %v", i, err)
		}
		if gotB != `"s_beta"` {
			t.Fatalf("iter %d B: got %q", i, gotB)
		}
	}

	if resets := srv.resetOps.Load(); resets != 0 {
		t.Fatalf("RESET search_path count = %d during schema switches, want 0", resets)
	}
	if sets := srv.setOps.Load(); sets != 20 {
		t.Fatalf("SET search_path count = %d for 20 alternating queries, want 20 (1 per switch, 0 resets)", sets)
	}
}

func TestSharedPoolDirectCheckoutResetsSearchPathFailClosed(t *testing.T) {
	srv := &fakeSharedPGServer{}
	_, mp := newFakeSharedManagedPool(t, srv, 1, 1)
	dbA := multiplexedPool(mp, "s_tenant_a")
	defer dbA.Close()

	var got string
	if err := dbA.QueryRow(`SELECT current_schema()`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != `"s_tenant_a"` {
		t.Fatalf("multiplexed got %q, want %q", got, `"s_tenant_a"`)
	}
	if srv.resetOps.Load() != 0 {
		t.Fatalf("expected 0 resets before direct checkout, got %d", srv.resetOps.Load())
	}

	// Direct Shared() caller MUST see empty search_path (fail-closed) via lazy ResetSession.
	var direct string
	if err := mp.DB().QueryRow(`SELECT current_schema()`).Scan(&direct); err != nil {
		t.Fatal(err)
	}
	if direct != "" {
		t.Fatalf("CROSS-TENANT LEAK: direct Shared() query saw search_path %q, want empty", direct)
	}
	if srv.resetOps.Load() != 1 {
		t.Fatalf("expected 1 lazy reset on transition to direct checkout, got %d", srv.resetOps.Load())
	}

	// Subsequent direct Shared() query pays 0 resets because sharedSchema is already "".
	if err := mp.DB().QueryRow(`SELECT current_schema()`).Scan(&direct); err != nil {
		t.Fatal(err)
	}
	if direct != "" || srv.resetOps.Load() != 1 {
		t.Fatalf("second direct query: schema=%q resets=%d, want empty / 1", direct, srv.resetOps.Load())
	}
}

func TestSharedPoolDirectResetFailureDiscardsBackendFailClosed(t *testing.T) {
	srv := &fakeSharedPGServer{}
	_, mp := newFakeSharedManagedPool(t, srv, 2, 1)
	dbA := multiplexedPool(mp, "s_tenant_a")
	defer dbA.Close()

	var got string
	if err := dbA.QueryRow(`SELECT current_schema()`).Scan(&got); err != nil {
		t.Fatal(err)
	}

	// Fail the lazy SET search_path = '' inside ResetSession. database/sql must
	// discard the dirty backend and dial a clean one with search_path == "".
	srv.failNextReset.Store(1)
	var direct string
	if err := mp.DB().QueryRow(`SELECT current_schema()`).Scan(&direct); err != nil {
		t.Fatalf("direct query after reset failure: %v", err)
	}
	if direct != "" {
		t.Fatalf("direct query after reset failure saw %q, want empty", direct)
	}
	if srv.closes.Load() < 1 || srv.dials.Load() < 2 {
		t.Fatalf("expected failed backend to be discarded and redialed: closes=%d dials=%d", srv.closes.Load(), srv.dials.Load())
	}
}

func TestSchemaConnPreparedDeallocatesAndConcurrentRaceIsolation(t *testing.T) {
	srv := &fakeSharedPGServer{}
	reg, mp := newFakeSharedManagedPool(t, srv, 4, 4)

	// Prepared statement still executes DEALLOCATE ALL on Close without resetting search_path.
	dbPrep := multiplexedPool(mp, "s_prep")
	defer dbPrep.Close()
	stmt, err := dbPrep.Prepare(`SELECT current_schema()`)
	if err != nil {
		t.Fatal(err)
	}
	var got string
	if err := stmt.QueryRow().Scan(&got); err != nil {
		t.Fatal(err)
	}
	_ = stmt.Close()
	if got != `"s_prep"` || srv.deallocOps.Load() < 1 || srv.resetOps.Load() != 0 {
		t.Fatalf("prepared path: schema=%q dealloc=%d reset=%d", got, srv.deallocOps.Load(), srv.resetOps.Load())
	}

	// Concurrent multi-tenant + direct Shared() callers under -race.
	const tenants = 12
	dbs := make([]*sql.DB, tenants)
	for i := range tenants {
		dbs[i] = multiplexedPool(mp, fmt.Sprintf("s_t%02d", i))
		defer dbs[i].Close()
	}
	var wg sync.WaitGroup
	errCh := make(chan error, tenants*16)
	for i := range tenants {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			want := fmt.Sprintf(`"s_t%02d"`, idx)
			for iter := range 25 {
				var s string
				if err := dbs[idx].QueryRow(`SELECT current_schema()`).Scan(&s); err != nil {
					errCh <- fmt.Errorf("tenant %d iter %d: %w", idx, iter, err)
					return
				}
				if s != want {
					errCh <- fmt.Errorf("CROSS-TENANT LEAK tenant %d: got %q want %q", idx, s, want)
					return
				}
				if iter%5 == 0 {
					var d string
					if err := mp.DB().QueryRow(`SELECT current_schema()`).Scan(&d); err != nil {
						errCh <- fmt.Errorf("direct iter %d: %w", iter, err)
						return
					}
					if d != "" {
						errCh <- fmt.Errorf("DIRECT LEAK: got %q want empty", d)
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
	if active := reg.Metrics().TotalActiveLeases; active != 0 {
		t.Fatalf("leaked active leases = %d", active)
	}
}

// BenchmarkSchemaConnSearchPathCaching measures the per-query CPU and simulated
// loopback round-trip savings of caching search_path on idle shared backends vs
// eager SET + RESET on every query (the prior behavior).
func BenchmarkSchemaConnSearchPathCaching(b *testing.B) {
	b.Run("cached_same_schema", func(b *testing.B) {
		srv := &fakeSharedPGServer{}
		_, mp := newFakeSharedManagedPool(b, srv, 4, 4)
		db := multiplexedPool(mp, "s_bench")
		defer db.Close()
		var got string
		if err := db.QueryRow(`SELECT current_schema()`).Scan(&got); err != nil {
			b.Fatal(err)
		}
		srv.setOps.Store(0)
		srv.resetOps.Store(0)
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := db.QueryRow(`SELECT current_schema()`).Scan(&got); err != nil {
				b.Fatal(err)
			}
		}
		b.StopTimer()
		b.ReportMetric(float64(srv.setOps.Load()+srv.resetOps.Load())/float64(b.N), "search_path_ops/op")
	})

	b.Run("eager_set_and_reset_baseline", func(b *testing.B) {
		srv := &fakeSharedPGServer{}
		_, mp := newFakeSharedManagedPool(b, srv, 4, 4)
		db := multiplexedPool(mp, "s_bench")
		defer db.Close()
		ctx := context.Background()
		var got string
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := db.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&got); err != nil {
				b.Fatal(err)
			}
			// Simulate prior eager RESET on Close by forcing a direct reset round-trip.
			if err := mp.DB().QueryRowContext(ctx, `SELECT current_schema()`).Scan(&got); err != nil {
				b.Fatal(err)
			}
		}
		b.StopTimer()
		b.ReportMetric(float64(srv.setOps.Load()+srv.resetOps.Load())/float64(b.N), "search_path_ops/op")
	})
}
