// SPDX-License-Identifier: Apache-2.0 OR MIT

package governance

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// DAO implements the HIP-1352 OpenZeppelin Governor + TimelockController + Zoo DAO
// protocol governance state machine with checkpointed voting, bounded emergency
// safeguards, hash-chained replayable records, and permissionless forkability.
type DAO struct {
	mu sync.RWMutex

	genesis         GenesisState
	domain          EIP712Domain
	config          GovernanceConfig
	currentEpoch    uint64
	currentTime     time.Time
	protocolVerTag  string
	treasuryBalance uint64
	epochSpend      map[uint64]uint64

	parameters map[string]ParameterSpec
	verifiers  map[string]VerifierStandard
	models     map[string]ModelEntry
	guardians  map[string]bool

	// Checkpointed voting power per normalized EIP-55 address.
	balances          map[string]uint64
	delegates         map[string]string
	powerCheckpoints  map[string][]PowerCheckpoint
	supplyCheckpoints []PowerCheckpoint

	proposals map[string]*Proposal
	voted     map[string]map[string]VoteReceipt

	pauses         map[string]PauseState
	guardianNonces map[string]uint64
	disbursements  []TreasuryDisbursement

	records []RecordEvent
}

// DefaultGenesis creates a deterministic multi-party genesis state with no Hanzo-admin override.
func DefaultGenesis(domain EIP712Domain, cfg GovernanceConfig, voters map[string]uint64, guardians []string, genesisTime time.Time) GenesisState {
	if genesisTime.IsZero() {
		genesisTime = time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	}
	return GenesisState{
		ProtocolVersion: ProtocolVersion,
		Domain:          domain,
		Config:          cfg,
		GenesisTime:     genesisTime.UTC(),
		InitialEpoch:    1,
		ProtocolVerTag:  "hanzo-protocol/1.0.0",
		TreasuryBalance: 1_000_000,
		InitialVoters:   voters,
		Guardians:       guardians,
		Parameters: map[string]ParameterSpec{
			"protocol.fee_bps": {
				Key:         "protocol.fee_bps",
				Value:       50,
				MinValue:    0,
				MaxValue:    500,
				Critical:    false,
				Description: "Noncritical protocol settlement fee in basis points",
			},
			"scheduler.max_latency_ms": {
				Key:         "scheduler.max_latency_ms",
				Value:       2500,
				MinValue:    100,
				MaxValue:    30000,
				Critical:    false,
				Description: "Noncritical Enso stateless scheduler max target latency",
			},
			"verifier.min_bond_units": {
				Key:         "verifier.min_bond_units",
				Value:       10000,
				MinValue:    1000,
				MaxValue:    1000000,
				Critical:    true,
				Description: "Critical minimum verifier stake bond",
			},
		},
		Verifiers: map[string]VerifierStandard{
			"det-sha256-v1": {
				ID:                "det-sha256-v1",
				VerificationClass: "deterministic_recomputation_sha256",
				MinQuorumBps:      6667,
				MaxErrorPPM:       0,
				Active:            true,
			},
		},
		Models: map[string]ModelEntry{
			"zen-7b-instruct": {
				ModelID:      "zen-7b-instruct",
				Version:      "1.0.0",
				DigestSHA256: strings.Repeat("a", 64),
				License:      "Apache-2.0",
				Deprecated:   false,
			},
		},
	}
}

// NewDAO initializes a fresh DAO from a validated GenesisState and records event 0.
func NewDAO(g GenesisState) (*DAO, error) {
	if err := validateConfig(g.Config); err != nil {
		return nil, err
	}
	if _, err := NormalizeAddress(g.Domain.VerifyingContract); err != nil {
		return nil, fmt.Errorf("%w: invalid verifyingContract", ErrInvalidRequest)
	}
	if g.Domain.ChainID == 0 || strings.TrimSpace(g.Domain.Name) == "" {
		return nil, fmt.Errorf("%w: invalid EIP-712 domain", ErrInvalidRequest)
	}
	if g.GenesisTime.IsZero() {
		g.GenesisTime = time.Now().UTC()
	} else {
		g.GenesisTime = g.GenesisTime.UTC()
	}
	if g.InitialEpoch == 0 {
		g.InitialEpoch = 1
	}
	if g.ProtocolVersion == "" {
		g.ProtocolVersion = ProtocolVersion
	}

	normVoters := make(map[string]uint64, len(g.InitialVoters))
	for addr, bal := range g.InitialVoters {
		norm, err := NormalizeAddress(addr)
		if err != nil {
			return nil, fmt.Errorf("%w: voter %q: %v", ErrInvalidRequest, addr, err)
		}
		normVoters[norm] = bal
	}
	normGuardians := make([]string, 0, len(g.Guardians))
	guardSet := make(map[string]bool, len(g.Guardians))
	for _, ga := range g.Guardians {
		norm, err := NormalizeAddress(ga)
		if err != nil {
			return nil, fmt.Errorf("%w: guardian %q: %v", ErrInvalidRequest, ga, err)
		}
		if !guardSet[norm] {
			guardSet[norm] = true
			normGuardians = append(normGuardians, norm)
		}
	}
	sort.Strings(normGuardians)

	// Deep copy genesis so external mutations cannot corrupt replay.
	genCopy := GenesisState{
		ProtocolVersion: g.ProtocolVersion,
		Domain:          g.Domain,
		Config:          g.Config,
		GenesisTime:     g.GenesisTime,
		InitialEpoch:    g.InitialEpoch,
		ProtocolVerTag:  g.ProtocolVerTag,
		TreasuryBalance: g.TreasuryBalance,
		InitialVoters:   normVoters,
		Guardians:       normGuardians,
		Parameters:      make(map[string]ParameterSpec, len(g.Parameters)),
		Verifiers:       make(map[string]VerifierStandard, len(g.Verifiers)),
		Models:          make(map[string]ModelEntry, len(g.Models)),
	}
	genCopy.Config.AllowedEmergencyTargets = append([]string(nil), g.Config.AllowedEmergencyTargets...)
	sort.Strings(genCopy.Config.AllowedEmergencyTargets)
	for k, v := range g.Parameters {
		genCopy.Parameters[k] = v
	}
	for k, v := range g.Verifiers {
		genCopy.Verifiers[k] = v
	}
	for k, v := range g.Models {
		genCopy.Models[k] = v
	}

	d := &DAO{
		genesis:          genCopy,
		domain:           genCopy.Domain,
		config:           genCopy.Config,
		currentEpoch:     genCopy.InitialEpoch,
		currentTime:      genCopy.GenesisTime,
		protocolVerTag:   genCopy.ProtocolVerTag,
		treasuryBalance:  genCopy.TreasuryBalance,
		epochSpend:       make(map[uint64]uint64),
		parameters:       make(map[string]ParameterSpec, len(genCopy.Parameters)),
		verifiers:        make(map[string]VerifierStandard, len(genCopy.Verifiers)),
		models:           make(map[string]ModelEntry, len(genCopy.Models)),
		guardians:        guardSet,
		balances:         make(map[string]uint64, len(normVoters)),
		delegates:        make(map[string]string, len(normVoters)),
		powerCheckpoints: make(map[string][]PowerCheckpoint, len(normVoters)),
		proposals:        make(map[string]*Proposal),
		voted:            make(map[string]map[string]VoteReceipt),
		pauses:           make(map[string]PauseState),
		guardianNonces:   make(map[string]uint64),
	}
	for k, v := range genCopy.Parameters {
		d.parameters[k] = v
	}
	for k, v := range genCopy.Verifiers {
		d.verifiers[k] = v
	}
	for k, v := range genCopy.Models {
		d.models[k] = v
	}

	var totalSupply uint64
	voterAddrs := make([]string, 0, len(normVoters))
	for addr := range normVoters {
		voterAddrs = append(voterAddrs, addr)
	}
	sort.Strings(voterAddrs)
	for _, addr := range voterAddrs {
		bal := normVoters[addr]
		d.balances[addr] = bal
		d.delegates[addr] = addr
		d.writePowerCheckpointLocked(addr, d.currentEpoch, bal)
		totalSupply += bal
	}
	d.writeSupplyCheckpointLocked(d.currentEpoch, totalSupply)

	d.appendRecordLocked("genesis", "protocol", map[string]any{
		"chainId":        d.domain.ChainID,
		"initialEpoch":   d.currentEpoch,
		"totalSupply":    totalSupply,
		"protocolVerTag": d.protocolVerTag,
	})
	return d, nil
}

