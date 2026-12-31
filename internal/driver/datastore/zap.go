// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package datastore

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hanzo-ds/go/lib/column"
	"github.com/hanzo-ds/go/lib/driver"
	"github.com/hanzo-ds/go/lib/proto"
	chproto "github.com/hanzo-ds/native/proto"
	"hanzo.ai/cloud/sdk/env"
	cloudzt "hanzo.ai/cloud/sdk/zt"
	"zap-proto.io/go/transport"
)

const (
	zapDSDefaultPort = "9996"
	zapDSDefaultDB   = "hanzo"

	envDSZAPTLSCert       = "DATASTORE_ZAP_TLS_CERT"
	envDSZAPTLSKey        = "DATASTORE_ZAP_TLS_KEY"
	envDSZAPTLSCA         = "DATASTORE_ZAP_TLS_CA"
	envDSZAPTLSServerName = "DATASTORE_ZAP_TLS_SERVER_NAME"

	envHanzoZAPTLSCert       = "HANZO_ZAP_TLS_CERT"
	envHanzoZAPTLSKey        = "HANZO_ZAP_TLS_KEY"
	envHanzoZAPTLSCA         = "HANZO_ZAP_TLS_CA"
	envHanzoZAPTLSServerName = "ZAP_TLS_SERVER_NAME"
	envHanzoPQTLSDIR         = "HANZO_PQ_TLS_DIR"
)

// IsZAPURL reports whether raw names a Hanzo Datastore Pure-PQ ZAP endpoint
// (zap://, zap+pq://, or zap+purepq://). Non-ZAP endpoints (host:9000,
// clickhouse://, http://, https://) return false and stay on the existing
// native/HTTP driver for zero-downtime rollout.
func IsZAPURL(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(s, "zap://") ||
		strings.HasPrefix(s, "zap+pq://") ||
		strings.HasPrefix(s, "zap+purepq://") ||
		strings.HasPrefix(s, "zap+zt://") ||
		strings.HasPrefix(s, "zap+pq+zt://") ||
		strings.HasPrefix(s, "zap+purepq+zt://")
}

// ZAPOptions configures a Pure-PQ mTLS 1.3 Hanzo Datastore ZAP client (:9996).
// TLS is unconditionally pinned to Pure-PQ TLS 1.3 (MLKEM1024 + FIPS 204 ML-DSA).
type ZAPOptions struct {
	Addr        string
	Auth        ZAPAuthCredentials
	TLSConfig   *tls.Config
	CertFile    string
	KeyFile     string
	CAFile      string
	ServerName  string
	DialTimeout time.Duration
	Lanes       int
}

// ParseZAPURL parses a zap://, zap+pq://, or zap+purepq:// URL into ZAPOptions.
func ParseZAPURL(rawURL string) (ZAPOptions, error) {
	s := strings.TrimSpace(rawURL)
	if !IsZAPURL(s) {
		return ZAPOptions{}, fmt.Errorf("datastore zap: unsupported scheme in %q", rawURL)
	}
	u, err := url.Parse(s)
	if err != nil {
		return ZAPOptions{}, fmt.Errorf("datastore zap: parse url: %w", err)
	}
	host := u.Hostname()
	if host == "" {
		return ZAPOptions{}, fmt.Errorf("datastore zap: missing host in %q", rawURL)
	}
	if svc, ok := cloudzt.ServiceName(s); ok && !cloudzt.IsHost(host) {
		host = svc + ".zt"
	}
	port := u.Port()
	if port == "" {
		port = zapDSDefaultPort
	}
	opts := ZAPOptions{
		Addr:        net.JoinHostPort(host, port),
		DialTimeout: 5 * time.Second,
	}
	if u.User != nil {
		opts.Auth.User = u.User.Username()
		opts.Auth.Password, _ = u.User.Password()
	}
	if db := strings.TrimPrefix(u.Path, "/"); db != "" {
		opts.Auth.Database = db
	}
	q := u.Query()
	if opts.Auth.User == "" {
		opts.Auth.User = strings.TrimSpace(q.Get("username"))
	}
	if opts.Auth.Password == "" {
		opts.Auth.Password = q.Get("password")
	}
	if tok := strings.TrimSpace(q.Get("token")); tok != "" {
		opts.Auth.Token = tok
	}
	if db := strings.TrimSpace(q.Get("database")); db != "" {
		opts.Auth.Database = db
	}
	if sn := strings.TrimSpace(q.Get("server_name")); sn != "" {
		opts.ServerName = sn
	}
	return opts, nil
}

func resolveDSZAPTLSEnv(opts *ZAPOptions) error {
	cert := opts.CertFile
	if cert == "" {
		cert = env.First(envDSZAPTLSCert)
	}
	key := opts.KeyFile
	if key == "" {
		key = env.First(envDSZAPTLSKey)
	}
	ca := opts.CAFile
	if ca == "" {
		ca = env.First(envDSZAPTLSCA)
	}
	sn := opts.ServerName
	if sn == "" {
		sn = env.First(envDSZAPTLSServerName)
	}
	resolved, err := cloudzt.ResolvePQTLSFiles(cloudzt.PQTLSFiles{
		CertFile:   cert,
		KeyFile:    key,
		CAFile:     ca,
		ServerName: sn,
	})
	if err != nil {
		return fmt.Errorf("datastore zap: %w", err)
	}
	opts.CertFile = resolved.CertFile
	opts.KeyFile = resolved.KeyFile
	opts.CAFile = resolved.CAFile
	opts.ServerName = resolved.ServerName
	return nil
}

