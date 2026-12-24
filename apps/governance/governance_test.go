// SPDX-License-Identifier: Apache-2.0 OR MIT

package governance

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"lux.network/crypto/secp256k1"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

type testParty struct {
	name  string
	key   *KeyPair
	power uint64
}

func setupMultiPartyDAO(t *testing.T) (*DAO, []testParty, *KeyPair) {
	t.Helper()
	specs := []struct {
		name  string
		power uint64
	}{
		{"alice", 300},
		{"bob", 250},
		{"carol", 200},
		{"dave", 150},
		{"erin", 100},
	}
	parties := make([]testParty, 0, len(specs))
	voters := make(map[string]uint64, len(specs))
	for _, s := range specs {
		kp, err := KeyPairFromSeed([]byte("test-party-" + s.name))
		if err != nil {
			t.Fatalf("derive key %s: %v", s.name, err)
		}
		parties = append(parties, testParty{name: s.name, key: kp, power: s.power})
		voters[kp.Address()] = s.power
	}
	guardian, err := KeyPairFromSeed([]byte("test-guardian-1"))
	if err != nil {
		t.Fatalf("derive guardian: %v", err)
	}
	gen := DefaultGenesis(DefaultDomain(), DefaultConfig(), voters, []string{guardian.Address()}, time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC))
	dao, err := NewDAO(gen)
	if err != nil {
		t.Fatalf("NewDAO: %v", err)
	}
	return dao, parties, guardian
}

// TestAcceptance_MultiPartyTimelockedParameterChange verifies the core HIP-1352
// acceptance criterion: a 5-party test DAO changes a noncritical parameter
// through a timelocked vote without any Hanzo-admin override, and the full
// governance log replays deterministically to the exact same StateRoot.
func TestAcceptance_MultiPartyTimelockedParameterChange(t *testing.T) {
	dao, parties, _ := setupMultiPartyDAO(t)
	dom := dao.Domain()

	// Verify permanent Hanzo-admin override is explicitly forbidden.
	if err := dao.AttemptAdminOverride("hanzo-admin", "protocol.fee_bps", 125); !errors.Is(err, ErrAdminOverrideForbidden) {
		t.Fatalf("expected ErrAdminOverrideForbidden, got %v", err)
	}

	// Step 1: Alice proposes changing noncritical protocol.fee_bps from 50 -> 35.
	req, err := SignProposal(dom, parties[0].key, ProposalRequest{
		Title:       "Reduce protocol settlement fee to 35 bps",
		Description: "Lower noncritical fee_bps to improve provider competitiveness",
		Actions: []ProposalAction{{
			Kind:       ActionSetParameter,
			ParamKey:   "protocol.fee_bps",
			ParamValue: 35,
		}},
		Salt: "hip1352-acceptance-1",
	})
	if err != nil {
		t.Fatalf("SignProposal: %v", err)
	}
	prop, err := dao.Propose(req)
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}
	if prop.Critical {
		t.Fatalf("expected noncritical proposal")
	}

	// Cannot vote while Pending (before VotingDelayEpochs).
	earlyBallot, _ := SignBallot(dom, parties[0].key, SignedBallot{
		ProposalID:    prop.ID,
		Support:       VoteFor,
		SnapshotEpoch: prop.SnapshotEpoch,
		Nonce:         1,
	})
	if _, err := dao.CastVote(earlyBallot); !errors.Is(err, ErrVotingClosed) {
		t.Fatalf("expected ErrVotingClosed while Pending, got %v", err)
	}

	// Advance into voting window.
	dao.AdvanceClock(1, 1*time.Second)

	// Multi-party voting: Alice (300 For), Bob (250 For), Carol (200 Against), Dave (150 Abstain).
	// Total supply = 1000. Quorum = 40% = 400. For+Abstain = 700 >= 400. For (550) > Against (200).
	votes := []struct {
		idx     int
		support VoteSupport
		reason  string
	}{
		{0, VoteFor, "supports lower fee"},
		{1, VoteFor, "agrees"},
		{2, VoteAgainst, "prefers 50 bps"},
		{3, VoteAbstain, "neutral"},
	}
	for _, v := range votes {
		b, err := SignBallot(dom, parties[v.idx].key, SignedBallot{
			ProposalID:    prop.ID,
			Support:       v.support,
			SnapshotEpoch: prop.SnapshotEpoch,
			Nonce:         1,
			Reason:        v.reason,
		})
		if err != nil {
			t.Fatalf("SignBallot(%d): %v", v.idx, err)
		}
		if _, err := dao.CastVote(b); err != nil {
			t.Fatalf("CastVote(%d): %v", v.idx, err)
		}
	}

	// Advance past EndEpoch.
	dao.AdvanceClock(5, 5*time.Second)
	st, err := dao.ProposalState(prop.ID)
	if err != nil || st != StateSucceeded {
		t.Fatalf("expected StateSucceeded, got %s (err=%v)", st, err)
	}

	// Cannot execute directly without queuing in Timelock.
	if _, err := dao.Execute(prop.ID); !errors.Is(err, ErrTimelockNotReady) {
		t.Fatalf("expected ErrTimelockNotReady before queue, got %v", err)
	}

	// Queue in Timelock.
	queued, err := dao.Queue(prop.ID)
	if err != nil {
		t.Fatalf("Queue: %v", err)
	}
	if queued.OperationID == "" || queued.ETA == nil {
		t.Fatalf("expected non-empty OperationID and ETA")
	}

	// Premature execution before TimelockDelay (5s) must fail.
	dao.AdvanceClock(0, 4*time.Second)
	if _, err := dao.Execute(prop.ID); !errors.Is(err, ErrTimelockNotReady) {
		t.Fatalf("expected ErrTimelockNotReady at 4s < 5s, got %v", err)
	}

	// Advance past TimelockDelay and execute.
	dao.AdvanceClock(0, 2*time.Second)
	executed, err := dao.Execute(prop.ID)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if executed.State != StateExecuted {
		t.Fatalf("expected StateExecuted, got %s", executed.State)
	}

	// Double execution must fail.
	if _, err := dao.Execute(prop.ID); !errors.Is(err, ErrAlreadyExecuted) {
		t.Fatalf("expected ErrAlreadyExecuted, got %v", err)
	}

	snap := dao.Snapshot()
	if snap.Parameters["protocol.fee_bps"].Value != 35 {
		t.Fatalf("expected protocol.fee_bps=35, got %d", snap.Parameters["protocol.fee_bps"].Value)
	}

	// Replay entire governance record log from genesis in a clean DAO.
	replayed, err := VerifyAndReplay(dao.Genesis(), dao.Records())
	if err != nil {
		t.Fatalf("VerifyAndReplay: %v", err)
	}
	if replayed.Snapshot().StateRoot != snap.StateRoot {
		t.Fatalf("replayed stateRoot mismatch: got %s want %s", replayed.Snapshot().StateRoot, snap.StateRoot)
	}
	if replayed.Snapshot().Parameters["protocol.fee_bps"].Value != 35 {
		t.Fatalf("replayed parameter mismatch")
	}
}