func validateConfig(cfg GovernanceConfig) error {
	if cfg.VotingPeriodEpochs == 0 {
		return fmt.Errorf("%w: votingPeriodEpochs must be > 0", ErrInvalidRequest)
	}
	if cfg.QuorumBps == 0 || cfg.QuorumBps > BasisPointsDenom {
		return fmt.Errorf("%w: quorumBps must be in (0, 10000]", ErrInvalidRequest)
	}
	if cfg.CriticalSupermajorityBps < 5001 || cfg.CriticalSupermajorityBps > BasisPointsDenom {
		return fmt.Errorf("%w: criticalSupermajorityBps must be in [5001, 10000]", ErrInvalidRequest)
	}
	if cfg.TimelockDelay < MinAllowedTimelockDelay {
		return fmt.Errorf("%w: timelockDelay below protocol floor", ErrInvalidRequest)
	}
	if cfg.CriticalTimelockDelay < cfg.TimelockDelay {
		return fmt.Errorf("%w: criticalTimelockDelay must be >= timelockDelay", ErrInvalidRequest)
	}
	if cfg.TimelockGracePeriod <= 0 {
		return fmt.Errorf("%w: timelockGracePeriod must be > 0", ErrInvalidRequest)
	}
	if cfg.EmergencyMaxPauseDuration <= 0 || cfg.EmergencyMaxPauseDuration > MaxAllowedEmergencyPauseDuration {
		return fmt.Errorf("%w: emergencyMaxPauseDuration violates ceiling", ErrEmergencyAbuse)
	}
	if cfg.EmergencyCooldown <= 0 {
		return fmt.Errorf("%w: emergencyCooldown must be > 0", ErrEmergencyAbuse)
	}
	for _, target := range cfg.AllowedEmergencyTargets {
		if isForbiddenEmergencyTarget(target) {
			return fmt.Errorf("%w: target %q cannot be paused", ErrEmergencyAbuse, target)
		}
	}
	return nil
}

func isForbiddenEmergencyTarget(target string) bool {
	t := strings.ToLower(strings.TrimSpace(target))
	switch t {
	case "", "governance", "timelock", "voting", "treasury", "fork", "quorum", "all", "*":
		return true
	}
	if strings.Contains(t, "govern") || strings.Contains(t, "timelock") || strings.Contains(t, "treasury") || strings.Contains(t, "fork") {
		return true
	}
	return false
}

// Domain returns the DAO's EIP-712 domain.
func (d *DAO) Domain() EIP712Domain {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.domain
}

// Config returns the DAO's governance configuration.
func (d *DAO) Config() GovernanceConfig {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.config
}

// AdvanceClock deterministically advances epochs and wall-clock time and records the step.
func (d *DAO) AdvanceClock(deltaEpochs uint64, deltaTime time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if deltaEpochs == 0 && deltaTime == 0 {
		return
	}
	d.currentEpoch += deltaEpochs
	d.currentTime = d.currentTime.Add(deltaTime).UTC()
	d.appendRecordLocked("advance_clock", "protocol", map[string]any{
		"deltaEpochs": deltaEpochs,
		"deltaTimeNs": deltaTime.Nanoseconds(),
		"epoch":       d.currentEpoch,
	})
}

// SetVoterBalance updates a voter's balance at the current epoch (for example,
// modeling a flash loan or stake acquisition) and writes a new checkpoint.
// Because proposals bind strictly to SnapshotEpoch, post-snapshot balance boosts
// CANNOT inflate voting power on already-created proposals.
func (d *DAO) SetVoterBalance(addr string, newBalance uint64) error {
	norm, err := NormalizeAddress(addr)
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.setVoterBalanceLocked(norm, newBalance)
	d.appendRecordLocked("set_balance", norm, map[string]any{
		"address": norm,
		"balance": newBalance,
	})
	return nil
}

func (d *DAO) setVoterBalanceLocked(norm string, newBalance uint64) {
	oldBal := d.balances[norm]
	del := d.delegates[norm]
	if del == "" {
		del = norm
		d.delegates[norm] = norm
	}
	d.balances[norm] = newBalance

	// Update delegate's checkpointed voting power.
	oldDelPower := d.votingPowerAtLocked(del, d.currentEpoch)
	var newDelPower uint64
	if newBalance >= oldBal {
		newDelPower = oldDelPower + (newBalance - oldBal)
	} else {
		diff := oldBal - newBalance
		if diff >= oldDelPower {
			newDelPower = 0
		} else {
			newDelPower = oldDelPower - diff
		}
	}
	d.writePowerCheckpointLocked(del, d.currentEpoch, newDelPower)

	// Update total supply checkpoint.
	oldSupply := d.supplyAtLocked(d.currentEpoch)
	var newSupply uint64
	if newBalance >= oldBal {
		newSupply = oldSupply + (newBalance - oldBal)
	} else {
		diff := oldBal - newBalance
		if diff >= oldSupply {
			newSupply = 0
		} else {
			newSupply = oldSupply - diff
		}
	}
	d.writeSupplyCheckpointLocked(d.currentEpoch, newSupply)
}