func buildDSPurePQTLS(opts ZAPOptions) (*tls.Config, error) {
	if err := resolveDSZAPTLSEnv(&opts); err != nil {
		return nil, err
	}
	base := opts.TLSConfig.Clone()
	if base == nil {
		base = &tls.Config{}
	}
	if opts.CAFile != "" && base.RootCAs == nil {
		pemBytes, err := os.ReadFile(opts.CAFile)
		if err != nil {
			return nil, fmt.Errorf("datastore zap: read CA %s: %w", opts.CAFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("datastore zap: no valid certificates in CA %s", opts.CAFile)
		}
		base.RootCAs = pool
	}
	if opts.CertFile != "" && len(base.Certificates) == 0 {
		pair, err := tls.LoadX509KeyPair(opts.CertFile, opts.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("datastore zap: load client keypair (%s, %s): %w", opts.CertFile, opts.KeyFile, err)
		}
		base.Certificates = []tls.Certificate{pair}
	}
	for i := range base.Certificates {
		cert := &base.Certificates[i]
		if len(cert.Certificate) > 0 {
			for j, der := range cert.Certificate {
				parsed, err := x509.ParseCertificate(der)
				if err != nil {
					return nil, fmt.Errorf("%w: datastore zap parse client cert[%d][%d]: %v", transport.ErrPurePQRequired, i, j, err)
				}
				if !transport.IsPQCert(parsed) {
					return nil, fmt.Errorf("%w: datastore zap client cert[%d][%d] uses %v/%v, want FIPS 204 ML-DSA",
						transport.ErrPurePQRequired, i, j, parsed.PublicKeyAlgorithm, parsed.SignatureAlgorithm)
				}
			}
		} else if cert.Leaf != nil && !transport.IsPQCert(cert.Leaf) {
			return nil, fmt.Errorf("%w: datastore zap client cert[%d] uses %v/%v, want FIPS 204 ML-DSA",
				transport.ErrPurePQRequired, i, cert.Leaf.PublicKeyAlgorithm, cert.Leaf.SignatureAlgorithm)
		}
	}
	if base.ServerName == "" {
		if opts.ServerName != "" {
			base.ServerName = opts.ServerName
		} else if host, _, err := net.SplitHostPort(opts.Addr); err == nil && host != "" {
			if cloudzt.IsHost(host) && len(base.Certificates) > 0 {
				base.ServerName = cloudzt.MeshServerName(host, base.Certificates[0])
			} else {
				base.ServerName = host
			}
		}
	}
	// Unconditional Pure-PQ TLS 1.3 (MLKEM1024 + FIPS 204 ML-DSA).
	return transport.PurePQTLSConfig(base), nil
}

// ---------------------------------------------------------------------------
// Single Pure-PQ mTLS 1.3 Cap'n Proto Two-Party RPC lane
// ---------------------------------------------------------------------------

const (
	zapWriteTimeout  = 30 * time.Second
	zapFinishTimeout = 2 * time.Second
)

type pendingResult struct {
	ret rpcReturn
	err error
}

type zapLane struct {
	conn         *tls.Conn
	tlsState     tls.ConnectionState
	bootstrapCap uint32
	slot         int

	writeMu sync.Mutex
	nextQID atomic.Uint32

	pendMu  sync.Mutex
	pending map[uint32]chan pendingResult

	closed   atomic.Bool
	closeErr atomic.Value // error
	done     chan struct{}
}

func dialZAPLane(ctx context.Context, addr string, tlsCfg *tls.Config, timeout time.Duration, auth ZAPAuthCredentials) (*zapLane, error) {
	dialCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		if deadline, hasDeadline := ctx.Deadline(); !hasDeadline || time.Until(deadline) > timeout {
			dialCtx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
	}
	var (
		raw net.Conn
		err error
	)
	if svc, ok := cloudzt.ServiceName(addr); ok {
		raw, err = ztDialFunc(dialCtx, svc)
	} else {
		dialer := &net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}
		raw, err = dialer.DialContext(dialCtx, "tcp", addr)
	}
	if err != nil {
		return nil, fmt.Errorf("datastore zap dial %s: %w", addr, err)
	}
	if tcp, ok := raw.(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true)
	}
	tc := tls.Client(raw, tlsCfg)
	if err := tc.HandshakeContext(dialCtx); err != nil {
		_ = tc.Close()
		return nil, fmt.Errorf("datastore zap pure-pq handshake %s: %w", addr, err)
	}
	st := tc.ConnectionState()
	if err := transport.VerifyPurePQTLSState(&st); err != nil {
		_ = tc.Close()
		return nil, fmt.Errorf("datastore zap pure-pq verify %s: %w", addr, err)
	}

	l := &zapLane{
		conn:     tc,
		tlsState: st,
		pending:  make(map[uint32]chan pendingResult),
		done:     make(chan struct{}),
	}
	go l.readLoop()

	// Bootstrap DB::Zap::Datastore capability.
	bootCap, err := l.bootstrap(dialCtx)
	if err != nil {
		_ = l.Close()
		return nil, err
	}
	l.bootstrapCap = bootCap

	// Bind session identity once per lane when credentials are supplied.
	if auth.User != "" || auth.Password != "" || auth.Token != "" {
		if _, err := l.authenticate(dialCtx, auth); err != nil {
			_ = l.Close()
			return nil, fmt.Errorf("datastore zap authenticate: %w", err)
		}
	}
	return l, nil
}

func (l *zapLane) isClosed() bool { return l.closed.Load() }

func (l *zapLane) fail(err error) {
	if err == nil {
		err = transport.ErrClosed
	}
	if l.closed.CompareAndSwap(false, true) {
		l.closeErr.Store(err)
		_ = l.conn.Close()
		l.pendMu.Lock()
		for id, ch := range l.pending {
			ch <- pendingResult{err: err}
			delete(l.pending, id)
		}
		l.pendMu.Unlock()
	}
}

func (l *zapLane) Close() error {
	l.fail(transport.ErrClosed)
	<-l.done
	return nil
}

func (l *zapLane) writeFrame(ctx context.Context, frame []byte, fallbackTimeout time.Duration) error {
	if fallbackTimeout <= 0 {
		fallbackTimeout = zapWriteTimeout
	}
	deadline := time.Now().Add(fallbackTimeout)
	if ctx != nil {
		if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
			deadline = d
		}
	}
	l.writeMu.Lock()
	if l.closed.Load() {
		l.writeMu.Unlock()
		return transport.ErrClosed
	}
	if err := l.conn.SetWriteDeadline(deadline); err != nil {
		l.writeMu.Unlock()
		l.fail(err)
		return err
	}
	_, err := l.conn.Write(frame)
	l.writeMu.Unlock()
	if err != nil {
		l.fail(err)
	}
	return err
}

