// Copyright 2026 Hanzo AI, Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package rlvr

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/namespace"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"

	// The sole Hanzo SQLite driver facade.
	_ "hanzo.ai/sqlite"
)

// Domain errors mapped by HTTP handlers to exact status codes.
var (
	ErrEmptyEpoch          = errors.New("rlvr: cannot seal an empty epoch with zero credited leaves")
	ErrPlaceholderContract = errors.New("rlvr: RLVR_SETTLEMENT_CONTRACT must be configured to a non-placeholder deployed address before sealing")

	errNotFound          = errors.New("rlvr: not found")
	errForbidden         = errors.New("rlvr: forbidden")
	errRateLimited       = errors.New("rlvr: contributor lease rate limit exceeded")
	errConcurrencyCap    = errors.New("rlvr: contributor concurrent lease limit reached")
	errNodeLimitExceeded = errors.New("rlvr: contributor distinct node limit reached")
	errNoAvailableTasks  = errors.New("rlvr: no available tasks for contributor in requested domain")
	errTaskExhausted     = errors.New("rlvr: rejected attempt limit reached for task in current epoch")
	errLeaseExpired      = errors.New("rlvr: lease expired")
	errLeaseConsumed     = errors.New("rlvr: lease already consumed")
	errDuplicateSubmit   = errors.New("rlvr: duplicate verified submission for task and contributor in epoch")
	errModelSHAMismatch  = errors.New("rlvr: model_sha does not match lease pinned_model_sha")
	errInvalidSignature  = errors.New("rlvr: ML-DSA-65 signature verification failed")
	errVerificationFail  = errors.New("rlvr: deterministic answer verification failed")
	errEpochNotSealed    = errors.New("rlvr: epoch is still open and not sealed")
	errBadInput          = errors.New("rlvr: invalid input")
)

const maxRateBuckets = 65_536

const rlvrSchemaSQL = `
CREATE TABLE IF NOT EXISTS rlvr_epochs (
  epoch_id            INTEGER PRIMARY KEY,
  status              TEXT NOT NULL,
  epoch_salt_hex      TEXT NOT NULL,
  chain_id            INTEGER NOT NULL,
  settlement_contract TEXT NOT NULL,
  merkle_root         TEXT NOT NULL DEFAULT '',
  leaf_count          INTEGER NOT NULL DEFAULT 0,
  total_credit_wei    TEXT NOT NULL DEFAULT '0',
  opened_at           TEXT NOT NULL,
  sealed_at           TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS rlvr_node_keys (
  org_id          TEXT NOT NULL,
  contributor_id  TEXT NOT NULL,
  node_id         TEXT NOT NULL,
  public_key_sha256 TEXT NOT NULL,
  first_seen_at   TEXT NOT NULL,
  PRIMARY KEY (org_id, contributor_id, node_id)
);
CREATE INDEX IF NOT EXISTS ix_rlvr_node_keys_contrib ON rlvr_node_keys(org_id, contributor_id);

CREATE TABLE IF NOT EXISTS rlvr_leases (
  lease_id         TEXT PRIMARY KEY,
  task_id          TEXT NOT NULL,
  domain           TEXT NOT NULL,
  contributor_id   TEXT NOT NULL,
  org_id           TEXT NOT NULL,
  node_id          TEXT NOT NULL,
  wallet_address   TEXT NOT NULL DEFAULT '',
  pinned_model_id  TEXT NOT NULL,
  pinned_model_sha TEXT NOT NULL,
  epoch_id         INTEGER NOT NULL,
  issued_at        INTEGER NOT NULL,
  expires_at       INTEGER NOT NULL,
  status           TEXT NOT NULL DEFAULT 'active',
  consumed_at      INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS ix_rlvr_leases_contrib_status ON rlvr_leases(org_id, contributor_id, status, expires_at);
CREATE INDEX IF NOT EXISTS ix_rlvr_leases_contrib_task ON rlvr_leases(org_id, contributor_id, epoch_id, task_id, status);

CREATE TABLE IF NOT EXISTS verified_rollouts (
  rollout_id          TEXT PRIMARY KEY,
  lease_id            TEXT NOT NULL UNIQUE,
  epoch_id            INTEGER NOT NULL,
  task_id             TEXT NOT NULL,
  domain              TEXT NOT NULL,
  contributor_id      TEXT NOT NULL,
  org_id              TEXT NOT NULL,
  node_id             TEXT NOT NULL,
  recipient_address   TEXT NOT NULL,
  public_key_sha256   TEXT NOT NULL,
  signature_alg       TEXT NOT NULL,
  signature_b64       TEXT NOT NULL,
  model_sha           TEXT NOT NULL,
  reasoning_trace     TEXT NOT NULL,
  final_answer        TEXT NOT NULL,
  verifier_witness    TEXT NOT NULL,
  witness_sha256      TEXT NOT NULL,
  receipt_digest      TEXT NOT NULL,
  stake_amount        REAL NOT NULL,
  stake_multiplier    REAL NOT NULL,
  credit_awarded_wei  TEXT NOT NULL,
  spot_check_required INTEGER NOT NULL DEFAULT 0,
  spot_check_seed     TEXT NOT NULL,
  promotion_state     TEXT NOT NULL DEFAULT 'quarantined_for_gate',
  verified_at         TEXT NOT NULL,
  UNIQUE(epoch_id, task_id, contributor_id, org_id)
);
CREATE INDEX IF NOT EXISTS ix_verified_rollouts_contrib ON verified_rollouts(org_id, contributor_id, epoch_id);
CREATE INDEX IF NOT EXISTS ix_verified_rollouts_epoch ON verified_rollouts(epoch_id, promotion_state);

CREATE TABLE IF NOT EXISTS rlvr_epoch_credits (
  epoch_id              INTEGER NOT NULL,
  org_id                TEXT NOT NULL,
  contributor_id        TEXT NOT NULL,
  recipient_address     TEXT NOT NULL,
  verified_rollouts     INTEGER NOT NULL DEFAULT 0,
  spot_checked_rollouts INTEGER NOT NULL DEFAULT 0,
  credit_wei            TEXT NOT NULL DEFAULT '0',
  PRIMARY KEY (epoch_id, org_id, contributor_id, recipient_address)
);
CREATE INDEX IF NOT EXISTS ix_rlvr_epoch_credits_contrib ON rlvr_epoch_credits(org_id, contributor_id, epoch_id);

CREATE TABLE IF NOT EXISTS rlvr_epoch_proofs (
  epoch_id          INTEGER NOT NULL,
  recipient_address TEXT NOT NULL,
  contributor_id    TEXT NOT NULL,
  amount_wei        TEXT NOT NULL,
  leaf_index        INTEGER NOT NULL,
  leaf_hex          TEXT NOT NULL,
  proof_json        TEXT NOT NULL,
  PRIMARY KEY (epoch_id, recipient_address)
);
`