// VotingPowerAt returns an address's checkpointed voting power at snapshotEpoch.
func (d *DAO) VotingPowerAt(addr string, snapshotEpoch uint64) uint64 {
	norm, err := NormalizeAddress(addr)
	if err != nil {
		return 0
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.votingPowerAtLocked(norm, snapshotEpoch)
}

func (d *DAO) votingPowerAtLocked(norm string, epoch uint64) uint64 {
	cps := d.powerCheckpoints[norm]
	if len(cps) == 0 {
		return 0
	}
	idx := sort.Search(len(cps), func(i int) bool { return cps[i].Epoch > epoch })
	if idx == 0 {
		return 0
	}
	return cps[idx-1].Power
}

func (d *DAO) supplyAtLocked(epoch uint64) uint64 {
	if len(d.supplyCheckpoints) == 0 {
		return 0
	}
	idx := sort.Search(len(d.supplyCheckpoints), func(i int) bool { return d.supplyCheckpoints[i].Epoch > epoch })
	if idx == 0 {
		return 0
	}
	return d.supplyCheckpoints[idx-1].Power
}

func (d *DAO) writePowerCheckpointLocked(norm string, epoch uint64, power uint64) {
	cps := d.powerCheckpoints[norm]
	if n := len(cps); n > 0 && cps[n-1].Epoch == epoch {
		cps[n-1].Power = power
		d.powerCheckpoints[norm] = cps
		return
	}
	d.powerCheckpoints[norm] = append(cps, PowerCheckpoint{Epoch: epoch, Power: power})
}

func (d *DAO) writeSupplyCheckpointLocked(epoch uint64, supply uint64) {
	if n := len(d.supplyCheckpoints); n > 0 && d.supplyCheckpoints[n-1].Epoch == epoch {
		d.supplyCheckpoints[n-1].Power = supply
		return
	}
	d.supplyCheckpoints = append(d.supplyCheckpoints, PowerCheckpoint{Epoch: epoch, Power: supply})
}

// AttemptAdminOverride explicitly models and rejects any attempt to mutate protocol
// state via a permanent Hanzo-admin override without a timelocked DAO vote.
func (d *DAO) AttemptAdminOverride(caller string, paramKey string, value int64) error {
	return fmt.Errorf("%w: caller %s cannot override %s=%d without timelocked DAO vote", ErrAdminOverrideForbidden, caller, paramKey, value)
}

// Propose validates a proposer-signed EIP-712 proposal request and creates a proposal.
func (d *DAO) Propose(req ProposalRequest) (*Proposal, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.proposeLocked(req)
}

func (d *DAO) proposeLocked(req ProposalRequest) (*Proposal, error) {
	proposerNorm, err := NormalizeAddress(req.Proposer)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidProposal, err)
	}
	req.Proposer = proposerNorm

	if strings.TrimSpace(req.Title) == "" || len(req.Actions) == 0 {
		return nil, fmt.Errorf("%w: title and at least one action are required", ErrInvalidProposal)
	}

	// Verify EIP-712 proposer signature.
	digest, err := ProposalDigest(d.domain, req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidProposal, err)
	}
	recovered, err := RecoverSignerAddress(digest, req.Signature)
	if err != nil {
		return nil, err
	}
	if !SameAddress(recovered, proposerNorm) {
		return nil, fmt.Errorf("%w: proposer signature mismatch", ErrInvalidSignature)
	}

	// Verify proposer threshold at current epoch.
	proposerPower := d.votingPowerAtLocked(proposerNorm, d.currentEpoch)
	if proposerPower < d.config.ProposalThreshold {
		return nil, fmt.Errorf("%w: have %d, need %d", ErrInsufficientThreshold, proposerPower, d.config.ProposalThreshold)
	}

	// Validate every action strictly before accepting the proposal.
	critical, err := d.validateActionsLocked(req.Actions)
	if err != nil {
		return nil, err
	}

	actionsRaw, err := CanonicalJSON(req.Actions)
	if err != nil {
		return nil, err
	}
	actionsDigest := Keccak256Bytes(actionsRaw)
	actionsHash := "0x" + hex.EncodeToString(actionsDigest[:])
	descDigest := Keccak256Bytes([]byte(req.Description))
	descHash := "0x" + hex.EncodeToString(descDigest[:])
	propIDBytes := Keccak256Bytes([]byte(proposerNorm), []byte(actionsHash), []byte(descHash), []byte(req.Salt))
	propID := "prop-" + hex.EncodeToString(propIDBytes[:12])

	if _, exists := d.proposals[propID]; exists {
		return nil, fmt.Errorf("%w: %s", ErrProposalExists, propID)
	}

	snapshotEpoch := d.currentEpoch
	startEpoch := snapshotEpoch + d.config.VotingDelayEpochs
	endEpoch := startEpoch + d.config.VotingPeriodEpochs - 1
	snapshotSupply := d.supplyAtLocked(snapshotEpoch)
	if snapshotSupply == 0 {
		return nil, fmt.Errorf("%w: zero snapshot supply", ErrInvalidProposal)
	}

	actionsCopy := make([]ProposalAction, len(req.Actions))
	copy(actionsCopy, req.Actions)

	p := &Proposal{
		ID:              propID,
		Proposer:        proposerNorm,
		Title:           req.Title,
		Description:     req.Description,
		DescriptionHash: descHash,
		Actions:         actionsCopy,
		ActionsHash:     actionsHash,
		Salt:            req.Salt,
		Critical:        critical,
		SnapshotEpoch:   snapshotEpoch,
		StartEpoch:      startEpoch,
		EndEpoch:        endEpoch,
		SnapshotSupply:  snapshotSupply,
		CreatedAt:       d.currentTime,
		State:           StatePending,
		Signature:       req.Signature,
	}
	if d.currentEpoch >= p.StartEpoch && d.currentEpoch <= p.EndEpoch {
		p.State = StateActive
	}
	d.proposals[propID] = p
	d.voted[propID] = make(map[string]VoteReceipt)

	d.appendRecordLocked("propose", proposerNorm, req)
	cp := *p
	return &cp, nil
}