func (l *zapLane) readLoop() {
	defer close(l.done)
	br := bufio.NewReaderSize(l.conn, 64<<10)
	for {
		msg, err := readCapnpMessage(br)
		if err != nil {
			l.fail(err)
			return
		}
		which, ret, abortReason, err := decodeRPCMessage(msg)
		if err != nil {
			l.fail(err)
			return
		}
		switch which {
		case rpcMsgReturn:
			l.pendMu.Lock()
			ch := l.pending[ret.answerID]
			delete(l.pending, ret.answerID)
			l.pendMu.Unlock()
			if ch != nil {
				ch <- pendingResult{ret: ret}
			}
		case rpcMsgAbort:
			l.fail(fmt.Errorf("datastore zap abort: %s", abortReason))
			return
		}
	}
}

func (l *zapLane) sendQuestion(ctx context.Context, qid uint32, frame []byte, keepResultCaps bool) (rpcReturn, error) {
	if err := ctx.Err(); err != nil {
		return rpcReturn{}, err
	}
	ch := make(chan pendingResult, 1)
	l.pendMu.Lock()
	if l.closed.Load() {
		l.pendMu.Unlock()
		if v := l.closeErr.Load(); v != nil {
			return rpcReturn{}, v.(error)
		}
		return rpcReturn{}, transport.ErrClosed
	}
	l.pending[qid] = ch
	l.pendMu.Unlock()

	if err := l.writeFrame(ctx, frame, zapWriteTimeout); err != nil {
		l.pendMu.Lock()
		delete(l.pending, qid)
		l.pendMu.Unlock()
		return rpcReturn{}, err
	}

	select {
	case res := <-ch:
		if res.err != nil {
			return rpcReturn{}, res.err
		}
		if !res.ret.noFinishNeeded {
			_ = l.writeFrame(nil, encodeFinishMessage(qid, !keepResultCaps), zapFinishTimeout)
		}
		if res.ret.which != rpcRetResults {
			return rpcReturn{}, fmt.Errorf("datastore zap: %s", res.ret.errText)
		}
		return res.ret, nil
	case <-ctx.Done():
		l.pendMu.Lock()
		delete(l.pending, qid)
		l.pendMu.Unlock()
		_ = l.writeFrame(nil, encodeFinishMessage(qid, true), zapFinishTimeout)
		return rpcReturn{}, ctx.Err()
	}
}

func (l *zapLane) bootstrap(ctx context.Context) (uint32, error) {
	qid := l.nextQID.Add(1)
	ret, err := l.sendQuestion(ctx, qid, encodeBootstrapMessage(qid), true)
	if err != nil {
		return 0, fmt.Errorf("datastore zap bootstrap: %w", err)
	}
	capIdx, ok := ret.results.getCapIdx(0)
	if !ok {
		return 0, errors.New("datastore zap bootstrap: missing capability pointer")
	}
	return resolveExportedCapFromPayload(ret.results, capIdx)
}

func (l *zapLane) call(
	ctx context.Context,
	capID uint32,
	interfaceID uint64,
	methodID uint16,
	keepResultCaps bool,
	writeParams func(payload capnpStructBuilder),
) (rpcReturn, error) {
	qid := l.nextQID.Add(1)
	frame := encodeCallMessage(qid, capID, interfaceID, methodID, !keepResultCaps, writeParams)
	return l.sendQuestion(ctx, qid, frame, keepResultCaps)
}

func (l *zapLane) release(capID uint32) {
	if l == nil || l.closed.Load() {
		return
	}
	_ = l.writeFrame(nil, encodeReleaseMessage(capID, 1), zapFinishTimeout)
}

func (l *zapLane) authenticate(ctx context.Context, auth ZAPAuthCredentials) (string, error) {
	ret, err := l.call(ctx, l.bootstrapCap, ifaceIDDatastore, methodDSAuthenticate, false, func(payload capnpStructBuilder) {
		params := payload.initStruct(0, 0, 1)
		writeAuthCredentials(params.initStruct(0, 0, 4), auth)
	})
	if err != nil {
		return "", err
	}
	res, ok := ret.results.getStruct(0)
	if !ok {
		return "", errors.New("datastore zap authenticate: missing result struct")
	}
	if !res.bit(0) {
		return "", errors.New("datastore zap authenticate: authentication rejected")
	}
	return res.getText(0), nil
}

// ---------------------------------------------------------------------------
// Striped multi-lane Pure-PQ mTLS 1.3 ZAPClient
// ---------------------------------------------------------------------------

type laneDial struct {
	done chan struct{}
	lane *zapLane
	err  error
}

// ZAPClient is a concurrency-safe, multi-lane striped Pure-PQ mTLS 1.3 client
// for hanzoai/datastore's native ZapServer (:9996, datastore.zap).
type ZAPClient struct {
	addr        string
	auth        ZAPAuthCredentials
	tlsCfg      *tls.Config
	dialTimeout time.Duration

	closeCtx    context.Context
	closeCancel context.CancelFunc

	mu      sync.Mutex
	lanes   []*zapLane
	dialing []*laneDial
	rr      atomic.Uint64
	closed  atomic.Bool

	schemaMu    sync.RWMutex
	schemaCache map[string]map[string]string
}

// OpenZAP parses a zap:// / zap+pq:// / zap+purepq:// URL and returns a
// Pure-PQ mTLS 1.3 Hanzo Datastore client.
func OpenZAP(rawURL string) (*ZAPClient, error) {
	opts, err := ParseZAPURL(rawURL)
	if err != nil {
		return nil, err
	}
	return NewZAPClient(opts)
}

// NewZAPClient constructs a multi-lane Pure-PQ mTLS 1.3 Hanzo Datastore ZAP client.
func NewZAPClient(opts ZAPOptions) (*ZAPClient, error) {
	if strings.TrimSpace(opts.Addr) == "" {
		return nil, errors.New("datastore zap: empty addr")
	}
	tlsCfg, err := buildDSPurePQTLS(opts)
	if err != nil {
		return nil, err
	}
	timeout := opts.DialTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	nLanes := opts.Lanes
	if nLanes <= 0 {
		nLanes = transport.DefaultLanes()
	}
	if opts.Auth.Database == "" {
		opts.Auth.Database = zapDSDefaultDB
	}
	closeCtx, closeCancel := context.WithCancel(context.Background())
	return &ZAPClient{
		addr:        opts.Addr,
		auth:        opts.Auth,
		tlsCfg:      tlsCfg,
		dialTimeout: timeout,
		closeCtx:    closeCtx,
		closeCancel: closeCancel,
		lanes:       make([]*zapLane, nLanes),
		dialing:     make([]*laneDial, nLanes),
		schemaCache: make(map[string]map[string]string),
	}, nil
}