// TestRejectInvalidProposals verifies all invalid proposal classes are rejected.
func TestRejectInvalidProposals(t *testing.T) {
	dao, parties, _ := setupMultiPartyDAO(t)
	dom := dao.Domain()

	// 1. Empty actions.
	req, _ := SignProposal(dom, parties[0].key, ProposalRequest{Title: "Empty", Salt: "s1"})
	if _, err := dao.Propose(req); !errors.Is(err, ErrInvalidProposal) {
		t.Fatalf("expected ErrInvalidProposal for empty actions, got %v", err)
	}

	// 2. Out-of-bounds parameter value.
	req, _ = SignProposal(dom, parties[0].key, ProposalRequest{
		Title:   "Excessive fee",
		Actions: []ProposalAction{{Kind: ActionSetParameter, ParamKey: "protocol.fee_bps", ParamValue: 9999}},
		Salt:    "s2",
	})
	if _, err := dao.Propose(req); !errors.Is(err, ErrInvalidProposal) {
		t.Fatalf("expected ErrInvalidProposal for out-of-bounds param, got %v", err)
	}

	// 3. Unknown parameter key.
	req, _ = SignProposal(dom, parties[0].key, ProposalRequest{
		Title:   "Unknown param",
		Actions: []ProposalAction{{Kind: ActionSetParameter, ParamKey: "nonexistent.key", ParamValue: 1}},
		Salt:    "s3",
	})
	if _, err := dao.Propose(req); !errors.Is(err, ErrInvalidProposal) {
		t.Fatalf("expected ErrInvalidProposal for unknown param, got %v", err)
	}

	// 4. Permanent admin override action.
	req, _ = SignProposal(dom, parties[0].key, ProposalRequest{
		Title:   "Backdoor admin override",
		Actions: []ProposalAction{{Kind: ActionAdminOverride, ParamKey: "protocol.fee_bps", ParamValue: 0}},
		Salt:    "s4",
	})
	if _, err := dao.Propose(req); !errors.Is(err, ErrAdminOverrideForbidden) {
		t.Fatalf("expected ErrAdminOverrideForbidden, got %v", err)
	}

	// 5. Proposer below threshold (outsider with 0 power).
	outsider, _ := KeyPairFromSeed([]byte("outsider-zero"))
	req, _ = SignProposal(dom, outsider, ProposalRequest{
		Title:   "Spam proposal",
		Actions: []ProposalAction{{Kind: ActionSetParameter, ParamKey: "protocol.fee_bps", ParamValue: 40}},
		Salt:    "s5",
	})
	if _, err := dao.Propose(req); !errors.Is(err, ErrInsufficientThreshold) {
		t.Fatalf("expected ErrInsufficientThreshold, got %v", err)
	}

	// 6. Treasury disbursement exceeding per-proposal cap.
	req, _ = SignProposal(dom, parties[0].key, ProposalRequest{
		Title:   "Drain treasury",
		Actions: []ProposalAction{{Kind: ActionTreasuryDisburse, Recipient: parties[1].key.Address(), Amount: 900_000, Memo: "drain"}},
		Salt:    "s6",
	})
	if _, err := dao.Propose(req); !errors.Is(err, ErrTreasuryExceeded) {
		t.Fatalf("expected ErrTreasuryExceeded, got %v", err)
	}

	// 7. Forged proposer signature (signed by Bob, claiming Alice).
	forged, _ := SignProposal(dom, parties[1].key, ProposalRequest{
		Title:   "Forged",
		Actions: []ProposalAction{{Kind: ActionSetParameter, ParamKey: "protocol.fee_bps", ParamValue: 45}},
		Salt:    "s7",
	})
	forged.Proposer = parties[0].key.Address()
	if _, err := dao.Propose(forged); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for forged proposer, got %v", err)
	}
}

