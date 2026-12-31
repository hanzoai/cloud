// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package sqlzap

import (
	"context"
	"crypto/tls"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"strings"
	"sync"
	"time"

	cloudzt "hanzo.ai/cloud/sdk/zt"
	"zap-proto.io/go/transport"
)

// DriverName is the database/sql driver name registered for Pure-PQ binary SQL ZAP.
const DriverName = "sqlzap"

func init() {
	sql.Register(DriverName, Driver{})
}

// ztDialFunc can be overridden in tests; production uses cloudzt.DialContext.
var ztDialFunc = cloudzt.DialContext

// Driver implements database/sql/driver.Driver and DriverContext for Pure-PQ
// binary SQL ZAP. IsPostgres returns true so hanzo.ai/orm and hanzo.ai/cloud/sdk/dialect
// treat *sql.DB handles opened through sqlzap as PostgreSQL servers.
type Driver struct{}

// IsPostgres marks sqlzap as a PostgreSQL-compatible server driver.
func (Driver) IsPostgres() bool { return true }

// Open opens a single database/sql/driver.Conn from a sql+pq:// DSN.
func (d Driver) Open(dsn string) (driver.Conn, error) {
	c, err := d.OpenConnector(dsn)
	if err != nil {
		return nil, err
	}
	return c.Connect(context.Background())
}

// OpenConnector parses a sql+pq:// DSN and builds a fail-closed Pure-PQ mTLS 1.3 Connector.
func (Driver) OpenConnector(dsn string) (driver.Connector, error) {
	return OpenConnector(dsn)
}

// OpenConnector parses a sql+pq:// DSN and returns a Pure-PQ binary SQL ZAP Connector.
func OpenConnector(dsn string) (*Connector, error) {
	opts, err := ParseDSN(dsn)
	if err != nil {
		return nil, err
	}
	return NewConnector(opts)
}

// Open parses a sql+pq:// DSN and returns a *sql.DB backed by Pure-PQ binary SQL ZAP.
func Open(dsn string) (*sql.DB, error) {
	c, err := OpenConnector(dsn)
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(c), nil
}

const (
	// Bound idle verified transaction sockets per Connector and reap them well
	// below zap_fdw's zap.tx_idle_timeout (10s) so idle connectors never pin
	// scarce server tx_workers across pods.
	defaultTxPoolMaxIdle = 4
	defaultTxPoolIdleTTL = 4 * time.Second
)

type idleTxConn struct {
	tc         *tls.Conn
	returnedAt time.Time
}

// Connector implements database/sql/driver.Connector over Pure-PQ mTLS 1.3 binary SQL ZAP.
type Connector struct {
	opts   Options
	tlsCfg *tls.Config

	txPoolMu     sync.Mutex
	txPool       []idleTxConn
	txPoolClosed bool
	txPoolReaper *time.Timer
	txPoolMax    int           // zero -> defaultTxPoolMaxIdle
	txPoolTTL    time.Duration // zero -> defaultTxPoolIdleTTL
}

var _ io.Closer = (*Connector)(nil)

func (c *Connector) txMaxIdle() int {
	if c.txPoolMax > 0 {
		return c.txPoolMax
	}
	return defaultTxPoolMaxIdle
}

func (c *Connector) txTTL() time.Duration {
	if c.txPoolTTL > 0 {
		return c.txPoolTTL
	}
	return defaultTxPoolIdleTTL
}