func (c *ZAPClient) acquireLane(ctx context.Context) (*zapLane, error) {
	idx := int(c.rr.Add(1)-1) % len(c.lanes)
	return c.acquireLaneSlot(ctx, idx)
}

func (c *ZAPClient) acquireLaneSlot(ctx context.Context, idx int) (*zapLane, error) {
	if c.closed.Load() {
		return nil, transport.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	for {
		c.mu.Lock()
		if c.closed.Load() {
			c.mu.Unlock()
			return nil, transport.ErrClosed
		}
		if l := c.lanes[idx]; l != nil && !l.isClosed() {
			c.mu.Unlock()
			return l, nil
		}
		inflight := c.dialing[idx]
		if inflight == nil {
			inflight = &laneDial{done: make(chan struct{})}
			c.dialing[idx] = inflight
			go c.dialSlot(idx, inflight, ctx)
		}
		c.mu.Unlock()

		select {
		case <-inflight.done:
			if inflight.err != nil {
				return nil, inflight.err
			}
			if inflight.lane != nil && !inflight.lane.isClosed() {
				return inflight.lane, nil
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (c *ZAPClient) dialSlot(idx int, d *laneDial, originCtx context.Context) {
	dialCtx, cancel := context.WithTimeout(context.WithoutCancel(originCtx), c.dialTimeout)
	stopClose := context.AfterFunc(c.closeCtx, cancel)
	lane, err := dialZAPLane(dialCtx, c.addr, c.tlsCfg, c.dialTimeout, c.auth)
	stopClose()
	cancel()

	var closeExtra *zapLane
	c.mu.Lock()
	if c.dialing[idx] == d {
		c.dialing[idx] = nil
	}
	if err != nil {
		d.err = err
	} else if c.closed.Load() {
		d.err = transport.ErrClosed
		closeExtra = lane
	} else if existing := c.lanes[idx]; existing != nil && !existing.isClosed() {
		d.lane = existing
		closeExtra = lane
	} else {
		lane.slot = idx
		c.lanes[idx] = lane
		d.lane = lane
	}
	close(d.done)
	c.mu.Unlock()

	if closeExtra != nil {
		_ = closeExtra.Close()
	}
}

func isStaleLaneErr(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var mid midFrameReadErr
	if errors.As(err, &mid) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, transport.ErrClosed) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "closed network connection")
}

func (c *ZAPClient) callBootstrap(
	ctx context.Context,
	methodID uint16,
	writeParams func(payload capnpStructBuilder),
) (rpcReturn, error) {
	lane, err := c.acquireLane(ctx)
	if err != nil {
		return rpcReturn{}, err
	}
	ret, err := lane.call(ctx, lane.bootstrapCap, ifaceIDDatastore, methodID, false, writeParams)
	if err != nil && isStaleLaneErr(err) && ctx.Err() == nil && !c.closed.Load() {
		lane.fail(err)
		fresh, dialErr := c.acquireLaneSlot(ctx, lane.slot)
		if dialErr != nil {
			return rpcReturn{}, dialErr
		}
		return fresh.call(ctx, fresh.bootstrapCap, ifaceIDDatastore, methodID, false, writeParams)
	}
	return ret, err
}

// Close shuts down every Pure-PQ mTLS 1.3 lane.
func (c *ZAPClient) Close() error {
	if c == nil || !c.closed.CompareAndSwap(false, true) {
		return nil
	}
	if c.closeCancel != nil {
		c.closeCancel()
	}
	c.mu.Lock()
	lanes := c.lanes
	c.lanes = make([]*zapLane, len(lanes))
	c.mu.Unlock()
	for _, l := range lanes {
		if l != nil {
			_ = l.Close()
		}
	}
	return nil
}

// TLSState returns the verified Pure-PQ TLS 1.3 state of an active lane.
func (c *ZAPClient) TLSState() *tls.ConnectionState {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, l := range c.lanes {
		if l != nil && !l.isClosed() {
			st := l.tlsState
			return &st
		}
	}
	return nil
}

// Authenticate verifies credentials against DB::Zap::Datastore.authenticate.
func (c *ZAPClient) Authenticate(ctx context.Context, auth ZAPAuthCredentials) (string, error) {
	lane, err := c.acquireLane(ctx)
	if err != nil {
		return "", err
	}
	return lane.authenticate(ctx, auth)
}

// Ping verifies Datastore reachability over Pure-PQ mTLS 1.3 ZAP (binary Native).
func (c *ZAPClient) Ping(ctx context.Context) error {
	_, err := c.ExecQuery(ctx, "SELECT 1", "Native")
	return err
}

// ExecQuery invokes DB::Zap::Datastore.execQuery and returns raw bytes in format
// (defaulting to ClickHouse binary columnar "Native" format; zero HTTP/JSON).
func (c *ZAPClient) ExecQuery(ctx context.Context, sql, format string) ([]byte, error) {
	if format == "" {
		format = "Native"
	}
	ret, err := c.callBootstrap(ctx, methodDSExecQuery, func(payload capnpStructBuilder) {
		params := payload.initStruct(0, 0, 3)
		params.setText(0, sql)
		params.setText(1, format)
		if c.auth != (ZAPAuthCredentials{}) {
			writeAuthCredentials(params.initStruct(2, 0, 4), c.auth)
		}
	})
	if err != nil {
		return nil, err
	}
	res, ok := ret.results.getStruct(0)
	if !ok {
		return nil, nil
	}
	return res.getData(0), nil
}

// Exec binds positional ? arguments safely and executes a DDL or DML statement.
func (c *ZAPClient) Exec(ctx context.Context, stmt string, args ...any) error {
	bound, err := bindDatastoreSQL(stmt, args)
	if err != nil {
		return err
	}
	_, err = c.ExecQuery(ctx, bound, "Native")
	return err
}

// Query binds positional ? arguments safely, runs SELECT in binary ClickHouse
// Native columnar format over Pure-PQ ZAP, and decodes each column into its
// native Go type (zero HTTP, zero JSON).
func (c *ZAPClient) Query(ctx context.Context, sql string, args ...any) ([]map[string]any, error) {
	bound, err := bindDatastoreSQL(sql, args)
	if err != nil {
		return nil, err
	}
	raw, err := c.ExecQuery(ctx, bound, "Native")
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, nil
	}
	return decodeDatastoreNativeRows(raw)
}

// Insert invokes DB::Zap::Datastore.insert and returns the number of written rows.
func (c *ZAPClient) Insert(ctx context.Context, database, table, format string, rows []byte) (uint64, error) {
	if database == "" {
		database = c.auth.Database
	}
	if format == "" {
		format = "Native"
	}
	ret, err := c.callBootstrap(ctx, methodDSInsert, func(payload capnpStructBuilder) {
		params := payload.initStruct(0, 0, 5)
		params.setText(0, database)
		params.setText(1, table)
		params.setText(2, format)
		params.setData(3, rows)
		if c.auth != (ZAPAuthCredentials{}) {
			writeAuthCredentials(params.initStruct(4, 0, 4), c.auth)
		}
	})
	if err != nil {
		return 0, err
	}
	res, ok := ret.results.getStruct(0)
	if !ok {
		return 0, nil
	}
	return res.uint64(0), nil
}

// InsertRows encodes tabular rows as a binary ClickHouse Native columnar block
// (revision 0, zero JSON) and appends them via DB::Zap::Datastore.insertColumnarBatch.
// table may be "db.table" or bare "table".
func (c *ZAPClient) InsertRows(ctx context.Context, table string, columns []string, rows [][]any) (uint64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	db, tbl := splitQualifiedTable(table, c.auth.Database)
	colTypes := c.lookupTableColumnTypes(ctx, db, tbl)
	payload, colChunks, err := encodeNativeInsertBlock(columns, rows, colTypes)
	if err != nil {
		return 0, err
	}
	written, err := c.InsertColumnarBatch(ctx, ColumnarBatch{
		Database: db,
		Table:    tbl,
		Format:   "Native",
		RowCount: uint64(len(rows)),
		Columns:  colChunks,
		Payload:  payload,
	})
	if err != nil {
		c.invalidateTableSchema(db, tbl)
		return 0, err
	}
	return written, nil
}

func (c *ZAPClient) invalidateTableSchema(db, tbl string) {
	c.schemaMu.Lock()
	delete(c.schemaCache, db+"."+tbl)
	c.schemaMu.Unlock()
}

func (c *ZAPClient) lookupTableColumnTypes(ctx context.Context, db, tbl string) map[string]string {
	key := db + "." + tbl
	c.schemaMu.RLock()
	cached, ok := c.schemaCache[key]
	c.schemaMu.RUnlock()
	if ok {
		return cached
	}
	raw, err := c.ExecQuery(ctx, fmt.Sprintf("DESCRIBE TABLE `%s`.`%s`", db, tbl), "Native")
	if err != nil || len(raw) == 0 {
		return nil
	}
	descRows, err := decodeDatastoreNativeRows(raw)
	if err != nil || len(descRows) == 0 {
		return nil
	}
	types := make(map[string]string, len(descRows))
	for _, r := range descRows {
		name, _ := r["name"].(string)
		typ, _ := r["type"].(string)
		if name != "" && typ != "" {
			types[name] = typ
		}
	}
	if len(types) == 0 {
		return nil
	}
	c.schemaMu.Lock()
	c.schemaCache[key] = types
	c.schemaMu.Unlock()
	return types
}

// InsertColumnarBatch invokes DB::Zap::Datastore.insertColumnarBatch.
func (c *ZAPClient) InsertColumnarBatch(ctx context.Context, batch ColumnarBatch) (uint64, error) {
	if batch.Database == "" {
		batch.Database = c.auth.Database
	}
	if batch.Auth == (ZAPAuthCredentials{}) {
		batch.Auth = c.auth
	}
	ret, err := c.callBootstrap(ctx, methodDSInsertColumnarBatch, func(payload capnpStructBuilder) {
		params := payload.initStruct(0, 0, 1)
		writeColumnarBatch(params.initStruct(0, 1, 6), batch)
	})
	if err != nil {
		return 0, err
	}
	res, ok := ret.results.getStruct(0)
	if !ok {
		return 0, nil
	}
	return res.uint64(0), nil
}

// ZAPInsertStream is an active DB::Zap::BatchInsertStream capability.
type ZAPInsertStream struct {
	lane   *zapLane
	capID  uint32
	closed atomic.Bool
}

// OpenInsertStream invokes DB::Zap::Datastore.openInsertStream.
func (c *ZAPClient) OpenInsertStream(ctx context.Context, database, table, format string) (*ZAPInsertStream, error) {
	lane, err := c.acquireLane(ctx)
	if err != nil {
		return nil, err
	}
	if database == "" {
		database = c.auth.Database
	}
	if format == "" {
		format = "Native"
	}
	ret, err := lane.call(ctx, lane.bootstrapCap, ifaceIDDatastore, methodDSOpenInsertStream, true, func(payload capnpStructBuilder) {
		params := payload.initStruct(0, 0, 4)
		params.setText(0, database)
		params.setText(1, table)
		params.setText(2, format)
		if c.auth != (ZAPAuthCredentials{}) {
			writeAuthCredentials(params.initStruct(3, 0, 4), c.auth)
		}
	})
	if err != nil {
		return nil, err
	}
	res, ok := ret.results.getStruct(0)
	if !ok {
		return nil, errors.New("datastore zap openInsertStream: missing result struct")
	}
	capIdx, ok := res.getCapIdx(0)
	if !ok {
		return nil, errors.New("datastore zap openInsertStream: missing stream capability")
	}
	exportID, err := resolveExportedCapFromPayload(ret.results, capIdx)
	if err != nil {
		return nil, err
	}
	return &ZAPInsertStream{lane: lane, capID: exportID}, nil
}

// PushBatch sends one ColumnarBatch over the open BatchInsertStream.
func (s *ZAPInsertStream) PushBatch(ctx context.Context, batch ColumnarBatch) (uint64, error) {
	if s.closed.Load() {
		return 0, transport.ErrClosed
	}
	ret, err := s.lane.call(ctx, s.capID, ifaceIDBatchInsertStream, methodInsertStreamPushBatch, false, func(payload capnpStructBuilder) {
		params := payload.initStruct(0, 0, 1)
		writeColumnarBatch(params.initStruct(0, 1, 6), batch)
	})
	if err != nil {
		return 0, err
	}
	res, ok := ret.results.getStruct(0)
	if !ok {
		return 0, nil
	}
	return res.uint64(0), nil
}

// Finish completes the BatchInsertStream and returns total written rows.
func (s *ZAPInsertStream) Finish(ctx context.Context) (uint64, error) {
	if s.closed.Load() {
		return 0, transport.ErrClosed
	}
	ret, err := s.lane.call(ctx, s.capID, ifaceIDBatchInsertStream, methodInsertStreamFinish, false, func(payload capnpStructBuilder) {
		payload.initStruct(0, 0, 0)
	})
	if err != nil {
		return 0, err
	}
	res, ok := ret.results.getStruct(0)
	if !ok {
		return 0, nil
	}
	return res.uint64(0), nil
}

// Close releases the remote BatchInsertStream capability.
func (s *ZAPInsertStream) Close() error {
	if s != nil && s.closed.CompareAndSwap(false, true) {
		s.lane.release(s.capID)
	}
	return nil
}

// ZAPQueryStream is an active DB::Zap::QueryResultStream capability.
type ZAPQueryStream struct {
	lane   *zapLane
	capID  uint32
	closed atomic.Bool
}

// StreamQuery invokes DB::Zap::Datastore.streamQuery.
func (c *ZAPClient) StreamQuery(ctx context.Context, sql, format string) (*ZAPQueryStream, error) {
	lane, err := c.acquireLane(ctx)
	if err != nil {
		return nil, err
	}
	if format == "" {
		format = "Native"
	}
	ret, err := lane.call(ctx, lane.bootstrapCap, ifaceIDDatastore, methodDSStreamQuery, true, func(payload capnpStructBuilder) {
		params := payload.initStruct(0, 0, 3)
		params.setText(0, sql)
		params.setText(1, format)
		if c.auth != (ZAPAuthCredentials{}) {
			writeAuthCredentials(params.initStruct(2, 0, 4), c.auth)
		}
	})
	if err != nil {
		return nil, err
	}
	res, ok := ret.results.getStruct(0)
	if !ok {
		return nil, errors.New("datastore zap streamQuery: missing result struct")
	}
	capIdx, ok := res.getCapIdx(0)
	if !ok {
		return nil, errors.New("datastore zap streamQuery: missing stream capability")
	}
	exportID, err := resolveExportedCapFromPayload(ret.results, capIdx)
	if err != nil {
		return nil, err
	}
	return &ZAPQueryStream{lane: lane, capID: exportID}, nil
}

// NextChunk reads the next bounded chunk from QueryResultStream.
func (s *ZAPQueryStream) NextChunk(ctx context.Context, maxBytes uint32) (chunk []byte, done bool, rowsRead uint64, err error) {
	if s.closed.Load() {
		return nil, true, 0, transport.ErrClosed
	}
	if maxBytes == 0 {
		maxBytes = defaultQueryChunkBytes
	}
	ret, err := s.lane.call(ctx, s.capID, ifaceIDQueryResultStream, methodQueryStreamNextChunk, false, func(payload capnpStructBuilder) {
		params := payload.initStruct(0, 1, 0)
		// NextChunkParams.maxBytes has Cap'n Proto default 1048576 (XOR on wire).
		params.setUint32(0, maxBytes^defaultQueryChunkBytes)
	})
	if err != nil {
		return nil, false, 0, err
	}
	res, ok := ret.results.getStruct(0)
	if !ok {
		return nil, true, 0, nil
	}
	return res.getData(0), res.bit(0), res.uint64(8), nil
}

// Cancel cancels the server-side streaming query.
func (s *ZAPQueryStream) Cancel(ctx context.Context) error {
	if s.closed.Load() {
		return nil
	}
	_, err := s.lane.call(ctx, s.capID, ifaceIDQueryResultStream, methodQueryStreamCancel, false, func(payload capnpStructBuilder) {
		payload.initStruct(0, 0, 0)
	})
	return err
}

// Close releases the remote QueryResultStream capability.
func (s *ZAPQueryStream) Close() error {
	if s != nil && s.closed.CompareAndSwap(false, true) {
		s.lane.release(s.capID)
	}
	return nil
}

// ---------------------------------------------------------------------------
// SQL binding, JSONEachRow encoding, and JSON typed row decoding
// ---------------------------------------------------------------------------

func splitQualifiedTable(table, defaultDB string) (db, tbl string) {
	table = strings.TrimSpace(table)
	if dot := strings.IndexByte(table, '.'); dot > 0 {
		return strings.Trim(table[:dot], "`"), strings.Trim(table[dot+1:], "`")
	}
	if defaultDB == "" {
		defaultDB = zapDSDefaultDB
	}
	return defaultDB, strings.Trim(table, "`")
}

func formatSQLLiteral(v any) (string, error) {
	switch x := v.(type) {
	case nil:
		return "NULL", nil
	case string:
		return quoteSQLString(x), nil
	case []byte:
		return quoteSQLString(string(x)), nil
	case bool:
		if x {
			return "1", nil
		}
		return "0", nil
	case int:
		return strconv.Itoa(x), nil
	case int8:
		return strconv.FormatInt(int64(x), 10), nil
	case int16:
		return strconv.FormatInt(int64(x), 10), nil
	case int32:
		return strconv.FormatInt(int64(x), 10), nil
	case int64:
		return strconv.FormatInt(x, 10), nil
	case uint:
		return strconv.FormatUint(uint64(x), 10), nil
	case uint8:
		return strconv.FormatUint(uint64(x), 10), nil
	case uint16:
		return strconv.FormatUint(uint64(x), 10), nil
	case uint32:
		return strconv.FormatUint(uint64(x), 10), nil
	case uint64:
		return strconv.FormatUint(x, 10), nil
	case float32:
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return "0", nil
		}
		return strconv.FormatFloat(float64(x), 'g', -1, 32), nil
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return "0", nil
		}
		return strconv.FormatFloat(x, 'g', -1, 64), nil
	case time.Time:
		return quoteSQLString(x.UTC().Format("2006-01-02 15:04:05.000")), nil
	default:
		return quoteSQLString(fmt.Sprint(x)), nil
	}
}

