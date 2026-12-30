package zoo

// store.go — Durable SQL persistence for mutable generation metadata/docs and
// live timestamped status updates, backed by per-org *sql.DB (via cloud.OrgStore
// or an injected *sql.DB) with automatic graceful in-memory fallback when no
// writable database is configured in unit tests.

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
)

const zooSchemaSQL = `
CREATE TABLE IF NOT EXISTS zoo_generation_state (
	family             TEXT NOT NULL,
	generation         TEXT NOT NULL,
	stage              TEXT NOT NULL DEFAULT '',
	visibility         TEXT NOT NULL DEFAULT '',
	owner              TEXT NOT NULL DEFAULT '',
	workstream         TEXT NOT NULL DEFAULT '',
	summary            TEXT NOT NULL DEFAULT '',
	docs_markdown      TEXT NOT NULL DEFAULT '',
	next_milestone     TEXT NOT NULL DEFAULT '',
	sha256_verified    INTEGER,
	bf16_gates_passed  INTEGER,
	quant_gates_passed INTEGER,
	gate_total         INTEGER,
	gate_program       TEXT NOT NULL DEFAULT '',
	receipt_refs_json  TEXT NOT NULL DEFAULT '',
	formats_json       TEXT NOT NULL DEFAULT '',
	blockers_json      TEXT NOT NULL DEFAULT '',
	updated_at         TEXT NOT NULL DEFAULT '',
	updated_by         TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (family, generation)
);

CREATE TABLE IF NOT EXISTS zoo_status_updates (
	id          TEXT PRIMARY KEY,
	family      TEXT NOT NULL,
	species     TEXT NOT NULL,
	generation  TEXT NOT NULL,
	kind        TEXT NOT NULL,
	title       TEXT NOT NULL,
	body        TEXT NOT NULL DEFAULT '',
	metrics_json TEXT NOT NULL DEFAULT '{}',
	commit_sha  TEXT NOT NULL DEFAULT '',
	receipt_url TEXT NOT NULL DEFAULT '',
	visibility  TEXT NOT NULL DEFAULT 'public',
	actor       TEXT NOT NULL DEFAULT '',
	created_at  TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_zoo_status_updates_created ON zoo_status_updates(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_zoo_status_updates_fg ON zoo_status_updates(family, generation, created_at DESC);

CREATE TABLE IF NOT EXISTS zoo_generation_leases (
	org             TEXT NOT NULL DEFAULT 'hanzo',
	family          TEXT NOT NULL,
	species         TEXT NOT NULL DEFAULT '',
	generation      TEXT NOT NULL,
	track           TEXT NOT NULL DEFAULT '',
	mode            TEXT NOT NULL DEFAULT 'exclusive',
	holder          TEXT NOT NULL DEFAULT '',
	work            TEXT NOT NULL DEFAULT '',
	node            TEXT NOT NULL DEFAULT '',
	job_id          TEXT NOT NULL DEFAULT '',
	fencing_token   INTEGER NOT NULL DEFAULT 0,
	claimed_at      TEXT NOT NULL DEFAULT '',
	renewed_at      TEXT NOT NULL DEFAULT '',
	expires_at      TEXT NOT NULL DEFAULT '',
	expires_unix_ns INTEGER NOT NULL DEFAULT 0,
	active          INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (org, family, generation, track)
);

CREATE INDEX IF NOT EXISTS idx_zoo_generation_leases_fg ON zoo_generation_leases(org, family, generation);

CREATE TABLE IF NOT EXISTS zoo_weight_audits (
	org              TEXT NOT NULL DEFAULT 'hanzo',
	family           TEXT NOT NULL,
	species          TEXT NOT NULL DEFAULT '',
	generation       TEXT NOT NULL,
	artifact_key     TEXT NOT NULL,
	format           TEXT NOT NULL DEFAULT '',
	hf_repo          TEXT NOT NULL DEFAULT '',
	hf_revision      TEXT NOT NULL DEFAULT '',
	weight_sha256    TEXT NOT NULL DEFAULT '',
	hf_sha256_match  INTEGER NOT NULL DEFAULT 0,
	sha_verified     INTEGER NOT NULL DEFAULT 0,
	decode_tok_s     REAL,
	ttft_ms          REAL,
	peak_vram_gib    REAL,
	gate_program     TEXT NOT NULL DEFAULT '',
	gates_passed     INTEGER NOT NULL DEFAULT 0,
	gates_total      INTEGER NOT NULL DEFAULT 12,
	track            TEXT NOT NULL DEFAULT '',
	visibility       TEXT NOT NULL DEFAULT 'public',
	checks_json      TEXT NOT NULL DEFAULT '{}',
	confirmed        INTEGER NOT NULL DEFAULT 0,
	confirmed_by     TEXT NOT NULL DEFAULT '',
	confirmed_at     TEXT NOT NULL DEFAULT '',
	confirmed_sha256 TEXT NOT NULL DEFAULT '',
	confirm_note     TEXT NOT NULL DEFAULT '',
	updated_at       TEXT NOT NULL DEFAULT '',
	updated_by       TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (org, family, generation, artifact_key)
);

CREATE INDEX IF NOT EXISTS idx_zoo_weight_audits_fg ON zoo_weight_audits(org, family, generation);

CREATE TABLE IF NOT EXISTS zoo_agent_heartbeats (
	org               TEXT NOT NULL DEFAULT 'hanzo',
	agent_id          TEXT NOT NULL,
	session_name      TEXT NOT NULL DEFAULT '',
	agent_harness     TEXT NOT NULL DEFAULT '',
	agent_llm         TEXT NOT NULL DEFAULT '',
	machine_id        TEXT NOT NULL DEFAULT '',
	hardware_class    TEXT NOT NULL DEFAULT '',
	gpu_backend       TEXT NOT NULL DEFAULT '',
	target_model      TEXT NOT NULL DEFAULT '',
	study_id          TEXT NOT NULL DEFAULT '',
	phase             TEXT NOT NULL DEFAULT '',
	step_current      INTEGER NOT NULL DEFAULT 0,
	step_total        INTEGER NOT NULL DEFAULT 0,
	last_metric       TEXT NOT NULL DEFAULT '',
	job_id            TEXT NOT NULL DEFAULT '',
	eta               TEXT NOT NULL DEFAULT '',
	ttl_seconds       INTEGER NOT NULL DEFAULT 300,
	status            TEXT NOT NULL DEFAULT 'active',
	actor             TEXT NOT NULL DEFAULT '',
	last_heartbeat_at TEXT NOT NULL DEFAULT '',
	updated_at        TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (org, agent_id)
);

CREATE INDEX IF NOT EXISTS idx_zoo_agent_heartbeats_org ON zoo_agent_heartbeats(org, updated_at DESC);

CREATE TABLE IF NOT EXISTS zoo_evolution_rounds (
	round_id                TEXT PRIMARY KEY,
	model_id                TEXT NOT NULL DEFAULT 'zen8',
	family                  TEXT NOT NULL DEFAULT 'zen',
	generation              TEXT NOT NULL DEFAULT 'zen8',
	status                  TEXT NOT NULL DEFAULT 'active',
	base_checkpoint_sha256  TEXT NOT NULL DEFAULT '',
	promotion_gate          TEXT NOT NULL DEFAULT '12/12 hanzo-gate + blind SEI v1.0',
	min_cosine              REAL NOT NULL DEFAULT 0.25,
	max_rel_frob            REAL NOT NULL DEFAULT 0.05,
	trim_fraction           REAL NOT NULL DEFAULT 0.2,
	max_norm_ratio          REAL NOT NULL DEFAULT 5.0,
	target_subspace         TEXT NOT NULL DEFAULT '',
	description             TEXT NOT NULL DEFAULT '',
	created_at              TEXT NOT NULL DEFAULT '',
	updated_at              TEXT NOT NULL DEFAULT '',
	updated_by              TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS zoo_evolution_deltas (
	id                       TEXT PRIMARY KEY,
	round_id                 TEXT NOT NULL,
	schema_version           TEXT NOT NULL DEFAULT 'zen8-fed-delta/v1',
	base_checkpoint_sha256   TEXT NOT NULL,
	contributor_node_id      TEXT NOT NULL,
	contributor_node_id_norm TEXT NOT NULL,
	contributor_actor        TEXT NOT NULL DEFAULT '',
	opt_in_consent           INTEGER NOT NULL DEFAULT 1,
	payload_sha256           TEXT NOT NULL,
	payload_encoding         TEXT NOT NULL DEFAULT 'safetensors',
	max_rel_frob             REAL NOT NULL DEFAULT 0.0,
	observed_l2_norm         REAL NOT NULL DEFAULT 0.0,
	hardware_arch            TEXT NOT NULL DEFAULT '',
	local_eval_summary_json  TEXT NOT NULL DEFAULT '{}',
	ml_dsa_65_pubkey_hex     TEXT NOT NULL DEFAULT '',
	signature_hex            TEXT NOT NULL DEFAULT '',
	organization             TEXT NOT NULL DEFAULT 'Hanzo AI, Inc. · San Francisco, CA',
	url                      TEXT NOT NULL DEFAULT 'https://hanzo.ai',
	status                   TEXT NOT NULL DEFAULT 'pending_verification',
	created_at               TEXT NOT NULL DEFAULT '',
	received_at              TEXT NOT NULL DEFAULT '',
	UNIQUE (round_id, contributor_node_id_norm),
	UNIQUE (round_id, payload_sha256)
);

CREATE INDEX IF NOT EXISTS idx_zoo_evolution_deltas_round ON zoo_evolution_deltas(round_id, received_at DESC);
CREATE INDEX IF NOT EXISTS idx_zoo_evolution_deltas_pubkey ON zoo_evolution_deltas(round_id, ml_dsa_65_pubkey_hex);
`

