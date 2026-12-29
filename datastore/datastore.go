package datastore

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"hanzo.ai/backoff"

	dsdriver "hanzo.ai/cloud/internal/driver/datastore"
	"hanzo.ai/cloud/internal/driver/pq"
	cloudzt "hanzo.ai/cloud/sdk/zt"
	ormds "hanzo.ai/orm/datastore"
)

func init() {
	ormds.RegisterZTDialer(cloudzt.DialContext)
}

// warehouseClient is the narrow internal contract implemented by both
// hanzo.ai/orm/datastore.Conn (native :9000 / HTTP :8123) and zapWarehouse
// (Pure-PQ mTLS 1.3 ZAP :9996).
type warehouseClient interface {
	Ready() bool
	Wait(ctx context.Context) error
	Query(ctx context.Context, query string, args ...any) ([]map[string]any, error)
	Exec(ctx context.Context, stmt string, args ...any) error
}

var (
	once sync.Once
	conn warehouseClient
)

// open returns the process's warehouse connection, establishing it on first
// call. Every exported function funnels through it, so "the connection" has one
// definition and one construction site.
//
// When DATASTORE_ZAP_ADDR / DATASTORE_ZAP_URL is set, or DATASTORE_ADDR /
// DATASTORE_URL targets an internal Hanzo Datastore endpoint (datastore.zt,
// datastore.hanzo.svc*, :9996) or zap*:// scheme, the warehouse speaks Pure-PQ
// mTLS 1.3 ZAP (:9996) by default. Loopback/dev endpoints stay on
// hanzo.ai/orm/datastore unless HANZO_ZAP_REQUIRE_PQ=true (which fails closed).
func open() warehouseClient {
	once.Do(func() {
		cfg := ormds.Env()
		if z := dsdriver.ExplicitZAPAddr(); z != "" {
			cfg.Addr = z
		} else if cfg.Addr == "" {
			cfg.Addr = strings.TrimSpace(os.Getenv("DATASTORE_URL"))
		}
		conn = openForConfig(cfg)
	})
	return conn
}

func openForConfig(cfg ormds.Config) warehouseClient {
	origCfg := cfg
	if zapAddr, ok := dsdriver.InternalZAPEndpoint(cfg.Addr); ok {
		cfg.Addr = zapAddr
		if dsdriver.IsZAPURL(origCfg.Addr) {
			return openZAPWarehouse(cfg)
		}
		return openZAPWarehouseWithFallback(cfg, origCfg)
	}
	if dsdriver.NeedsTLS(cfg.Addr, dsdriver.TLSOptions{Role: "cloud"}) {
		return openMTLSWarehouse(cfg)
	}
	if strings.TrimSpace(cfg.Addr) != "" && pq.RequirePQ() {
		log := cfg.Log
		if log == nil {
			log = slog.Default()
		}
		log.Error("datastore plaintext refused (fail-closed)", "addr", cfg.Addr, "err", pq.ErrPQRequired)
		return &zapWarehouse{log: log, disabled: true, ready: make(chan struct{}), stop: make(chan struct{})}
	}
	return ormds.Open(cfg)
}

// Configured reports whether any Hanzo Datastore endpoint env var
// (DATASTORE_ZAP_ADDR, DATASTORE_ZAP_URL, DATASTORE_ADDR, or DATASTORE_URL) is set.
func Configured() bool {
	if dsdriver.ExplicitZAPAddr() != "" {
		return true
	}
	return strings.TrimSpace(os.Getenv("DATASTORE_ADDR")) != "" ||
		strings.TrimSpace(os.Getenv("DATASTORE_URL")) != ""
}

// Connect starts the connection now rather than at the first call that needs
// it. It never blocks. A subsystem calls it at mount so its first request finds
// a dial already under way instead of the one that request itself began.
func Connect() { open() }