// Close drains and closes any idle pooled transaction sockets.
// database/sql.DB.Close invokes this automatically via io.Closer.
func (c *Connector) Close() error {
	c.txPoolMu.Lock()
	if c.txPoolClosed {
		c.txPoolMu.Unlock()
		return nil
	}
	c.txPoolClosed = true
	if c.txPoolReaper != nil {
		c.txPoolReaper.Stop()
		c.txPoolReaper = nil
	}
	conns := c.txPool
	c.txPool = nil
	c.txPoolMu.Unlock()

	var errs []error
	for _, entry := range conns {
		if err := entry.tc.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// acquireTxConn returns a verified, non-expired Pure-PQ socket from txPool
// (skipping dialPurePQ and redundant checkIdentity) or dials a fresh one.
func (c *Connector) acquireTxConn(ctx context.Context) (*tls.Conn, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	ttl := c.txTTL()
	now := time.Now()

	var expired []idleTxConn
	c.txPoolMu.Lock()
	if c.txPoolClosed {
		c.txPoolMu.Unlock()
		return nil, false, net.ErrClosed
	}
	// LIFO: the most recently returned socket is freshest against server idle
	// timeout. If the tail is expired, every earlier entry is expired as well.
	if n := len(c.txPool); n > 0 {
		last := c.txPool[n-1]
		if now.Sub(last.returnedAt) < ttl {
			c.txPool[n-1] = idleTxConn{}
			c.txPool = c.txPool[:n-1]
			if len(c.txPool) == 0 && c.txPoolReaper != nil {
				c.txPoolReaper.Stop()
				c.txPoolReaper = nil
			}
			c.txPoolMu.Unlock()
			return last.tc, true, nil
		}
		expired = c.txPool
		c.txPool = nil
		if c.txPoolReaper != nil {
			c.txPoolReaper.Stop()
			c.txPoolReaper = nil
		}
	}
	c.txPoolMu.Unlock()

	for _, entry := range expired {
		_ = entry.tc.Close()
	}

	tc, err := c.dialPurePQ(ctx)
	if err != nil {
		return nil, false, err
	}
	return tc, false, nil
}

// releaseTxConn returns a clean, verified transaction socket to txPool after
// OpSQLCommit or OpSQLRollback succeeds, or closes it if the pool is closed or full.
func (c *Connector) releaseTxConn(tc *tls.Conn) {
	if tc == nil {
		return
	}
	if err := tc.SetDeadline(time.Time{}); err != nil {
		_ = tc.NetConn().Close()
		return
	}
	maxIdle := c.txMaxIdle()
	ttl := c.txTTL()
	now := time.Now()

	var evict []idleTxConn
	c.txPoolMu.Lock()
	if c.txPoolClosed {
		c.txPoolMu.Unlock()
		_ = tc.Close()
		return
	}
	cut := 0
	for cut < len(c.txPool) && now.Sub(c.txPool[cut].returnedAt) >= ttl {
		cut++
	}
	if cut > 0 {
		evict = append(evict, c.txPool[:cut]...)
		remaining := copy(c.txPool, c.txPool[cut:])
		clear(c.txPool[remaining:])
		c.txPool = c.txPool[:remaining]
	}
	if len(c.txPool) >= maxIdle {
		c.txPoolMu.Unlock()
		for _, entry := range evict {
			_ = entry.tc.Close()
		}
		_ = tc.Close()
		return
	}
	c.txPool = append(c.txPool, idleTxConn{tc: tc, returnedAt: now})
	if c.txPoolReaper == nil {
		delay := time.Until(c.txPool[0].returnedAt.Add(ttl))
		if delay <= 0 {
			delay = time.Millisecond
		}
		c.txPoolReaper = time.AfterFunc(delay, c.reapExpiredTxConns)
	}
	c.txPoolMu.Unlock()

	for _, entry := range evict {
		_ = entry.tc.Close()
	}
}

func (c *Connector) reapExpiredTxConns() {
	ttl := c.txTTL()
	now := time.Now()

	var expired []idleTxConn
	c.txPoolMu.Lock()
	if c.txPoolClosed {
		c.txPoolMu.Unlock()
		return
	}
	cut := 0
	for cut < len(c.txPool) && now.Sub(c.txPool[cut].returnedAt) >= ttl {
		cut++
	}
	if cut > 0 {
		expired = append(expired, c.txPool[:cut]...)
		remaining := copy(c.txPool, c.txPool[cut:])
		clear(c.txPool[remaining:])
		c.txPool = c.txPool[:remaining]
	}
	if len(c.txPool) > 0 {
		delay := time.Until(c.txPool[0].returnedAt.Add(ttl))
		if delay <= 0 {
			delay = time.Millisecond
		}
		c.txPoolReaper = time.AfterFunc(delay, c.reapExpiredTxConns)
	} else {
		c.txPoolReaper = nil
	}
	c.txPoolMu.Unlock()

	for _, entry := range expired {
		_ = entry.tc.Close()
	}
}

// NewConnector validates opts and builds a fail-closed Pure-PQ mTLS 1.3 Connector.
func NewConnector(opts Options) (*Connector, error) {
	if strings.TrimSpace(opts.Addr) == "" {
		return nil, errors.New("sql zap: addr is required")
	}
	if opts.DialTimeout <= 0 {
		opts.DialTimeout = defaultDialTimeout
	}
	if opts.OpTimeout <= 0 {
		opts.OpTimeout = defaultOpTimeout
	}
	tlsCfg, err := BuildPurePQTLS(opts)
	if err != nil {
		return nil, err
	}
	return &Connector{opts: opts, tlsCfg: tlsCfg}, nil
}

// Driver returns the sqlzap Driver.
func (*Connector) Driver() driver.Driver { return Driver{} }

// Connect dials a verified Pure-PQ mTLS 1.3 binary SQL ZAP connection.
func (c *Connector) Connect(ctx context.Context) (driver.Conn, error) {
	tc, err := c.dialPurePQ(ctx)
	if err != nil {
		return nil, err
	}
	return &Conn{
		connector:  c,
		stmtConn:   tc,
		searchPath: c.opts.SearchPath,
	}, nil
}

func (c *Connector) dialPurePQ(ctx context.Context) (*tls.Conn, error) {
	dialCtx, cancel := context.WithTimeout(ctx, c.opts.DialTimeout)
	defer cancel()
	var raw net.Conn
	var err error
	if c.opts.ZTService != "" {
		raw, err = ztDialFunc(dialCtx, c.opts.ZTService)
	} else {
		d := &net.Dialer{Timeout: c.opts.DialTimeout, KeepAlive: 30 * time.Second}
		raw, err = d.DialContext(dialCtx, "tcp", c.opts.Addr)
	}
	if err != nil {
		return nil, err
	}
	if tcp, ok := raw.(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true)
	}
	tc := tls.Client(raw, c.tlsCfg)
	if err := tc.HandshakeContext(dialCtx); err != nil {
		_ = tc.Close()
		return nil, err
	}
	st := tc.ConnectionState()
	if err := transport.VerifyPurePQTLSState(&st); err != nil {
		_ = tc.Close()
		return nil, err
	}
	if err := c.checkIdentity(dialCtx, tc); err != nil {
		_ = tc.NetConn().Close()
		return nil, err
	}
	return tc, nil
}

// A ZAP listener is authenticated by mTLS. A DSN cannot select a PostgreSQL
// role or database on a fixed worker pool. Assert both before using any new
// socket, including transaction and reconnect sockets. Check before BEGIN so
// the probe cannot establish a transaction snapshot. Never transmit a password
// or interpolate a tenant identifier into SQL.
const identitySQL = `SELECT
    ($1 = '' OR (session_user::pg_catalog.text COLLATE "C" = $1
                AND current_user::pg_catalog.text COLLATE "C" = $1))
    AND ($2 = '' OR pg_catalog.current_database()::pg_catalog.text COLLATE "C" = $2)
    AS zap_identity`

func (c *Connector) checkIdentity(ctx context.Context, tc *tls.Conn) error {
	if c.opts.User == "" && c.opts.Database == "" {
		return nil
	}
	req := EncodeRequest(OpSQLQuery, FlagReadOnly, identitySQL, "", []Arg{
		{OID: OIDText, Value: []byte(c.opts.User)},
		{OID: OIDText, Value: []byte(c.opts.Database)},
	})
	probe := Conn{connector: c}
	reply, err := probe.exchangeOn(ctx, tc, req)
	if err != nil {
		return fmt.Errorf("sql zap: verify worker identity: %w", err)
	}
	rs, err := DecodeResultSet(reply)
	if err != nil {
		return fmt.Errorf("sql zap: verify worker identity: %w", err)
	}
	if len(rs.Columns) != 1 || rs.Columns[0].Name != "zap_identity" || rs.Columns[0].OID != OIDBool ||
		len(rs.Rows) != 1 || len(rs.Rows[0]) != 1 || rs.Rows[0][0].Null || string(rs.Rows[0][0].Value) != "t" {
		return errors.New("sql zap: listener does not match the requested login and database")
	}
	return nil
}

// Conn is one pooled database/sql/driver.Conn speaking native binary SQL ZAP
// over Pure-PQ mTLS 1.3. Non-transaction statements reuse stmtConn; transactions
// open a dedicated txConn via OpSQLBegin and release it on Commit/Rollback so
// idle pooled connections never pin a server tx_worker.
type Conn struct {
	connector *Connector

	mu         sync.Mutex
	stmtConn   *tls.Conn
	txConn     *tls.Conn
	inTx       bool
	txReadOnly bool
	closed     bool
	searchPath string
}

var (
	_ driver.Conn               = (*Conn)(nil)
	_ driver.ExecerContext      = (*Conn)(nil)
	_ driver.QueryerContext     = (*Conn)(nil)
	_ driver.ConnPrepareContext = (*Conn)(nil)
	_ driver.ConnBeginTx        = (*Conn)(nil)
	_ driver.Pinger             = (*Conn)(nil)
	_ driver.SessionResetter    = (*Conn)(nil)
	_ driver.Validator          = (*Conn)(nil)
	_ driver.NamedValueChecker  = (*Conn)(nil)
)

// IsValid implements driver.Validator.
func (c *Conn) IsValid() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.closed && !c.inTx && c.stmtConn != nil
}