func (d *DAO) validateActionsLocked(actions []ProposalAction) (bool, error) {
	critical := false
	var proposalTreasuryTotal uint64
	for i, a := range actions {
		switch a.Kind {
		case ActionAdminOverride:
			return false, fmt.Errorf("%w: action[%d] attempts permanent admin override", ErrAdminOverrideForbidden, i)
		case ActionSetParameter:
			spec, ok := d.parameters[a.ParamKey]
			if !ok {
				return false, fmt.Errorf("%w: action[%d] unknown parameter %q", ErrInvalidProposal, i, a.ParamKey)
			}
			if a.ParamValue < spec.MinValue || a.ParamValue > spec.MaxValue {
				return false, fmt.Errorf("%w: action[%d] parameter %q=%d out of bounds [%d,%d]", ErrInvalidProposal, i, a.ParamKey, a.ParamValue, spec.MinValue, spec.MaxValue)
			}
			if spec.Critical {
				critical = true
			}
		case ActionTreasuryDisburse:
			if _, err := NormalizeAddress(a.Recipient); err != nil {
				return false, fmt.Errorf("%w: action[%d] invalid treasury recipient", ErrInvalidProposal, i)
			}
			if a.Amount == 0 {
				return false, fmt.Errorf("%w: action[%d] treasury amount must be > 0", ErrInvalidProposal, i)
			}
			proposalTreasuryTotal += a.Amount
			if proposalTreasuryTotal > d.config.TreasuryMaxPerProposal {
				return false, fmt.Errorf("%w: proposal total %d exceeds maxPerProposal %d", ErrTreasuryExceeded, proposalTreasuryTotal, d.config.TreasuryMaxPerProposal)
			}
			if proposalTreasuryTotal > d.treasuryBalance {
				return false, fmt.Errorf("%w: proposal total %d exceeds balance %d", ErrTreasuryExceeded, proposalTreasuryTotal, d.treasuryBalance)
			}
			critical = true
		case ActionSetVerifierStandard:
			if a.Verifier == nil || strings.TrimSpace(a.Verifier.ID) == "" || strings.TrimSpace(a.Verifier.VerificationClass) == "" {
				return false, fmt.Errorf("%w: action[%d] incomplete verifier standard", ErrInvalidProposal, i)
			}
			if a.Verifier.MinQuorumBps == 0 || a.Verifier.MinQuorumBps > BasisPointsDenom {
				return false, fmt.Errorf("%w: action[%d] verifier minQuorumBps out of bounds", ErrInvalidProposal, i)
			}
			critical = true
		case ActionSetModelRegistry:
			if a.Model == nil || strings.TrimSpace(a.Model.ModelID) == "" || strings.TrimSpace(a.Model.Version) == "" || strings.TrimSpace(a.Model.License) == "" {
				return false, fmt.Errorf("%w: action[%d] incomplete model entry", ErrInvalidProposal, i)
			}
			if len(a.Model.DigestSHA256) != 64 {
				return false, fmt.Errorf("%w: action[%d] model digestSha256 must be 64 hex chars", ErrInvalidProposal, i)
			}
			if _, err := hex.DecodeString(a.Model.DigestSHA256); err != nil {
				return false, fmt.Errorf("%w: action[%d] invalid model digestSha256 hex", ErrInvalidProposal, i)
			}
		case ActionProtocolUpgrade:
			if strings.TrimSpace(a.UpgradeVersion) == "" || len(a.UpgradeHash) != 64 {
				return false, fmt.Errorf("%w: action[%d] invalid protocol upgrade spec", ErrInvalidProposal, i)
			}
			if _, err := hex.DecodeString(a.UpgradeHash); err != nil {
				return false, fmt.Errorf("%w: action[%d] invalid upgrade hash hex", ErrInvalidProposal, i)
			}
			critical = true
		case ActionEmergencyUnpause:
			if !d.isAllowedEmergencyTargetLocked(a.Target) {
				return false, fmt.Errorf("%w: action[%d] unknown emergency target %q", ErrInvalidProposal, i, a.Target)
			}
		case ActionRevokeGuardian:
			if _, err := NormalizeAddress(a.Guardian); err != nil {
				return false, fmt.Errorf("%w: action[%d] invalid guardian address", ErrInvalidProposal, i)
			}
			critical = true
		default:
			return false, fmt.Errorf("%w: action[%d] unsupported kind %q", ErrInvalidProposal, i, a.Kind)
		}
	}
	return critical, nil
}

// CastVote verifies an EIP-712 signed ballot and tallies its checkpointed voting power.
func (d *DAO) CastVote(ballot SignedBallot) (*VoteReceipt, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.castVoteLocked(ballot)
}

func (d *DAO) castVoteLocked(ballot SignedBallot) (*VoteReceipt, error) {
	p, ok := d.proposals[ballot.ProposalID]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrProposalNotFound, ballot.ProposalID)
	}
	voterNorm, err := NormalizeAddress(ballot.Voter)
	if err != nil {
		return nil, err
	}
	ballot.Voter = voterNorm

	if ballot.Support != VoteAgainst && ballot.Support != VoteFor && ballot.Support != VoteAbstain {
		return nil, fmt.Errorf("%w: invalid vote support %d", ErrInvalidRequest, ballot.Support)
	}
	if ballot.SnapshotEpoch != p.SnapshotEpoch {
		return nil, fmt.Errorf("%w: ballot snapshotEpoch %d != proposal snapshotEpoch %d", ErrInvalidRequest, ballot.SnapshotEpoch, p.SnapshotEpoch)
	}

	state := d.proposalStateLocked(p)
	if state != StateActive {
		return nil, fmt.Errorf("%w: proposal %s is %s (epoch=%d, window=[%d,%d])", ErrVotingClosed, p.ID, state, d.currentEpoch, p.StartEpoch, p.EndEpoch)
	}
	if _, already := d.voted[p.ID][voterNorm]; already {
		return nil, fmt.Errorf("%w: %s on %s", ErrAlreadyVoted, voterNorm, p.ID)
	}

	// Verify EIP-712 signature under this DAO's domain.
	digest, err := BallotDigest(d.domain, ballot)
	if err != nil {
		return nil, err
	}
	recovered, err := RecoverSignerAddress(digest, ballot.Signature)
	if err != nil {
		return nil, err
	}
	if !SameAddress(recovered, voterNorm) {
		return nil, fmt.Errorf("%w: ballot signer mismatch", ErrInvalidSignature)
	}

	// Strictly use checkpointed voting power at proposal.SnapshotEpoch (blocks flash loans).
	weight := d.votingPowerAtLocked(voterNorm, p.SnapshotEpoch)
	if weight == 0 {
		return nil, fmt.Errorf("%w: %s has 0 power at epoch %d", ErrZeroVotingPower, voterNorm, p.SnapshotEpoch)
	}

	switch ballot.Support {
	case VoteAgainst:
		p.AgainstVotes += weight
	case VoteFor:
		p.ForVotes += weight
	case VoteAbstain:
		p.AbstainVotes += weight
	}
	p.VoterCount++
	p.State = StateActive

	receipt := VoteReceipt{
		ProposalID:    p.ID,
		Voter:         voterNorm,
		Support:       ballot.Support,
		Weight:        weight,
		SnapshotEpoch: p.SnapshotEpoch,
		Epoch:         d.currentEpoch,
		Timestamp:     d.currentTime,
		Signature:     ballot.Signature,
	}
	d.voted[p.ID][voterNorm] = receipt
	d.appendRecordLocked("cast_vote", voterNorm, ballot)
	cp := receipt
	return &cp, nil
}