// TestRejectQuorumAndVotingAttacks verifies flash-loan immunity, double-vote
// rejection, Sybil zero-power rejection, quorum-shortfall defeat, Abstain-only
// defeat, and EIP-2 high-S signature rejection.
func TestRejectQuorumAndVotingAttacks(t *testing.T) {
	dao, parties, _ := setupMultiPartyDAO(t)
	dom := dao.Domain()

	// Create proposal at epoch 1 (snapshotEpoch=1).
	req, _ := SignProposal(dom, parties[0].key, ProposalRequest{
		Title:   "Adjust scheduler max latency",
		Actions: []ProposalAction{{Kind: ActionSetParameter, ParamKey: "scheduler.max_latency_ms", ParamValue: 1800}},
		Salt:    "quorum-attack-1",
	})
	prop, err := dao.Propose(req)
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}

	// Advance to epoch 2 (voting active).
	dao.AdvanceClock(1, 1*time.Second)

	// Flash-loan attack: outsider acquires 5,000 tokens at epoch 2 (after snapshotEpoch=1).
	attacker, _ := KeyPairFromSeed([]byte("flash-loan-attacker"))
	if err := dao.SetVoterBalance(attacker.Address(), 5000); err != nil {
		t.Fatalf("SetVoterBalance: %v", err)
	}
	flashBallot, _ := SignBallot(dom, attacker, SignedBallot{
		ProposalID:    prop.ID,
		Support:       VoteFor,
		SnapshotEpoch: prop.SnapshotEpoch,
		Nonce:         1,
	})
	if _, err := dao.CastVote(flashBallot); !errors.Is(err, ErrZeroVotingPower) {
		t.Fatalf("expected ErrZeroVotingPower for post-snapshot flash loan, got %v", err)
	}

	// Erin (100) acquires +2000 post-snapshot: her ballot must still count ONLY her snapshot weight (100).
	if err := dao.SetVoterBalance(parties[4].key.Address(), 2100); err != nil {
		t.Fatalf("SetVoterBalance erin: %v", err)
	}
	erinBallot, _ := SignBallot(dom, parties[4].key, SignedBallot{
		ProposalID:    prop.ID,
		Support:       VoteFor,
		SnapshotEpoch: prop.SnapshotEpoch,
		Nonce:         1,
	})
	rec, err := dao.CastVote(erinBallot)
	if err != nil {
		t.Fatalf("CastVote erin: %v", err)
	}
	if rec.Weight != 100 {
		t.Fatalf("flash-loan leak! expected snapshot weight 100, got %d", rec.Weight)
	}

	// Double-vote rejection.
	erinDup, _ := SignBallot(dom, parties[4].key, SignedBallot{
		ProposalID:    prop.ID,
		Support:       VoteFor,
		SnapshotEpoch: prop.SnapshotEpoch,
		Nonce:         2,
	})
	if _, err := dao.CastVote(erinDup); !errors.Is(err, ErrAlreadyVoted) {
		t.Fatalf("expected ErrAlreadyVoted, got %v", err)
	}

	// EIP-2 high-S malleable signature rejection.
	bobBallot, _ := SignBallot(dom, parties[1].key, SignedBallot{
		ProposalID:    prop.ID,
		Support:       VoteFor,
		SnapshotEpoch: prop.SnapshotEpoch,
		Nonce:         1,
	})
	malleated := bobBallot
	sigBytes, _ := hex.DecodeString(strings.TrimPrefix(bobBallot.Signature, "0x"))
	sVal := new(big.Int).SetBytes(sigBytes[32:64])
	highS := new(big.Int).Sub(secp256k1.S256().Params().N, sVal)
	copy(sigBytes[32:64], secp256k1.PaddedBigBytes(highS, 32))
	sigBytes[64] ^= 1
	malleated.Signature = "0x" + hex.EncodeToString(sigBytes)
	if _, err := dao.CastVote(malleated); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for high-S malleable ballot, got %v", err)
	}

	// End voting with only Erin's 100 votes (< 400 quorum). Must be Defeated & rejected from Queue.
	dao.AdvanceClock(5, 5*time.Second)
	st, _ := dao.ProposalState(prop.ID)
	if st != StateDefeated {
		t.Fatalf("expected StateDefeated on quorum shortfall, got %s", st)
	}
	if _, err := dao.Queue(prop.ID); !errors.Is(err, ErrQuorumNotReached) {
		t.Fatalf("expected ErrQuorumNotReached, got %v", err)
	}
}