func quoteSQLString(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('\'')
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			b.WriteString(`\\`)
		case '\'':
			b.WriteString(`\'`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case 0:
			b.WriteString(`\0`)
		default:
			b.WriteByte(s[i])
		}
	}
	b.WriteByte('\'')
	return b.String()
}

func bindDatastoreSQL(query string, args []any) (string, error) {
	if len(args) == 0 {
		return query, nil
	}
	var b strings.Builder
	b.Grow(len(query) + len(args)*16)
	argIdx := 0
	inSingle := false
	inBacktick := false
	for i := 0; i < len(query); i++ {
		ch := query[i]
		if inSingle {
			b.WriteByte(ch)
			if ch == '\\' && i+1 < len(query) {
				i++
				b.WriteByte(query[i])
			} else if ch == '\'' {
				inSingle = false
			}
			continue
		}
		if inBacktick {
			b.WriteByte(ch)
			if ch == '`' {
				inBacktick = false
			}
			continue
		}
		switch ch {
		case '\'':
			inSingle = true
			b.WriteByte(ch)
		case '`':
			inBacktick = true
			b.WriteByte(ch)
		case '?':
			if argIdx >= len(args) {
				return "", fmt.Errorf("datastore zap: placeholder #%d has no argument", argIdx+1)
			}
			lit, err := formatSQLLiteral(args[argIdx])
			if err != nil {
				return "", err
			}
			b.WriteString(lit)
			argIdx++
		default:
			b.WriteByte(ch)
		}
	}
	return b.String(), nil
}

