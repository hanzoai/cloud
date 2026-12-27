package network

// community_store.go — durable dual-dialect SQL persistence (locus.Use + sdk/dialect)
// for the Zen 8 Open Network zero-trust community scheduler (nodes, heartbeats,
// verified work receipts, typed tasks, active leases, consumed replay nonces,
// Byzantine slash events) and the immutable on-chain settlement outbox
// (`network_settlements`).
//
// Stored in namespace.System() under subsystem "network" (already registered in
// manifest.SQLStores["network"] = "network"), so it runs identically on encrypted
// local SQLite and production hanzo-sql PostgreSQL without losing 48h progress,
// replay nonces, slash records, or pending on-chain settlements across restarts.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/apps/entitlement"
	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/namespace"
	luxlog "lux.network/log"

	_ "hanzo.ai/sqlite"
)

const (
	// DefaultSettlementChainID is Hanzo L1 Mainnet (default on-chain settlement target).
	DefaultSettlementChainID int64 = 36963
	// LuxSettlementChainID is Lux C-Chain Mainnet (alternate on-chain settlement target).
	LuxSettlementChainID int64 = 96369

	// SettlementKindEpochCredit records an earned Stake-for-SI epoch compute credit.
	SettlementKindEpochCredit = "epoch_credit"
	// SettlementKindSlash records a deterministic 10-25% Byzantine slashing penalty.
	SettlementKindSlash = "slash"

	// SettlementStatusPending marks a settlement queued in the outbox awaiting on-chain relay.
	SettlementStatusPending = "pending"
	// SettlementStatusSettled marks a settlement acknowledged with a verified on-chain tx_hash.
	SettlementStatusSettled = "settled"
)

var (
	errSettlementNotFound   = errors.New("network: settlement record not found")
	errSettlementConflict   = errors.New("network: settlement conflict with existing tx_hash, finality, or receipt")
	errInvalidTxHash        = errors.New("network: tx_hash must be a 0x-prefixed 64-hex-character hash")
	errInvalidFinalityProof = errors.New("network: finality_proof must be a 0x-prefixed 64-hex-character hash")
	errMissingFaultProof    = errors.New("network: slash settlement requires verifiable cryptographic fault_proof_sha256")
	errInvalidChainID       = errors.New("network: chain_id must be 36963 (Hanzo L1) or 96369 (Lux)")

	txHashRE = regexp.MustCompile(`^0x[0-9a-fA-F]{64}$`)
)

func normalizeFinalityProof(raw string) (string, error) {
	h := strings.TrimSpace(raw)
	if h == "" {
		return "", nil
	}
	if !txHashRE.MatchString(h) {
		return "", errInvalidFinalityProof
	}
	return strings.ToLower(h), nil
}

func normalizeSettlementChainID(chainID int64) (int64, error) {
	if chainID == 0 {
		return DefaultSettlementChainID, nil
	}
	if chainID != DefaultSettlementChainID && chainID != LuxSettlementChainID {
		return 0, errInvalidChainID
	}
	return chainID, nil
}

func normalizeTxHash(raw string) (string, error) {
	h := strings.TrimSpace(raw)
	if !txHashRE.MatchString(h) {
		return "", errInvalidTxHash
	}
	return strings.ToLower(h), nil
}

func deterministicSettlementID(parts ...string) string {
	h := sha256.New()
	_, _ = h.Write([]byte("hanzo-settlement/1"))
	for _, p := range parts {
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(p))
	}
	return "stl-" + hex.EncodeToString(h.Sum(nil))[:16]
}

func computeReceiptSHA256(p entitlement.ReceiptPayload) string {
	canonical, err := entitlement.CanonicalReceiptPayload(p)
	if err != nil {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%+v", p)))
		return hex.EncodeToString(sum[:])
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:])
}

// SettlementRecord is one immutable outbox entry in network_settlements ready for
// on-chain Stake-for-SI credit or Byzantine slashing relay.
type SettlementRecord struct {
	SettlementID    string
	Seq             int64
	Kind            string
	OrgID           string
	OwnerSubject    string
	DeviceID        string
	TaskID          string
	LeaseID         string
	EpochDate       string
	ChainID         int64
	SICredit        float64
	BaseCompute     float64
	Availability    float64
	StakeAmount     float64
	StakeMultiplier float64
	SlashBPS         int
	SlashedAmount    float64
	SlashReason      string
	FaultProofSHA256 string
	ReceiptID        string
	ReceiptSHA256    string
	Status           string
	TxHash           string
	FinalizedBlock   uint64
	FinalityProof    string
	AckedBy          string
	CreatedAt        time.Time
	SettledAt        *time.Time
}

type communityHolder struct {
	mu      sync.Mutex
	dataDir string
	log     luxlog.Logger
	now     func() time.Time
	store   *communityStore
	closed  bool
}

func newCommunityHolder(dataDir string, log luxlog.Logger, now func() time.Time) *communityHolder {
	return &communityHolder{
		dataDir: dataDir,
		log:     log,
		now:     now,
	}
}

func (h *communityHolder) Get() (*communityStore, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, errors.New("network: community store is closed")
	}
	if h.store != nil {
		return h.store, nil
	}
	st, err := locus.Use(context.Background(), h.log, namespace.System(), "network", h.dataDir, func(db *sql.DB) (*communityStore, error) {
		return openCommunityStore(db, h.now)
	})
	if err != nil {
		return nil, fmt.Errorf("open community store: %w", err)
	}
	h.store = st
	return st, nil
}

func (h *communityHolder) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	if h.store == nil {
		return nil
	}
	err := h.store.Close()
	h.store = nil
	return err
}

type communityStore struct {
	mu             sync.Mutex
	db             *sql.DB
	d              dialect.Dialect
	sched          *entitlement.CommunityScheduler
	nodeChains     map[string]int64
	receiptDigests map[string]string
}