// Store owns the isolated RLVR SQLite/SQL persistence, per-contributor lease
// rate limiter, deterministic task bank, and atomic PoAI credit/epoch ledger.
type Store struct {
	mu                       sync.Mutex
	db                       *sql.DB
	ownsDB                   bool
	now                      func() time.Time
	leaseTTL                 time.Duration
	maxConcurrent            int
	maxPerWindow             int
	rateWindow               time.Duration
	maxNodesPerContributor   int
	maxRejectedPerTask       int
	spotCheckRateBPS         uint16
	chainID                  uint64
	settlementContract       string
	allowPlaceholderContract bool
	stakeOracle              StakeOracle
	checkpoints              []PinnedCheckpoint
	tasks                    []TaskSpec
	tasksByID                map[string]TaskSpec
	leaseCursor              int
	rateLog                  map[string][]time.Time
	lastRateSweep            time.Time
	metrics                  storeMeters
}

type storeMeters struct {
	leasesIssued     metric.Int64Counter
	rolloutsVerified metric.Int64Counter
	rolloutsRejected metric.Int64Counter
	epochsSealed     metric.Int64Counter
}

func newStoreMeters() storeMeters {
	m := otel.Meter("hanzo.ai/cloud/apps/rlvr")
	leases, _ := m.Int64Counter("hanzo_rlvr_leases_issued_total", metric.WithDescription("Total RLVR task leases issued"))
	verified, _ := m.Int64Counter("hanzo_rlvr_rollouts_verified_total", metric.WithDescription("Total RLVR rollouts deterministically verified and quarantined"))
	rejected, _ := m.Int64Counter("hanzo_rlvr_rollouts_rejected_total", metric.WithDescription("Total RLVR rollouts rejected by deterministic verifier"))
	sealed, _ := m.Int64Counter("hanzo_rlvr_epochs_sealed_total", metric.WithDescription("Total PoAI epochs sealed into Merkle roots"))
	return storeMeters{
		leasesIssued:     leases,
		rolloutsVerified: verified,
		rolloutsRejected: rejected,
		epochsSealed:     sealed,
	}
}

func openStore(opt Options) (*Store, error) {
	nowFn := opt.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	leaseTTL := opt.LeaseTTL
	if leaseTTL <= 0 {
		leaseTTL = DefaultLeaseTTL
	}
	maxConc := opt.MaxConcurrentLeasesPerNode
	if maxConc <= 0 {
		maxConc = DefaultMaxConcurrentLeasesPerContributor
	}
	maxPerWin := opt.MaxLeasesPerWindow
	if maxPerWin <= 0 {
		maxPerWin = DefaultMaxLeasesPerWindow
	}
	rateWin := opt.RateWindow
	if rateWin <= 0 {
		rateWin = DefaultRateWindow
	}
	maxNodes := opt.MaxNodesPerContributor
	if maxNodes <= 0 {
		maxNodes = DefaultMaxNodesPerContributor
	}
	maxRej := opt.MaxRejectedAttemptsPerTask
	if maxRej <= 0 {
		maxRej = DefaultMaxRejectedAttemptsPerTask
	}
	spotRate := DefaultSpotCheckRateBPS
	if opt.SpotCheckRateBPS != nil {
		spotRate = *opt.SpotCheckRateBPS
	}
	chainID := opt.ChainID
	if chainID == 0 {
		chainID = HanzoMainnetChainID
	}
	contract := strings.TrimSpace(opt.SettlementContract)
	if contract == "" {
		contract = DefaultSettlementContract
	}
	if _, norm, err := ParseEVMAddress(contract); err != nil {
		return nil, fmt.Errorf("rlvr: invalid settlement contract %q: %w", contract, err)
	} else {
		contract = norm
	}

	oracle := opt.StakeOracle
	if oracle == nil {
		oracle = ZeroStakeOracle{}
	}

	checkpoints := opt.PinnedCheckpoints
	if len(checkpoints) == 0 {
		checkpoints = DefaultPinnedCheckpoints()
	}
	tasks := opt.Tasks
	if len(tasks) == 0 {
		tasks = DefaultTaskBank()
	}
	tasksByID := make(map[string]TaskSpec, len(tasks))
	for _, tk := range tasks {
		tasksByID[tk.TaskID] = tk
	}

	var (
		db     *sql.DB
		ownsDB bool
		err    error
	)
	switch {
	case opt.DB != nil:
		db = opt.DB
	case opt.MemoryOnly || strings.TrimSpace(opt.DataDir) == "":
		db, err = sql.Open("sqlite", ":memory:")
		if err != nil {
			return nil, fmt.Errorf("rlvr: open in-memory sqlite: %w", err)
		}
		db.SetMaxOpenConns(1)
		ownsDB = true
	default:
		db, err = locus.Use(context.Background(), nil, namespace.System(), "rlvr", opt.DataDir, func(opened *sql.DB) (*sql.DB, error) {
			return opened, nil
		})
		if err != nil {
			return nil, fmt.Errorf("rlvr: open locus store: %w", err)
		}
		ownsDB = true
	}

	st := &Store{
		db:                       db,
		ownsDB:                   ownsDB,
		now:                      nowFn,
		leaseTTL:                 leaseTTL,
		maxConcurrent:            maxConc,
		maxPerWindow:             maxPerWin,
		rateWindow:               rateWin,
		maxNodesPerContributor:   maxNodes,
		maxRejectedPerTask:       maxRej,
		spotCheckRateBPS:         spotRate,
		chainID:                  chainID,
		settlementContract:       contract,
		allowPlaceholderContract: opt.AllowPlaceholderContract,
		stakeOracle:              oracle,
		checkpoints:              append([]PinnedCheckpoint(nil), checkpoints...),
		tasks:                    append([]TaskSpec(nil), tasks...),
		tasksByID:                tasksByID,
		rateLog:                  make(map[string][]time.Time),
		metrics:                  newStoreMeters(),
	}
	if err := st.migrate(); err != nil {
		if ownsDB {
			_ = db.Close()
		}
		return nil, err
	}
	if err := st.ensureOpenEpoch(context.Background()); err != nil {
		if ownsDB {
			_ = db.Close()
		}
		return nil, err
	}
	return st, nil
}

func (s *Store) migrate() error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := dialect.Of(s.db).Migrate(ctx, s.db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, rlvrSchemaSQL)
		return err
	}); err != nil {
		return fmt.Errorf("rlvr migrate: %w", err)
	}
	return nil
}

func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ownsDB && s.db != nil {
		return s.db.Close()
	}
	return nil
}

func randomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func (s *Store) ensureOpenEpoch(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ensureOpenEpochLocked(ctx)
}