func inferNativeColumnType(rows [][]any, colIdx int) string {
	hasNil := false
	base := ""
	for _, r := range rows {
		if colIdx >= len(r) || r[colIdx] == nil {
			hasNil = true
			continue
		}
		if base != "" {
			continue
		}
		switch v := r[colIdx].(type) {
		case string, []byte:
			base = "String"
		case bool:
			base = "Bool"
		case int8:
			base = "Int8"
		case int16:
			base = "Int16"
		case int32:
			base = "Int32"
		case int, int64:
			base = "Int64"
		case uint8:
			base = "UInt8"
		case uint16:
			base = "UInt16"
		case uint32:
			base = "UInt32"
		case uint, uint64:
			base = "UInt64"
		case float32:
			base = "Float32"
		case float64:
			base = "Float64"
		case time.Time:
			base = "DateTime64(3, 'UTC')"
		case []string:
			base = "Array(String)"
		case map[string]string:
			base = "Map(String, String)"
		default:
			rv := reflect.ValueOf(v)
			if rv.Kind() == reflect.Ptr && rv.IsNil() {
				hasNil = true
				continue
			}
			base = "String"
		}
	}
	if base == "" {
		return "Nullable(String)"
	}
	if hasNil && !strings.HasPrefix(base, "Array(") && !strings.HasPrefix(base, "Map(") {
		return "Nullable(" + base + ")"
	}
	return base
}