// GenerationOverride holds durable mutable overrides layered on top of the
// canonical baseline catalog for one (family, generation).
type GenerationOverride struct {
	Family           string          `json:"family"`
	Generation       string          `json:"generation"`
	Stage            string          `json:"stage,omitempty"`
	Visibility       string          `json:"visibility,omitempty"`
	Owner            string          `json:"owner,omitempty"`
	Workstream       string          `json:"workstream,omitempty"`
	Summary          string          `json:"summary,omitempty"`
	DocsMarkdown     string          `json:"docs_markdown,omitempty"`
	NextMilestone    string          `json:"next_milestone,omitempty"`
	SHA256Verified   *bool           `json:"sha256_verified,omitempty"`
	BF16GatesPassed  *int            `json:"bf16_gates_passed,omitempty"`
	QuantGatesPassed *int            `json:"quant_gates_passed,omitempty"`
	GateTotal        *int            `json:"gate_total,omitempty"`
	GateProgram      string          `json:"gate_program,omitempty"`
	ReceiptRefs      []string        `json:"receipt_refs,omitempty"`
	HasReceiptRefs   bool            `json:"-"`
	Formats          []FormatVariant `json:"formats,omitempty"`
	HasFormats       bool            `json:"-"`
	Blockers         []string        `json:"blockers,omitempty"`
	HasBlockers      bool            `json:"-"`
	UpdatedAt        string          `json:"updated_at,omitempty"`
	UpdatedBy        string          `json:"updated_by,omitempty"`
}

