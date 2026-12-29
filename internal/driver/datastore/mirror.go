package datastore

// The datastore OLAP mirror — the copy of the audit trail for fleet-wide,
// long-retention, cross-deployment query. It implements audit.Mirror.
//
// The datastore is the natural OLAP audit sink: the table is a MergeTree, which
// is INSERT-ONLY by engine — datastore rejects UPDATE/DELETE against it at parse
// time ("MergeTree does not support mutations"), so the mirror is append-only at
// the storage layer, matching the local chain's discipline. We create the table
// idempotently before the first insert (CREATE TABLE IF NOT EXISTS).
//
// This mirror is NEVER the integrity authority — the hash-chain is. Its rows carry
// the same seq + hash so an operator CAN cross-check the OLAP copy against the chain.
// The recorder decides what is sent and when (sdk/audit/mirror.go); what is done here
// is to store a batch once and to say so only when it is written.
//
// WRITTEN MEANS ON ONE COPY. The others fetch it from there. A server lost before
// they did takes confirmed records with it, and they are still in the chain.

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	datastore "github.com/hanzo-ds/go"
	"hanzo.ai/cloud/internal/driver/pq"
	"hanzo.ai/cloud/sdk/audit"
	luxlog "lux.network/log"
)

// mirror is the audit table in the datastore.
type mirror struct {
	mu          sync.Mutex
	conn        datastore.Conn
	zap         *ZAPClient // set when conn speaks ZAP, whose selects go through the client
	rawAddr     string
	db          string
	canFallback bool
	table       string // db.table
	made        atomic.Bool
}

// tokenHolds is how long after its first try a batch is still recognised by its token
// alone: half of what a replicated table remembers by default
// (replicated_deduplication_window_seconds, an hour).
const tokenHolds = 30 * time.Minute

// auditEnv reads CLOUD_AUDIT_DATASTORE_<suffix>; auditEnvOr adds a default when unset.
func auditEnv(suffix string) string {
	return os.Getenv("CLOUD_AUDIT_DATASTORE_" + suffix)
}

func auditEnvOr(suffix, def string) string {
	if v := auditEnv(suffix); v != "" {
		return v
	}
	return def
}

// New builds the OLAP mirror from operator config, or returns nil when no datastore is
// configured (mirroring is optional — the local chain is the authority). It does not
// connect: a datastore that is away when the process starts is reached when it is back.
//
// Config (all from env / KMS-injected secrets, never hard-coded):
//
//	CLOUD_AUDIT_DATASTORE_ZAP_ADDR  optional Pure-PQ ZAP override (zap+pq://...:9996)
//	CLOUD_AUDIT_DATASTORE_ADDR      datastore endpoint (internal Hanzo datastore hosts
//	                                promote automatically to Pure-PQ ZAP :9996)
//	CLOUD_AUDIT_DATASTORE_DB        database (default "hanzo")
//	CLOUD_AUDIT_DATASTORE_TABLE     table (default "audit_log")
//	CLOUD_AUDIT_DATASTORE_USER      user
//	CLOUD_AUDIT_DATASTORE_PASSWORD  password (KMS-backed secret)
func New(log luxlog.Logger) (audit.Mirror, error) {
	rawAddr := auditEnv("ADDR")
	addr, useZAP := ResolveAuditEndpoint(rawAddr)
	if addr == "" {
		return nil, nil // no datastore configured — local chain only.
	}
	db := auditEnvOr("DB", "hanzo")
	table := auditEnvOr("TABLE", "audit_log")
	explicitZAP := strings.TrimSpace(auditEnv("ZAP_ADDR")) != "" || IsZAPURL(rawAddr)

	m := &mirror{
		rawAddr:     rawAddr,
		db:          db,
		canFallback: useZAP && !explicitZAP && !pq.RequirePQ(),
		table:       db + "." + table,
	}
	if useZAP {
		opts, parseErr := ParseZAPURL(addr)
		if parseErr != nil {
			return nil, fmt.Errorf("audit mirror: %w", parseErr)
		}
		if opts.Auth.Database == "" {
			opts.Auth.Database = db
		}
		if opts.Auth.User == "" {
			opts.Auth.User = auditEnv("USER")
		}
		if opts.Auth.Password == "" {
			opts.Auth.Password = auditEnv("PASSWORD")
		}
		opts.DialTimeout = 5 * time.Second
		zc, zerr := NewZAPClient(opts)
		if zerr != nil {
			return nil, fmt.Errorf("audit mirror: %w", zerr)
		}
		m.zap, m.conn = zc, zc.DriverConn()
	} else {
		opts, oerr := buildAuditMirrorOptions(addr, db)
		if oerr != nil {
			return nil, fmt.Errorf("audit mirror: %w", oerr)
		}
		conn, err := datastore.Open(opts)
		if err != nil {
			return nil, fmt.Errorf("audit mirror: open: %w", err)
		}
		m.conn = conn
	}
	if log != nil {
		log.Info("audit OLAP mirror configured", "addr", addr, "table", m.table, "zap", m.zap != nil)
	}
	return m, nil
}