// TestRejectEmergencyActionAbuse verifies bounded emergency safeguards:
// allowed operational pause works and auto-expires, while governance/timelock/treasury
// pause attempts, over-duration pauses, rolling-pause cooldown bypasses, and
// unauthorized callers are all rejected.
func TestRejectEmergencyActionAbuse(t *testing.T) {
	dao, parties, guardian := setupMultiPartyDAO(t)
	dom := dao.Domain()

	// 1. Unauthorized caller attempting emergency pause.
	unauth, _ := SignEmergencyPause(dom, parties[0].key, EmergencyPauseRequest{
		Target:   "inference_routing",
		Duration: 1 * time.Hour,
		Reason:   "unauthorized attempt",
		Nonce:    1,
	})
	if _, err := dao.EmergencyPause(unauth); !errors.Is(err, ErrUnauthorizedGuardian) {
		t.Fatalf("expected ErrUnauthorizedGuardian, got %v", err)
	}

	// 2. Guardian attempting to pause governance, timelock, treasury, or fork.
	for i, forbidden := range []string{"governance", "timelock", "treasury", "fork", "all"} {
		bad, _ := SignEmergencyPause(dom, guardian, EmergencyPauseRequest{
			Target:   forbidden,
			Duration: 1 * time.Hour,
			Reason:   "abuse attempt",
			Nonce:    uint64(i + 1),
		})
		if _, err := dao.EmergencyPause(bad); !errors.Is(err, ErrEmergencyAbuse) {
			t.Fatalf("expected ErrEmergencyAbuse for target %q, got %v", forbidden, err)
		}
	}

	// 3. Guardian attempting permanent / over-limit pause (48h > 6h max).
	tooLong, _ := SignEmergencyPause(dom, guardian, EmergencyPauseRequest{
		Target:   "inference_routing",
		Duration: 48 * time.Hour,
		Reason:   "permanent pause attempt",
		Nonce:    10,
	})
	if _, err := dao.EmergencyPause(tooLong); !errors.Is(err, ErrEmergencyAbuse) {
		t.Fatalf("expected ErrEmergencyAbuse for over-duration pause, got %v", err)
	}

	// 4. Legitimate bounded pause (2h) succeeds and auto-expires.
	valid, _ := SignEmergencyPause(dom, guardian, EmergencyPauseRequest{
		Target:   "inference_routing",
		Duration: 2 * time.Hour,
		Reason:   "mitigate malformed router exploit",
		Nonce:    11,
	})
	if _, err := dao.EmergencyPause(valid); err != nil {
		t.Fatalf("valid EmergencyPause failed: %v", err)
	}
	if !dao.IsTargetPaused("inference_routing") {
		t.Fatalf("expected inference_routing to be paused")
	}

	// 5. Rolling pause attempt immediately after expiry (inside 12h cooldown) MUST fail.
	dao.AdvanceClock(0, 3*time.Hour) // pause expired, still inside 12h cooldown
	if dao.IsTargetPaused("inference_routing") {
		t.Fatalf("expected pause to auto-expire after 2h")
	}
	rolling, _ := SignEmergencyPause(dom, guardian, EmergencyPauseRequest{
		Target:   "inference_routing",
		Duration: 2 * time.Hour,
		Reason:   "rolling permanent pause abuse",
		Nonce:    12,
	})
	if _, err := dao.EmergencyPause(rolling); !errors.Is(err, ErrEmergencyAbuse) {
		t.Fatalf("expected ErrEmergencyAbuse during cooldown, got %v", err)
	}
}