// Ready reports whether the warehouse is reachable. Read paths gate on it to
// return an honest gap rather than zeroes, and write paths to skip an insert
// that would be lost. It is assignable as a bare func() bool.
func Ready() bool { return open().Ready() }

// Query runs a read and materialises the result, decoding each column into its
// native scan type keyed by column name. Placeholders bind positionally from
// args and are never interpolated into the statement, so a tenant predicate
// holds whatever the tenant value contains.
func Query(ctx context.Context, query string, args ...any) ([]map[string]any, error) {
	return open().Query(ctx, query, args...)
}

// Exec runs a statement — engine DDL, or an insert. Placeholders bind
// positionally from args.
func Exec(ctx context.Context, stmt string, args ...any) error {
	return open().Exec(ctx, stmt, args...)
}

// Wait blocks until the warehouse is reachable, the context ends, or the client
// is closed. It returns datastore.ErrUnavailable for a client that can never
// become ready, so a readiness probe fails fast on a misconfiguration instead
// of timing out.
func Wait(ctx context.Context) error { return open().Wait(ctx) }

// ---------------------------------------------------------------------------
// Pure-PQ mTLS 1.3 ZAP warehouse adapter (mirrors orm/datastore.Conn lifecycle)
// ---------------------------------------------------------------------------

type zapWarehouse struct {
	opts        dsdriver.ZAPOptions
	fallbackCfg ormds.Config
	database    string
	log         *slog.Logger
	disabled    bool

	mu       sync.RWMutex
	client   *dsdriver.ZAPClient
	fallback warehouseClient
	closed   bool

	ready chan struct{}
	stop  chan struct{}
}

func openZAPWarehouse(cfg ormds.Config) *zapWarehouse {
	return openZAPWarehouseWithFallback(cfg, ormds.Config{})
}

func openZAPWarehouseWithFallback(cfg, fallbackCfg ormds.Config) *zapWarehouse {
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	w := &zapWarehouse{
		fallbackCfg: fallbackCfg,
		log:         log,
		ready:       make(chan struct{}),
		stop:        make(chan struct{}),
	}
	opts, err := dsdriver.ParseZAPURL(cfg.Addr)
	if err != nil {
		w.disabled = true
		log.Error("datastore zap disabled", "reason", err)
		return w
	}
	if opts.Auth.Database == "" {
		opts.Auth.Database = cfg.Database
	}
	if opts.Auth.Database == "" {
		opts.Auth.Database = "hanzo"
	}
	if opts.Auth.User == "" {
		opts.Auth.User = cfg.User
	}
	if opts.Auth.Password == "" {
		opts.Auth.Password = cfg.Password
	}
	if cfg.DialTimeout > 0 {
		opts.DialTimeout = cfg.DialTimeout
	}
	if !identSQL(opts.Auth.Database) {
		w.disabled = true
		log.Error("datastore zap disabled", "reason", "database is not a bare identifier", "database", opts.Auth.Database)
		return w
	}
	w.opts = opts
	w.database = opts.Auth.Database
	go w.connect()
	return w
}

func identSQL(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		switch {
		case r == '_', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
		case i > 0 && r >= '0' && r <= '9':
		default:
			return false
		}
	}
	return true
}