// IsHealthy reports whether the connection is open and not stuck in an open transaction.
func (c *Conn) IsHealthy() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.closed && !c.inTx && c.stmtConn != nil
}

// SearchPath returns the active session search_path carried in binary ZAP frames.
func (c *Conn) SearchPath() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.searchPath
}

// SetSearchPath updates the session search_path carried in binary ZAP frames.
func (c *Conn) SetSearchPath(sp string) {
	c.mu.Lock()
	c.searchPath = sp
	c.mu.Unlock()
}

// ResetSession implements driver.SessionResetter.
func (c *Conn) ResetSession(ctx context.Context) error {
	c.mu.Lock()
	closed := c.closed || c.stmtConn == nil
	inTx := c.inTx
	c.mu.Unlock()
	if closed || inTx {
		return driver.ErrBadConn
	}
	return nil
}

// CheckNamedValue implements driver.NamedValueChecker so Go types like []byte,
// time.Time, json.RawMessage, and integers pass through to our typed binary
// SQL ZAP encoder without database/sql rejecting them.
func (c *Conn) CheckNamedValue(nv *driver.NamedValue) error {
	if nv.Name != "" {
		return fmt.Errorf("sql zap: named parameters not supported")
	}
	if nv.Value == nil {
		return nil
	}
	if valuer, ok := nv.Value.(driver.Valuer); ok {
		v, err := valuer.Value()
		if err != nil {
			return err
		}
		nv.Value = v
		return nil
	}
	switch nv.Value.(type) {
	case string, []byte, bool,
		int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64,
		float32, float64, time.Time:
		return nil
	default:
		// Support typed slices/strings (e.g. json.RawMessage -> []byte, custom string enums).
		rv := reflect.ValueOf(nv.Value)
		switch rv.Kind() {
		case reflect.String:
			nv.Value = rv.String()
			return nil
		case reflect.Slice:
			if rv.Type().Elem().Kind() == reflect.Uint8 {
				if rv.IsNil() {
					nv.Value = nil
				} else {
					nv.Value = rv.Bytes()
				}
				return nil
			}
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			nv.Value = rv.Int()
			return nil
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			nv.Value = rv.Uint()
			return nil
		case reflect.Float32, reflect.Float64:
			nv.Value = rv.Float()
			return nil
		case reflect.Bool:
			nv.Value = rv.Bool()
			return nil
		}
		return driver.ErrSkip
	}
}