func openCommunityStore(db *sql.DB, nowFn func() time.Time) (*communityStore, error) {
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	s := &communityStore{
		db: db,
		d:  dialect.Of(db),
		sched: entitlement.NewCommunityScheduler(entitlement.CommunitySchedulerConfig{
			Now: nowFn,
		}),
		nodeChains:     make(map[string]int64),
		receiptDigests: make(map[string]string),
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	err := s.d.Migrate(ctx, db, func(tx *sql.Tx) error {
		for _, ddl := range []string{`
CREATE TABLE IF NOT EXISTS community_nodes (
  device_id          TEXT NOT NULL PRIMARY KEY,
  owner_subject      TEXT NOT NULL DEFAULT '',
  org_id             TEXT NOT NULL,
  share_scope        TEXT NOT NULL,
  public_key         TEXT NOT NULL,
  backend            TEXT NOT NULL,
  memory_gb          INTEGER NOT NULL DEFAULT 0,
  tier               TEXT NOT NULL,
  opted_in           INTEGER NOT NULL DEFAULT 0,
  consent_signed     INTEGER NOT NULL DEFAULT 0,
  base_compute_score DOUBLE PRECISION NOT NULL DEFAULT 0,
  stake_amount       DOUBLE PRECISION NOT NULL DEFAULT 0,
  previously_active  INTEGER NOT NULL DEFAULT 0,
  strikes            INTEGER NOT NULL DEFAULT 0,
  slashed                    INTEGER NOT NULL DEFAULT 0,
  chain_id                   BIGINT NOT NULL DEFAULT 36963,
  tee_tier                   TEXT NOT NULL DEFAULT '',
  attestation_ready          INTEGER NOT NULL DEFAULT 0,
  composite_attestation_root TEXT NOT NULL DEFAULT '',
  workload_classes_json      TEXT NOT NULL DEFAULT '[]',
  created_at                 BIGINT NOT NULL,
  updated_at                 BIGINT NOT NULL
)`, `
CREATE INDEX IF NOT EXISTS ix_community_nodes_org ON community_nodes(org_id, device_id)`, `
CREATE TABLE IF NOT EXISTS community_heartbeats (
  seq        BIGINT NOT NULL PRIMARY KEY,
  device_id  TEXT NOT NULL,
  ts_unix_ns BIGINT NOT NULL,
  opted_in   INTEGER NOT NULL DEFAULT 0,
  idle       INTEGER NOT NULL DEFAULT 0,
  signed     INTEGER NOT NULL DEFAULT 0
)`, `
CREATE INDEX IF NOT EXISTS ix_community_heartbeats_dev ON community_heartbeats(device_id, ts_unix_ns)`, `
CREATE TABLE IF NOT EXISTS community_work_receipts (
  receipt_id     TEXT NOT NULL PRIMARY KEY,
  device_id      TEXT NOT NULL,
  task_id        TEXT NOT NULL DEFAULT '',
  lease_id       TEXT NOT NULL DEFAULT '',
  epoch_date     TEXT NOT NULL,
  receipt_sha256 TEXT NOT NULL DEFAULT '',
  issued_at_ns   BIGINT NOT NULL,
  verified       INTEGER NOT NULL DEFAULT 1
)`, `
CREATE INDEX IF NOT EXISTS ix_community_work_receipts_dev ON community_work_receipts(device_id, epoch_date)`, `
CREATE TABLE IF NOT EXISTS community_tasks (
  task_id    TEXT NOT NULL PRIMARY KEY,
  seq        BIGINT NOT NULL,
  kind       TEXT NOT NULL,
  task_json  TEXT NOT NULL,
  leased_by  TEXT NOT NULL DEFAULT '',
  completed  INTEGER NOT NULL DEFAULT 0,
  created_at BIGINT NOT NULL,
  updated_at BIGINT NOT NULL
)`, `
CREATE INDEX IF NOT EXISTS ix_community_tasks_seq ON community_tasks(seq ASC)`, `
CREATE TABLE IF NOT EXISTS community_leases (
  lease_id      TEXT NOT NULL PRIMARY KEY,
  task_id       TEXT NOT NULL,
  device_id     TEXT NOT NULL,
  nonce         TEXT NOT NULL,
  lease_json    TEXT NOT NULL,
  task_json     TEXT NOT NULL,
  expires_at_ns BIGINT NOT NULL
)`, `
CREATE INDEX IF NOT EXISTS ix_community_leases_dev ON community_leases(device_id, lease_id)`, `
CREATE TABLE IF NOT EXISTS community_consumed_nonces (
  nonce       TEXT NOT NULL PRIMARY KEY,
  device_id   TEXT NOT NULL,
  consumed_at BIGINT NOT NULL
)`, `
CREATE TABLE IF NOT EXISTS community_slash_events (
  seq            BIGINT NOT NULL PRIMARY KEY,
  device_id      TEXT NOT NULL,
  org_id         TEXT NOT NULL,
  receipt_id     TEXT NOT NULL DEFAULT '',
  event_json     TEXT NOT NULL,
  occurred_at_ns BIGINT NOT NULL
)`, `
CREATE INDEX IF NOT EXISTS ix_community_slash_org ON community_slash_events(org_id, seq DESC)`, `
CREATE TABLE IF NOT EXISTS network_settlements (
  settlement_id    TEXT NOT NULL PRIMARY KEY,
  seq              BIGINT NOT NULL,
  kind             TEXT NOT NULL,
  org_id           TEXT NOT NULL,
  owner_subject    TEXT NOT NULL DEFAULT '',
  device_id        TEXT NOT NULL,
  task_id          TEXT NOT NULL DEFAULT '',
  lease_id         TEXT NOT NULL DEFAULT '',
  epoch_date       TEXT NOT NULL DEFAULT '',
  chain_id         BIGINT NOT NULL,
  si_credit        DOUBLE PRECISION NOT NULL DEFAULT 0,
  base_compute     DOUBLE PRECISION NOT NULL DEFAULT 0,
  availability     DOUBLE PRECISION NOT NULL DEFAULT 0,
  stake_amount     DOUBLE PRECISION NOT NULL DEFAULT 0,
  stake_multiplier DOUBLE PRECISION NOT NULL DEFAULT 0,
  slash_bps        INTEGER NOT NULL DEFAULT 0,
  slashed_amount   DOUBLE PRECISION NOT NULL DEFAULT 0,
  slash_reason     TEXT NOT NULL DEFAULT '',
  fault_proof_sha256 TEXT NOT NULL DEFAULT '',
  receipt_id       TEXT NOT NULL DEFAULT '',
  receipt_sha256   TEXT NOT NULL DEFAULT '',
  status           TEXT NOT NULL,
  tx_hash          TEXT NOT NULL DEFAULT '',
  finalized_block  BIGINT NOT NULL DEFAULT 0,
  finality_proof   TEXT NOT NULL DEFAULT '',
  acked_by         TEXT NOT NULL DEFAULT '',
  created_at_ns    BIGINT NOT NULL,
  settled_at_ns    BIGINT NOT NULL DEFAULT 0
)`, `
CREATE INDEX IF NOT EXISTS ix_network_settlements_org ON network_settlements(org_id, seq DESC)`, `
CREATE INDEX IF NOT EXISTS ix_network_settlements_status ON network_settlements(status, seq DESC)`, `
CREATE UNIQUE INDEX IF NOT EXISTS ux_network_settlements_receipt ON network_settlements(kind, receipt_id) WHERE receipt_id != ''`} {
			if _, err := tx.ExecContext(ctx, ddl); err != nil {
				return err
			}
		}
		// Additive column upgrades for existing databases.
		for _, alter := range []string{
			`ALTER TABLE network_settlements ADD COLUMN fault_proof_sha256 TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE network_settlements ADD COLUMN finalized_block BIGINT NOT NULL DEFAULT 0`,
			`ALTER TABLE network_settlements ADD COLUMN finality_proof TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE community_nodes ADD COLUMN tee_tier TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE community_nodes ADD COLUMN attestation_ready INTEGER NOT NULL DEFAULT 0`,
			`ALTER TABLE community_nodes ADD COLUMN composite_attestation_root TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE community_nodes ADD COLUMN workload_classes_json TEXT NOT NULL DEFAULT '[]'`,
		} {
			if _, err := tx.ExecContext(ctx, alter); err != nil {
				low := strings.ToLower(err.Error())
				if !strings.Contains(low, "duplicate column") && !strings.Contains(low, "already exists") {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("network: community store migrate: %w", err)
	}
	if err := s.hydrateLocked(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("network: community store hydrate: %w", err)
	}
	return s, nil
}

func (s *communityStore) Close() error { return s.db.Close() }

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *communityStore) hydrateLocked(ctx context.Context) error {
	nodeMap := make(map[string]*entitlement.CommunityNode)
	nodeChains := make(map[string]int64)
	receiptDigests := make(map[string]string)

	rows, err := s.db.QueryContext(ctx, `
SELECT device_id, owner_subject, org_id, share_scope, public_key, backend,
       memory_gb, tier, opted_in, consent_signed, base_compute_score,
       stake_amount, previously_active, strikes, slashed, chain_id,
       tee_tier, attestation_ready, composite_attestation_root, workload_classes_json
FROM community_nodes ORDER BY device_id ASC`)
	if err != nil {
		return fmt.Errorf("load community_nodes: %w", err)
	}
	for rows.Next() {
		var n entitlement.CommunityNode
		var backend, tier, workloadsJSON string
		var optedIn, consentSigned, prevActive, slashed, attReady int
		var chainID int64
		if err := rows.Scan(
			&n.Device.DeviceID, &n.Device.OwnerSubject, &n.Device.OrgID,
			&n.ShareScope, &n.PublicKey, &backend,
			&n.MemoryGB, &tier, &optedIn, &consentSigned, &n.Device.BaseComputeScore,
			&n.Device.StakeAmount, &prevActive, &n.Device.Strikes, &slashed, &chainID,
			&n.TeeTier, &attReady, &n.CompositeAttestationRoot, &workloadsJSON,
		); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan community_node: %w", err)
		}
		n.Backend = entitlement.ComputeBackend(backend)
		n.Tier = entitlement.DeviceTier(tier)
		n.Device.OptedIn = optedIn != 0
		n.Device.ConsentSigned = consentSigned != 0
		n.Device.PreviouslyActive = prevActive != 0
		n.Device.Slashed = slashed != 0
		n.AttestationReady = attReady != 0
		if workloadsJSON != "" && workloadsJSON != "[]" {
			var wcs []string
			if json.Unmarshal([]byte(workloadsJSON), &wcs) == nil && len(wcs) > 0 {
				n.WorkloadClasses = wcs
			}
		}
		if chainID == 0 {
			chainID = DefaultSettlementChainID
		}
		nodeChains[n.Device.DeviceID] = chainID
		cp := n
		nodeMap[n.Device.DeviceID] = &cp
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	hbRows, err := s.db.QueryContext(ctx, `
SELECT device_id, ts_unix_ns, opted_in, idle, signed
FROM community_heartbeats ORDER BY seq ASC`)
	if err != nil {
		return fmt.Errorf("load community_heartbeats: %w", err)
	}
	for hbRows.Next() {
		var devID string
		var tsNs int64
		var optedIn, idle, signed int
		if err := hbRows.Scan(&devID, &tsNs, &optedIn, &idle, &signed); err != nil {
			_ = hbRows.Close()
			return fmt.Errorf("scan community_heartbeat: %w", err)
		}
		if n, ok := nodeMap[devID]; ok {
			n.Heartbeats = append(n.Heartbeats, entitlement.Zen8Heartbeat{
				DeviceID:  devID,
				Timestamp: time.Unix(0, tsNs).UTC(),
				OptedIn:   optedIn != 0,
				Idle:      idle != 0,
				Signed:    signed != 0,
			})
		}
	}
	if err := hbRows.Err(); err != nil {
		_ = hbRows.Close()
		return err
	}
	_ = hbRows.Close()

	rcptRows, err := s.db.QueryContext(ctx, `
SELECT receipt_id, device_id, epoch_date, receipt_sha256, issued_at_ns, verified
FROM community_work_receipts ORDER BY issued_at_ns ASC, receipt_id ASC`)
	if err != nil {
		return fmt.Errorf("load community_work_receipts: %w", err)
	}
	for rcptRows.Next() {
		var r entitlement.Zen8WorkReceipt
		var digest string
		var issuedNs int64
		var verified int
		if err := rcptRows.Scan(&r.ReceiptID, &r.DeviceID, &r.EpochDate, &digest, &issuedNs, &verified); err != nil {
			_ = rcptRows.Close()
			return fmt.Errorf("scan community_work_receipt: %w", err)
		}
		r.IssuedAt = time.Unix(0, issuedNs).UTC()
		r.Verified = verified != 0
		if digest != "" {
			receiptDigests[r.ReceiptID] = digest
		}
		if n, ok := nodeMap[r.DeviceID]; ok {
			n.Receipts = append(n.Receipts, r)
		}
	}
	if err := rcptRows.Err(); err != nil {
		_ = rcptRows.Close()
		return err
	}
	_ = rcptRows.Close()

	var tasks []entitlement.CommunityQueuedTask
	var maxSeq int64
	taskRows, err := s.db.QueryContext(ctx, `
SELECT seq, task_json, leased_by, completed
FROM community_tasks ORDER BY seq ASC`)
	if err != nil {
		return fmt.Errorf("load community_tasks: %w", err)
	}
	for taskRows.Next() {
		var seq int64
		var taskJSON, leasedBy string
		var completed int
		if err := taskRows.Scan(&seq, &taskJSON, &leasedBy, &completed); err != nil {
			_ = taskRows.Close()
			return fmt.Errorf("scan community_task: %w", err)
		}
		var task entitlement.CommunityTask
		if err := json.Unmarshal([]byte(taskJSON), &task); err != nil {
			_ = taskRows.Close()
			return fmt.Errorf("decode community_task: %w", err)
		}
		tasks = append(tasks, entitlement.CommunityQueuedTask{
			Task:       task,
			EnqueuedAt: seq,
			LeasedBy:   leasedBy,
			Completed:  completed != 0,
		})
		if seq > maxSeq {
			maxSeq = seq
		}
	}
	if err := taskRows.Err(); err != nil {
		_ = taskRows.Close()
		return err
	}
	_ = taskRows.Close()

	var leases []entitlement.CommunityActiveLease
	leaseRows, err := s.db.QueryContext(ctx, `
SELECT lease_json, task_json
FROM community_leases ORDER BY lease_id ASC`)
	if err != nil {
		return fmt.Errorf("load community_leases: %w", err)
	}
	for leaseRows.Next() {
		var leaseJSON, taskJSON string
		if err := leaseRows.Scan(&leaseJSON, &taskJSON); err != nil {
			_ = leaseRows.Close()
			return fmt.Errorf("scan community_lease: %w", err)
		}
		var al entitlement.CommunityActiveLease
		if err := json.Unmarshal([]byte(leaseJSON), &al.Lease); err != nil {
			_ = leaseRows.Close()
			return fmt.Errorf("decode community_lease: %w", err)
		}
		if err := json.Unmarshal([]byte(taskJSON), &al.Task); err != nil {
			_ = leaseRows.Close()
			return fmt.Errorf("decode community_lease task: %w", err)
		}
		leases = append(leases, al)
	}
	if err := leaseRows.Err(); err != nil {
		_ = leaseRows.Close()
		return err
	}
	_ = leaseRows.Close()

	nonces := make(map[string]string)
	nonceRows, err := s.db.QueryContext(ctx, `SELECT nonce, device_id FROM community_consumed_nonces`)
	if err != nil {
		return fmt.Errorf("load community_consumed_nonces: %w", err)
	}
	for nonceRows.Next() {
		var nonce, devID string
		if err := nonceRows.Scan(&nonce, &devID); err != nil {
			_ = nonceRows.Close()
			return fmt.Errorf("scan community_consumed_nonce: %w", err)
		}
		nonces[nonce] = devID
	}
	if err := nonceRows.Err(); err != nil {
		_ = nonceRows.Close()
		return err
	}
	_ = nonceRows.Close()

	var slashLog []entitlement.SlashEvent
	slashRows, err := s.db.QueryContext(ctx, `SELECT event_json FROM community_slash_events ORDER BY seq ASC`)
	if err != nil {
		return fmt.Errorf("load community_slash_events: %w", err)
	}
	for slashRows.Next() {
		var raw string
		if err := slashRows.Scan(&raw); err != nil {
			_ = slashRows.Close()
			return fmt.Errorf("scan community_slash_event: %w", err)
		}
		var ev entitlement.SlashEvent
		if err := json.Unmarshal([]byte(raw), &ev); err != nil {
			_ = slashRows.Close()
			return fmt.Errorf("decode community_slash_event: %w", err)
		}
		slashLog = append(slashLog, ev)
	}
	if err := slashRows.Err(); err != nil {
		_ = slashRows.Close()
		return err
	}
	_ = slashRows.Close()

	nodes := make([]entitlement.CommunityNode, 0, len(nodeMap))
	for _, n := range nodeMap {
		nodes = append(nodes, *n)
	}
	sort.Slice(nodes, func(i, j int) bool {
		return nodes[i].Device.DeviceID < nodes[j].Device.DeviceID
	})

	s.sched.RestoreSnapshot(entitlement.CommunitySnapshot{
		Nodes:          nodes,
		Tasks:          tasks,
		Leases:         leases,
		ConsumedNonces: nonces,
		SlashLog:       slashLog,
		Seq:            maxSeq,
	})
	s.nodeChains = nodeChains
	s.receiptDigests = receiptDigests
	return nil
}

func (s *communityStore) GetNode(deviceID string) (entitlement.CommunityNode, int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.sched.GetNode(deviceID)
	if !ok {
		return entitlement.CommunityNode{}, 0, false
	}
	cid := s.nodeChains[n.Device.DeviceID]
	if cid == 0 {
		cid = DefaultSettlementChainID
	}
	return n, cid, true
}

func (s *communityStore) RegisterNode(ctx context.Context, node entitlement.CommunityNode, chainID int64, now time.Time) (entitlement.CommunityNode, int64, entitlement.Zen8ContributorEvaluation, error) {
	cid, err := normalizeSettlementChainID(chainID)
	if err != nil {
		return entitlement.CommunityNode{}, 0, entitlement.Zen8ContributorEvaluation{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	_, existed := s.sched.GetNode(node.Device.DeviceID)
	if err := s.sched.RegisterNode(node); err != nil {
		return entitlement.CommunityNode{}, 0, entitlement.Zen8ContributorEvaluation{}, err
	}
	saved, ok := s.sched.GetNode(node.Device.DeviceID)
	if !ok {
		return entitlement.CommunityNode{}, 0, entitlement.Zen8ContributorEvaluation{}, entitlement.ErrNodeNotFound
	}

	workloadsJSON := "[]"
	if len(saved.WorkloadClasses) > 0 {
		if b, merr := json.Marshal(saved.WorkloadClasses); merr == nil {
			workloadsJSON = string(b)
		}
	}

	if err := dialect.Text(
		saved.Device.DeviceID, saved.Device.OwnerSubject, saved.Device.OrgID,
		saved.ShareScope, saved.PublicKey, string(saved.Backend), string(saved.Tier),
		saved.TeeTier, saved.CompositeAttestationRoot, workloadsJSON,
	); err != nil {
		_ = s.hydrateLocked(ctx)
		return entitlement.CommunityNode{}, 0, entitlement.Zen8ContributorEvaluation{}, err
	}

	tx, err := s.d.BeginWrite(ctx, s.db)
	if err != nil {
		_ = s.hydrateLocked(ctx)
		return entitlement.CommunityNode{}, 0, entitlement.Zen8ContributorEvaluation{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	nowMs := now.UTC().UnixMilli()
	_, err = tx.ExecContext(ctx, `
INSERT INTO community_nodes (
  device_id, owner_subject, org_id, share_scope, public_key, backend,
  memory_gb, tier, opted_in, consent_signed, base_compute_score,
  stake_amount, previously_active, strikes, slashed, chain_id,
  tee_tier, attestation_ready, composite_attestation_root, workload_classes_json,
  created_at, updated_at
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22)
ON CONFLICT(device_id) DO UPDATE SET
  owner_subject = excluded.owner_subject,
  org_id = excluded.org_id,
  share_scope = excluded.share_scope,
  public_key = excluded.public_key,
  backend = excluded.backend,
  memory_gb = excluded.memory_gb,
  tier = excluded.tier,
  opted_in = excluded.opted_in,
  consent_signed = excluded.consent_signed,
  base_compute_score = excluded.base_compute_score,
  stake_amount = excluded.stake_amount,
  previously_active = excluded.previously_active,
  strikes = excluded.strikes,
  slashed = excluded.slashed,
  chain_id = excluded.chain_id,
  tee_tier = excluded.tee_tier,
  attestation_ready = excluded.attestation_ready,
  composite_attestation_root = excluded.composite_attestation_root,
  workload_classes_json = excluded.workload_classes_json,
  updated_at = excluded.updated_at`,
		saved.Device.DeviceID, saved.Device.OwnerSubject, saved.Device.OrgID,
		saved.ShareScope, saved.PublicKey, string(saved.Backend),
		saved.MemoryGB, string(saved.Tier), boolToInt(saved.Device.OptedIn), boolToInt(saved.Device.ConsentSigned),
		saved.Device.BaseComputeScore, saved.Device.StakeAmount,
		boolToInt(saved.Device.PreviouslyActive), saved.Device.Strikes, boolToInt(saved.Device.Slashed),
		cid, saved.TeeTier, boolToInt(saved.AttestationReady), saved.CompositeAttestationRoot, workloadsJSON,
		nowMs, nowMs,
	)
	if err != nil {
		_ = s.hydrateLocked(ctx)
		return entitlement.CommunityNode{}, 0, entitlement.Zen8ContributorEvaluation{}, fmt.Errorf("upsert community_node: %w", err)
	}

	if !existed && len(saved.Heartbeats) > 0 {
		if err := insertHeartbeatsTx(ctx, tx, saved.Heartbeats); err != nil {
			_ = s.hydrateLocked(ctx)
			return entitlement.CommunityNode{}, 0, entitlement.Zen8ContributorEvaluation{}, err
		}
	}

	if err := tx.Commit(); err != nil {
		_ = s.hydrateLocked(ctx)
		return entitlement.CommunityNode{}, 0, entitlement.Zen8ContributorEvaluation{}, fmt.Errorf("commit: %w", err)
	}

	s.nodeChains[saved.Device.DeviceID] = cid
	eval, _, _ := s.sched.EvaluateNode(saved.Device.DeviceID, now.UTC())
	return saved, cid, eval, nil
}

func insertHeartbeatsTx(ctx context.Context, tx *sql.Tx, hbs []entitlement.Zen8Heartbeat) error {
	var maxSeq int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM community_heartbeats`).Scan(&maxSeq); err != nil {
		return fmt.Errorf("max heartbeat seq: %w", err)
	}
	stmt, err := tx.PrepareContext(ctx, `
INSERT INTO community_heartbeats (seq, device_id, ts_unix_ns, opted_in, idle, signed)
VALUES ($1,$2,$3,$4,$5,$6)`)
	if err != nil {
		return fmt.Errorf("prepare insert heartbeat: %w", err)
	}
	defer func() { _ = stmt.Close() }()
	for i, hb := range hbs {
		if err := dialect.Text(hb.DeviceID); err != nil {
			return err
		}
		if _, err := stmt.ExecContext(ctx,
			maxSeq+int64(i+1), strings.TrimSpace(hb.DeviceID), hb.Timestamp.UTC().UnixNano(),
			boolToInt(hb.OptedIn), boolToInt(hb.Idle), boolToInt(hb.Signed),
		); err != nil {
			return fmt.Errorf("insert heartbeat: %w", err)
		}
	}
	return nil
}

func insertSettlementTx(ctx context.Context, tx *sql.Tx, rec SettlementRecord) (SettlementRecord, bool, error) {
	if rec.Kind == SettlementKindSlash && strings.TrimSpace(rec.FaultProofSHA256) == "" {
		return SettlementRecord{}, false, errMissingFaultProof
	}
	if err := dialect.Text(
		rec.SettlementID, rec.Kind, rec.OrgID, rec.OwnerSubject, rec.DeviceID,
		rec.TaskID, rec.LeaseID, rec.EpochDate, rec.SlashReason, rec.FaultProofSHA256,
		rec.ReceiptID, rec.ReceiptSHA256, rec.Status, rec.TxHash, rec.FinalityProof, rec.AckedBy,
	); err != nil {
		return SettlementRecord{}, false, err
	}

	var exists int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM network_settlements WHERE settlement_id=$1`, rec.SettlementID).Scan(&exists)
	if err == nil {
		existing, qerr := querySettlementByID(ctx, tx, rec.SettlementID)
		return existing, false, qerr
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return SettlementRecord{}, false, fmt.Errorf("check settlement: %w", err)
	}

	// Enforce idempotent receipt IDs across settlements of the same kind.
	if rec.ReceiptID != "" {
		var existingID string
		rerr := tx.QueryRowContext(ctx,
			`SELECT settlement_id FROM network_settlements WHERE kind=$1 AND receipt_id=$2 LIMIT 1`,
			rec.Kind, rec.ReceiptID,
		).Scan(&existingID)
		if rerr == nil {
			existing, qerr := querySettlementByID(ctx, tx, existingID)
			if qerr != nil {
				return SettlementRecord{}, false, qerr
			}
			if existing.DeviceID != rec.DeviceID || (rec.ReceiptSHA256 != "" && existing.ReceiptSHA256 != "" && existing.ReceiptSHA256 != rec.ReceiptSHA256) {
				return SettlementRecord{}, false, errSettlementConflict
			}
			return existing, false, nil
		}
		if !errors.Is(rerr, sql.ErrNoRows) {
			return SettlementRecord{}, false, fmt.Errorf("check settlement receipt_id: %w", rerr)
		}
	}

	var maxSeq int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM network_settlements`).Scan(&maxSeq); err != nil {
		return SettlementRecord{}, false, fmt.Errorf("max settlement seq: %w", err)
	}
	rec.Seq = maxSeq + 1
	var settledNs int64
	if rec.SettledAt != nil {
		settledNs = rec.SettledAt.UTC().UnixNano()
	}

	_, err = tx.ExecContext(ctx, `
INSERT INTO network_settlements (
  settlement_id, seq, kind, org_id, owner_subject, device_id,
  task_id, lease_id, epoch_date, chain_id,
  si_credit, base_compute, availability, stake_amount, stake_multiplier,
  slash_bps, slashed_amount, slash_reason, fault_proof_sha256,
  receipt_id, receipt_sha256, status, tx_hash, finalized_block, finality_proof, acked_by,
  created_at_ns, settled_at_ns
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28)`,
		rec.SettlementID, rec.Seq, rec.Kind, rec.OrgID, rec.OwnerSubject, rec.DeviceID,
		rec.TaskID, rec.LeaseID, rec.EpochDate, rec.ChainID,
		rec.SICredit, rec.BaseCompute, rec.Availability, rec.StakeAmount, rec.StakeMultiplier,
		rec.SlashBPS, rec.SlashedAmount, rec.SlashReason, rec.FaultProofSHA256,
		rec.ReceiptID, rec.ReceiptSHA256, rec.Status, rec.TxHash, int64(rec.FinalizedBlock), rec.FinalityProof, rec.AckedBy,
		rec.CreatedAt.UTC().UnixNano(), settledNs,
	)
	if err != nil {
		return SettlementRecord{}, false, fmt.Errorf("insert settlement: %w", err)
	}
	return rec, true, nil
}

func (s *communityStore) RecordHeartbeats(ctx context.Context, hbs []entitlement.Zen8Heartbeat, now time.Time) ([]entitlement.Zen8ContributorEvaluation, []SettlementRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.sched.RecordHeartbeats(hbs); err != nil {
		return nil, nil, err
	}

	seen := make(map[string]struct{}, len(hbs))
	devIDs := make([]string, 0, len(hbs))
	for _, hb := range hbs {
		id := strings.TrimSpace(hb.DeviceID)
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			devIDs = append(devIDs, id)
		}
	}
	sort.Strings(devIDs)

	evals := make([]entitlement.Zen8ContributorEvaluation, 0, len(devIDs))
	nowUTC := now.UTC()
	for _, id := range devIDs {
		eval, _, err := s.sched.EvaluateNode(id, nowUTC)
		if err != nil {
			_ = s.hydrateLocked(ctx)
			return nil, nil, err
		}
		evals = append(evals, eval)
	}

	tx, err := s.d.BeginWrite(ctx, s.db)
	if err != nil {
		_ = s.hydrateLocked(ctx)
		return nil, nil, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := insertHeartbeatsTx(ctx, tx, hbs); err != nil {
		_ = s.hydrateLocked(ctx)
		return nil, nil, err
	}

	var emitted []SettlementRecord
	for _, eval := range evals {
		if eval.State != entitlement.ActiveCredited || eval.CreditEarned <= 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE community_nodes SET previously_active=1, updated_at=$1 WHERE device_id=$2`,
			nowUTC.UnixMilli(), eval.DeviceID,
		); err != nil {
			_ = s.hydrateLocked(ctx)
			return nil, nil, fmt.Errorf("update node previously_active: %w", err)
		}

		node, ok := s.sched.GetNode(eval.DeviceID)
		if !ok {
			continue
		}
		cid := s.nodeChains[eval.DeviceID]
		if cid == 0 {
			cid = DefaultSettlementChainID
		}
		avail := eval.Stage1AvailabilityRatio
		if eval.EpochAvailabilityRatio != nil {
			avail = *eval.EpochAvailabilityRatio
		}
		baseCompute := node.Device.BaseComputeScore
		if baseCompute <= 0 {
			baseCompute = 1.0
		}

		for _, epochDate := range eval.CompletedCommittedEpochs {
			var rcptID, taskID, leaseID, rcptSHA string
			err := tx.QueryRowContext(ctx, `
SELECT receipt_id, task_id, lease_id, receipt_sha256
FROM community_work_receipts
WHERE device_id=$1 AND epoch_date=$2 AND verified=1
ORDER BY issued_at_ns DESC, receipt_id DESC LIMIT 1`,
				eval.DeviceID, epochDate,
			).Scan(&rcptID, &taskID, &leaseID, &rcptSHA)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				_ = s.hydrateLocked(ctx)
				return nil, nil, fmt.Errorf("lookup epoch work receipt: %w", err)
			}

			stlID := deterministicSettlementID(SettlementKindEpochCredit, eval.DeviceID, epochDate, rcptID)
			rec := SettlementRecord{
				SettlementID:    stlID,
				Kind:            SettlementKindEpochCredit,
				OrgID:           node.Device.OrgID,
				OwnerSubject:    node.Device.OwnerSubject,
				DeviceID:        eval.DeviceID,
				TaskID:          taskID,
				LeaseID:         leaseID,
				EpochDate:       epochDate,
				ChainID:         cid,
				SICredit:        eval.CreditEarned,
				BaseCompute:     baseCompute,
				Availability:    avail,
				StakeAmount:     node.Device.StakeAmount,
				StakeMultiplier: entitlement.StakeMultiplier(node.Device.StakeAmount),
				ReceiptID:       rcptID,
				ReceiptSHA256:   rcptSHA,
				Status:          SettlementStatusPending,
				CreatedAt:       nowUTC,
			}
			insertedRec, inserted, err := insertSettlementTx(ctx, tx, rec)
			if err != nil {
				_ = s.hydrateLocked(ctx)
				return nil, nil, err
			}
			if inserted {
				emitted = append(emitted, insertedRec)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		_ = s.hydrateLocked(ctx)
		return nil, nil, fmt.Errorf("commit: %w", err)
	}
	return evals, emitted, nil
}

func (s *communityStore) EnqueueTask(ctx context.Context, task entitlement.CommunityTask, now time.Time) (entitlement.CommunityTask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.sched.EnqueueTask(task); err != nil {
		return entitlement.CommunityTask{}, err
	}
	snap := s.sched.ExportSnapshot()
	var saved entitlement.CommunityQueuedTask
	found := false
	targetID := strings.TrimSpace(task.TaskID)
	for _, qt := range snap.Tasks {
		if qt.Task.TaskID == targetID {
			saved = qt
			found = true
			break
		}
	}
	if !found {
		_ = s.hydrateLocked(ctx)
		return entitlement.CommunityTask{}, errors.New("network: enqueued task missing from snapshot")
	}

	taskJSON, err := json.Marshal(saved.Task)
	if err != nil {
		_ = s.hydrateLocked(ctx)
		return entitlement.CommunityTask{}, fmt.Errorf("encode task: %w", err)
	}
	if err := dialect.Text(saved.Task.TaskID, string(saved.Task.Kind), string(taskJSON)); err != nil {
		_ = s.hydrateLocked(ctx)
		return entitlement.CommunityTask{}, err
	}

	tx, err := s.d.BeginWrite(ctx, s.db)
	if err != nil {
		_ = s.hydrateLocked(ctx)
		return entitlement.CommunityTask{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	nowMs := now.UTC().UnixMilli()
	_, err = tx.ExecContext(ctx, `
INSERT INTO community_tasks (task_id, seq, kind, task_json, leased_by, completed, created_at, updated_at)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		saved.Task.TaskID, saved.EnqueuedAt, string(saved.Task.Kind), string(taskJSON),
		saved.LeasedBy, boolToInt(saved.Completed), nowMs, nowMs,
	)
	if err != nil {
		_ = s.hydrateLocked(ctx)
		return entitlement.CommunityTask{}, fmt.Errorf("insert community_task: %w", err)
	}
	if err := tx.Commit(); err != nil {
		_ = s.hydrateLocked(ctx)
		return entitlement.CommunityTask{}, fmt.Errorf("commit: %w", err)
	}
	return saved.Task, nil
}

func (s *communityStore) syncLeasesAndTasksTx(ctx context.Context, tx *sql.Tx, snap entitlement.CommunitySnapshot, now time.Time) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM community_leases`); err != nil {
		return fmt.Errorf("clear leases: %w", err)
	}
	for _, al := range snap.Leases {
		leaseJSON, err := json.Marshal(al.Lease)
		if err != nil {
			return fmt.Errorf("encode lease: %w", err)
		}
		taskJSON, err := json.Marshal(al.Task)
		if err != nil {
			return fmt.Errorf("encode lease task: %w", err)
		}
		if err := dialect.Text(al.Lease.LeaseID, al.Lease.TaskID, al.Lease.DeviceID, al.Lease.Nonce, string(leaseJSON), string(taskJSON)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO community_leases (lease_id, task_id, device_id, nonce, lease_json, task_json, expires_at_ns)
VALUES ($1,$2,$3,$4,$5,$6,$7)`,
			al.Lease.LeaseID, al.Lease.TaskID, al.Lease.DeviceID, al.Lease.Nonce,
			string(leaseJSON), string(taskJSON), al.Lease.ExpiresAt.UTC().UnixNano(),
		); err != nil {
			return fmt.Errorf("insert lease: %w", err)
		}
	}

	nowMs := now.UTC().UnixMilli()
	for _, qt := range snap.Tasks {
		if _, err := tx.ExecContext(ctx, `
UPDATE community_tasks SET leased_by=$1, completed=$2, updated_at=$3 WHERE task_id=$4`,
			qt.LeasedBy, boolToInt(qt.Completed), nowMs, qt.Task.TaskID,
		); err != nil {
			return fmt.Errorf("update task lease state: %w", err)
		}
	}
	return nil
}

func (s *communityStore) LeaseTask(ctx context.Context, req entitlement.LeaseRequest) (*entitlement.TaskLease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	lease, err := s.sched.LeaseTask(req)
	if err != nil {
		return nil, err
	}
	snap := s.sched.ExportSnapshot()

	tx, err := s.d.BeginWrite(ctx, s.db)
	if err != nil {
		_ = s.hydrateLocked(ctx)
		return nil, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.syncLeasesAndTasksTx(ctx, tx, snap, req.Now); err != nil {
		_ = s.hydrateLocked(ctx)
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		_ = s.hydrateLocked(ctx)
		return nil, fmt.Errorf("commit: %w", err)
	}
	return lease, nil
}

func (s *communityStore) SubmitReceipt(
	ctx context.Context,
	req entitlement.SubmitReceiptRequest,
	chainIDOverride int64,
	now time.Time,
) (*entitlement.SubmitOutcome, *SettlementRecord, string, error) {
	var overrideCID int64
	if chainIDOverride != 0 {
		var err error
		overrideCID, err = normalizeSettlementChainID(chainIDOverride)
		if err != nil {
			return nil, nil, "", err
		}
	}
	receiptSHA := computeReceiptSHA256(req.Payload)
	nowUTC := now.UTC()
	req.Now = nowUTC

	s.mu.Lock()
	defer s.mu.Unlock()

	deviceID := strings.TrimSpace(req.Payload.DeviceID)
	preNode, _ := s.sched.GetNode(deviceID)
	preLease, _ := s.sched.GetLease(req.Payload.LeaseID)

	outcome, err := s.sched.SubmitReceipt(req)
	if err != nil {
		if errors.Is(err, entitlement.ErrLeaseExpired) {
			snap := s.sched.ExportSnapshot()
			if tx, berr := s.d.BeginWrite(ctx, s.db); berr == nil {
				if serr := s.syncLeasesAndTasksTx(ctx, tx, snap, nowUTC); serr == nil {
					_ = tx.Commit()
				} else {
					_ = tx.Rollback()
				}
			}
		}
		return nil, nil, "", err
	}

	cid := overrideCID
	if cid == 0 {
		cid = s.nodeChains[deviceID]
	}
	if cid == 0 {
		cid = DefaultSettlementChainID
	}

	snap := s.sched.ExportSnapshot()
	tx, err := s.d.BeginWrite(ctx, s.db)
	if err != nil {
		_ = s.hydrateLocked(ctx)
		return nil, nil, "", fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.syncLeasesAndTasksTx(ctx, tx, snap, nowUTC); err != nil {
		_ = s.hydrateLocked(ctx)
		return nil, nil, "", err
	}

	var settlement *SettlementRecord

	if outcome.Slashed {
		if _, err := tx.ExecContext(ctx,
			`UPDATE community_nodes SET slashed=1, updated_at=$1 WHERE device_id=$2`,
			nowUTC.UnixMilli(), deviceID,
		); err != nil {
			_ = s.hydrateLocked(ctx)
			return nil, nil, "", fmt.Errorf("mark node slashed: %w", err)
		}

		if outcome.SlashEvent != nil {
			var maxSlashSeq int64
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM community_slash_events`).Scan(&maxSlashSeq); err != nil {
				_ = s.hydrateLocked(ctx)
				return nil, nil, "", fmt.Errorf("max slash seq: %w", err)
			}
			evJSON, err := json.Marshal(outcome.SlashEvent)
			if err != nil {
				_ = s.hydrateLocked(ctx)
				return nil, nil, "", fmt.Errorf("encode slash event: %w", err)
			}
			if err := dialect.Text(outcome.SlashEvent.DeviceID, outcome.SlashEvent.OrgID, outcome.SlashEvent.ReceiptID, string(evJSON)); err != nil {
				_ = s.hydrateLocked(ctx)
				return nil, nil, "", err
			}
			if _, err := tx.ExecContext(ctx, `
INSERT INTO community_slash_events (seq, device_id, org_id, receipt_id, event_json, occurred_at_ns)
VALUES ($1,$2,$3,$4,$5,$6)`,
				maxSlashSeq+1, outcome.SlashEvent.DeviceID, outcome.SlashEvent.OrgID,
				outcome.SlashEvent.ReceiptID, string(evJSON), outcome.SlashEvent.OccurredAt.UTC().UnixNano(),
			); err != nil {
				_ = s.hydrateLocked(ctx)
				return nil, nil, "", fmt.Errorf("insert slash event: %w", err)
			}

			epochDate := strings.TrimSpace(req.Payload.EpochDate)
			if epochDate == "" {
				epochDate = preLease.EpochDate
			}
			taskID := strings.TrimSpace(req.Payload.TaskID)
			if taskID == "" {
				taskID = preLease.TaskID
			}
			leaseID := strings.TrimSpace(req.Payload.LeaseID)
			if leaseID == "" {
				leaseID = preLease.LeaseID
			}
			reason := string(outcome.SlashEvent.Decision.Reason)
			stlID := deterministicSettlementID(SettlementKindSlash, deviceID, leaseID, outcome.ReceiptID, reason)
			rec := SettlementRecord{
				SettlementID:     stlID,
				Kind:             SettlementKindSlash,
				OrgID:            outcome.SlashEvent.OrgID,
				OwnerSubject:     outcome.SlashEvent.OwnerSubject,
				DeviceID:         deviceID,
				TaskID:           taskID,
				LeaseID:          leaseID,
				EpochDate:        epochDate,
				ChainID:          cid,
				StakeAmount:      outcome.SlashEvent.StakeAmount,
				SlashBPS:         outcome.SlashEvent.Decision.SlashBPS,
				SlashedAmount:    outcome.SlashEvent.SlashedAmount,
				SlashReason:      reason,
				FaultProofSHA256: outcome.SlashEvent.FaultProofSHA256,
				ReceiptID:        outcome.ReceiptID,
				ReceiptSHA256:    receiptSHA,
				Status:           SettlementStatusPending,
				CreatedAt:        nowUTC,
			}
			insertedRec, _, err := insertSettlementTx(ctx, tx, rec)
			if err != nil {
				_ = s.hydrateLocked(ctx)
				return nil, nil, "", err
			}
			settlement = &insertedRec
		}
	} else if outcome.Accepted {
		nonce := strings.TrimSpace(req.Payload.Nonce)
		if err := dialect.Text(nonce, deviceID, outcome.ReceiptID, preLease.TaskID, preLease.LeaseID, preLease.EpochDate, receiptSHA); err != nil {
			_ = s.hydrateLocked(ctx)
			return nil, nil, "", err
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO community_consumed_nonces (nonce, device_id, consumed_at)
VALUES ($1,$2,$3)
ON CONFLICT(nonce) DO NOTHING`,
			nonce, deviceID, nowUTC.UnixMilli(),
		); err != nil {
			_ = s.hydrateLocked(ctx)
			return nil, nil, "", fmt.Errorf("insert consumed nonce: %w", err)
		}

		issuedAt := req.Payload.IssuedAt.UTC()
		if issuedAt.IsZero() {
			issuedAt = nowUTC
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO community_work_receipts (receipt_id, device_id, task_id, lease_id, epoch_date, receipt_sha256, issued_at_ns, verified)
VALUES ($1,$2,$3,$4,$5,$6,$7,1)
ON CONFLICT(receipt_id) DO NOTHING`,
			outcome.ReceiptID, deviceID, preLease.TaskID, preLease.LeaseID,
			preLease.EpochDate, receiptSHA, issuedAt.UnixNano(),
		); err != nil {
			_ = s.hydrateLocked(ctx)
			return nil, nil, "", fmt.Errorf("insert work receipt: %w", err)
		}

		if outcome.Evaluation.State == entitlement.ActiveCredited {
			if _, err := tx.ExecContext(ctx,
				`UPDATE community_nodes SET previously_active=1, updated_at=$1 WHERE device_id=$2`,
				nowUTC.UnixMilli(), deviceID,
			); err != nil {
				_ = s.hydrateLocked(ctx)
				return nil, nil, "", fmt.Errorf("update node previously_active: %w", err)
			}
			if outcome.CreditEarned > 0 {
				avail := outcome.Evaluation.Stage1AvailabilityRatio
				if outcome.Evaluation.EpochAvailabilityRatio != nil {
					avail = *outcome.Evaluation.EpochAvailabilityRatio
				}
				baseCompute := preNode.Device.BaseComputeScore
				if baseCompute <= 0 {
					baseCompute = 1.0
				}
				epochDate := preLease.EpochDate
				if epochDate == "" && len(outcome.Evaluation.CompletedCommittedEpochs) > 0 {
					epochDate = outcome.Evaluation.CompletedCommittedEpochs[len(outcome.Evaluation.CompletedCommittedEpochs)-1]
				}
				stlID := deterministicSettlementID(SettlementKindEpochCredit, deviceID, epochDate, outcome.ReceiptID)
				rec := SettlementRecord{
					SettlementID:    stlID,
					Kind:            SettlementKindEpochCredit,
					OrgID:           preNode.Device.OrgID,
					OwnerSubject:    preNode.Device.OwnerSubject,
					DeviceID:        deviceID,
					TaskID:          preLease.TaskID,
					LeaseID:         preLease.LeaseID,
					EpochDate:       epochDate,
					ChainID:         cid,
					SICredit:        outcome.CreditEarned,
					BaseCompute:     baseCompute,
					Availability:    avail,
					StakeAmount:     preNode.Device.StakeAmount,
					StakeMultiplier: entitlement.StakeMultiplier(preNode.Device.StakeAmount),
					ReceiptID:       outcome.ReceiptID,
					ReceiptSHA256:   receiptSHA,
					Status:          SettlementStatusPending,
					CreatedAt:       nowUTC,
				}
				insertedRec, _, err := insertSettlementTx(ctx, tx, rec)
				if err != nil {
					_ = s.hydrateLocked(ctx)
					return nil, nil, "", err
				}
				settlement = &insertedRec
			}
		}
	}

	if err := tx.Commit(); err != nil {
		_ = s.hydrateLocked(ctx)
		return nil, nil, "", fmt.Errorf("commit: %w", err)
	}
	if outcome.Accepted && outcome.ReceiptID != "" {
		s.receiptDigests[outcome.ReceiptID] = receiptSHA
	}
	return outcome, settlement, receiptSHA, nil
}

func (s *communityStore) CohortSnapshot(now time.Time) entitlement.CohortSummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sched.CohortSnapshot(now)
}

func scanSettlementRow(scan func(dest ...any) error) (SettlementRecord, error) {
	var r SettlementRecord
	var finalizedBlock int64
	var createdNs, settledNs int64
	if err := scan(
		&r.SettlementID, &r.Seq, &r.Kind, &r.OrgID, &r.OwnerSubject, &r.DeviceID,
		&r.TaskID, &r.LeaseID, &r.EpochDate, &r.ChainID,
		&r.SICredit, &r.BaseCompute, &r.Availability, &r.StakeAmount, &r.StakeMultiplier,
		&r.SlashBPS, &r.SlashedAmount, &r.SlashReason, &r.FaultProofSHA256,
		&r.ReceiptID, &r.ReceiptSHA256, &r.Status, &r.TxHash, &finalizedBlock, &r.FinalityProof, &r.AckedBy,
		&createdNs, &settledNs,
	); err != nil {
		return SettlementRecord{}, err
	}
	if finalizedBlock > 0 {
		r.FinalizedBlock = uint64(finalizedBlock)
	}
	r.CreatedAt = time.Unix(0, createdNs).UTC()
	if settledNs > 0 {
		t := time.Unix(0, settledNs).UTC()
		r.SettledAt = &t
	}
	return r, nil
}

func querySettlementByID(ctx context.Context, q sqlQuerier, settlementID string) (SettlementRecord, error) {
	row := q.QueryRowContext(ctx, `
SELECT settlement_id, seq, kind, org_id, owner_subject, device_id,
       task_id, lease_id, epoch_date, chain_id,
       si_credit, base_compute, availability, stake_amount, stake_multiplier,
       slash_bps, slashed_amount, slash_reason, fault_proof_sha256,
       receipt_id, receipt_sha256, status, tx_hash, finalized_block, finality_proof, acked_by,
       created_at_ns, settled_at_ns
FROM network_settlements WHERE settlement_id=$1`, settlementID)
	rec, err := scanSettlementRow(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return SettlementRecord{}, errSettlementNotFound
	}
	if err != nil {
		return SettlementRecord{}, fmt.Errorf("get settlement: %w", err)
	}
	return rec, nil
}

func (s *communityStore) ListSettlements(ctx context.Context, orgFilter, statusFilter, kindFilter string, limit int) ([]SettlementRecord, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	if err := dialect.Text(orgFilter, statusFilter, kindFilter); err != nil {
		return nil, err
	}

	var conds []string
	var args []any
	addCond := func(col, val string) {
		if val == "" {
			return
		}
		args = append(args, val)
		conds = append(conds, fmt.Sprintf("%s=$%d", col, len(args)))
	}
	addCond("org_id", orgFilter)
	addCond("status", statusFilter)
	addCond("kind", kindFilter)

	query := `
SELECT settlement_id, seq, kind, org_id, owner_subject, device_id,
       task_id, lease_id, epoch_date, chain_id,
       si_credit, base_compute, availability, stake_amount, stake_multiplier,
       slash_bps, slashed_amount, slash_reason, fault_proof_sha256,
       receipt_id, receipt_sha256, status, tx_hash, finalized_block, finality_proof, acked_by,
       created_at_ns, settled_at_ns
FROM network_settlements`
	if len(conds) > 0 {
		query += " WHERE " + strings.Join(conds, " AND ")
	}
	args = append(args, limit)
	query += fmt.Sprintf(" ORDER BY seq DESC LIMIT $%d", len(args))

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list settlements: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]SettlementRecord, 0)
	for rows.Next() {
		rec, err := scanSettlementRow(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("scan settlement: %w", err)
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (s *communityStore) AckSettlement(ctx context.Context, settlementID, txHash string, finalizedBlock uint64, finalityProof, ackedBy string, now time.Time) (SettlementRecord, error) {
	id := strings.TrimSpace(settlementID)
	if id == "" {
		return SettlementRecord{}, errors.New("network: settlement_id is required")
	}
	normHash, err := normalizeTxHash(txHash)
	if err != nil {
		return SettlementRecord{}, err
	}
	normProof, err := normalizeFinalityProof(finalityProof)
	if err != nil {
		return SettlementRecord{}, err
	}
	ackedBy = strings.TrimSpace(ackedBy)
	if err := dialect.Text(id, normHash, normProof, ackedBy); err != nil {
		return SettlementRecord{}, err
	}

	verifiedFinality := finalizedBlock > 0 && normProof != ""

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.d.BeginWrite(ctx, s.db)
	if err != nil {
		return SettlementRecord{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	existing, err := querySettlementByID(ctx, tx, id)
	if err != nil {
		return SettlementRecord{}, err
	}
	if existing.Status == SettlementStatusSettled {
		if !strings.EqualFold(existing.TxHash, normHash) {
			return SettlementRecord{}, errSettlementConflict
		}
		if verifiedFinality && (existing.FinalizedBlock != finalizedBlock || !strings.EqualFold(existing.FinalityProof, normProof)) {
			return SettlementRecord{}, errSettlementConflict
		}
		return existing, nil
	}
	if existing.TxHash != "" && !strings.EqualFold(existing.TxHash, normHash) {
		return SettlementRecord{}, errSettlementConflict
	}

	if !verifiedFinality {
		// Bare unconfirmed tx_hash: record observed hash while remaining pending
		// until FinalizedBlock > 0 and a verified FinalityProof are confirmed.
		if _, err := tx.ExecContext(ctx, `
UPDATE network_settlements
SET tx_hash=$1, acked_by=$2
WHERE settlement_id=$3`,
			normHash, ackedBy, id,
		); err != nil {
			return SettlementRecord{}, fmt.Errorf("record pending settlement tx: %w", err)
		}
	} else {
		nowUTC := now.UTC()
		if _, err := tx.ExecContext(ctx, `
UPDATE network_settlements
SET status=$1, tx_hash=$2, finalized_block=$3, finality_proof=$4, acked_by=$5, settled_at_ns=$6
WHERE settlement_id=$7`,
			SettlementStatusSettled, normHash, int64(finalizedBlock), normProof, ackedBy, nowUTC.UnixNano(), id,
		); err != nil {
			return SettlementRecord{}, fmt.Errorf("ack settlement: %w", err)
		}
	}
	updated, err := querySettlementByID(ctx, tx, id)
	if err != nil {
		return SettlementRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return SettlementRecord{}, fmt.Errorf("commit: %w", err)
	}
	return updated, nil
}
