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
	"math/big"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/namespace"

	// The sole Hanzo SQLite driver facade.
	_ "hanzo.ai/sqlite"
)

// Domain errors mapped by HTTP handlers to exact status codes.
var (
	errNotFound          = errors.New("rlvr: not found")
	errForbidden         = errors.New("rlvr: forbidden")
	errRateLimited       = errors.New("rlvr: node lease rate limit exceeded")
	errConcurrencyCap    = errors.New("rlvr: node concurrent lease limit reached")
	errNoAvailableTasks  = errors.New("rlvr: no available tasks for node in requested domain")
	errLeaseExpired      = errors.New("rlvr: lease expired")
	errLeaseConsumed     = errors.New("rlvr: lease already consumed")
	errDuplicateSubmit   = errors.New("rlvr: duplicate verified submission for task and node in epoch")
	errModelSHAMismatch  = errors.New("rlvr: model_sha does not match lease pinned_model_sha")
	errInvalidSignature  = errors.New("rlvr: ML-DSA-65 signature verification failed")
	errVerificationFail  = errors.New("rlvr: deterministic answer verification failed")
	errEpochNotSealed    = errors.New("rlvr: epoch is still open and not sealed")
	errBadInput          = errors.New("rlvr: invalid input")
)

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
CREATE INDEX IF NOT EXISTS ix_rlvr_leases_node_status ON rlvr_leases(node_id, status, expires_at);
CREATE INDEX IF NOT EXISTS ix_rlvr_leases_contributor ON rlvr_leases(contributor_id, epoch_id);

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
  UNIQUE(epoch_id, task_id, node_id)
);
CREATE INDEX IF NOT EXISTS ix_verified_rollouts_contrib ON verified_rollouts(contributor_id, epoch_id);
CREATE INDEX IF NOT EXISTS ix_verified_rollouts_epoch ON verified_rollouts(epoch_id, promotion_state);

CREATE TABLE IF NOT EXISTS rlvr_epoch_credits (
  epoch_id              INTEGER NOT NULL,
  contributor_id        TEXT NOT NULL,
  org_id                TEXT NOT NULL,
  recipient_address     TEXT NOT NULL,
  verified_rollouts     INTEGER NOT NULL DEFAULT 0,
  spot_checked_rollouts INTEGER NOT NULL DEFAULT 0,
  credit_wei            TEXT NOT NULL DEFAULT '0',
  PRIMARY KEY (epoch_id, recipient_address)
);
CREATE INDEX IF NOT EXISTS ix_rlvr_epoch_credits_contrib ON rlvr_epoch_credits(contributor_id, epoch_id);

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