// Ping implements driver.Pinger via native binary OpSQLPing (0x15).
func (c *Conn) Ping(ctx context.Context) error {
	frame := EncodeRequest(OpSQLPing, 0, "", "", nil)
	resp, err := c.exchange(ctx, frame, true)
	if err != nil {
		return err
	}
	if resp.Status != 0 {
		return &ZAPError{Status: resp.Status, State: resp.SQLState, Message: string(resp.Meta)}
	}
	return nil
}

// Close closes any open transaction and underlying Pure-PQ mTLS connections.
func (c *Conn) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	txConn := c.txConn
	stmtConn := c.stmtConn
	c.txConn = nil
	c.stmtConn = nil
	c.inTx = false
	c.mu.Unlock()

	var errs []error
	if txConn != nil {
		_ = txConn.SetDeadline(time.Now().Add(500 * time.Millisecond))
		_, _ = txConn.Write(EncodeRequest(OpSQLRollback, 0, "", "", nil))
		if err := txConn.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if stmtConn != nil {
		if err := stmtConn.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Prepare implements driver.Conn.
func (c *Conn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

// PrepareContext implements driver.ConnPrepareContext. Plans are cached on the
// server worker (zap_spi.c kept_plan) so no extra round-trip is needed.
func (c *Conn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return nil, driver.ErrBadConn
	}
	return &Stmt{conn: c, query: query}, nil
}

// ExecInternal executes internal driver housekeeping queries (such as
// SET search_path = ... or DEALLOCATE ALL) without triggering query observers.
func (c *Conn) ExecInternal(ctx context.Context, query string) error {
	if sp, handled := parseSearchPathControl(query); handled {
		c.mu.Lock()
		inTx := c.inTx
		c.searchPath = sp
		c.mu.Unlock()
		if !inTx {
			return nil
		}
		// Inside an active tx, also execute on the tx worker so session-local
		// state matches if the query omits search_path or uses SET LOCAL.
		_, err := c.execRaw(ctx, query, nil)
		return err
	}
	if strings.EqualFold(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(query), ";")), "DEALLOCATE ALL") {
		return nil
	}
	_, err := c.execRaw(ctx, query, nil)
	return err
}