// ProposalState returns the live computed lifecycle state of a proposal.
func (d *DAO) ProposalState(proposalID string) (ProposalState, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	p, ok := d.proposals[proposalID]
	if !ok {
		return "", fmt.Errorf("%w: %s", ErrProposalNotFound, proposalID)
	}
	return d.proposalStateLocked(p), nil
}

func (d *DAO) proposalStateLocked(p *Proposal) ProposalState {
	if p.State == StateExecuted || p.State == StateCanceled || p.State == StateExpired {
		return p.State
	}
	if p.State == StateQueued {
		if p.ETA != nil && d.currentTime.After(p.ETA.Add(d.config.TimelockGracePeriod)) {
			return StateExpired
		}
		return StateQueued
	}
	if d.currentEpoch < p.StartEpoch {
		return StatePending
	}
	if d.currentEpoch <= p.EndEpoch {
		return StateActive
	}
	// Voting window has ended; check quorum and approval rules.
	if !d.quorumReachedLocked(p) || !d.voteSucceededLocked(p) {
		return StateDefeated
	}
	return StateSucceeded
}

func (d *DAO) quorumReachedLocked(p *Proposal) bool {
	// Ceiling division: ceil(SnapshotSupply * QuorumBps / 10000)
	required := (p.SnapshotSupply*uint64(d.config.QuorumBps) + BasisPointsDenom - 1) / BasisPointsDenom
	participation := p.ForVotes + p.AbstainVotes
	return participation >= required
}

func (d *DAO) voteSucceededLocked(p *Proposal) bool {
	if p.ForVotes <= p.AgainstVotes {
		return false
	}
	if p.Critical {
		decisive := p.ForVotes + p.AgainstVotes
		if decisive == 0 {
			return false
		}
		return p.ForVotes*BasisPointsDenom >= decisive*uint64(d.config.CriticalSupermajorityBps)
	}
	return true
}

func computeOperationID(p *Proposal) string {
	h := Keccak256Bytes([]byte(p.ID), []byte(p.ActionsHash), []byte(p.Salt))
	return "0x" + hex.EncodeToString(h[:])
}

// Queue schedules a Succeeded proposal in the TimelockController with mandatory minDelay.
func (d *DAO) Queue(proposalID string) (*Proposal, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.queueLocked(proposalID)
}

func (d *DAO) queueLocked(proposalID string) (*Proposal, error) {
	p, ok := d.proposals[proposalID]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrProposalNotFound, proposalID)
	}
	state := d.proposalStateLocked(p)
	if state != StateSucceeded {
		if d.currentEpoch > p.EndEpoch && !d.quorumReachedLocked(p) {
			return nil, fmt.Errorf("%w: proposal %s failed quorum", ErrQuorumNotReached, proposalID)
		}
		return nil, fmt.Errorf("%w: proposal %s is %s", ErrProposalNotSucceeded, proposalID, state)
	}

	delay := d.config.TimelockDelay
	if p.Critical {
		delay = d.config.CriticalTimelockDelay
	}
	now := d.currentTime
	eta := now.Add(delay).UTC()
	p.OperationID = computeOperationID(p)
	p.QueuedAt = &now
	p.ETA = &eta
	p.State = StateQueued

	d.appendRecordLocked("queue_timelock", "timelock", map[string]any{
		"proposalId":  p.ID,
		"operationId": p.OperationID,
		"eta":         eta.Format(time.RFC3339Nano),
	})
	cp := *p
	return &cp, nil
}

// Execute executes a Queued proposal once its timelock ETA has elapsed and before grace expiry.
func (d *DAO) Execute(proposalID string) (*Proposal, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.executeLocked(proposalID)
}

func (d *DAO) executeLocked(proposalID string) (*Proposal, error) {
	p, ok := d.proposals[proposalID]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrProposalNotFound, proposalID)
	}
	if p.State == StateExecuted {
		return nil, fmt.Errorf("%w: %s", ErrAlreadyExecuted, proposalID)
	}
	if p.State != StateQueued || p.ETA == nil {
		return nil, fmt.Errorf("%w: proposal %s must be queued in timelock first (state=%s)", ErrTimelockNotReady, proposalID, d.proposalStateLocked(p))
	}
	if d.currentTime.Before(*p.ETA) {
		return nil, fmt.Errorf("%w: now=%s < eta=%s", ErrTimelockNotReady, d.currentTime.Format(time.RFC3339), p.ETA.Format(time.RFC3339))
	}
	if d.currentTime.After(p.ETA.Add(d.config.TimelockGracePeriod)) {
		p.State = StateExpired
		return nil, fmt.Errorf("%w: proposal %s expired after grace period", ErrTimelockExpired, proposalID)
	}
	if p.OperationID != computeOperationID(p) {
		return nil, fmt.Errorf("%w: operationId mismatch on %s", ErrOperationMismatch, proposalID)
	}

	// Re-check treasury limits atomically before applying any action.
	var totalDisburse uint64
	for _, a := range p.Actions {
		if a.Kind == ActionTreasuryDisburse {
			totalDisburse += a.Amount
		}
	}
	if totalDisburse > 0 {
		if totalDisburse > d.treasuryBalance {
			return nil, fmt.Errorf("%w: insufficient balance %d for %d", ErrTreasuryExceeded, d.treasuryBalance, totalDisburse)
		}
		if d.epochSpend[d.currentEpoch]+totalDisburse > d.config.TreasuryMaxPerEpoch {
			return nil, fmt.Errorf("%w: epoch spend %d + %d exceeds maxPerEpoch %d", ErrTreasuryExceeded, d.epochSpend[d.currentEpoch], totalDisburse, d.config.TreasuryMaxPerEpoch)
		}
	}

	// Apply all actions deterministically.
	for _, a := range p.Actions {
		switch a.Kind {
		case ActionSetParameter:
			spec := d.parameters[a.ParamKey]
			spec.Value = a.ParamValue
			d.parameters[a.ParamKey] = spec
		case ActionTreasuryDisburse:
			recip, _ := NormalizeAddress(a.Recipient)
			d.treasuryBalance -= a.Amount
			d.epochSpend[d.currentEpoch] += a.Amount
			d.disbursements = append(d.disbursements, TreasuryDisbursement{
				ProposalID: p.ID,
				Recipient:  recip,
				Amount:     a.Amount,
				Memo:       a.Memo,
				Epoch:      d.currentEpoch,
				ExecutedAt: d.currentTime,
			})
		case ActionSetVerifierStandard:
			d.verifiers[a.Verifier.ID] = *a.Verifier
		case ActionSetModelRegistry:
			d.models[a.Model.ModelID] = *a.Model
		case ActionProtocolUpgrade:
			d.protocolVerTag = a.UpgradeVersion
		case ActionEmergencyUnpause:
			if ps, exists := d.pauses[a.Target]; exists {
				ps.ManuallyCleared = true
				ps.ExpiresAt = d.currentTime
				d.pauses[a.Target] = ps
			}
		case ActionRevokeGuardian:
			ga, _ := NormalizeAddress(a.Guardian)
			delete(d.guardians, ga)
		}
	}

	now := d.currentTime
	p.ExecutedAt = &now
	p.State = StateExecuted

	d.appendRecordLocked("execute_timelock", "timelock", map[string]any{
		"proposalId":  p.ID,
		"operationId": p.OperationID,
	})
	cp := *p
	return &cp, nil
}