func (s *Store) ensureOpenEpochLocked(ctx context.Context) error {
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM rlvr_epochs WHERE status = ?`, EpochStatusOpen).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	var maxID sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(epoch_id) FROM rlvr_epochs`).Scan(&maxID); err != nil {
		return err
	}
	nextID := uint64(1)
	if maxID.Valid && maxID.Int64 >= 1 {
		nextID = uint64(maxID.Int64) + 1
	}
	saltHex, err := randomHex(32)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO rlvr_epochs (epoch_id, status, epoch_salt_hex, chain_id, settlement_contract, opened_at)
		VALUES (?, ?, ?, ?, ?, ?)`,
		int64(nextID), EpochStatusOpen, saltHex, int64(s.chainID), s.settlementContract, s.now().UTC().Format(time.RFC3339),
	)
	return err
}

func (s *Store) activeEpochLocked(ctx context.Context) (epochID uint64, salt []byte, err error) {
	var id int64
	var saltHex string
	err = s.db.QueryRowContext(ctx, `
		SELECT epoch_id, epoch_salt_hex FROM rlvr_epochs WHERE status = ? ORDER BY epoch_id DESC LIMIT 1`,
		EpochStatusOpen,
	).Scan(&id, &saltHex)
	if err != nil {
		return 0, nil, err
	}
	salt, err = hex.DecodeString(saltHex)
	if err != nil {
		return 0, nil, err
	}
	return uint64(id), salt, nil
}

func (s *Store) verifierPolicy() VerifierPolicy {
	stakeSource := "server_stake_oracle"
	if _, isZero := s.stakeOracle.(ZeroStakeOracle); isZero {
		stakeSource = "zero_default_until_onchain_oracle"
	}
	return VerifierPolicy{
		SignatureAlg:               SignatureAlgMLDSA65,
		SignatureDomain:            RolloutSigningDomain,
		PromotionState:             PromotionStateQuarantined,
		AutoMergeEnabled:           false,
		PullOnly:                   true,
		SpotCheckRateBPS:           s.spotCheckRateBPS,
		MaxConcurrentPerContrib:    s.maxConcurrent,
		MaxLeasesPerWindow:         s.maxPerWindow,
		MaxNodesPerContributor:     s.maxNodesPerContributor,
		MaxRejectedAttemptsPerTask: s.maxRejectedPerTask,
		LeaseTTLSeconds:            int64(s.leaseTTL.Seconds()),
		MaxStake:                   MaxStake,
		StakeMultiplierFormula:     "1.0 + 0.25 * ln(1 + min(stake, MAX_STAKE))",
		StakeSource:                stakeSource,
		MerkleChainID:              s.chainID,
		SettlementContract:         s.settlementContract,
		MerkleLeafEncodingSchema:   "keccak256(keccak256(abi.encode(chainId, settlementContract, epochId, recipientAddress, amountWei)))",
	}
}

// Status returns public health and accounting metrics for GET /v1/rlvr/status.
func (s *Store) Status(ctx context.Context) (*StatusOut, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	epochID, _, err := s.activeEpochLocked(ctx)
	if err != nil {
		return nil, err
	}
	nowUnix := s.now().UTC().Unix()

	var verifiedRollouts, activeLeases, sealedEpochs, activeContributors int64
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM verified_rollouts`).Scan(&verifiedRollouts)
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM rlvr_leases WHERE status = ? AND expires_at > ?`, LeaseStatusActive, nowUnix).Scan(&activeLeases)
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM rlvr_epochs WHERE status = ?`, EpochStatusSealed).Scan(&sealedEpochs)
	_ = s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM (
			SELECT org_id, contributor_id FROM verified_rollouts
			UNION
			SELECT org_id, contributor_id FROM rlvr_leases WHERE status = ? AND expires_at > ?
		)`, LeaseStatusActive, nowUnix).Scan(&activeContributors)

	totalCredits := big.NewInt(0)
	rows, err := s.db.QueryContext(ctx, `SELECT total_credit_wei FROM rlvr_epochs`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var creditStr string
		if scanErr := rows.Scan(&creditStr); scanErr != nil {
			_ = rows.Close()
			return nil, scanErr
		}
		if amt, ok := new(big.Int).SetString(strings.TrimSpace(creditStr), 10); ok && amt.Sign() > 0 {
			totalCredits.Add(totalCredits, amt)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	stakeOracleMode := StakeOracleModeZero
	stakeContract := ""
	if oc, ok := s.stakeOracle.(*OnChainStakeOracle); ok && oc != nil {
		stakeOracleMode = StakeOracleModeOnChain
		stakeContract = oc.Contract()
	}
	_, _, contractErr := ParseEVMAddress(s.settlementContract)
	settlementConfigured := contractErr == nil && !strings.EqualFold(s.settlementContract, DefaultSettlementContract)

	return &StatusOut{
		OK:                   true,
		Status:               "ok",
		Subsystem:            "rlvr",
		ActiveEpochID:        epochID,
		PinnedCheckpoints:    append([]PinnedCheckpoint(nil), s.checkpoints...),
		VerifierPolicy:       s.verifierPolicy(),
		ActiveContributors:   activeContributors,
		VerifiedRollouts:     verifiedRollouts,
		ActiveLeases:         activeLeases,
		SealedEpochs:         sealedEpochs,
		TaskPoolSize:         len(s.tasks),
		StakeOracleMode:      stakeOracleMode,
		StakeContract:        stakeContract,
		SettlementConfigured: settlementConfigured,
		TotalCreditsWei:      totalCredits.String(),
	}, nil
}

func validateNodeID(nodeID string) (string, error) {
	id := strings.TrimSpace(nodeID)
	if len(id) < 3 || len(id) > MaxNodeIDLen {
		return "", fmt.Errorf("%w: node_id length must be between 3 and %d", errBadInput, MaxNodeIDLen)
	}
	for _, r := range id {
		valid := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' || r == ':'
		if !valid {
			return "", fmt.Errorf("%w: node_id contains illegal character %q", errBadInput, r)
		}
	}
	return id, nil
}

func validateHexSHA256(s string) (string, error) {
	trimmed := strings.ToLower(strings.TrimSpace(s))
	if len(trimmed) != 64 {
		return "", fmt.Errorf("%w: model_sha must be 64 hex characters", errBadInput)
	}
	if _, err := hex.DecodeString(trimmed); err != nil {
		return "", fmt.Errorf("%w: model_sha must be valid hex", errBadInput)
	}
	return trimmed, nil
}

func (s *Store) selectCheckpointLocked(preferredModelID string) (PinnedCheckpoint, error) {
	want := strings.TrimSpace(preferredModelID)
	if want == "" {
		return s.checkpoints[0], nil
	}
	for _, cp := range s.checkpoints {
		if strings.EqualFold(cp.ModelID, want) {
			return cp, nil
		}
	}
	return PinnedCheckpoint{}, fmt.Errorf("%w: model %q is not in pinned_checkpoints", errBadInput, want)
}

func contributorBucketKey(orgID, contributorID string) string {
	return orgID + "\x00" + contributorID
}

func (s *Store) sweepRateLogLocked(now time.Time) {
	cutoff := now.Add(-s.rateWindow)
	for k, hist := range s.rateLog {
		kept := hist[:0]
		for _, ts := range hist {
			if ts.After(cutoff) {
				kept = append(kept, ts)
			}
		}
		if len(kept) == 0 {
			delete(s.rateLog, k)
		} else {
			s.rateLog[k] = kept
		}
	}
	s.lastRateSweep = now
}

func (s *Store) checkAndRecordRateLimitLocked(orgID, contributorID string, now time.Time) bool {
	if s.lastRateSweep.IsZero() || now.Sub(s.lastRateSweep) >= s.rateWindow || len(s.rateLog) >= maxRateBuckets {
		s.sweepRateLogLocked(now)
	}
	key := contributorBucketKey(orgID, contributorID)
	cutoff := now.Add(-s.rateWindow)
	hist := s.rateLog[key]
	kept := hist[:0]
	for _, ts := range hist {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= s.maxPerWindow {
		s.rateLog[key] = kept
		return false
	}
	if _, exists := s.rateLog[key]; !exists && len(s.rateLog) >= maxRateBuckets {
		return false
	}
	kept = append(kept, now)
	s.rateLog[key] = kept
	return true
}

// LeaseTask issues a bounded, pull-only RLVR task lease for an authenticated
// contributor while enforcing per-(org_id, contributor_id) concurrency caps,
// rate limits, distinct node caps, and ground-truth grinding caps.
func (s *Store) LeaseTask(ctx context.Context, contributorID, orgID string, in LeaseTaskIn) (*LeaseTaskOut, error) {
	nodeID, err := validateNodeID(in.NodeID)
	if err != nil {
		return nil, err
	}
	domainFilter := strings.ToLower(strings.TrimSpace(in.Domain))
	if domainFilter != "" && !IsValidDomain(domainFilter) {
		return nil, fmt.Errorf("%w: domain must be one of math, code, tool, or reasoning", errBadInput)
	}
	walletNorm := ""
	if strings.TrimSpace(in.WalletAddress) != "" {
		_, walletNorm, err = ParseEVMAddress(in.WalletAddress)
		if err != nil {
			return nil, fmt.Errorf("%w: wallet_address: %v", errBadInput, err)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	cp, err := s.selectCheckpointLocked(in.PreferredModelID)
	if err != nil {
		return nil, err
	}

	now := s.now().UTC()
	nowUnix := now.Unix()

	if !s.checkAndRecordRateLimitLocked(orgID, contributorID, now) {
		return nil, errRateLimited
	}

	// Enforce per-(org_id, contributor_id) distinct node cap before leasing.
	var knownNode int
	if err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM rlvr_node_keys WHERE org_id = ? AND contributor_id = ? AND node_id = ?`,
		orgID, contributorID, nodeID,
	).Scan(&knownNode); err != nil {
		return nil, err
	}
	if knownNode == 0 {
		var totalNodes int
		if err := s.db.QueryRowContext(ctx, `
			SELECT COUNT(DISTINCT node_id) FROM (
				SELECT node_id FROM rlvr_node_keys WHERE org_id = ? AND contributor_id = ?
				UNION
				SELECT node_id FROM rlvr_leases WHERE org_id = ? AND contributor_id = ? AND status = ? AND expires_at > ?
			)`, orgID, contributorID, orgID, contributorID, LeaseStatusActive, nowUnix,
		).Scan(&totalNodes); err != nil {
			return nil, err
		}
		var activeForNode int
		_ = s.db.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM rlvr_leases WHERE org_id = ? AND contributor_id = ? AND node_id = ? AND status = ? AND expires_at > ?`,
			orgID, contributorID, nodeID, LeaseStatusActive, nowUnix,
		).Scan(&activeForNode)
		if activeForNode == 0 && totalNodes >= s.maxNodesPerContributor {
			return nil, errNodeLimitExceeded
		}
	}

	// Enforce per-(org_id, contributor_id) active lease concurrency cap.
	var activeCount int
	if err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM rlvr_leases WHERE org_id = ? AND contributor_id = ? AND status = ? AND expires_at > ?`,
		orgID, contributorID, LeaseStatusActive, nowUnix,
	).Scan(&activeCount); err != nil {
		return nil, err
	}
	if activeCount >= s.maxConcurrent {
		return nil, errConcurrencyCap
	}

	epochID, _, err := s.activeEpochLocked(ctx)
	if err != nil {
		return nil, err
	}

	// Exclude tasks this (org_id, contributor_id) already verified, currently
	// holds active, or exhausted via rejected attempts in this epoch.
	busyTasks := map[string]bool{}
	rows, err := s.db.QueryContext(ctx, `
		SELECT task_id FROM verified_rollouts WHERE epoch_id = ? AND org_id = ? AND contributor_id = ?
		UNION
		SELECT task_id FROM rlvr_leases WHERE epoch_id = ? AND org_id = ? AND contributor_id = ? AND status = ? AND expires_at > ?
		UNION
		SELECT task_id FROM rlvr_leases
		WHERE epoch_id = ? AND org_id = ? AND contributor_id = ? AND status = ?
		GROUP BY task_id HAVING COUNT(*) >= ?`,
		int64(epochID), orgID, contributorID,
		int64(epochID), orgID, contributorID, LeaseStatusActive, nowUnix,
		int64(epochID), orgID, contributorID, LeaseStatusRejected, s.maxRejectedPerTask,
	)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var tid string
		if err := rows.Scan(&tid); err == nil {
			busyTasks[tid] = true
		}
	}
	_ = rows.Close()

	var chosen *TaskSpec
	for i := 0; i < len(s.tasks); i++ {
		idx := (s.leaseCursor + i) % len(s.tasks)
		cand := s.tasks[idx]
		if domainFilter != "" && cand.Domain != domainFilter {
			continue
		}
		if busyTasks[cand.TaskID] {
			continue
		}
		chosen = &cand
		s.leaseCursor = (idx + 1) % len(s.tasks)
		break
	}
	if chosen == nil {
		return nil, errNoAvailableTasks
	}

	randSuffix, err := randomHex(16)
	if err != nil {
		return nil, err
	}
	leaseID := "rlvr_lease_" + randSuffix
	expires := now.Add(s.leaseTTL)

	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO rlvr_leases (
			lease_id, task_id, domain, contributor_id, org_id, node_id,
			wallet_address, pinned_model_id, pinned_model_sha, epoch_id,
			issued_at, expires_at, status, consumed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0)`,
		leaseID, chosen.TaskID, chosen.Domain, contributorID, orgID, nodeID,
		walletNorm, cp.ModelID, cp.ModelSHA, int64(epochID),
		nowUnix, expires.Unix(), LeaseStatusActive,
	); err != nil {
		return nil, err
	}
	s.metrics.leasesIssued.Add(ctx, 1)

	return &LeaseTaskOut{
		LeaseID:        leaseID,
		TaskID:         chosen.TaskID,
		Domain:         chosen.Domain,
		Prompt:         chosen.Prompt,
		PinnedModelID:  cp.ModelID,
		PinnedModelSHA: cp.ModelSHA,
		EpochID:        epochID,
		IssuedAt:       now.Format(time.RFC3339),
		ExpiresAt:      expires.Format(time.RFC3339),
		SigningDomain:  RolloutSigningDomain,
	}, nil
}

// SubmitRollout verifies lease ownership, expiry, pinned model SHA, ML-DSA-65
// signature with cryptographic node_id binding and TOFU pinning, replay
// protection, and deterministic answer correctness (outside s.mu.Lock()), then
// atomically quarantines the verified rollout and accrues PoAI credit via the
// server-side StakeOracle.
func (s *Store) SubmitRollout(ctx context.Context, contributorID, orgID string, in SubmitRolloutIn) (*SubmitRolloutOut, error) {
	// Pre-decode validation outside the lock.
	leaseID := strings.TrimSpace(in.LeaseID)
	if len(leaseID) == 0 || len(leaseID) > MaxLeaseIDLen {
		return nil, fmt.Errorf("%w: lease_id must be 1..%d chars", errBadInput, MaxLeaseIDLen)
	}
	nodeID, err := validateNodeID(in.NodeID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.SignatureAlg) != SignatureAlgMLDSA65 {
		return nil, fmt.Errorf("%w: signature_alg must be %q", errBadInput, SignatureAlgMLDSA65)
	}
	pkTrim := strings.TrimSpace(in.PublicKeyB64)
	if len(pkTrim) == 0 || len(pkTrim) > MaxPublicKeyB64Len {
		return nil, fmt.Errorf("%w: public_key_b64 must be 1..%d chars", errBadInput, MaxPublicKeyB64Len)
	}
	sigTrim := strings.TrimSpace(in.SignatureB64)
	if len(sigTrim) == 0 || len(sigTrim) > MaxSignatureB64Len {
		return nil, fmt.Errorf("%w: signature_b64 must be 1..%d chars", errBadInput, MaxSignatureB64Len)
	}
	gotSHA, err := validateHexSHA256(in.ModelSHA)
	if err != nil {
		return nil, err
	}
	if len(in.ReasoningTrace) == 0 || len(in.ReasoningTrace) > MaxReasoningTraceSize {
		return nil, fmt.Errorf("%w: reasoning_trace must be 1..%d bytes", errBadInput, MaxReasoningTraceSize)
	}
	if len(in.FinalAnswer) == 0 || len(in.FinalAnswer) > MaxFinalAnswerSize {
		return nil, fmt.Errorf("%w: final_answer must be 1..%d bytes", errBadInput, MaxFinalAnswerSize)
	}
	if len(in.VerifierWitness) == 0 || len(in.VerifierWitness) > MaxVerifierWitness {
		return nil, fmt.Errorf("%w: verifier_witness must be 1..%d bytes", errBadInput, MaxVerifierWitness)
	}
	if math.IsNaN(in.StakeAmount) || math.IsInf(in.StakeAmount, 0) || in.StakeAmount < 0 {
		return nil, fmt.Errorf("%w: stake_amount must be a finite non-negative number", errBadInput)
	}

	var reqWalletNorm string
	if strings.TrimSpace(in.WalletAddress) != "" {
		_, reqWalletNorm, err = ParseEVMAddress(in.WalletAddress)
		if err != nil {
			return nil, fmt.Errorf("%w: wallet_address: %v", errBadInput, err)
		}
	}

	// Phase 1: Brief lock to read lease metadata and validate lease/checkpoint bounds.
	var (
		taskID         string
		domain         string
		leaseContrib   string
		leaseOrg       string
		leaseNodeID    string
		leaseWallet    string
		pinnedModelSHA string
		epochIDInt     int64
		expiresAtUnix  int64
		leaseStatus    string
		task           TaskSpec
		taskOK         bool
	)
	s.mu.Lock()
	err = s.db.QueryRowContext(ctx, `
		SELECT task_id, domain, contributor_id, org_id, node_id, wallet_address,
		       pinned_model_sha, epoch_id, expires_at, status
		FROM rlvr_leases WHERE lease_id = ?`, leaseID,
	).Scan(
		&taskID, &domain, &leaseContrib, &leaseOrg, &leaseNodeID, &leaseWallet,
		&pinnedModelSHA, &epochIDInt, &expiresAtUnix, &leaseStatus,
	)
	nowPhase1 := s.now().UTC()
	if err == nil {
		task, taskOK = s.tasksByID[taskID]
	}
	s.mu.Unlock()

	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound
	}
	if err != nil {
		return nil, err
	}

	if leaseContrib != contributorID || leaseOrg != orgID {
		return nil, fmt.Errorf("%w: lease belongs to another contributor", errForbidden)
	}
	if leaseNodeID != nodeID {
		return nil, fmt.Errorf("%w: node_id mismatch", errForbidden)
	}
	if leaseStatus != LeaseStatusActive {
		return nil, errLeaseConsumed
	}
	if nowPhase1.Unix() > expiresAtUnix {
		return nil, errLeaseExpired
	}
	if leaseWallet != "" && reqWalletNorm != "" && leaseWallet != reqWalletNorm {
		return nil, fmt.Errorf("%w: wallet_address does not match lease-bound wallet", errBadInput)
	}

	wantSHA := strings.ToLower(strings.TrimSpace(pinnedModelSHA))
	if len(gotSHA) != len(wantSHA) || subtle.ConstantTimeCompare([]byte(gotSHA), []byte(wantSHA)) != 1 {
		return nil, errModelSHAMismatch
	}
	if !taskOK {
		return nil, fmt.Errorf("%w: unknown task %q", errNotFound, taskID)
	}

	// Phase 2 (UNLOCKED): Run FIPS 204 ML-DSA-65 verification, deterministic
	// verifier grading, and server-side StakeOracle lookup outside s.mu.Lock().
	signingPayload := RolloutSigningPayload{
		LeaseID:         leaseID,
		TaskID:          taskID,
		NodeID:          nodeID,
		ModelSHA:        gotSHA,
		ReasoningTrace:  in.ReasoningTrace,
		FinalAnswer:     in.FinalAnswer,
		VerifierWitness: in.VerifierWitness,
		WalletAddress:   reqWalletNorm,
	}
	pubRaw, pubSHA, receiptDigest, sigErr := VerifyRolloutSignature(pkTrim, sigTrim, signingPayload)
	if sigErr != nil {
		return nil, fmt.Errorf("%w: %v", errInvalidSignature, sigErr)
	}

	recipientAddr := leaseWallet
	if recipientAddr == "" {
		recipientAddr = reqWalletNorm
	}
	if recipientAddr == "" {
		recipientAddr = DeriveRecipientAddress(pubRaw)
	}
	// Defensive non-zero check on resolved recipient address.
	if _, norm, err := ParseEVMAddress(recipientAddr); err != nil {
		return nil, fmt.Errorf("%w: resolved recipient address invalid: %v", errBadInput, err)
	} else {
		recipientAddr = norm
	}

	verRes := VerifyRollout(task, in.ReasoningTrace, in.FinalAnswer, in.VerifierWitness)

	var oracleStake float64
	if verRes.Passed {
		oracleStake, err = s.stakeOracle.EffectiveStake(ctx, contributorID, orgID, recipientAddr)
		if err != nil {
			return nil, fmt.Errorf("rlvr stake oracle: %w", err)
		}
	}

	// Phase 3: Atomic commit under s.mu.Lock() + SQL transaction with CAS lease transition.
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now().UTC()
	if now.Unix() > expiresAtUnix {
		return nil, errLeaseExpired
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	// Re-check lease status inside tx before mutating anything.
	var curLeaseStatus string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM rlvr_leases WHERE lease_id = ?`, leaseID).Scan(&curLeaseStatus); err != nil {
		return nil, err
	}
	if curLeaseStatus != LeaseStatusActive {
		return nil, errLeaseConsumed
	}

	// Enforce TOFU node key pinning and distinct node cap scoped to (org_id, contributor_id).
	var pinnedKeySHA string
	err = tx.QueryRowContext(ctx, `
		SELECT public_key_sha256 FROM rlvr_node_keys WHERE org_id = ? AND contributor_id = ? AND node_id = ?`,
		orgID, contributorID, nodeID,
	).Scan(&pinnedKeySHA)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		var registeredNodes int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM rlvr_node_keys WHERE org_id = ? AND contributor_id = ?`,
			orgID, contributorID,
		).Scan(&registeredNodes); err != nil {
			return nil, err
		}
		if registeredNodes >= s.maxNodesPerContributor {
			return nil, errNodeLimitExceeded
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO rlvr_node_keys (org_id, contributor_id, node_id, public_key_sha256, first_seen_at)
			VALUES (?, ?, ?, ?, ?)`,
			orgID, contributorID, nodeID, pubSHA, now.Format(time.RFC3339),
		); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	default:
		if subtle.ConstantTimeCompare([]byte(pinnedKeySHA), []byte(pubSHA)) != 1 {
			return nil, fmt.Errorf("%w: node_id %q is pinned to a different ML-DSA-65 public key", errForbidden, nodeID)
		}
	}

	// Resolve target open epoch inside tx.
	targetEpochID := uint64(epochIDInt)
	var epochStatus, epochSaltHex string
	if err := tx.QueryRowContext(ctx, `SELECT status, epoch_salt_hex FROM rlvr_epochs WHERE epoch_id = ?`, epochIDInt).Scan(&epochStatus, &epochSaltHex); err != nil {
		return nil, err
	}
	var epochSalt []byte
	if epochStatus != EpochStatusOpen {
		var openID int64
		if err := tx.QueryRowContext(ctx, `
			SELECT epoch_id, epoch_salt_hex FROM rlvr_epochs WHERE status = ? ORDER BY epoch_id DESC LIMIT 1`,
			EpochStatusOpen,
		).Scan(&openID, &epochSaltHex); err != nil {
			return nil, err
		}
		targetEpochID = uint64(openID)
	}
	epochSalt, err = hex.DecodeString(epochSaltHex)
	if err != nil {
		return nil, err
	}

	// Enforce per-(org_id, contributor_id) task uniqueness in epoch (defeats node_id Sybil farming).
	var dupCount int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM verified_rollouts WHERE epoch_id = ? AND task_id = ? AND contributor_id = ? AND org_id = ?`,
		int64(targetEpochID), taskID, contributorID, orgID,
	).Scan(&dupCount); err != nil {
		return nil, err
	}
	if dupCount > 0 {
		return nil, errDuplicateSubmit
	}

	// Enforce ground-truth grinding cap per (org_id, contributor_id, epoch_id, task_id).
	var rejectedCount int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM rlvr_leases
		WHERE epoch_id = ? AND org_id = ? AND contributor_id = ? AND task_id = ? AND status = ?`,
		int64(targetEpochID), orgID, contributorID, taskID, LeaseStatusRejected,
	).Scan(&rejectedCount); err != nil {
		return nil, err
	}
	if rejectedCount >= s.maxRejectedPerTask {
		return nil, errTaskExhausted
	}

	if !verRes.Passed {
		res, err := tx.ExecContext(ctx, `
			UPDATE rlvr_leases SET status = ?, consumed_at = ? WHERE lease_id = ? AND status = ?`,
			LeaseStatusRejected, now.Unix(), leaseID, LeaseStatusActive,
		)
		if err != nil {
			return nil, err
		}
		affected, _ := res.RowsAffected()
		if affected != 1 {
			return nil, errLeaseConsumed
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		s.metrics.rolloutsRejected.Add(ctx, 1)
		return nil, fmt.Errorf("%w: %s", errVerificationFail, verRes.Reason)
	}

	// CAS lease -> verified.
	res, err := tx.ExecContext(ctx, `
		UPDATE rlvr_leases SET status = ?, consumed_at = ? WHERE lease_id = ? AND status = ?`,
		LeaseStatusVerified, now.Unix(), leaseID, LeaseStatusActive,
	)
	if err != nil {
		return nil, err
	}
	affected, _ := res.RowsAffected()
	if affected != 1 {
		return nil, errLeaseConsumed
	}

	spotRequired, spotSeed := ShouldSpotCheck(epochSalt, leaseID, taskID, nodeID, receiptDigest, s.spotCheckRateBPS)

	baseMicro := task.BaseRewardMicroAI
	if baseMicro == 0 {
		baseMicro = DefaultBaseRewardMicroAI
	}
	effStake := EffectiveStake(oracleStake)
	rewardWei, mult := ComputeRewardWei(BaseRewardWei(baseMicro), effStake)

	rolloutSuffix, err := randomHex(16)
	if err != nil {
		return nil, err
	}
	rolloutID := "rlvr_rollout_" + rolloutSuffix
	verifiedAtStr := now.Format(time.RFC3339)

	spotInt := 0
	if spotRequired {
		spotInt = 1
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO verified_rollouts (
			rollout_id, lease_id, epoch_id, task_id, domain, contributor_id, org_id,
			node_id, recipient_address, public_key_sha256, signature_alg, signature_b64,
			model_sha, reasoning_trace, final_answer, verifier_witness, witness_sha256,
			receipt_digest, stake_amount, stake_multiplier, credit_awarded_wei,
			spot_check_required, spot_check_seed, promotion_state, verified_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rolloutID, leaseID, int64(targetEpochID), taskID, domain, contributorID, orgID,
		nodeID, recipientAddr, pubSHA, SignatureAlgMLDSA65, sigTrim,
		gotSHA, in.ReasoningTrace, in.FinalAnswer, in.VerifierWitness, verRes.WitnessSHA256,
		receiptDigest, effStake, mult, rewardWei.String(),
		spotInt, spotSeed, PromotionStateQuarantined, verifiedAtStr,
	); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return nil, errDuplicateSubmit
		}
		return nil, err
	}

	// Upsert PoAI credit ledger row keyed by (epoch_id, org_id, contributor_id, recipient_address).
	// Because each contributor has its own primary key partition, another contributor
	// specifying the same wallet_address can NEVER lock out this contributor.
	var existingCreditStr string
	var existingRollouts, existingSpot int64
	err = tx.QueryRowContext(ctx, `
		SELECT credit_wei, verified_rollouts, spot_checked_rollouts
		FROM rlvr_epoch_credits
		WHERE epoch_id = ? AND org_id = ? AND contributor_id = ? AND recipient_address = ?`,
		int64(targetEpochID), orgID, contributorID, recipientAddr,
	).Scan(&existingCreditStr, &existingRollouts, &existingSpot)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO rlvr_epoch_credits (
				epoch_id, org_id, contributor_id, recipient_address,
				verified_rollouts, spot_checked_rollouts, credit_wei
			) VALUES (?, ?, ?, ?, 1, ?, ?)`,
			int64(targetEpochID), orgID, contributorID, recipientAddr,
			int64(spotInt), rewardWei.String(),
		); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	default:
		prev, ok := new(big.Int).SetString(existingCreditStr, 10)
		if !ok {
			prev = big.NewInt(0)
		}
		next := new(big.Int).Add(prev, rewardWei)
		if _, err := tx.ExecContext(ctx, `
			UPDATE rlvr_epoch_credits
			SET verified_rollouts = ?, spot_checked_rollouts = ?, credit_wei = ?
			WHERE epoch_id = ? AND org_id = ? AND contributor_id = ? AND recipient_address = ?`,
			existingRollouts+1, existingSpot+int64(spotInt), next.String(),
			int64(targetEpochID), orgID, contributorID, recipientAddr,
		); err != nil {
			return nil, err
		}
	}

	var epochTotalStr string
	if err := tx.QueryRowContext(ctx, `SELECT total_credit_wei FROM rlvr_epochs WHERE epoch_id = ?`, int64(targetEpochID)).Scan(&epochTotalStr); err != nil {
		return nil, err
	}
	epochTotal, ok := new(big.Int).SetString(epochTotalStr, 10)
	if !ok {
		epochTotal = big.NewInt(0)
	}
	epochTotal.Add(epochTotal, rewardWei)
	if _, err := tx.ExecContext(ctx, `UPDATE rlvr_epochs SET total_credit_wei = ? WHERE epoch_id = ?`, epochTotal.String(), int64(targetEpochID)); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.metrics.rolloutsVerified.Add(ctx, 1)

	return &SubmitRolloutOut{
		RolloutID:         rolloutID,
		LeaseID:           leaseID,
		TaskID:            taskID,
		EpochID:           targetEpochID,
		Verified:          true,
		PromotionState:    PromotionStateQuarantined,
		SpotCheckRequired: spotRequired,
		SpotCheckSeed:     spotSeed,
		ReceiptDigest:     receiptDigest,
		WitnessSHA256:     verRes.WitnessSHA256,
		RecipientAddress:  recipientAddr,
		StakeEffective:    effStake,
		StakeMultiplier:   mult,
		CreditAwardedWei:  rewardWei.String(),
		VerifiedAt:        verifiedAtStr,
	}, nil
}

// Credits returns the contributor's pending vs finalized PoAI credit breakdown.
func (s *Store) Credits(ctx context.Context, contributorID, orgID string) (*CreditsOut, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rows, err := s.db.QueryContext(ctx, `
		SELECT c.epoch_id, e.status, c.recipient_address, c.verified_rollouts,
		       c.spot_checked_rollouts, c.credit_wei, e.merkle_root
		FROM rlvr_epoch_credits c
		JOIN rlvr_epochs e ON e.epoch_id = c.epoch_id
		WHERE c.org_id = ? AND c.contributor_id = ?
		ORDER BY c.epoch_id ASC, c.recipient_address ASC`,
		orgID, contributorID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	total := big.NewInt(0)
	pending := big.NewInt(0)
	finalized := big.NewInt(0)
	var totalRollouts, totalSpot int64
	var primaryRecipient string
	breakdown := make([]EpochCreditBreakdown, 0)

	for rows.Next() {
		var (
			epID       int64
			status     string
			recipient  string
			rollouts   int64
			spotCount  int64
			creditStr  string
			merkleRoot string
		)
		if err := rows.Scan(&epID, &status, &recipient, &rollouts, &spotCount, &creditStr, &merkleRoot); err != nil {
			return nil, err
		}
		if primaryRecipient == "" {
			primaryRecipient = recipient
		}
		amt, ok := new(big.Int).SetString(creditStr, 10)
		if !ok {
			amt = big.NewInt(0)
		}
		total.Add(total, amt)
		if status == EpochStatusSealed {
			finalized.Add(finalized, amt)
		} else {
			pending.Add(pending, amt)
		}
		totalRollouts += rollouts
		totalSpot += spotCount
		breakdown = append(breakdown, EpochCreditBreakdown{
			EpochID:          uint64(epID),
			Status:           status,
			RecipientAddress: recipient,
			VerifiedRollouts: rollouts,
			CreditWei:        amt.String(),
			MerkleRoot:       merkleRoot,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return &CreditsOut{
		ContributorID:        contributorID,
		OrgID:                orgID,
		RecipientAddress:     primaryRecipient,
		TotalCreditWei:       total.String(),
		PendingCreditWei:     pending.String(),
		FinalizedCreditWei:   finalized.String(),
		VerifiedRolloutCount: totalRollouts,
		SpotCheckedCount:     totalSpot,
		Epochs:               breakdown,
		SignedAt:             s.now().UTC().Format(time.RFC3339),
		SignatureAlg:         SignatureAlgMLDSA65,
		SignatureDomain:      CreditAttestationDomain,
	}, nil
}

// SealActiveEpoch transactionally snapshots the current open epoch's credits,
// aggregates payouts by unique non-zero recipient_address, computes the
// deterministic PoAISettlementV1 Keccak-256 Merkle tree, guards the epoch
// transition with a CAS UPDATE, persists all inclusion proofs, and opens the
// next epoch in ONE SQL transaction.
func (s *Store) SealActiveEpoch(ctx context.Context) (*SealEpochOut, error) {
	if _, _, err := ParseEVMAddress(s.settlementContract); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPlaceholderContract, err)
	}
	if !s.allowPlaceholderContract && strings.EqualFold(s.settlementContract, DefaultSettlementContract) {
		return nil, ErrPlaceholderContract
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var epochIDInt int64
	var openedAt string
	err = tx.QueryRowContext(ctx, `
		SELECT epoch_id, opened_at FROM rlvr_epochs WHERE status = ? ORDER BY epoch_id DESC LIMIT 1`,
		EpochStatusOpen,
	).Scan(&epochIDInt, &openedAt)
	if err != nil {
		return nil, err
	}
	epochID := uint64(epochIDInt)

	rows, err := tx.QueryContext(ctx, `
		SELECT contributor_id, recipient_address, credit_wei
		FROM rlvr_epoch_credits
		WHERE epoch_id = ?
		ORDER BY recipient_address ASC, contributor_id ASC`, epochIDInt,
	)
	if err != nil {
		return nil, err
	}

	// Aggregate by unique normalized non-zero recipient_address so cross-contributor
	// shared wallets sum cleanly into one Merkle leaf and never cause DoS or duplicates.
	type aggEntry struct {
		contributorID string
		amount        *big.Int
	}
	byRecipient := make(map[string]*aggEntry)
	total := big.NewInt(0)
	for rows.Next() {
		var contrib, recipient, creditStr string
		if err := rows.Scan(&contrib, &recipient, &creditStr); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_, normAddr, err := ParseEVMAddress(recipient)
		if err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("corrupt recipient address in epoch %d: %w", epochID, err)
		}
		amt, ok := new(big.Int).SetString(creditStr, 10)
		if !ok || amt.Sign() <= 0 {
			continue
		}
		total.Add(total, amt)
		if existing, exists := byRecipient[normAddr]; exists {
			existing.amount.Add(existing.amount, amt)
		} else {
			byRecipient[normAddr] = &aggEntry{
				contributorID: contrib,
				amount:        new(big.Int).Set(amt),
			}
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	if len(byRecipient) == 0 {
		return nil, ErrEmptyEpoch
	}

	inputs := make([]MerkleLeafInput, 0, len(byRecipient))
	for addr, agg := range byRecipient {
		inputs = append(inputs, MerkleLeafInput{
			ContributorID:    agg.contributorID,
			RecipientAddress: addr,
			AmountWei:        agg.amount,
		})
	}

	tree, err := BuildMerkleTree(s.chainID, s.settlementContract, epochID, inputs)
	if err != nil {
		return nil, err
	}

	nowStr := s.now().UTC().Format(time.RFC3339)
	nextEpochID := epochID + 1
	nextSaltHex, err := randomHex(32)
	if err != nil {
		return nil, err
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE rlvr_epochs
		SET status = ?, merkle_root = ?, leaf_count = ?, total_credit_wei = ?, sealed_at = ?
		WHERE epoch_id = ? AND status = ?`,
		EpochStatusSealed, tree.RootHex, int64(len(tree.Leaves)), total.String(), nowStr,
		epochIDInt, EpochStatusOpen,
	)
	if err != nil {
		return nil, err
	}
	affected, _ := res.RowsAffected()
	if affected != 1 {
		return nil, errEpochNotSealed
	}

	for _, lf := range tree.Leaves {
		proofJSON, err := json.Marshal(lf.ProofHex)
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO rlvr_epoch_proofs (
				epoch_id, recipient_address, contributor_id, amount_wei,
				leaf_index, leaf_hex, proof_json
			) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			epochIDInt, lf.RecipientAddress, lf.ContributorID, lf.AmountWei,
			lf.LeafIndex, lf.LeafHex, string(proofJSON),
		); err != nil {
			return nil, err
		}
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO rlvr_epochs (epoch_id, status, epoch_salt_hex, chain_id, settlement_contract, opened_at)
		VALUES (?, ?, ?, ?, ?, ?)`,
		int64(nextEpochID), EpochStatusOpen, nextSaltHex, int64(s.chainID), s.settlementContract, nowStr,
	); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.metrics.epochsSealed.Add(ctx, 1)

	return &SealEpochOut{
		SealedEpoch: EpochSummary{
			EpochID:             epochID,
			Status:              EpochStatusSealed,
			ChainID:             s.chainID,
			ContractPlaceholder: s.settlementContract,
			MerkleRoot:          tree.RootHex,
			LeafCount:           int64(len(tree.Leaves)),
			TotalCreditWei:      total.String(),
			OpenedAt:            openedAt,
			SealedAt:            nowStr,
		},
		NextEpochID: nextEpochID,
	}, nil
}

// ListEpochs lists all PoAI accounting epochs (sealed and active).
func (s *Store) ListEpochs(ctx context.Context) (*EpochsOut, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rows, err := s.db.QueryContext(ctx, `
		SELECT epoch_id, status, chain_id, settlement_contract, merkle_root,
		       leaf_count, total_credit_wei, opened_at, sealed_at
		FROM rlvr_epochs ORDER BY epoch_id DESC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var activeID uint64
	out := make([]EpochSummary, 0)
	for rows.Next() {
		var (
			id, chainID, leafCount int64
			ep                     EpochSummary
		)
		if err := rows.Scan(&id, &ep.Status, &chainID, &ep.ContractPlaceholder, &ep.MerkleRoot, &leafCount, &ep.TotalCreditWei, &ep.OpenedAt, &ep.SealedAt); err != nil {
			return nil, err
		}
		ep.EpochID = uint64(id)
		ep.ChainID = uint64(chainID)
		ep.LeafCount = leafCount
		if ep.Status == EpochStatusOpen && activeID == 0 {
			activeID = ep.EpochID
		}
		out = append(out, ep)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return &EpochsOut{
		ActiveEpochID: activeID,
		Data:          out,
		Total:         len(out),
	}, nil
}