func buildAuditMirrorOptions(addr, db string) (*datastore.Options, error) {
	explicitTLS := false
	if v := strings.TrimSpace(auditEnv("TLS")); v != "" {
		if b, err := strconv.ParseBool(v); err == nil && b {
			explicitTLS = true
		}
	}
	if strings.Contains(addr, "://") {
		opts, err := ParseDSNForRole(addr, "cloud")
		if err != nil {
			return nil, err
		}
		if opts.Auth.Database == "" {
			opts.Auth.Database = db
		}
		if opts.Auth.Username == "" {
			opts.Auth.Username = auditEnv("USER")
		}
		if opts.Auth.Password == "" {
			opts.Auth.Password = auditEnv("PASSWORD")
		}
		if opts.DialTimeout <= 0 {
			opts.DialTimeout = 5 * time.Second
		}
		if explicitTLS && opts.TLS == nil {
			if err := ConfigureOptions(addr, opts, true, TLSOptions{Role: "cloud"}); err != nil {
				return nil, err
			}
		} else if opts.TLS != nil && len(opts.TLS.Certificates) > 0 && opts.TLS.Certificates[0].Leaf != nil {
			ApplyAuthForMTLS(&opts.Auth, strings.TrimSpace(opts.TLS.Certificates[0].Leaf.Subject.CommonName))
		}
		return opts, nil
	}

	dialAddr, ztDial := PrepareAddr(addr)
	opts := &datastore.Options{
		Addr: []string{dialAddr},
		Auth: datastore.Auth{
			Database: db,
			Username: auditEnv("USER"),
			Password: auditEnv("PASSWORD"),
		},
		DialContext: ztDial,
		DialTimeout: 5 * time.Second,
	}
	if IsHTTPAddr(addr) {
		opts.Protocol = datastore.HTTP
	}
	if err := ConfigureOptions(addr, opts, explicitTLS, TLSOptions{Role: "cloud"}); err != nil {
		return nil, err
	}
	return opts, nil
}

// ensureTable creates the append-only audit table if it does not exist. MergeTree
// = insert-only (mutations rejected at parse time). Partitioned by month and
// ordered for the (org, time) query pattern; seq + hash are carried so the OLAP
// copy is cross-checkable against the local chain.
func (m *mirror) clients() (datastore.Conn, *ZAPClient) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.conn, m.zap
}