// EmergencyPause activates a strictly bounded, auto-expiring operational pause
// signed by an authorized guardian. Governance, timelock, treasury, and fork
// surfaces can NEVER be paused.
func (d *DAO) EmergencyPause(req EmergencyPauseRequest) (*PauseState, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.emergencyPauseLocked(req)
}

func (d *DAO) emergencyPauseLocked(req EmergencyPauseRequest) (*PauseState, error) {
	guardNorm, err := NormalizeAddress(req.Guardian)
	if err != nil {
		return nil, err
	}
	req.Guardian = guardNorm

	if !d.guardians[guardNorm] {
		return nil, fmt.Errorf("%w: %s", ErrUnauthorizedGuardian, guardNorm)
	}

	// Verify EIP-712 guardian signature.
	digest, err := EmergencyPauseDigest(d.domain, req)
	if err != nil {
		return nil, err
	}
	recovered, err := RecoverSignerAddress(digest, req.Signature)
	if err != nil {
		return nil, err
	}
	if !SameAddress(recovered, guardNorm) {
		return nil, fmt.Errorf("%w: guardian signature mismatch", ErrInvalidSignature)
	}

	// Strict target scope check (never allow pausing governance, timelock, treasury, or fork).
	if isForbiddenEmergencyTarget(req.Target) || !d.isAllowedEmergencyTargetLocked(req.Target) {
		return nil, fmt.Errorf("%w: target %q is outside bounded emergency scope", ErrEmergencyAbuse, req.Target)
	}
	// Strict duration bounds.
	if req.Duration <= 0 || req.Duration > d.config.EmergencyMaxPauseDuration || req.Duration > MaxAllowedEmergencyPauseDuration {
		return nil, fmt.Errorf("%w: duration %s exceeds max %s", ErrEmergencyAbuse, req.Duration, d.config.EmergencyMaxPauseDuration)
	}
	// Replay nonce check.
	if req.Nonce <= d.guardianNonces[guardNorm] {
		return nil, fmt.Errorf("%w: stale guardian nonce %d <= %d", ErrEmergencyAbuse, req.Nonce, d.guardianNonces[guardNorm])
	}
	// Cooldown check (blocks rolling permanent pauses).
	if prev, exists := d.pauses[req.Target]; exists {
		if !prev.ManuallyCleared && d.currentTime.Before(prev.CooldownUntil) {
			return nil, fmt.Errorf("%w: target %q in cooldown until %s", ErrEmergencyAbuse, req.Target, prev.CooldownUntil.Format(time.RFC3339))
		}
	}

	d.guardianNonces[guardNorm] = req.Nonce
	expires := d.currentTime.Add(req.Duration).UTC()
	ps := PauseState{
		Target:        req.Target,
		Guardian:      guardNorm,
		Reason:        req.Reason,
		StartedAt:     d.currentTime,
		ExpiresAt:     expires,
		CooldownUntil: expires.Add(d.config.EmergencyCooldown).UTC(),
	}
	d.pauses[req.Target] = ps
	d.appendRecordLocked("emergency_pause", guardNorm, req)
	cp := ps
	return &cp, nil
}

func (d *DAO) isAllowedEmergencyTargetLocked(target string) bool {
	for _, t := range d.config.AllowedEmergencyTargets {
		if t == target {
			return true
		}
	}
	return false
}

// IsTargetPaused reports whether an operational target is currently paused (auto-expires).
func (d *DAO) IsTargetPaused(target string) bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	ps, ok := d.pauses[target]
	if !ok || ps.ManuallyCleared {
		return false
	}
	return d.currentTime.Before(ps.ExpiresAt)
}

// Proposal returns a snapshot copy of a proposal with live computed state.
func (d *DAO) Proposal(proposalID string) (*Proposal, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	p, ok := d.proposals[proposalID]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrProposalNotFound, proposalID)
	}
	cp := *p
	cp.State = d.proposalStateLocked(p)
	cp.Actions = append([]ProposalAction(nil), p.Actions...)
	return &cp, nil
}

// Proposals returns all proposals sorted deterministically by ID.
func (d *DAO) Proposals() []Proposal {
	d.mu.RLock()
	defer d.mu.RUnlock()
	ids := make([]string, 0, len(d.proposals))
	for id := range d.proposals {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]Proposal, 0, len(ids))
	for _, id := range ids {
		p := d.proposals[id]
		cp := *p
		cp.State = d.proposalStateLocked(p)
		cp.Actions = append([]ProposalAction(nil), p.Actions...)
		out = append(out, cp)
	}
	return out
}

// Records returns a copy of the immutable hash-chained governance record log.
func (d *DAO) Records() []RecordEvent {
	d.mu.RLock()
	defer d.mu.RUnlock()
	out := make([]RecordEvent, len(d.records))
	copy(out, d.records)
	return out
}

// Genesis returns a copy of the DAO's GenesisState.
func (d *DAO) Genesis() GenesisState {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.genesis
}

// Snapshot returns the deterministic current StateSnapshot and StateRoot.
func (d *DAO) Snapshot() StateSnapshot {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.snapshotLocked()
}

func (d *DAO) snapshotLocked() StateSnapshot {
	params := make(map[string]ParameterSpec, len(d.parameters))
	for k, v := range d.parameters {
		params[k] = v
	}
	vers := make(map[string]VerifierStandard, len(d.verifiers))
	for k, v := range d.verifiers {
		vers[k] = v
	}
	mods := make(map[string]ModelEntry, len(d.models))
	for k, v := range d.models {
		mods[k] = v
	}
	guards := make([]string, 0, len(d.guardians))
	for g := range d.guardians {
		guards = append(guards, g)
	}
	sort.Strings(guards)

	activePauses := make(map[string]PauseState)
	for k, ps := range d.pauses {
		if !ps.ManuallyCleared && d.currentTime.Before(ps.ExpiresAt) {
			activePauses[k] = ps
		}
	}
	disb := make([]TreasuryDisbursement, len(d.disbursements))
	copy(disb, d.disbursements)

	lastHash := ""
	if len(d.records) > 0 {
		lastHash = d.records[len(d.records)-1].RecordHash
	}

	return StateSnapshot{
		ProtocolVersion: ProtocolVersion,
		Domain:          d.domain,
		CurrentEpoch:    d.currentEpoch,
		CurrentTime:     d.currentTime,
		ProtocolVerTag:  d.protocolVerTag,
		TreasuryBalance: d.treasuryBalance,
		TotalSupply:     d.supplyAtLocked(d.currentEpoch),
		Parameters:      params,
		Verifiers:       vers,
		Models:          mods,
		Guardians:       guards,
		ActivePauses:    activePauses,
		Disbursements:   disb,
		ProposalCount:   len(d.proposals),
		RecordCount:     len(d.records),
		LastRecordHash:  lastHash,
		StateRoot:       d.computeStateRootLocked(),
	}
}