// ExecContext implements driver.ExecerContext via OpSQLExec (0x11).
func (c *Conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if len(args) == 0 {
		if sp, handled := parseSearchPathControl(query); handled {
			c.mu.Lock()
			inTx := c.inTx
			c.searchPath = sp
			c.mu.Unlock()
			if !inTx {
				return sqlResult{affected: 0}, nil
			}
		}
	}
	return c.execRaw(ctx, query, args)
}

func (c *Conn) execRaw(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	binArgs, err := encodeNamedValues(args)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	sp := c.searchPath
	var flags uint32
	if c.inTx && c.txReadOnly {
		flags |= FlagReadOnly
	}
	c.mu.Unlock()

	frame := EncodeRequest(OpSQLExec, flags, query, sp, binArgs)
	resp, err := c.exchange(ctx, frame, false)
	if err != nil {
		return nil, err
	}
	if resp.Status != 0 {
		return nil, &ZAPError{Status: resp.Status, State: resp.SQLState, Message: string(resp.Meta)}
	}
	return sqlResult{affected: int64(resp.Rows)}, nil
}

type readProbeKey struct{}

// WithReadOnlyProbe permits one reconnect for a side-effect-free readiness
// query. Never use it for application queries (including INSERT ... RETURNING).
// Exec and transaction requests never opt into retry.
func WithReadOnlyProbe(ctx context.Context) context.Context {
	return context.WithValue(ctx, readProbeKey{}, true)
}

// QueryContext implements driver.QueryerContext via OpSQLQuery (0x10).
func (c *Conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	binArgs, err := encodeNamedValues(args)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	sp := c.searchPath
	var flags uint32
	if c.inTx && c.txReadOnly {
		flags |= FlagReadOnly
	}
	c.mu.Unlock()

	frame := EncodeRequest(OpSQLQuery, flags, query, sp, binArgs)
	probe, _ := ctx.Value(readProbeKey{}).(bool)
	resp, err := c.exchange(ctx, frame, probe)
	if err != nil {
		return nil, err
	}
	rs, err := DecodeResultSet(resp)
	if err != nil {
		return nil, err
	}
	return &sqlRows{rs: rs}, nil
}