// TestCriticalTreasuryVerifierModelAndTimelockExpiry verifies supermajority
// governance for treasury, verifier standards, model registry, and timelock expiry.
func TestCriticalTreasuryVerifierModelAndTimelockExpiry(t *testing.T) {
	dao, parties, _ := setupMultiPartyDAO(t)
	dom := dao.Domain()

	recipient := parties[4].key.Address()
	req, _ := SignProposal(dom, parties[0].key, ProposalRequest{
		Title: "Fund verifier audit & register model v2",
		Actions: []ProposalAction{
			{Kind: ActionTreasuryDisburse, Recipient: recipient, Amount: 100_000, Memo: "security audit grant"},
			{Kind: ActionSetVerifierStandard, Verifier: &VerifierStandard{
				ID: "zk-snark-v2", VerificationClass: "cryptographic_zk_proof", MinQuorumBps: 7500, MaxErrorPPM: 0, Active: true,
			}},
			{Kind: ActionSetModelRegistry, Model: &ModelEntry{
				ModelID: "zen-32b-instruct", Version: "2.0.0", DigestSHA256: strings.Repeat("b", 64), License: "Apache-2.0",
			}},
		},
		Salt: "critical-bundle-1",
	})
	prop, err := dao.Propose(req)
	if err != nil {
		t.Fatalf("Propose critical: %v", err)
	}
	if !prop.Critical {
		t.Fatalf("expected Critical=true")
	}

	dao.AdvanceClock(1, 1*time.Second)
	// Alice (300) + Bob (250) + Carol (200) = 750 For; Dave (150) Against -> 750/900 = 83.3% >= 66.67% supermajority.
	for _, v := range []struct {
		i int
		s VoteSupport
	}{{0, VoteFor}, {1, VoteFor}, {2, VoteFor}, {3, VoteAgainst}} {
		b, _ := SignBallot(dom, parties[v.i].key, SignedBallot{
			ProposalID: prop.ID, Support: v.s, SnapshotEpoch: prop.SnapshotEpoch, Nonce: 1,
		})
		if _, err := dao.CastVote(b); err != nil {
			t.Fatalf("CastVote(%d): %v", v.i, err)
		}
	}
	dao.AdvanceClock(5, 5*time.Second)
	if _, err := dao.Queue(prop.ID); err != nil {
		t.Fatalf("Queue: %v", err)
	}
	// CriticalTimelockDelay is 10s; 6s must fail.
	dao.AdvanceClock(0, 6*time.Second)
	if _, err := dao.Execute(prop.ID); !errors.Is(err, ErrTimelockNotReady) {
		t.Fatalf("expected ErrTimelockNotReady at 6s < 10s, got %v", err)
	}
	dao.AdvanceClock(0, 5*time.Second)
	if _, err := dao.Execute(prop.ID); err != nil {
		t.Fatalf("Execute critical: %v", err)
	}
	snap := dao.Snapshot()
	if snap.TreasuryBalance != 900_000 {
		t.Fatalf("expected treasury 900000, got %d", snap.TreasuryBalance)
	}
	if _, ok := snap.Verifiers["zk-snark-v2"]; !ok {
		t.Fatalf("expected zk-snark-v2 verifier registered")
	}
	if _, ok := snap.Models["zen-32b-instruct"]; !ok {
		t.Fatalf("expected zen-32b-instruct model registered")
	}

	// Test TimelockGracePeriod expiration on a second proposal.
	req2, _ := SignProposal(dom, parties[0].key, ProposalRequest{
		Title:   "Expiring proposal",
		Actions: []ProposalAction{{Kind: ActionSetParameter, ParamKey: "protocol.fee_bps", ParamValue: 40}},
		Salt:    "expire-1",
	})
	p2, err := dao.Propose(req2)
	if err != nil {
		t.Fatalf("Propose p2: %v", err)
	}
	dao.AdvanceClock(1, 1*time.Second)
	for _, idx := range []int{0, 1} {
		b, _ := SignBallot(dom, parties[idx].key, SignedBallot{
			ProposalID: p2.ID, Support: VoteFor, SnapshotEpoch: p2.SnapshotEpoch, Nonce: 2,
		})
		_, _ = dao.CastVote(b)
	}
	dao.AdvanceClock(5, 5*time.Second)
	_, _ = dao.Queue(p2.ID)
	dao.AdvanceClock(0, 2*time.Hour) // past 1h grace period
	if _, err := dao.Execute(p2.ID); !errors.Is(err, ErrTimelockExpired) {
		t.Fatalf("expected ErrTimelockExpired, got %v", err)
	}
}