// StatusUpdate is one timestamped progress/gate/release/blocker event appended
// to a family generation.
type StatusUpdate struct {
	ID         string         `json:"id"`
	Family     string         `json:"family"`
	Species    string         `json:"species"`
	Generation string         `json:"generation"`
	Kind       string         `json:"kind"`
	Title      string         `json:"title"`
	Body       string         `json:"body,omitempty"`
	Metrics    map[string]any `json:"metrics,omitempty"`
	CommitSHA  string         `json:"commit_sha,omitempty"`
	ReceiptURL string         `json:"receipt_url,omitempty"`
	Visibility string         `json:"visibility"`
	Actor      string         `json:"actor"`
	CreatedAt  string         `json:"created_at"`
}

// sqlZooDB wraps one *sql.DB connection and satisfies io.Closer for OrgStore.
type sqlZooDB struct {
	db    *sql.DB
	owned bool
}

func openSQLZooDB(raw *sql.DB) (*sqlZooDB, error) {
	return initSQLZooDB(raw, true)
}

func initSQLZooDB(raw *sql.DB, owned bool) (*sqlZooDB, error) {
	_, _ = raw.Exec(`PRAGMA busy_timeout = 5000;`)
	if _, err := raw.Exec(zooSchemaSQL); err != nil {
		if owned {
			_ = raw.Close()
		}
		return nil, fmt.Errorf("zoo sql schema init: %w", err)
	}
	return &sqlZooDB{db: raw, owned: owned}, nil
}

func (s *sqlZooDB) Close() error {
	if s == nil || s.db == nil || !s.owned {
		return nil
	}
	return s.db.Close()
}