// Store owns the isolated RLVR SQLite/SQL persistence, per-node lease rate
// limiter, deterministic task bank, and atomic PoAI credit/epoch ledger.
type Store struct {
	mu                 sync.Mutex
	db                 *sql.DB
	ownsDB             bool
	now                func() time.Time
	leaseTTL           time.Duration
	maxConcurrent      int
	maxPerWindow       int
	rateWindow         time.Duration
	spotCheckRateBPS   uint16
	chainID            uint64
	settlementContract string
	checkpoints        []PinnedCheckpoint
	tasks              []TaskSpec
	tasksByID          map[string]TaskSpec
	leaseCursor        int
	nodeRateLog        map[string][]time.Time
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
		maxConc = DefaultMaxConcurrentLeasesPerNode
	}
	maxPerWin := opt.MaxLeasesPerWindow
	if maxPerWin <= 0 {
		maxPerWin = DefaultMaxLeasesPerWindow
	}
	rateWin := opt.RateWindow
	if rateWin <= 0 {
		rateWin = DefaultRateWindow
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
		db:                 db,
		ownsDB:             ownsDB,
		now:                nowFn,
		leaseTTL:           leaseTTL,
		maxConcurrent:      maxConc,
		maxPerWindow:       maxPerWin,
		rateWindow:         rateWin,
		spotCheckRateBPS:   spotRate,
		chainID:            chainID,
		settlementContract: contract,
		checkpoints:        append([]PinnedCheckpoint(nil), checkpoints...),
		tasks:              append([]TaskSpec(nil), tasks...),
		tasksByID:          tasksByID,
		nodeRateLog:        make(map[string][]time.Time),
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
	return VerifierPolicy{
		SignatureAlg:             SignatureAlgMLDSA65,
		SignatureDomain:          RolloutSigningDomain,
		PromotionState:           PromotionStateQuarantined,
		AutoMergeEnabled:         false,
		PullOnly:                 true,
		SpotCheckRateBPS:         s.spotCheckRateBPS,
		MaxConcurrentPerNode:     s.maxConcurrent,
		MaxLeasesPerWindow:       s.maxPerWindow,
		LeaseTTLSeconds:          int64(s.leaseTTL.Seconds()),
		MaxStake:                 MaxStake,
		StakeMultiplierFormula:   "1.0 + 0.25 * ln(1 + min(stake, MAX_STAKE))",
		MerkleChainID:            s.chainID,
		SettlementContract:       s.settlementContract,
		MerkleLeafEncodingSchema: "keccak256(keccak256(abi.encode(chainId, settlementContract, epochId, recipientAddress, amountWei)))",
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
		SELECT COUNT(DISTINCT contributor_id) FROM (
			SELECT contributor_id FROM verified_rollouts
			UNION
			SELECT contributor_id FROM rlvr_leases WHERE status = ? AND expires_at > ?
		)`, LeaseStatusActive, nowUnix).Scan(&activeContributors)

	return &StatusOut{
		OK:                 true,
		Status:             "ok",
		Subsystem:          "rlvr",
		ActiveEpochID:      epochID,
		PinnedCheckpoints:  append([]PinnedCheckpoint(nil), s.checkpoints...),
		VerifierPolicy:     s.verifierPolicy(),
		ActiveContributors: activeContributors,
		VerifiedRollouts:   verifiedRollouts,
		ActiveLeases:       activeLeases,
		SealedEpochs:       sealedEpochs,
		TaskPoolSize:       len(s.tasks),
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

func (s *Store) checkAndRecordRateLimitLocked(nodeID string, now time.Time) bool {
	cutoff := now.Add(-s.rateWindow)
	hist := s.nodeRateLog[nodeID]
	kept := hist[:0]
	for _, ts := range hist {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= s.maxPerWindow {
		s.nodeRateLog[nodeID] = kept
		return false
	}
	kept = append(kept, now)
	s.nodeRateLog[nodeID] = kept
	return true
}

// LeaseTask issues a bounded, pull-only RLVR task lease for an authenticated
// contributor node while enforcing per-node concurrency caps and rate limits.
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

	if !s.checkAndRecordRateLimitLocked(nodeID, now) {
		return nil, errRateLimited
	}

	var activeCount int
	if err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM rlvr_leases WHERE node_id = ? AND status = ? AND expires_at > ?`,
		nodeID, LeaseStatusActive, nowUnix,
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

	// Avoid assigning tasks this node already verified or currently holds active in this epoch.
	busyTasks := map[string]bool{}
	rows, err := s.db.QueryContext(ctx, `
		SELECT task_id FROM verified_rollouts WHERE epoch_id = ? AND node_id = ?
		UNION
		SELECT task_id FROM rlvr_leases WHERE epoch_id = ? AND node_id = ? AND status = ? AND expires_at > ?`,
		int64(epochID), nodeID, int64(epochID), nodeID, LeaseStatusActive, nowUnix,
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
// signature, replay protection, and deterministic answer correctness, then
// quarantines the verified rollout and accrues PoAI credit.
func (s *Store) SubmitRollout(ctx context.Context, contributorID, orgID string, in SubmitRolloutIn) (*SubmitRolloutOut, error) {
	leaseID := strings.TrimSpace(in.LeaseID)
	if leaseID == "" {
		return nil, fmt.Errorf("%w: lease_id is required", errBadInput)
	}
	nodeID, err := validateNodeID(in.NodeID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.SignatureAlg) != SignatureAlgMLDSA65 {
		return nil, fmt.Errorf("%w: signature_alg must be %q", errBadInput, SignatureAlgMLDSA65)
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
	stakeMicro, err := StakeToMicro(in.StakeAmount)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errBadInput, err)
	}

	var reqWalletNorm string
	if strings.TrimSpace(in.WalletAddress) != "" {
		_, reqWalletNorm, err = ParseEVMAddress(in.WalletAddress)
		if err != nil {
			return nil, fmt.Errorf("%w: wallet_address: %v", errBadInput, err)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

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
	)
	err = s.db.QueryRowContext(ctx, `
		SELECT task_id, domain, contributor_id, org_id, node_id, wallet_address,
		       pinned_model_sha, epoch_id, expires_at, status
		FROM rlvr_leases WHERE lease_id = ?`, leaseID,
	).Scan(
		&taskID, &domain, &leaseContrib, &leaseOrg, &leaseNodeID, &leaseWallet,
		&pinnedModelSHA, &epochIDInt, &expiresAtUnix, &leaseStatus,
	)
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

	now := s.now().UTC()
	if now.Unix() > expiresAtUnix {
		return nil, errLeaseExpired
	}

	gotSHA := strings.ToLower(strings.TrimSpace(in.ModelSHA))
	wantSHA := strings.ToLower(strings.TrimSpace(pinnedModelSHA))
	if len(gotSHA) != len(wantSHA) || subtle.ConstantTimeCompare([]byte(gotSHA), []byte(wantSHA)) != 1 {
		return nil, errModelSHAMismatch
	}

	// Verify real FIPS 204 ML-DSA-65 signature BEFORE consuming the lease so an
	// unauthenticated or corrupted signature cannot grief a valid lease holder.
	signingPayload := RolloutSigningPayload{
		LeaseID:         leaseID,
		TaskID:          taskID,
		NodeID:          nodeID,
		ModelSHA:        gotSHA,
		ReasoningTrace:  in.ReasoningTrace,
		FinalAnswer:     in.FinalAnswer,
		VerifierWitness: in.VerifierWitness,
		StakeMicro:      stakeMicro,
	}
	pubRaw, pubSHA, receiptDigest, sigErr := VerifyRolloutSignature(in.PublicKeyB64, in.SignatureB64, signingPayload)
	if sigErr != nil {
		return nil, fmt.Errorf("%w: %v", errInvalidSignature, sigErr)
	}

	task, ok := s.tasksByID[taskID]
	if !ok {
		return nil, fmt.Errorf("%w: unknown task %q", errNotFound, taskID)
	}

	// Resolve recipient address: lease-bound wallet wins, else submit wallet,
	// else deterministic 20-byte EVM address derived from ML-DSA-65 public key.
	recipientAddr := leaseWallet
	if recipientAddr == "" {
		recipientAddr = reqWalletNorm
	}
	if recipientAddr == "" {
		recipientAddr = DeriveRecipientAddress(pubRaw)
	}

	// Ensure the epoch referenced by the lease is still open; if it was sealed
	// while the lease was in flight, credit accrues into the current active epoch.
	targetEpochID := uint64(epochIDInt)
	var epochStatus, epochSaltHex string
	err = s.db.QueryRowContext(ctx, `SELECT status, epoch_salt_hex FROM rlvr_epochs WHERE epoch_id = ?`, epochIDInt).Scan(&epochStatus, &epochSaltHex)
	if err != nil {
		return nil, err
	}
	var epochSalt []byte
	if epochStatus != EpochStatusOpen {
		targetEpochID, epochSalt, err = s.activeEpochLocked(ctx)
		if err != nil {
			return nil, err
		}
	} else {
		epochSalt, err = hex.DecodeString(epochSaltHex)
		if err != nil {
			return nil, err
		}
	}

	// Check idempotency / duplicate task-node submission in target epoch.
	var dupCount int
	if err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM verified_rollouts WHERE epoch_id = ? AND task_id = ? AND node_id = ?`,
		int64(targetEpochID), taskID, nodeID,
	).Scan(&dupCount); err != nil {
		return nil, err
	}
	if dupCount > 0 {
		return nil, errDuplicateSubmit
	}

	// Deterministic server-side answer verification.
	verRes := VerifyRollout(task, in.ReasoningTrace, in.FinalAnswer, in.VerifierWitness)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if !verRes.Passed {
		// Mark lease rejected so a single lease cannot be brute-forced. Zero credit awarded.
		if _, err := tx.ExecContext(ctx, `
			UPDATE rlvr_leases SET status = ?, consumed_at = ? WHERE lease_id = ? AND status = ?`,
			LeaseStatusRejected, now.Unix(), leaseID, LeaseStatusActive,
		); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %s", errVerificationFail, verRes.Reason)
	}

	// Mark lease verified atomically.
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

	// Deterministic anti-cheat spot-check scheduling.
	spotRequired, spotSeed := ShouldSpotCheck(epochSalt, leaseID, taskID, nodeID, receiptDigest, s.spotCheckRateBPS)

	// Concave, strictly capped Stake-for-SI PoAI credit calculation.
	baseMicro := task.BaseRewardMicroAI
	if baseMicro == 0 {
		baseMicro = DefaultBaseRewardMicroAI
	}
	rewardWei, mult := ComputeRewardWei(BaseRewardWei(baseMicro), in.StakeAmount)
	effStake := EffectiveStake(in.StakeAmount)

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
		nodeID, recipientAddr, pubSHA, SignatureAlgMLDSA65, strings.TrimSpace(in.SignatureB64),
		gotSHA, in.ReasoningTrace, in.FinalAnswer, in.VerifierWitness, verRes.WitnessSHA256,
		receiptDigest, effStake, mult, rewardWei.String(),
		spotInt, spotSeed, PromotionStateQuarantined, verifiedAtStr,
	); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return nil, errDuplicateSubmit
		}
		return nil, err
	}

	// Upsert PoAI credit ledger row for (targetEpochID, recipientAddr).
	var existingContrib, existingCreditStr string
	var existingRollouts, existingSpot int64
	err = tx.QueryRowContext(ctx, `
		SELECT contributor_id, credit_wei, verified_rollouts, spot_checked_rollouts
		FROM rlvr_epoch_credits WHERE epoch_id = ? AND recipient_address = ?`,
		int64(targetEpochID), recipientAddr,
	).Scan(&existingContrib, &existingCreditStr, &existingRollouts, &existingSpot)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO rlvr_epoch_credits (
				epoch_id, contributor_id, org_id, recipient_address,
				verified_rollouts, spot_checked_rollouts, credit_wei
			) VALUES (?, ?, ?, ?, 1, ?, ?)`,
			int64(targetEpochID), contributorID, orgID, recipientAddr,
			int64(spotInt), rewardWei.String(),
		); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	default:
		if existingContrib != contributorID {
			return nil, fmt.Errorf("%w: recipient_address %s is already bound to another contributor in epoch %d", errForbidden, recipientAddr, targetEpochID)
		}
		prev, ok := new(big.Int).SetString(existingCreditStr, 10)
		if !ok {
			prev = big.NewInt(0)
		}
		next := new(big.Int).Add(prev, rewardWei)
		if _, err := tx.ExecContext(ctx, `
			UPDATE rlvr_epoch_credits
			SET verified_rollouts = ?, spot_checked_rollouts = ?, credit_wei = ?
			WHERE epoch_id = ? AND recipient_address = ?`,
			existingRollouts+1, existingSpot+int64(spotInt), next.String(),
			int64(targetEpochID), recipientAddr,
		); err != nil {
			return nil, err
		}
	}

	// Keep epoch total_credit_wei current.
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
		WHERE c.contributor_id = ? AND c.org_id = ?
		ORDER BY c.epoch_id ASC`,
		contributorID, orgID,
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

// SealActiveEpoch seals the current open epoch, computes its deterministic
// Solidity-compatible Keccak-256 Merkle tree, persists all inclusion proofs,
// and opens the next epoch.
func (s *Store) SealActiveEpoch(ctx context.Context) (*SealEpochOut, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	epochID, _, err := s.activeEpochLocked(ctx)
	if err != nil {
		return nil, err
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT contributor_id, recipient_address, credit_wei
		FROM rlvr_epoch_credits
		WHERE epoch_id = ?`, int64(epochID),
	)
	if err != nil {
		return nil, err
	}
	var inputs []MerkleLeafInput
	total := big.NewInt(0)
	for rows.Next() {
		var contrib, recipient, creditStr string
		if err := rows.Scan(&contrib, &recipient, &creditStr); err != nil {
			_ = rows.Close()
			return nil, err
		}
		amt, ok := new(big.Int).SetString(creditStr, 10)
		if !ok || amt.Sign() <= 0 {
			continue
		}
		total.Add(total, amt)
		inputs = append(inputs, MerkleLeafInput{
			ContributorID:    contrib,
			RecipientAddress: recipient,
			AmountWei:        amt,
		})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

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

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		UPDATE rlvr_epochs
		SET status = ?, merkle_root = ?, leaf_count = ?, total_credit_wei = ?, sealed_at = ?
		WHERE epoch_id = ? AND status = ?`,
		EpochStatusSealed, tree.RootHex, int64(len(tree.Leaves)), total.String(), nowStr,
		int64(epochID), EpochStatusOpen,
	); err != nil {
		return nil, err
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
			int64(epochID), lf.RecipientAddress, lf.ContributorID, lf.AmountWei,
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

	var openedAt string
	if err := tx.QueryRowContext(ctx, `SELECT opened_at FROM rlvr_epochs WHERE epoch_id = ?`, int64(epochID)).Scan(&openedAt); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}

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
// epoch and recipient address (or authenticated contributor).
func (s *Store) EpochProof(ctx context.Context, epochID uint64, recipientAddr, contributorID string) (*EpochProofOut, error) {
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

	var (
		normRecipient string
		amountWei     string
		leafIndex     int
		leafHex       string
		proofJSON     string
	)
	if strings.TrimSpace(recipientAddr) != "" {
		_, normRecipient, err = ParseEVMAddress(recipientAddr)
		if err != nil {
			return nil, fmt.Errorf("%w: recipient: %v", errBadInput, err)
		}
		err = s.db.QueryRowContext(ctx, `
			SELECT recipient_address, amount_wei, leaf_index, leaf_hex, proof_json
			FROM rlvr_epoch_proofs WHERE epoch_id = ? AND recipient_address = ?`,
			int64(epochID), normRecipient,
		).Scan(&normRecipient, &amountWei, &leafIndex, &leafHex, &proofJSON)
	} else if strings.TrimSpace(contributorID) != "" {
		err = s.db.QueryRowContext(ctx, `
			SELECT recipient_address, amount_wei, leaf_index, leaf_hex, proof_json
			FROM rlvr_epoch_proofs WHERE epoch_id = ? AND contributor_id = ? ORDER BY leaf_index ASC LIMIT 1`,
			int64(epochID), strings.TrimSpace(contributorID),
		).Scan(&normRecipient, &amountWei, &leafIndex, &leafHex, &proofJSON)
	} else {
		return nil, fmt.Errorf("%w: recipient query param or authenticated contributor required", errBadInput)
	}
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