// TestReplayTamperDetectionAndForkHydration verifies tamper-evident replayable
// records and permissionless fork export, offline verification, independent
// hydration on a new chainId, and cross-fork replay isolation.
func TestReplayTamperDetectionAndForkHydration(t *testing.T) {
	dao, parties, _ := setupMultiPartyDAO(t)
	dom := dao.Domain()

	// Execute one timelocked parameter change so the log has rich state.
	req, _ := SignProposal(dom, parties[0].key, ProposalRequest{
		Title:   "Fork baseline param",
		Actions: []ProposalAction{{Kind: ActionSetParameter, ParamKey: "protocol.fee_bps", ParamValue: 25}},
		Salt:    "fork-base-1",
	})
	prop, _ := dao.Propose(req)
	dao.AdvanceClock(1, 1*time.Second)
	for _, idx := range []int{0, 1} {
		b, _ := SignBallot(dom, parties[idx].key, SignedBallot{
			ProposalID: prop.ID, Support: VoteFor, SnapshotEpoch: prop.SnapshotEpoch, Nonce: 1,
		})
		_, _ = dao.CastVote(b)
	}
	dao.AdvanceClock(5, 5*time.Second)
	_, _ = dao.Queue(prop.ID)
	dao.AdvanceClock(0, 6*time.Second)
	_, _ = dao.Execute(prop.ID)

	// Tamper detection: corrupting a single StateRoot or Payload must fail replay.
	recs := dao.Records()
	tampered := make([]RecordEvent, len(recs))
	copy(tampered, recs)
	tampered[len(tampered)-1].StateRoot = strings.Repeat("f", 64)
	if _, err := VerifyAndReplay(dao.Genesis(), tampered); !errors.Is(err, ErrReplayTampered) {
		t.Fatalf("expected ErrReplayTampered on modified stateRoot, got %v", err)
	}

	// Export signed ForkBundle & verify offline.
	bundle, err := dao.ExportForkBundle(parties[0].key)
	if err != nil {
		t.Fatalf("ExportForkBundle: %v", err)
	}
	if _, err := VerifyForkBundleOffline(bundle); err != nil {
		t.Fatalf("VerifyForkBundleOffline: %v", err)
	}

	// Hydrate onto an independent community fork with a new chainId.
	forkDomain := EIP712Domain{
		Name:              "CommunityForkGovernance",
		Version:           "1",
		ChainID:           99999,
		VerifyingContract: "0x0000000000000000000000000000000000009999",
	}
	forkedDAO, err := HydrateFromFork(bundle, forkDomain)
	if err != nil {
		t.Fatalf("HydrateFromFork: %v", err)
	}
	forkSnap := forkedDAO.Snapshot()
	if forkSnap.Parameters["protocol.fee_bps"].Value != 25 {
		t.Fatalf("fork did not preserve fee_bps=25, got %d", forkSnap.Parameters["protocol.fee_bps"].Value)
	}
	if forkSnap.TreasuryBalance != dao.Snapshot().TreasuryBalance {
		t.Fatalf("fork treasury mismatch")
	}

	// Cross-fork replay attack: proposal signed for parent domain MUST be rejected on forkedDAO.
	parentSigned, _ := SignProposal(dom, parties[0].key, ProposalRequest{
		Title:   "Cross-fork replay attempt",
		Actions: []ProposalAction{{Kind: ActionSetParameter, ParamKey: "protocol.fee_bps", ParamValue: 10}},
		Salt:    "cross-fork-1",
	})
	if _, err := forkedDAO.Propose(parentSigned); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for cross-fork replay, got %v", err)
	}
}