// Begin implements driver.Conn.
func (c *Conn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

// BeginTx implements driver.ConnBeginTx via OpSQLBegin (0x12) on a dedicated
// Pure-PQ mTLS 1.3 connection so idle pooled connections never pin a tx_worker.
func (c *Conn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, driver.ErrBadConn
	}
	if c.inTx {
		c.mu.Unlock()
		return nil, errors.New("sql zap: transaction already open on connection")
	}
	c.mu.Unlock()

	iso, err := mapIsolation(sql.IsolationLevel(opts.Isolation))
	if err != nil {
		return nil, err
	}

	txConn, pooled, err := c.connector.acquireTxConn(ctx)
	if err != nil {
		return nil, err
	}
	flags := uint32(iso) << IsoShift
	if opts.ReadOnly {
		flags |= FlagReadOnly
	}
	beginFrame := EncodeRequest(OpSQLBegin, flags, "", "", nil)
	resp, err := c.exchangeOn(ctx, txConn, beginFrame)
	if err != nil && pooled && ctx.Err() == nil && isConnBroken(err) {
		_ = txConn.NetConn().Close()
		txConn, err = c.connector.dialPurePQ(ctx)
		if err != nil {
			return nil, err
		}
		resp, err = c.exchangeOn(ctx, txConn, beginFrame)
	}
	if err != nil {
		_ = txConn.NetConn().Close()
		return nil, err
	}
	if resp.Status != 0 {
		_ = txConn.Close()
		return nil, &ZAPError{Status: resp.Status, State: resp.SQLState, Message: string(resp.Meta)}
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = txConn.Close()
		return nil, driver.ErrBadConn
	}
	c.txConn = txConn
	c.inTx = true
	c.txReadOnly = opts.ReadOnly
	c.mu.Unlock()

	return &sqlTx{conn: c}, nil
}

func mapIsolation(lvl sql.IsolationLevel) (Isolation, error) {
	switch lvl {
	case sql.LevelDefault, sql.LevelReadUncommitted, sql.LevelReadCommitted:
		return IsoReadCommitted, nil
	case sql.LevelRepeatableRead, sql.LevelSnapshot:
		return IsoRepeatableRead, nil
	case sql.LevelSerializable:
		return IsoSerializable, nil
	default:
		return 0, fmt.Errorf("sql zap: unsupported isolation level %v", lvl)
	}
}

func (c *Conn) exchange(ctx context.Context, frame []byte, retrySafe bool) (*RawResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, driver.ErrBadConn
	}
	if c.inTx {
		tx := c.txConn
		c.mu.Unlock()
		if tx == nil {
			return nil, driver.ErrBadConn
		}
		resp, err := c.exchangeOn(ctx, tx, frame)
		if err != nil {
			// A late reply must never be consumed as a subsequent statement's
			// result or as a COMMIT acknowledgement. Do not retry inside a tx.
			c.mu.Lock()
			if c.txConn == tx {
				c.txConn = nil
			}
			c.mu.Unlock()
			_ = tx.NetConn().Close()
		}
		return resp, err
	}
	tc := c.stmtConn
	c.mu.Unlock()
	if tc == nil {
		return nil, driver.ErrBadConn
	}

	// Leave a third of a bounded probe's remaining time for one fresh
	// handshake and read. Application statements get their full budget.
	first := ctx
	if deadline, ok := ctx.Deadline(); retrySafe && ok {
		var cancel context.CancelFunc
		first, cancel = context.WithDeadline(ctx, deadline.Add(-time.Until(deadline)/3))
		defer cancel()
	}
	resp, err := c.exchangeOn(first, tc, frame)
	if err == nil {
		return resp, nil
	}
	c.dropStmtConn(tc)
	// database/sql replays ErrBadConn. Never return it for a statement
	// that may have reached the server, even on EOF or a partial frame.
	if !retrySafe || ctx.Err() != nil || !(isConnBroken(err) || errors.Is(err, context.DeadlineExceeded)) {
		return nil, err
	}
	fresh, dialErr := c.connector.dialPurePQ(ctx)
	if dialErr != nil {
		return nil, fmt.Errorf("sql zap: %w; reconnect: %w", err, dialErr)
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = fresh.Close()
		return nil, net.ErrClosed
	}
	c.stmtConn = fresh
	c.mu.Unlock()
	resp, retryErr := c.exchangeOn(ctx, fresh, frame)
	if retryErr != nil {
		c.dropStmtConn(fresh)
		return nil, fmt.Errorf("sql zap: %w; retry: %w", err, retryErr)
	}
	return resp, nil
}