// EpochProof returns the exact Keccak-256 Merkle inclusion proof for a sealed
// epoch and recipient address (or authenticated org_id + contributor_id).
func (s *Store) EpochProof(ctx context.Context, epochID uint64, recipientAddr, contributorID, orgID string) (*EpochProofOut, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var (
		status     string
		chainID    int64
		contract   string
		merkleRoot string
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT status, chain_id, settlement_contract, merkle_root
		FROM rlvr_epochs WHERE epoch_id = ?`, int64(epochID),
	).Scan(&status, &chainID, &contract, &merkleRoot)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound
	}
	if err != nil {
		return nil, err
	}
	if status != EpochStatusSealed {
		return nil, errEpochNotSealed
	}

	var normRecipient string
	if strings.TrimSpace(recipientAddr) != "" {
		_, normRecipient, err = ParseEVMAddress(recipientAddr)
		if err != nil {
			return nil, fmt.Errorf("%w: recipient: %v", errBadInput, err)
		}
	} else if strings.TrimSpace(contributorID) != "" && strings.TrimSpace(orgID) != "" {
		err = s.db.QueryRowContext(ctx, `
			SELECT recipient_address FROM rlvr_epoch_credits
			WHERE epoch_id = ? AND org_id = ? AND contributor_id = ?
			ORDER BY recipient_address ASC LIMIT 1`,
			int64(epochID), strings.TrimSpace(orgID), strings.TrimSpace(contributorID),
		).Scan(&normRecipient)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errNotFound
		}
		if err != nil {
			return nil, err
		}
	} else {
		return nil, fmt.Errorf("%w: recipient query param or authenticated contributor required", errBadInput)
	}

	var (
		amountWei string
		leafIndex int
		leafHex   string
		proofJSON string
	)
	err = s.db.QueryRowContext(ctx, `
		SELECT amount_wei, leaf_index, leaf_hex, proof_json
		FROM rlvr_epoch_proofs WHERE epoch_id = ? AND recipient_address = ?`,
		int64(epochID), normRecipient,
	).Scan(&amountWei, &leafIndex, &leafHex, &proofJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound
	}
	if err != nil {
		return nil, err
	}

	var proof []string
	if err := json.Unmarshal([]byte(proofJSON), &proof); err != nil {
		return nil, err
	}
	if proof == nil {
		proof = []string{}
	}
	return &EpochProofOut{
		EpochID:             epochID,
		ChainID:             uint64(chainID),
		ContractPlaceholder: contract,
		RecipientAddress:    normRecipient,
		AmountWei:           amountWei,
		LeafIndex:           leafIndex,
		Leaf:                leafHex,
		Proof:               proof,
		Root:                merkleRoot,
	}, nil
}

// QuarantineStateCount returns the count of rows in verified_rollouts grouped
// by promotion_state (used by tests to assert 100% quarantine compliance).
func (s *Store) QuarantineStateCount(ctx context.Context) (map[string]int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, `SELECT promotion_state, COUNT(*) FROM verified_rollouts GROUP BY promotion_state`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]int64)
	for rows.Next() {
		var st string
		var cnt int64
		if err := rows.Scan(&st, &cnt); err != nil {
			return nil, err
		}
		out[st] = cnt
	}
	return out, rows.Err()
}