// TestZipHTTPAndConcurrency verifies the standalone zip.App HTTP surface and
// 16-goroutine -race safety.
func TestZipHTTPAndConcurrency(t *testing.T) {
	dao, parties, _ := setupMultiPartyDAO(t)
	app := zip.New(zip.Config{
		AppName:               "governance-test",
		Logger:                luxlog.NewNoOpLogger(),
		DisableStartupMessage: true,
	})
	if err := Mount(app, nil, dao, parties[0].key); err != nil {
		t.Fatalf("Mount: %v", err)
	}
	if err := app.Build(); err != nil {
		t.Fatalf("app.Build: %v", err)
	}

	// GET /v1/governance/health
	req := httptest.NewRequest(http.MethodGet, "/v1/governance/health", nil)
	resp, err := app.Fiber().Test(req)
	if err != nil {
		t.Fatalf("app.Test health: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	// POST /v1/governance/proposals
	pReq, _ := SignProposal(dao.Domain(), parties[0].key, ProposalRequest{
		Title:   "HTTP param update",
		Actions: []ProposalAction{{Kind: ActionSetParameter, ParamKey: "protocol.fee_bps", ParamValue: 42}},
		Salt:    "http-1",
	})
	body, _ := json.Marshal(pReq)
	postReq := httptest.NewRequest(http.MethodPost, "/v1/governance/proposals", bytes.NewReader(body))
	postReq.Header.Set("Content-Type", "application/json")
	resp2, err := app.Fiber().Test(postReq)
	if err != nil {
		t.Fatalf("app.Test propose: %v", err)
	}
	if resp2.StatusCode != http.StatusOK && resp2.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201, got %d", resp2.StatusCode)
	}

	// GET /v1/governance/fork/export -> POST /v1/governance/fork/verify
	expResp, err := app.Fiber().Test(httptest.NewRequest(http.MethodGet, "/v1/governance/fork/export", nil))
	if err != nil || expResp.StatusCode != http.StatusOK {
		t.Fatalf("export fork failed: status=%v err=%v", expResp, err)
	}
	var bundle ForkBundle
	if err := json.NewDecoder(expResp.Body).Decode(&bundle); err != nil {
		t.Fatalf("decode fork bundle: %v", err)
	}
	bRaw, _ := json.Marshal(bundle)
	verReq := httptest.NewRequest(http.MethodPost, "/v1/governance/fork/verify", bytes.NewReader(bRaw))
	verReq.Header.Set("Content-Type", "application/json")
	verResp, err := app.Fiber().Test(verReq)
	if err != nil || verResp.StatusCode != http.StatusOK {
		t.Fatalf("verify fork failed: err=%v", err)
	}

	// 16-goroutine -race concurrency check.
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			_ = dao.Snapshot()
			_ = dao.Proposals()
			_ = dao.Records()
			_ = dao.IsTargetPaused("inference_routing")
			if id%2 == 0 {
				r, _ := SignProposal(dao.Domain(), parties[id%len(parties)].key, ProposalRequest{
					Title:   fmt.Sprintf("Concurrent %d", id),
					Actions: []ProposalAction{{Kind: ActionSetParameter, ParamKey: "protocol.fee_bps", ParamValue: int64(20 + id)}},
					Salt:    fmt.Sprintf("conc-%d", id),
				})
				_, _ = dao.Propose(r)
			}
		}(g)
	}
	wg.Wait()
}