// zooStore coordinates durable SQL storage (injected DB or per-org OrgStore)
// with a concurrency-safe in-memory fallback when no writable DB is available.
type zooStore struct {
	direct   *sqlZooDB
	orgStore *cloud.OrgStore[*sqlZooDB]
	log      interface{ Warn(string, ...any) }
	now      func() time.Time
	leaseMu  sync.Mutex
	evoMu    sync.Mutex

	memMu         sync.RWMutex
	memStates     map[string]map[string]GenerationOverride // org -> "family/gen" -> override
	memUpdates    map[string][]StatusUpdate                // org -> updates
	memLeases     map[string]map[string]leaseRow           // org -> "family/gen/track" -> leaseRow
	memAudits     map[string]map[string]WeightAudit        // org -> "family/gen/artifact_key" -> audit
	memHeartbeats map[string]map[string]AgentHeartbeat     // org -> agent_id -> heartbeat
	memEvoRounds  map[string]EvolutionRound                // round_id -> round override
	memEvoDeltas  map[string][]EvolutionDeltaRecord        // round_id -> submitted deltas
}

func newZooStore(b cloud.Base, opt Options) (*zooStore, error) {
	nowFn := opt.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	st := &zooStore{
		log:           b.Log,
		now:           nowFn,
		memStates:     map[string]map[string]GenerationOverride{},
		memUpdates:    map[string][]StatusUpdate{},
		memLeases:     map[string]map[string]leaseRow{},
		memAudits:     map[string]map[string]WeightAudit{},
		memHeartbeats: map[string]map[string]AgentHeartbeat{},
		memEvoRounds:  map[string]EvolutionRound{},
		memEvoDeltas:  map[string][]EvolutionDeltaRecord{},
	}
	if opt.DB != nil {
		db, err := initSQLZooDB(opt.DB, false)
		if err != nil {
			return nil, err
		}
		st.direct = db
		return st, nil
	}
	if !opt.MemoryOnly {
		if strings.TrimSpace(opt.DataDir) != "" {
			b.DataDir = strings.TrimSpace(opt.DataDir)
		}
		if b.DataDir != "" {
			st.orgStore = cloud.NewOrgStore(b, "zoo", openSQLZooDB)
		}
	}
	return st, nil
}

func (s *zooStore) close() error {
	if s == nil {
		return nil
	}
	if s.orgStore != nil {
		s.orgStore.CloseAll()
	}
	if s.direct != nil {
		return s.direct.Close()
	}
	return nil
}

func (s *zooStore) dbFor(org string) *sql.DB {
	if s == nil {
		return nil
	}
	if s.direct != nil {
		return s.direct.db
	}
	if s.orgStore != nil {
		ns, err := principal.OrgNamespace(org, "")
		if err != nil {
			return nil
		}
		zdb, err := s.orgStore.For(ns)
		if err == nil && zdb != nil {
			return zdb.db
		}
		if s.log != nil && err != nil {
			s.log.Warn("zoo: org sql store fallback to memory", "org", org, "err", err)
		}
	}
	return nil
}

func (s *zooStore) syncOrg(org string) {
	if s == nil || s.orgStore == nil {
		return
	}
	if ns, err := principal.OrgNamespace(org, ""); err == nil {
		_, _ = s.orgStore.Sync(ns)
	}
}