func coerceNativeAppendValue(chType string, v any) any {
	if v == nil {
		return nil
	}
	base := unwrapChType(chType)
	switch x := v.(type) {
	case int:
		switch base {
		case "Int8":
			return int8(x)
		case "Int16":
			return int16(x)
		case "Int32":
			return int32(x)
		case "Int64":
			return int64(x)
		case "UInt8":
			return uint8(x)
		case "UInt16":
			return uint16(x)
		case "UInt32":
			return uint32(x)
		case "UInt64":
			return uint64(x)
		case "Float32":
			return float32(x)
		case "Float64":
			return float64(x)
		}
		return int64(x)
	case uint:
		switch base {
		case "UInt8":
			return uint8(x)
		case "UInt16":
			return uint16(x)
		case "UInt32":
			return uint32(x)
		case "Int64":
			return int64(x)
		}
		return uint64(x)
	case int64:
		switch base {
		case "UInt64":
			return uint64(x)
		case "UInt32":
			return uint32(x)
		case "Int32":
			return int32(x)
		case "UInt16":
			return uint16(x)
		case "Int16":
			return int16(x)
		case "UInt8":
			return uint8(x)
		case "Int8":
			return int8(x)
		}
	case uint64:
		switch base {
		case "Int64":
			return int64(x)
		case "UInt32":
			return uint32(x)
		case "Int32":
			return int32(x)
		}
	case bool:
		if base == "UInt8" {
			if x {
				return uint8(1)
			}
			return uint8(0)
		}
	case []byte:
		if base == "String" || strings.HasPrefix(base, "FixedString") {
			return string(x)
		}
	case time.Time:
		return x.UTC()
	}
	if base == "String" {
		if s, ok := v.(string); ok {
			return s
		}
		return fmt.Sprint(v)
	}
	return v
}

func encodeNativeInsertBlock(columns []string, rows [][]any, schemaTypes map[string]string) ([]byte, []ColumnChunk, error) {
	blk := &proto.Block{
		ServerContext: &column.ServerContext{Timezone: time.UTC},
	}
	colTypes := make([]string, len(columns))
	colChunks := make([]ColumnChunk, len(columns))
	for i, name := range columns {
		typ := ""
		if schemaTypes != nil {
			typ = schemaTypes[name]
		}
		if typ == "" {
			typ = inferNativeColumnType(rows, i)
		}
		colTypes[i] = typ
		colChunks[i] = ColumnChunk{Name: name, Type: typ}
		if err := blk.AddColumn(name, column.Type(typ)); err != nil {
			return nil, nil, fmt.Errorf("datastore zap: add Native column %s (%s): %w", name, typ, err)
		}
	}
	vals := make([]any, len(columns))
	for rIdx, row := range rows {
		if len(row) != len(columns) {
			return nil, nil, fmt.Errorf("datastore zap: row %d has %d values, want %d columns", rIdx, len(row), len(columns))
		}
		for i := range columns {
			vals[i] = coerceNativeAppendValue(colTypes[i], row[i])
		}
		if err := blk.Append(vals...); err != nil {
			return nil, nil, fmt.Errorf("datastore zap: append Native row %d: %w", rIdx, err)
		}
	}
	buf := new(chproto.Buffer)
	if err := blk.Encode(buf, 0); err != nil {
		return nil, nil, fmt.Errorf("datastore zap: encode Native block: %w", err)
	}
	return buf.Buf, colChunks, nil
}