func (w *zapWarehouse) live() (*dsdriver.ZAPClient, warehouseClient) {
	if w == nil {
		return nil, nil
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.closed {
		return nil, nil
	}
	return w.client, w.fallback
}

func (w *zapWarehouse) Ready() bool {
	c, fb := w.live()
	if c != nil {
		return true
	}
	return fb != nil && fb.Ready()
}

func (w *zapWarehouse) Wait(ctx context.Context) error {
	if w == nil || w.disabled {
		return ormds.ErrUnavailable
	}
	select {
	case <-w.ready:
		if w.Ready() {
			return nil
		}
		return ormds.ErrUnavailable
	case <-w.stop:
		return ormds.ErrUnavailable
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (w *zapWarehouse) Query(ctx context.Context, query string, args ...any) ([]map[string]any, error) {
	c, fb := w.live()
	if c != nil {
		return c.Query(ctx, query, args...)
	}
	if fb != nil {
		return fb.Query(ctx, query, args...)
	}
	return nil, ormds.ErrUnavailable
}

func (w *zapWarehouse) Exec(ctx context.Context, stmt string, args ...any) error {
	c, fb := w.live()
	if c != nil {
		return c.Exec(ctx, stmt, args...)
	}
	if fb != nil {
		return fb.Exec(ctx, stmt, args...)
	}
	return ormds.ErrUnavailable
}

func closeOptional(w warehouseClient) error {
	if c, ok := w.(interface{ Close() error }); ok {
		return c.Close()
	}
	return nil
}

func (w *zapWarehouse) Close() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	c := w.client
	fb := w.fallback
	w.client = nil
	w.fallback = nil
	w.mu.Unlock()
	close(w.stop)
	var cerr error
	if c != nil {
		cerr = c.Close()
	}
	if fb != nil {
		if ferr := closeOptional(fb); ferr != nil && cerr == nil {
			cerr = ferr
		}
	}
	return cerr
}

func (w *zapWarehouse) openFallback() warehouseClient {
	if dsdriver.NeedsTLS(w.fallbackCfg.Addr, dsdriver.TLSOptions{Role: "cloud"}) {
		return openMTLSWarehouse(w.fallbackCfg)
	}
	return ormds.Open(w.fallbackCfg)
}

func (w *zapWarehouse) connect() {
	step := backoff.NewStepper(backoff.Policy{
		Initial: 2 * time.Second,
		Max:     30 * time.Second,
		Factor:  2,
	})
	for {
		cli, err := w.dial()
		if err == nil {
			pctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if perr := cli.Exec(pctx, "CREATE DATABASE IF NOT EXISTS "+w.database); perr != nil {
				w.log.Warn("datastore zap ensure database", "database", w.database, "err", perr)
			}
			cancel()

			w.mu.Lock()
			if w.closed {
				w.mu.Unlock()
				_ = cli.Close()
				return
			}
			w.client = cli
			w.mu.Unlock()
			close(w.ready)
			w.log.Info("datastore zap connected (Pure-PQ mTLS 1.3)", "addr", w.opts.Addr, "database", w.database)
			return
		}
		if dsdriver.IsQueryIDEmptyErr(err) && w.fallbackCfg.Addr != "" && !pq.RequirePQ() {
			fb := w.openFallback()
			fbCtx, fbCancel := context.WithTimeout(context.Background(), 5*time.Second)
			fbErr := fb.Wait(fbCtx)
			fbCancel()
			if fbErr == nil {
				pctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				if perr := fb.Exec(pctx, "CREATE DATABASE IF NOT EXISTS "+w.database); perr != nil {
					w.log.Warn("datastore native fallback ensure database", "database", w.database, "err", perr)
				}
				cancel()
				w.mu.Lock()
				if w.closed {
					w.mu.Unlock()
					_ = closeOptional(fb)
					return
				}
				w.fallback = fb
				w.mu.Unlock()
				close(w.ready)
				w.log.Warn("datastore zap server rejected empty query_id; using native datastore fallback", "zap_addr", w.opts.Addr, "fallback_addr", w.fallbackCfg.Addr, "database", w.database)
				return
			}
			_ = closeOptional(fb)
		}
		delay := step.Next()
		w.log.Warn("datastore zap connect failed", "addr", w.opts.Addr, "retry_in", delay, "err", err)
		t := time.NewTimer(delay)
		select {
		case <-t.C:
		case <-w.stop:
			t.Stop()
			return
		}
	}
}

func (w *zapWarehouse) dial() (*dsdriver.ZAPClient, error) {
	cli, err := dsdriver.NewZAPClient(w.opts)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := cli.Ping(ctx); err != nil {
		_ = cli.Close()
		return nil, err
	}
	return cli, nil
}