func (m *mirror) fallbackIfQueryIDEmpty(err error) bool {
	if !IsQueryIDEmptyErr(err) {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.canFallback {
		return false
	}
	opts, oerr := buildAuditMirrorOptions(m.rawAddr, m.db)
	if oerr != nil {
		return false
	}
	conn, cerr := datastore.Open(opts)
	if cerr != nil {
		return false
	}
	if m.zap != nil {
		_ = m.zap.Close()
		m.zap = nil
	}
	m.conn = conn
	m.canFallback = false
	return true
}

func (m *mirror) ensureTable(ctx context.Context) error {
	ddl := fmt.Sprintf(`
CREATE TABLE IF NOT EXISTS %s (
  seq        UInt64,
  ts         DateTime64(3, 'UTC'),
  actor_org  LowCardinality(String),
  actor_sub  String,
  actor_email String,
  action     LowCardinality(String),
  res_type   LowCardinality(String),
  res_id     String,
  auth_method LowCardinality(String),
  is_admin   UInt8,
  result     LowCardinality(String),
  status     UInt16,
  reason     String,
  source_ip  String,
  user_agent String,
  request_id String,
  method     LowCardinality(String),
  path       String,
  prev_hash  String,
  hash       String
) ENGINE = MergeTree
PARTITION BY toYYYYMM(ts)
ORDER BY (actor_org, ts, seq)`, m.table)
	conn, _ := m.clients()
	if err := conn.Exec(ctx, ddl); err != nil {
		return fmt.Errorf("audit mirror: ensure table: %w", err)
	}
	return nil
}

// Store implements audit.Mirror. The before/after diffs are DELIBERATELY not here, and
// audit.Batch does not carry them: keeping the (already-redacted but still
// payload-bearing) diffs out of the fleet warehouse minimizes the blast radius of a
// warehouse compromise. The full record lives only in the access-controlled chain.
//
// A batch that was tried before may be stored already, its answer lost. While the
// table remembers it, the token settles that. Later, and where the token does not reach
// the table, every copy is asked which records it has, and only the others are sent.
func (m *mirror) Store(ctx context.Context, b audit.Batch) error {
	if !m.made.Load() {
		if err := m.ensureTable(ctx); err != nil {
			if !m.fallbackIfQueryIDEmpty(err) {
				return err
			}
			if retryErr := m.ensureTable(ctx); retryErr != nil {
				return retryErr
			}
		}
		m.made.Store(true)
	}
	_, zc := m.clients()
	if b.Tries > 1 {
		copies, replicated, err := m.copies(ctx)
		if err != nil {
			return err
		}
		if !replicated || zc != nil || time.Since(b.First) > tokenHolds {
			missing, err := m.missing(ctx, copies, b.Records)
			if err != nil || len(missing) == 0 {
				return err
			}
			if len(missing) < len(b.Records) {
				b.Token += ":" + strconv.FormatUint(missing[0].Seq, 10)
				b.Records = missing
			}
		}
	}
	return m.insert(ctx, b)
}

func (m *mirror) insert(ctx context.Context, b audit.Batch) error {
	ctx = datastore.Context(ctx, datastore.WithSettings(datastore.Settings{
		// The answer has to mean "written", and the block has to be this batch alone.
		"async_insert":               0,
		"insert_deduplicate":         1,
		"insert_deduplication_token": b.Token,
		"deduplicate_blocks_in_dependent_materialized_views": 1,
	}))
	conn, _ := m.clients()
	batch, err := conn.PrepareBatch(ctx, "INSERT INTO "+m.table+` (
  seq, ts, actor_org, actor_sub, actor_email, action, res_type, res_id,
  auth_method, is_admin, result, status, reason, source_ip, user_agent,
  request_id, method, path, prev_hash, hash)`)
	if err != nil {
		return fmt.Errorf("audit mirror: prepare: %w", err)
	}
	for _, r := range b.Records {
		if err := batch.Append(
			r.Seq, r.Time.UTC(), r.Actor.Org, r.Actor.Sub, r.Actor.Email,
			r.Action, r.Resource.Type, r.Resource.ID,
			r.Auth.Method, boolToUint8(r.Auth.IsAdmin),
			r.Outcome.Result, uint16(r.Outcome.Status), r.Outcome.Reason,
			r.SourceIP, r.UserAgent, r.RequestID, r.Method, r.Path,
			r.PrevHash, r.Hash,
		); err != nil {
			_ = batch.Abort()
			return fmt.Errorf("audit mirror: append: %w", err)
		}
	}
	return batch.Send()
}

// copies is where to look for what the table holds: in every copy of it, because one
// may not have yet what another has written, or in the table itself when it has no
// others. replicated says that it has.
func (m *mirror) copies(ctx context.Context) (from string, replicated bool, err error) {
	db, name, _ := strings.Cut(m.table, ".")
	rows, err := m.pairs(ctx, "SELECT engine AS a, name AS b FROM system.tables WHERE database = ? AND name = ?", db, name)
	if err != nil {
		return "", false, fmt.Errorf("audit mirror: engine of %s: %w", m.table, err)
	}
	if len(rows) == 1 && strings.HasPrefix(rows[0][0], "Replicated") {
		return "clusterAllReplicas('{cluster}', " + m.table + ")", true, nil
	}
	return m.table, false, nil
}

// missing answers which of recs no copy holds. A copy that does not answer fails the
// question: it may be the one that does.
func (m *mirror) missing(ctx context.Context, copies string, recs []audit.Record) ([]audit.Record, error) {
	first, last := recs[0].Time, recs[0].Time
	for _, r := range recs {
		if r.Time.Before(first) {
			first = r.Time
		}
		if r.Time.After(last) {
			last = r.Time
		}
	}
	rows, err := m.pairs(ctx, "SELECT DISTINCT toString(seq) AS a, hash AS b FROM "+copies+
		" WHERE ts >= fromUnixTimestamp64Milli(toInt64(?)) AND ts <= fromUnixTimestamp64Milli(toInt64(?)) AND seq >= ? AND seq <= ?"+
		" SETTINGS skip_unavailable_shards = 0",
		first.UnixMilli(), last.UnixMilli(), recs[0].Seq, recs[len(recs)-1].Seq)
	if err != nil {
		return nil, fmt.Errorf("audit mirror: what the copies hold: %w", err)
	}
	have := make(map[[2]string]bool, len(rows))
	for _, row := range rows {
		have[row] = true
	}
	var missing []audit.Record
	for _, r := range recs {
		if !have[[2]string{strconv.FormatUint(r.Seq, 10), r.Hash}] {
			missing = append(missing, r)
		}
	}
	return missing, nil
}

// pairs runs a select of two text columns, a and b, on either connection.
func (m *mirror) pairs(ctx context.Context, query string, args ...any) (out [][2]string, err error) {
	conn, zc := m.clients()
	if zc != nil {
		rows, err := zc.Query(ctx, query, args...)
		for _, row := range rows {
			out = append(out, [2]string{fmt.Sprint(row["a"]), fmt.Sprint(row["b"])})
		}
		return out, err
	}
	rows, err := conn.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p [2]string
		if err := rows.Scan(&p[0], &p[1]); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Close closes the connection to the datastore.
func (m *mirror) Close() error {
	conn, _ := m.clients()
	return conn.Close()
}

// Checkpoint persists a head-digest checkpoint to an INDEPENDENT digest table in
// the datastore — the AU-9 tail-truncation anchor. Because this lives in a store
// SEPARATE from the local SQLite chain, truncating the chain cannot also rewrite
// the checkpoint history: an external monitor querying this table sees the count
// series and alerts on any regression. Best-effort; a failure is dropped by the
// Recorder (the structured log carries the same digest). Implements
// audit.CheckpointSink.
func (m *mirror) Checkpoint(ctx context.Context, cp audit.Checkpoint) error {
	if err := m.ensureCheckpointTable(ctx); err != nil {
		if !m.fallbackIfQueryIDEmpty(err) {
			return err
		}
		if retryErr := m.ensureCheckpointTable(ctx); retryErr != nil {
			return retryErr
		}
	}
	conn, _ := m.clients()
	batch, err := conn.PrepareBatch(ctx, "INSERT INTO "+m.table+"_checkpoints (ts, count, head)")
	if err != nil {
		return fmt.Errorf("audit mirror: checkpoint prepare: %w", err)
	}
	if err := batch.Append(cp.Time.UTC(), cp.Count, cp.Head); err != nil {
		_ = batch.Abort()
		return fmt.Errorf("audit mirror: checkpoint append: %w", err)
	}
	return batch.Send()
}

// ensureCheckpointTable creates the append-only checkpoint digest table. A plain
// MergeTree ordered by time — the monitor reads the latest rows and checks that
// count never decreases.
func (m *mirror) ensureCheckpointTable(ctx context.Context) error {
	ddl := fmt.Sprintf(`
CREATE TABLE IF NOT EXISTS %s_checkpoints (
  ts    DateTime64(3, 'UTC'),
  count UInt64,
  head  String
) ENGINE = MergeTree
ORDER BY ts`, m.table)
	conn, _ := m.clients()
	if err := conn.Exec(ctx, ddl); err != nil {
		return fmt.Errorf("audit mirror: ensure checkpoint table: %w", err)
	}
	return nil
}

func boolToUint8(b bool) uint8 {
	if b {
		return 1
	}
	return 0
}