func decodeDatastoreNativeRows(raw []byte) ([]map[string]any, error) {
	reader := chproto.NewReader(bufio.NewReader(bytes.NewReader(raw)))
	var out []map[string]any
	for {
		blk := &proto.Block{
			ServerContext: &column.ServerContext{Timezone: time.UTC},
		}
		if err := blk.Decode(reader, 0); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("datastore zap: decode Native result: %w", err)
		}
		names := blk.ColumnsNames()
		for r := range blk.Rows() {
			row := make(map[string]any, len(names))
			for ci, col := range blk.Columns {
				v := col.Row(r, false)
				if _, isNullable := col.(*column.Nullable); isNullable && v != nil {
					rv := reflect.ValueOf(v)
					if rv.Kind() == reflect.Ptr {
						if rv.IsNil() {
							v = nil
						} else {
							v = rv.Elem().Interface()
						}
					}
				}
				row[names[ci]] = v
			}
			out = append(out, row)
		}
	}
	return out, nil
}

func unwrapChType(t string) string {
	t = strings.TrimSpace(t)
	for {
		switch {
		case strings.HasPrefix(t, "Nullable(") && strings.HasSuffix(t, ")"):
			t = t[len("Nullable(") : len(t)-1]
		case strings.HasPrefix(t, "LowCardinality(") && strings.HasSuffix(t, ")"):
			t = t[len("LowCardinality(") : len(t)-1]
		default:
			return t
		}
	}
}

// ---------------------------------------------------------------------------
// driver.Conn adapter (lets hanzo-ds/go callers like poaireceipt run over ZAP)
// ---------------------------------------------------------------------------

// DriverConn adapts ZAPClient to github.com/hanzo-ds/go/lib/driver.Conn so
// existing writers (e.g., o11y poaireceipt.Writer) speak Pure-PQ ZAP natively.
func (c *ZAPClient) DriverConn() driver.Conn {
	return &zapDriverConn{c: c}
}

type zapDriverConn struct {
	c *ZAPClient
}

var _ driver.Conn = (*zapDriverConn)(nil)

func (d *zapDriverConn) Contributors() []string { return []string{"hanzo-zap"} }
func (d *zapDriverConn) ServerVersion() (*driver.ServerVersion, error) {
	return &driver.ServerVersion{DisplayName: "hanzo-datastore-zap"}, nil
}
func (d *zapDriverConn) Ping(ctx context.Context) error { return d.c.Ping(ctx) }
func (d *zapDriverConn) Close() error                   { return d.c.Close() }
func (d *zapDriverConn) Stats() driver.Stats            { return driver.Stats{} }
func (d *zapDriverConn) Exec(ctx context.Context, query string, args ...any) error {
	return d.c.Exec(ctx, query, args...)
}
func (d *zapDriverConn) AsyncInsert(ctx context.Context, query string, _ bool, args ...any) error {
	return d.c.Exec(ctx, query, args...)
}
func (d *zapDriverConn) Select(context.Context, any, string, ...any) error {
	return errors.New("datastore zap driver.Conn: use ZAPClient.Query for SELECT")
}
func (d *zapDriverConn) Query(context.Context, string, ...any) (driver.Rows, error) {
	return nil, errors.New("datastore zap driver.Conn: use ZAPClient.Query for SELECT")
}
func (d *zapDriverConn) QueryRow(context.Context, string, ...any) driver.Row {
	return nil
}

func (d *zapDriverConn) PrepareBatch(ctx context.Context, query string, _ ...driver.PrepareBatchOption) (driver.Batch, error) {
	table, cols, err := parseInsertIntoHeader(query)
	if err != nil {
		return nil, err
	}
	return &zapDriverBatch{
		ctx:     ctx,
		c:       d.c,
		table:   table,
		columns: cols,
	}, nil
}

func parseInsertIntoHeader(query string) (table string, cols []string, err error) {
	q := strings.TrimSpace(query)
	upper := strings.ToUpper(q)
	idx := strings.Index(upper, "INSERT INTO ")
	if idx < 0 {
		return "", nil, fmt.Errorf("datastore zap PrepareBatch: expected INSERT INTO, got %q", query)
	}
	rest := strings.TrimSpace(q[idx+len("INSERT INTO "):])
	openParen := strings.IndexByte(rest, '(')
	closeParen := strings.IndexByte(rest, ')')
	if openParen <= 0 || closeParen <= openParen {
		return "", nil, fmt.Errorf("datastore zap PrepareBatch: missing column list in %q", query)
	}
	table = strings.TrimSpace(rest[:openParen])
	for _, col := range strings.Split(rest[openParen+1:closeParen], ",") {
		c := strings.Trim(strings.TrimSpace(col), "`")
		if c != "" {
			cols = append(cols, c)
		}
	}
	if len(cols) == 0 {
		return "", nil, fmt.Errorf("datastore zap PrepareBatch: empty column list in %q", query)
	}
	return table, cols, nil
}

type zapDriverBatch struct {
	ctx     context.Context
	c       *ZAPClient
	table   string
	columns []string
	rows    [][]any
	sent    bool
	aborted bool
}

var _ driver.Batch = (*zapDriverBatch)(nil)

func (b *zapDriverBatch) Abort() error {
	b.aborted = true
	b.rows = nil
	return nil
}

func (b *zapDriverBatch) Append(v ...any) error {
	if b.sent || b.aborted {
		return errors.New("datastore zap batch already closed")
	}
	cp := make([]any, len(v))
	copy(cp, v)
	b.rows = append(b.rows, cp)
	return nil
}

func (b *zapDriverBatch) AppendStruct(v any) error {
	return errors.New("datastore zap batch: AppendStruct not supported")
}

func (b *zapDriverBatch) Column(int) driver.BatchColumn { return nil }
func (b *zapDriverBatch) Columns() []column.Interface   { return nil }
func (b *zapDriverBatch) Flush() error                  { return nil }
func (b *zapDriverBatch) IsSent() bool                  { return b.sent }
func (b *zapDriverBatch) Rows() int                     { return len(b.rows) }
func (b *zapDriverBatch) Close() error                  { return nil }

func (b *zapDriverBatch) Send() error {
	if b.sent || b.aborted {
		return nil
	}
	b.sent = true
	if len(b.rows) == 0 {
		return nil
	}
	_, err := b.c.InsertRows(b.ctx, b.table, b.columns, b.rows)
	return err
}