func (d *DAO) computeStateRootLocked() string {
	guards := make([]string, 0, len(d.guardians))
	for g := range d.guardians {
		guards = append(guards, g)
	}
	sort.Strings(guards)

	propSummary := make(map[string]any, len(d.proposals))
	for id, p := range d.proposals {
		propSummary[id] = map[string]any{
			"state":        d.proposalStateLocked(p),
			"forVotes":     p.ForVotes,
			"againstVotes": p.AgainstVotes,
			"abstainVotes": p.AbstainVotes,
			"operationId":  p.OperationID,
		}
	}
	canonicalState := map[string]any{
		"chainId":         d.domain.ChainID,
		"currentEpoch":    d.currentEpoch,
		"protocolVerTag":  d.protocolVerTag,
		"treasuryBalance": d.treasuryBalance,
		"parameters":      d.parameters,
		"verifiers":       d.verifiers,
		"models":          d.models,
		"guardians":       guards,
		"balances":        d.balances,
		"proposals":       propSummary,
		"pauses":          d.pauses,
		"disbursements":   d.disbursements,
	}
	raw, _ := CanonicalJSON(canonicalState)
	return SHA256Hex([]byte("hanzo-gov-state-v1:"), raw)
}

func (d *DAO) appendRecordLocked(eventType, actor string, payload any) {
	seq := uint64(len(d.records))
	prevHash := strings.Repeat("0", 64)
	if seq > 0 {
		prevHash = d.records[seq-1].RecordHash
	}
	stateRoot := d.computeStateRootLocked()
	payloadRaw, _ := CanonicalJSON(payload)
	recHash := computeRecordHash(seq, eventType, d.currentEpoch, d.currentTime, actor, payloadRaw, prevHash, stateRoot)
	d.records = append(d.records, RecordEvent{
		Seq:        seq,
		EventType:  eventType,
		Epoch:      d.currentEpoch,
		Timestamp:  d.currentTime,
		Actor:      actor,
		Payload:    payload,
		PrevHash:   prevHash,
		RecordHash: recHash,
		StateRoot:  stateRoot,
	})
}

func computeRecordHash(seq uint64, eventType string, epoch uint64, ts time.Time, actor string, payloadRaw []byte, prevHash, stateRoot string) string {
	header := fmt.Sprintf("%d|%s|%d|%s|%s|%s|%s|", seq, eventType, epoch, ts.UTC().Format(time.RFC3339Nano), actor, prevHash, stateRoot)
	return SHA256Hex([]byte("hanzo-gov-rec-v1:"), []byte(header), payloadRaw)
}

// VerifyAndReplay deterministically replays an entire governance record log from
// GenesisState in a fresh DAO instance, verifying every hash chain link, EIP-712
// signature, state transition, and StateRoot.
func VerifyAndReplay(genesis GenesisState, records []RecordEvent) (*DAO, error) {
	if len(records) == 0 {
		return nil, fmt.Errorf("%w: empty record log", ErrReplayTampered)
	}
	replayed, err := NewDAO(genesis)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid genesis: %v", ErrReplayTampered, err)
	}

	// Verify record 0 (genesis) matches exactly.
	if err := verifyRecordMatch(records[0], replayed.records[0]); err != nil {
		return nil, err
	}

	for i := 1; i < len(records); i++ {
		rec := records[i]
		if rec.Seq != uint64(i) {
			return nil, fmt.Errorf("%w: non-sequential seq %d at index %d", ErrReplayTampered, rec.Seq, i)
		}
		if rec.PrevHash != records[i-1].RecordHash {
			return nil, fmt.Errorf("%w: broken prevHash link at seq %d", ErrReplayTampered, rec.Seq)
		}

		payloadBytes, err := CanonicalJSON(rec.Payload)
		if err != nil {
			return nil, fmt.Errorf("%w: marshal payload at seq %d: %v", ErrReplayTampered, rec.Seq, err)
		}

		switch rec.EventType {
		case "advance_clock":
			var p struct {
				DeltaEpochs uint64 `json:"deltaEpochs"`
				DeltaTimeNs int64  `json:"deltaTimeNs"`
			}
			if err := json.Unmarshal(payloadBytes, &p); err != nil {
				return nil, fmt.Errorf("%w: seq %d advance_clock: %v", ErrReplayTampered, rec.Seq, err)
			}
			replayed.AdvanceClock(p.DeltaEpochs, time.Duration(p.DeltaTimeNs))
		case "set_balance":
			var p struct {
				Address string `json:"address"`
				Balance uint64 `json:"balance"`
			}
			if err := json.Unmarshal(payloadBytes, &p); err != nil {
				return nil, fmt.Errorf("%w: seq %d set_balance: %v", ErrReplayTampered, rec.Seq, err)
			}
			if err := replayed.SetVoterBalance(p.Address, p.Balance); err != nil {
				return nil, fmt.Errorf("%w: seq %d set_balance failed: %v", ErrReplayTampered, rec.Seq, err)
			}
		case "propose":
			var req ProposalRequest
			if err := json.Unmarshal(payloadBytes, &req); err != nil {
				return nil, fmt.Errorf("%w: seq %d propose: %v", ErrReplayTampered, rec.Seq, err)
			}
			if _, err := replayed.Propose(req); err != nil {
				return nil, fmt.Errorf("%w: seq %d propose failed: %v", ErrReplayTampered, rec.Seq, err)
			}
		case "cast_vote":
			var b SignedBallot
			if err := json.Unmarshal(payloadBytes, &b); err != nil {
				return nil, fmt.Errorf("%w: seq %d cast_vote: %v", ErrReplayTampered, rec.Seq, err)
			}
			if _, err := replayed.CastVote(b); err != nil {
				return nil, fmt.Errorf("%w: seq %d cast_vote failed: %v", ErrReplayTampered, rec.Seq, err)
			}
		case "queue_timelock":
			var p struct {
				ProposalID string `json:"proposalId"`
			}
			if err := json.Unmarshal(payloadBytes, &p); err != nil {
				return nil, fmt.Errorf("%w: seq %d queue_timelock: %v", ErrReplayTampered, rec.Seq, err)
			}
			if _, err := replayed.Queue(p.ProposalID); err != nil {
				return nil, fmt.Errorf("%w: seq %d queue_timelock failed: %v", ErrReplayTampered, rec.Seq, err)
			}
		case "execute_timelock":
			var p struct {
				ProposalID string `json:"proposalId"`
			}
			if err := json.Unmarshal(payloadBytes, &p); err != nil {
				return nil, fmt.Errorf("%w: seq %d execute_timelock: %v", ErrReplayTampered, rec.Seq, err)
			}
			if _, err := replayed.Execute(p.ProposalID); err != nil {
				return nil, fmt.Errorf("%w: seq %d execute_timelock failed: %v", ErrReplayTampered, rec.Seq, err)
			}
		case "emergency_pause":
			var req EmergencyPauseRequest
			if err := json.Unmarshal(payloadBytes, &req); err != nil {
				return nil, fmt.Errorf("%w: seq %d emergency_pause: %v", ErrReplayTampered, rec.Seq, err)
			}
			if _, err := replayed.EmergencyPause(req); err != nil {
				return nil, fmt.Errorf("%w: seq %d emergency_pause failed: %v", ErrReplayTampered, rec.Seq, err)
			}
		default:
			return nil, fmt.Errorf("%w: unknown event type %q at seq %d", ErrReplayTampered, rec.EventType, rec.Seq)
		}

		expected := replayed.records[i]
		if err := verifyRecordMatch(rec, expected); err != nil {
			return nil, err
		}
	}
	return replayed, nil
}