func (c *Conn) dropStmtConn(tc *tls.Conn) {
	c.mu.Lock()
	if c.stmtConn != tc {
		c.mu.Unlock()
		return
	}
	c.stmtConn = nil
	c.mu.Unlock()
	// The stream is out of sync. TLS close_notify can itself block on a
	// stalled peer, so discard the transport directly.
	_ = tc.NetConn().Close()
}

func (c *Conn) exchangeOn(ctx context.Context, tc *tls.Conn, frame []byte) (*RawResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(c.connector.opts.OpTimeout)
	if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
		deadline = end
	}
	if err := tc.SetDeadline(deadline); err != nil {
		return nil, err
	}
	// If ctx cancels while blocked in read/write, interrupt via deadline.
	if ctx.Done() != nil {
		interrupted := make(chan struct{})
		stopCancel := context.AfterFunc(ctx, func() {
			_ = tc.SetDeadline(time.Now())
			close(interrupted)
		})
		// A racing callback must finish before the next owner sets its deadline.
		defer func() {
			if !stopCancel() {
				<-interrupted
			}
		}()
	}

	if _, err := tc.Write(frame); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	resp, err := ReadResponse(tc)
	if err != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return resp, err
}

func isConnBroken(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "closed network connection")
}

// sqlTx implements driver.Tx via OpSQLCommit (0x13) and OpSQLRollback (0x14).
type sqlTx struct {
	conn *Conn
	done bool
}

func (t *sqlTx) Commit() error {
	if t.done {
		return errors.New("sql zap: transaction already finished")
	}
	t.done = true

	t.conn.mu.Lock()
	txConn := t.conn.txConn
	t.conn.txConn = nil
	t.conn.inTx = false
	t.conn.txReadOnly = false
	t.conn.mu.Unlock()

	if txConn == nil {
		return driver.ErrBadConn
	}

	resp, err := t.conn.exchangeOn(context.Background(), txConn, EncodeRequest(OpSQLCommit, 0, "", "", nil))
	if err != nil {
		_ = txConn.NetConn().Close()
		return err
	}
	if resp.Status != 0 {
		_ = txConn.Close()
		return &ZAPError{Status: resp.Status, State: resp.SQLState, Message: string(resp.Meta)}
	}
	t.conn.connector.releaseTxConn(txConn)
	return nil
}

func (t *sqlTx) Rollback() error {
	if t.done {
		return nil
	}
	t.done = true

	t.conn.mu.Lock()
	txConn := t.conn.txConn
	t.conn.txConn = nil
	t.conn.inTx = false
	t.conn.txReadOnly = false
	t.conn.mu.Unlock()

	if txConn == nil {
		return nil
	}

	resp, err := t.conn.exchangeOn(context.Background(), txConn, EncodeRequest(OpSQLRollback, 0, "", "", nil))
	if err != nil {
		_ = txConn.NetConn().Close()
		return err
	}
	if resp.Status != 0 {
		_ = txConn.Close()
		return &ZAPError{Status: resp.Status, State: resp.SQLState, Message: string(resp.Meta)}
	}
	t.conn.connector.releaseTxConn(txConn)
	return nil
}

// Stmt implements driver.Stmt, StmtExecContext, and StmtQueryContext.
type Stmt struct {
	conn   *Conn
	query  string
	closed bool
}

var (
	_ driver.Stmt             = (*Stmt)(nil)
	_ driver.StmtExecContext  = (*Stmt)(nil)
	_ driver.StmtQueryContext = (*Stmt)(nil)
)

func (s *Stmt) Close() error {
	s.closed = true
	return nil
}

func (s *Stmt) NumInput() int { return -1 }

func (s *Stmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.ExecContext(context.Background(), valuesToNamed(args))
}

func (s *Stmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if s.closed {
		return nil, errors.New("sql zap: statement closed")
	}
	return s.conn.ExecContext(ctx, s.query, args)
}