func (s *zooStore) nowUTC() time.Time {
	if s != nil && s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

func stateKey(family, gen string) string {
	return strings.ToLower(strings.TrimSpace(family)) + "/" + strings.ToLower(strings.TrimSpace(gen))
}

func (s *zooStore) listOverrides(ctx context.Context, org string) (map[string]GenerationOverride, error) {
	if db := s.dbFor(org); db != nil {
		return sqlListOverrides(ctx, db)
	}
	s.memMu.RLock()
	defer s.memMu.RUnlock()
	out := map[string]GenerationOverride{}
	for k, v := range s.memStates[org] {
		out[k] = v
	}
	return out, nil
}

func (s *zooStore) putOverride(ctx context.Context, org string, ov GenerationOverride) error {
	if db := s.dbFor(org); db != nil {
		if err := sqlUpsertOverride(ctx, db, ov); err != nil {
			return err
		}
		s.syncOrg(org)
		return nil
	}
	s.memMu.Lock()
	defer s.memMu.Unlock()
	if s.memStates[org] == nil {
		s.memStates[org] = map[string]GenerationOverride{}
	}
	s.memStates[org][stateKey(ov.Family, ov.Generation)] = ov
	return nil
}

func (s *zooStore) appendUpdate(ctx context.Context, org string, u StatusUpdate) (StatusUpdate, error) {
	if u.ID == "" {
		u.ID = newUpdateID()
	}
	if u.CreatedAt == "" {
		u.CreatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if db := s.dbFor(org); db != nil {
		if err := sqlInsertUpdate(ctx, db, u); err != nil {
			return StatusUpdate{}, err
		}
		s.syncOrg(org)
		return u, nil
	}
	s.memMu.Lock()
	defer s.memMu.Unlock()
	s.memUpdates[org] = append(s.memUpdates[org], u)
	return u, nil
}

func (s *zooStore) listUpdates(ctx context.Context, org string, family, gen, kind string, limit int) ([]StatusUpdate, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	if db := s.dbFor(org); db != nil {
		return sqlListUpdates(ctx, db, family, gen, kind, limit)
	}
	s.memMu.RLock()
	src := append([]StatusUpdate(nil), s.memUpdates[org]...)
	s.memMu.RUnlock()

	fam := strings.ToLower(strings.TrimSpace(family))
	g := strings.ToLower(strings.TrimSpace(gen))
	k := strings.ToLower(strings.TrimSpace(kind))
	out := make([]StatusUpdate, 0, len(src))
	for _, u := range src {
		if fam != "" && !strings.EqualFold(u.Family, fam) && !strings.EqualFold(u.Species, fam) {
			continue
		}
		if g != "" && !strings.EqualFold(u.Generation, g) {
			continue
		}
		if k != "" && !strings.EqualFold(u.Kind, k) {
			continue
		}
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].ID > out[j].ID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ── SQL helpers ──────────────────────────────────────────────────────────────

func sqlListOverrides(ctx context.Context, db *sql.DB) (map[string]GenerationOverride, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT family, generation, stage, visibility, owner, workstream,
		       summary, docs_markdown, next_milestone,
		       sha256_verified, bf16_gates_passed, quant_gates_passed, gate_total,
		       gate_program, receipt_refs_json, formats_json, blockers_json,
		       updated_at, updated_by
		FROM zoo_generation_state`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[string]GenerationOverride{}
	for rows.Next() {
		var (
			ov                              GenerationOverride
			shaV, bf16G, quantG, gateTot    sql.NullInt64
			receiptsJSON, fmtsJSON, blkJSON string
		)
		if err := rows.Scan(
			&ov.Family, &ov.Generation, &ov.Stage, &ov.Visibility, &ov.Owner, &ov.Workstream,
			&ov.Summary, &ov.DocsMarkdown, &ov.NextMilestone,
			&shaV, &bf16G, &quantG, &gateTot,
			&ov.GateProgram, &receiptsJSON, &fmtsJSON, &blkJSON,
			&ov.UpdatedAt, &ov.UpdatedBy,
		); err != nil {
			return nil, err
		}
		if shaV.Valid {
			v := shaV.Int64 != 0
			ov.SHA256Verified = &v
		}
		if bf16G.Valid {
			v := int(bf16G.Int64)
			ov.BF16GatesPassed = &v
		}
		if quantG.Valid {
			v := int(quantG.Int64)
			ov.QuantGatesPassed = &v
		}
		if gateTot.Valid {
			v := int(gateTot.Int64)
			ov.GateTotal = &v
		}
		if receiptsJSON != "" {
			if err := json.Unmarshal([]byte(receiptsJSON), &ov.ReceiptRefs); err == nil {
				ov.HasReceiptRefs = true
			}
		}
		if fmtsJSON != "" {
			if err := json.Unmarshal([]byte(fmtsJSON), &ov.Formats); err == nil {
				ov.HasFormats = true
			}
		}
		if blkJSON != "" {
			if err := json.Unmarshal([]byte(blkJSON), &ov.Blockers); err == nil {
				ov.HasBlockers = true
			}
		}
		out[stateKey(ov.Family, ov.Generation)] = ov
	}
	return out, rows.Err()
}

func sqlUpsertOverride(ctx context.Context, db *sql.DB, ov GenerationOverride) error {
	var shaV, bf16G, quantG, gateTot any
	if ov.SHA256Verified != nil {
		if *ov.SHA256Verified {
			shaV = 1
		} else {
			shaV = 0
		}
	}
	if ov.BF16GatesPassed != nil {
		bf16G = *ov.BF16GatesPassed
	}
	if ov.QuantGatesPassed != nil {
		quantG = *ov.QuantGatesPassed
	}
	if ov.GateTotal != nil {
		gateTot = *ov.GateTotal
	}
	receiptsJSON := ""
	if ov.HasReceiptRefs {
		b, _ := json.Marshal(ov.ReceiptRefs)
		receiptsJSON = string(b)
	}
	fmtsJSON := ""
	if ov.HasFormats {
		b, _ := json.Marshal(ov.Formats)
		fmtsJSON = string(b)
	}
	blkJSON := ""
	if ov.HasBlockers {
		b, _ := json.Marshal(ov.Blockers)
		blkJSON = string(b)
	}
	_, err := db.ExecContext(ctx, `
		INSERT INTO zoo_generation_state (
			family, generation, stage, visibility, owner, workstream,
			summary, docs_markdown, next_milestone,
			sha256_verified, bf16_gates_passed, quant_gates_passed, gate_total,
			gate_program, receipt_refs_json, formats_json, blockers_json,
			updated_at, updated_by
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(family, generation) DO UPDATE SET
			stage = excluded.stage,
			visibility = excluded.visibility,
			owner = excluded.owner,
			workstream = excluded.workstream,
			summary = excluded.summary,
			docs_markdown = excluded.docs_markdown,
			next_milestone = excluded.next_milestone,
			sha256_verified = excluded.sha256_verified,
			bf16_gates_passed = excluded.bf16_gates_passed,
			quant_gates_passed = excluded.quant_gates_passed,
			gate_total = excluded.gate_total,
			gate_program = excluded.gate_program,
			receipt_refs_json = excluded.receipt_refs_json,
			formats_json = excluded.formats_json,
			blockers_json = excluded.blockers_json,
			updated_at = excluded.updated_at,
			updated_by = excluded.updated_by`,
		strings.ToLower(ov.Family), strings.ToLower(ov.Generation),
		ov.Stage, ov.Visibility, ov.Owner, ov.Workstream,
		ov.Summary, ov.DocsMarkdown, ov.NextMilestone,
		shaV, bf16G, quantG, gateTot,
		ov.GateProgram, receiptsJSON, fmtsJSON, blkJSON,
		ov.UpdatedAt, ov.UpdatedBy,
	)
	return err
}

func sqlInsertUpdate(ctx context.Context, db *sql.DB, u StatusUpdate) error {
	metricsJSON := "{}"
	if len(u.Metrics) > 0 {
		if b, err := json.Marshal(u.Metrics); err == nil {
			metricsJSON = string(b)
		}
	}
	_, err := db.ExecContext(ctx, `
		INSERT INTO zoo_status_updates (
			id, family, species, generation, kind, title, body,
			metrics_json, commit_sha, receipt_url, visibility, actor, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		u.ID, strings.ToLower(u.Family), strings.ToLower(u.Species), strings.ToLower(u.Generation),
		u.Kind, u.Title, u.Body, metricsJSON, u.CommitSHA, u.ReceiptURL, u.Visibility, u.Actor, u.CreatedAt,
	)
	return err
}

func sqlListUpdates(ctx context.Context, db *sql.DB, family, gen, kind string, limit int) ([]StatusUpdate, error) {
	where := []string{"1=1"}
	args := []any{}
	if f := strings.ToLower(strings.TrimSpace(family)); f != "" {
		where = append(where, "(LOWER(family) = ? OR LOWER(species) = ?)")
		args = append(args, f, f)
	}
	if g := strings.ToLower(strings.TrimSpace(gen)); g != "" {
		where = append(where, "LOWER(generation) = ?")
		args = append(args, g)
	}
	if k := strings.ToLower(strings.TrimSpace(kind)); k != "" {
		where = append(where, "LOWER(kind) = ?")
		args = append(args, k)
	}
	args = append(args, limit)
	q := `SELECT id, family, species, generation, kind, title, body,
	             metrics_json, commit_sha, receipt_url, visibility, actor, created_at
	      FROM zoo_status_updates
	      WHERE ` + strings.Join(where, " AND ") + `
	      ORDER BY created_at DESC, id DESC LIMIT ?`
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []StatusUpdate{}
	for rows.Next() {
		var u StatusUpdate
		var metricsJSON string
		if err := rows.Scan(
			&u.ID, &u.Family, &u.Species, &u.Generation, &u.Kind, &u.Title, &u.Body,
			&metricsJSON, &u.CommitSHA, &u.ReceiptURL, &u.Visibility, &u.Actor, &u.CreatedAt,
		); err != nil {
			return nil, err
		}
		if metricsJSON != "" && metricsJSON != "{}" {
			_ = json.Unmarshal([]byte(metricsJSON), &u.Metrics)
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func newUpdateID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "zu_" + hex.EncodeToString(b[:])
}