func verifyRecordMatch(claimed, expected RecordEvent) error {
	if claimed.Seq != expected.Seq || claimed.EventType != expected.EventType {
		return fmt.Errorf("%w: seq/type mismatch at seq %d", ErrReplayTampered, expected.Seq)
	}
	if claimed.StateRoot != expected.StateRoot {
		return fmt.Errorf("%w: stateRoot mismatch at seq %d (got %s, want %s)", ErrReplayTampered, expected.Seq, claimed.StateRoot, expected.StateRoot)
	}
	if claimed.RecordHash != expected.RecordHash {
		return fmt.Errorf("%w: recordHash mismatch at seq %d (got %s, want %s)", ErrReplayTampered, expected.Seq, claimed.RecordHash, expected.RecordHash)
	}
	return nil
}

// ExportForkBundle exports a portable, EIP-712 signed ForkBundle containing
// genesis, current state, voter balances, and the complete replayable record log.
func (d *DAO) ExportForkBundle(exporter *KeyPair) (*ForkBundle, error) {
	if exporter == nil {
		return nil, fmt.Errorf("%w: nil exporter key", ErrInvalidRequest)
	}
	d.mu.RLock()
	defer d.mu.RUnlock()

	snap := d.snapshotLocked()
	bals := make(map[string]uint64, len(d.balances))
	for k, v := range d.balances {
		bals[k] = v
	}
	recs := make([]RecordEvent, len(d.records))
	copy(recs, d.records)

	bundle := &ForkBundle{
		ProtocolVersion: ProtocolVersion,
		ExportedAt:      d.currentTime,
		SourceDomain:    d.domain,
		Genesis:         d.genesis,
		Snapshot:        snap,
		VoterBalances:   bals,
		Records:         recs,
		Exporter:        exporter.Address(),
	}
	digest, err := computeForkBundleDigest(bundle)
	if err != nil {
		return nil, err
	}
	bundle.BundleDigest = digest
	sigDigest := ForkBundleDigest(d.domain, digest)
	sig, err := exporter.SignDigest(sigDigest)
	if err != nil {
		return nil, err
	}
	bundle.Signature = sig
	return bundle, nil
}

func computeForkBundleDigest(b *ForkBundle) (string, error) {
	unsigned := map[string]any{
		"protocolVersion": b.ProtocolVersion,
		"exportedAt":      b.ExportedAt.UTC().Format(time.RFC3339Nano),
		"sourceDomain":    b.SourceDomain,
		"snapshot":        b.Snapshot,
		"voterBalances":   b.VoterBalances,
		"recordCount":     len(b.Records),
		"lastRecordHash":  b.Snapshot.LastRecordHash,
		"exporter":        b.Exporter,
	}
	raw, err := CanonicalJSON(unsigned)
	if err != nil {
		return "", err
	}
	return SHA256Hex([]byte("hanzo-gov-fork-v1:"), raw), nil
}

// VerifyForkBundleOffline verifies a ForkBundle's digest, EIP-712 signature,
// and full deterministic replay of its governance log with zero network or Hanzo calls.
func VerifyForkBundleOffline(b *ForkBundle) (*DAO, error) {
	if b == nil {
		return nil, fmt.Errorf("%w: nil fork bundle", ErrForkInvalid)
	}
	expectedDigest, err := computeForkBundleDigest(b)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrForkInvalid, err)
	}
	if b.BundleDigest != expectedDigest {
		return nil, fmt.Errorf("%w: bundleDigest mismatch", ErrForkInvalid)
	}
	sigDigest := ForkBundleDigest(b.SourceDomain, b.BundleDigest)
	recovered, err := RecoverSignerAddress(sigDigest, b.Signature)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrForkInvalid, err)
	}
	if !SameAddress(recovered, b.Exporter) {
		return nil, fmt.Errorf("%w: exporter signature mismatch", ErrForkInvalid)
	}
	replayed, err := VerifyAndReplay(b.Genesis, b.Records)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrForkInvalid, err)
	}
	if replayed.Snapshot().StateRoot != b.Snapshot.StateRoot {
		return nil, fmt.Errorf("%w: replayed stateRoot does not match bundle snapshot", ErrForkInvalid)
	}
	return replayed, nil
}

// HydrateFromFork verifies a ForkBundle offline and initializes an independent
// community-operated forked DAO under newDomain (different chainId/verifyingContract)
// preserving 100% of governed parameters, treasury, verifiers, models, guardians,
// and voter balances while isolating future EIP-712 signatures from the parent chain.
func HydrateFromFork(b *ForkBundle, newDomain EIP712Domain) (*DAO, error) {
	replayed, err := VerifyForkBundleOffline(b)
	if err != nil {
		return nil, err
	}
	if newDomain.ChainID == b.SourceDomain.ChainID && SameAddress(newDomain.VerifyingContract, b.SourceDomain.VerifyingContract) {
		return nil, fmt.Errorf("%w: fork domain must differ from source domain to prevent cross-fork replay", ErrForkInvalid)
	}
	snap := replayed.Snapshot()
	forkGenesis := GenesisState{
		ProtocolVersion: ProtocolVersion,
		Domain:          newDomain,
		Config:          replayed.Config(),
		GenesisTime:     snap.CurrentTime,
		InitialEpoch:    snap.CurrentEpoch + 1,
		ProtocolVerTag:  snap.ProtocolVerTag,
		TreasuryBalance: snap.TreasuryBalance,
		InitialVoters:   b.VoterBalances,
		Guardians:       snap.Guardians,
		Parameters:      snap.Parameters,
		Verifiers:       snap.Verifiers,
		Models:          snap.Models,
	}
	return NewDAO(forkGenesis)
}