func (s *Stmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.QueryContext(context.Background(), valuesToNamed(args))
}

func (s *Stmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if s.closed {
		return nil, errors.New("sql zap: statement closed")
	}
	return s.conn.QueryContext(ctx, s.query, args)
}

func valuesToNamed(args []driver.Value) []driver.NamedValue {
	if len(args) == 0 {
		return nil
	}
	out := make([]driver.NamedValue, len(args))
	for i, v := range args {
		out[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return out
}

type sqlResult struct {
	affected int64
}

func (sqlResult) LastInsertId() (int64, error) {
	return 0, errors.New("LastInsertId is not supported by PostgreSQL")
}

func (r sqlResult) RowsAffected() (int64, error) {
	return r.affected, nil
}

type sqlRows struct {
	rs     *ResultSet
	idx    int
	closed bool
}

var (
	_ driver.Rows                           = (*sqlRows)(nil)
	_ driver.RowsColumnTypeDatabaseTypeName = (*sqlRows)(nil)
	_ driver.RowsColumnTypeScanType         = (*sqlRows)(nil)
)

func (r *sqlRows) Columns() []string {
	cols := make([]string, len(r.rs.Columns))
	for i, c := range r.rs.Columns {
		cols[i] = c.Name
	}
	return cols
}

func (r *sqlRows) Close() error {
	r.closed = true
	return nil
}

func (r *sqlRows) Next(dest []driver.Value) error {
	if r.closed || r.idx >= len(r.rs.Rows) {
		return io.EOF
	}
	row := r.rs.Rows[r.idx]
	r.idx++
	for i := range dest {
		if i >= len(row) {
			dest[i] = nil
			continue
		}
		oid := uint32(OIDText)
		if i < len(r.rs.Columns) {
			oid = r.rs.Columns[i].OID
		}
		v, err := decodeCell(oid, row[i])
		if err != nil {
			return err
		}
		dest[i] = v
	}
	return nil
}

func (r *sqlRows) ColumnTypeDatabaseTypeName(index int) string {
	if index < 0 || index >= len(r.rs.Columns) {
		return ""
	}
	return oidTypeName(r.rs.Columns[index].OID)
}

func (r *sqlRows) ColumnTypeScanType(index int) reflect.Type {
	if index < 0 || index >= len(r.rs.Columns) {
		return reflect.TypeFor[any]()
	}
	switch r.rs.Columns[index].OID {
	case OIDBool:
		return reflect.TypeFor[bool]()
	case OIDInt2, OIDInt4, OIDInt8, OIDOID:
		return reflect.TypeFor[int64]()
	case OIDFloat4, OIDFloat8:
		return reflect.TypeFor[float64]()
	case OIDBytea, OIDJSON, OIDJSONB:
		return reflect.TypeFor[[]byte]()
	case OIDTimestamp, OIDTimestamptz, OIDDate:
		return reflect.TypeFor[time.Time]()
	default:
		return reflect.TypeFor[string]()
	}
}

// parseSearchPathControl detects standalone `SET [SESSION|LOCAL] search_path = ...`
// or `RESET search_path` statements so sqlzap carries the schema in the native
// binary ZAP search_path slot with zero extra round-trip.
func parseSearchPathControl(query string) (string, bool) {
	q := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(query), ";"))
	lower := strings.ToLower(q)
	if lower == "reset search_path" {
		return "", true
	}
	var rest string
	switch {
	case strings.HasPrefix(lower, "set search_path"):
		rest = strings.TrimSpace(q[len("set search_path"):])
	case strings.HasPrefix(lower, "set session search_path"):
		rest = strings.TrimSpace(q[len("set session search_path"):])
	case strings.HasPrefix(lower, "set local search_path"):
		rest = strings.TrimSpace(q[len("set local search_path"):])
	default:
		return "", false
	}
	if strings.HasPrefix(rest, "=") {
		rest = strings.TrimSpace(rest[1:])
	} else if strings.HasPrefix(strings.ToLower(rest), "to ") {
		rest = strings.TrimSpace(rest[3:])
	} else {
		return "", false
	}
	if rest == "''" || strings.EqualFold(rest, "default") {
		return "", true
	}
	return rest, true
}
