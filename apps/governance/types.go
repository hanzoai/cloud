// SPDX-License-Identifier: Apache-2.0 OR MIT

package governance

import (
	"errors"
	"time"
)

const (
	// ProtocolVersion identifies the versioned HIP-1352 governance protocol interface.
	ProtocolVersion = "hanzo-governance/v1"

	// VerificationClass explicitly states the cryptographic guarantees provided:
	// deterministic EIP-712 secp256k1 signature verification + SHA-256 hash-chained
	// state-transition replay. Never conflated with hardware attestations or
	// economic dispute games.
	VerificationClass = "ecdsa_secp256k1_eip712_sha256_hashchain"

	// MinAllowedTimelockDelay is the hard protocol floor for timelocked execution.
	MinAllowedTimelockDelay = 1 * time.Second

	// MaxAllowedEmergencyPauseDuration is the hard protocol ceiling for any
	// bounded emergency safeguard pause (24 hours).
	MaxAllowedEmergencyPauseDuration = 24 * time.Hour

	// BasisPointsDenom is 100% in basis points (10,000 bps).
	BasisPointsDenom = 10_000
)

var (
	ErrInvalidRequest        = errors.New("governance: invalid request")
	ErrInvalidSignature      = errors.New("governance: invalid secp256k1 signature")
	ErrInvalidProposal       = errors.New("governance: invalid proposal")
	ErrProposalNotFound      = errors.New("governance: proposal not found")
	ErrProposalExists        = errors.New("governance: duplicate proposal")
	ErrInsufficientThreshold = errors.New("governance: proposer voting power below threshold")
	ErrVotingClosed          = errors.New("governance: voting window not active")
	ErrAlreadyVoted          = errors.New("governance: voter already cast ballot for proposal")
	ErrZeroVotingPower       = errors.New("governance: zero voting power at proposal snapshot")
	ErrQuorumNotReached      = errors.New("governance: quorum not reached")
	ErrProposalNotSucceeded  = errors.New("governance: proposal did not succeed")
	ErrTimelockNotReady      = errors.New("governance: timelock minimum delay not elapsed")
	ErrTimelockExpired       = errors.New("governance: timelock operation expired")
	ErrAlreadyExecuted       = errors.New("governance: proposal already executed")
	ErrOperationMismatch     = errors.New("governance: timelock operation hash mismatch")
	ErrEmergencyAbuse        = errors.New("governance: emergency action violates safety bounds")
	ErrUnauthorizedGuardian  = errors.New("governance: caller is not an authorized guardian")
	ErrAdminOverrideForbidden = errors.New("governance: permanent admin override is forbidden by protocol")
	ErrTreasuryExceeded      = errors.New("governance: treasury disbursement exceeds balance or cap")
	ErrReplayTampered        = errors.New("governance: governance record log failed replay verification")
	ErrForkInvalid           = errors.New("governance: fork bundle verification failed")
)

// EIP712Domain binds all governance signatures to a specific chain and contract,
// preventing cross-chain and cross-fork replay attacks.
type EIP712Domain struct {
	Name              string `json:"name"`
	Version           string `json:"version"`
	ChainID           uint64 `json:"chainId"`
	VerifyingContract string `json:"verifyingContract"`
}

// DefaultDomain returns the default HIP-1352 EIP-712 domain for local/testnet DAOs.
func DefaultDomain() EIP712Domain {
	return EIP712Domain{
		Name:              "HanzoProtocolGovernance",
		Version:           "1",
		ChainID:           36963,
		VerifyingContract: "0x0000000000000000000000000000000000001352",
	}
}

// ActionKind enumerates the protocol-governed mutation types.
type ActionKind string

const (
	ActionSetParameter        ActionKind = "set_parameter"
	ActionTreasuryDisburse    ActionKind = "treasury_disburse"
	ActionSetVerifierStandard ActionKind = "set_verifier_standard"
	ActionSetModelRegistry    ActionKind = "set_model_registry"
	ActionProtocolUpgrade     ActionKind = "protocol_upgrade"
	ActionEmergencyUnpause    ActionKind = "emergency_unpause"
	ActionRevokeGuardian      ActionKind = "revoke_guardian"
	ActionAdminOverride       ActionKind = "admin_override" // always rejected by protocol
)

// ProposalState tracks the OpenZeppelin Governor + Timelock lifecycle.
type ProposalState string

const (
	StatePending   ProposalState = "pending"
	StateActive    ProposalState = "active"
	StateDefeated  ProposalState = "defeated"
	StateSucceeded ProposalState = "succeeded"
	StateQueued    ProposalState = "queued"
	StateExecuted  ProposalState = "executed"
	StateExpired   ProposalState = "expired"
	StateCanceled  ProposalState = "canceled"
)

// VoteSupport follows OpenZeppelin GovernorCountingSimple (0=Against, 1=For, 2=Abstain).
type VoteSupport uint8

const (
	VoteAgainst VoteSupport = 0
	VoteFor     VoteSupport = 1
	VoteAbstain VoteSupport = 2
)

// String returns the human-readable vote choice.
func (v VoteSupport) String() string {
	switch v {
	case VoteAgainst:
		return "against"
	case VoteFor:
		return "for"
	case VoteAbstain:
		return "abstain"
	default:
		return "invalid"
	}
}

// ParameterSpec defines a governable network parameter and its safe numeric bounds.
type ParameterSpec struct {
	Key         string `json:"key"`
	Value       int64  `json:"value"`
	MinValue    int64  `json:"minValue"`
	MaxValue    int64  `json:"maxValue"`
	Critical    bool   `json:"critical"`
	Description string `json:"description"`
}

// VerifierStandard defines a governed verification profile (distinguishing proof classes).
type VerifierStandard struct {
	ID                string `json:"id"`
	VerificationClass string `json:"verificationClass"`
	MinQuorumBps      uint32 `json:"minQuorumBps"`
	MaxErrorPPM       uint32 `json:"maxErrorPpm"`
	Active            bool   `json:"active"`
}

// ModelEntry represents an entry in the governed decentralized model registry.
type ModelEntry struct {
	ModelID      string `json:"modelId"`
	Version      string `json:"version"`
	DigestSHA256 string `json:"digestSha256"`
	License      string `json:"license"`
	Deprecated   bool   `json:"deprecated"`
}

// ProposalAction is a single typed, deterministic governance action.
type ProposalAction struct {
	Kind ActionKind `json:"kind"`

	// ActionSetParameter
	ParamKey   string `json:"paramKey,omitempty"`
	ParamValue int64  `json:"paramValue,omitempty"`

	// ActionTreasuryDisburse
	Recipient string `json:"recipient,omitempty"`
	Amount    uint64 `json:"amount,omitempty"`
	Memo      string `json:"memo,omitempty"`

	// ActionSetVerifierStandard
	Verifier *VerifierStandard `json:"verifier,omitempty"`

	// ActionSetModelRegistry
	Model *ModelEntry `json:"model,omitempty"`

	// ActionProtocolUpgrade
	UpgradeVersion string `json:"upgradeVersion,omitempty"`
	UpgradeHash    string `json:"upgradeHash,omitempty"`

	// ActionEmergencyUnpause / ActionRevokeGuardian
	Target   string `json:"target,omitempty"`
	Guardian string `json:"guardian,omitempty"`
}

// GovernanceConfig defines DAO quorum, voting period, timelock, treasury, and emergency bounds.
type GovernanceConfig struct {
	// VotingDelayEpochs is the delay between proposal creation and voting start.
	VotingDelayEpochs uint64 `json:"votingDelayEpochs"`
	// VotingPeriodEpochs is the duration of the voting window in epochs.
	VotingPeriodEpochs uint64 `json:"votingPeriodEpochs"`
	// ProposalThreshold is the minimum snapshot voting power required to propose.
	ProposalThreshold uint64 `json:"proposalThreshold"`
	// QuorumBps is the minimum fraction of snapshot total supply (For+Abstain) required (in bps).
	QuorumBps uint32 `json:"quorumBps"`
	// CriticalSupermajorityBps is the For/(For+Against) threshold for critical/treasury/upgrade actions.
	CriticalSupermajorityBps uint32 `json:"criticalSupermajorityBps"`
	// TimelockDelay is the mandatory delay before a queued noncritical proposal can execute.
	TimelockDelay time.Duration `json:"timelockDelay"`
	// CriticalTimelockDelay is the mandatory delay for critical/treasury/upgrade proposals.
	CriticalTimelockDelay time.Duration `json:"criticalTimelockDelay"`
	// TimelockGracePeriod is the window after ETA before a queued proposal expires.
	TimelockGracePeriod time.Duration `json:"timelockGracePeriod"`
	// TreasuryMaxPerProposal is the maximum single-proposal treasury disbursement.
	TreasuryMaxPerProposal uint64 `json:"treasuryMaxPerProposal"`
	// TreasuryMaxPerEpoch is the maximum cumulative treasury disbursement per epoch.
	TreasuryMaxPerEpoch uint64 `json:"treasuryMaxPerEpoch"`
	// EmergencyMaxPauseDuration caps any guardian pause (must be <= MaxAllowedEmergencyPauseDuration).
	EmergencyMaxPauseDuration time.Duration `json:"emergencyMaxPauseDuration"`
	// EmergencyCooldown prevents rolling permanent pauses on the same target.
	EmergencyCooldown time.Duration `json:"emergencyCooldown"`
	// AllowedEmergencyTargets restricts which non-governance operational surfaces may be paused.
	AllowedEmergencyTargets []string `json:"allowedEmergencyTargets"`
}

// DefaultConfig returns a balanced, test-friendly HIP-1352 governance configuration.
func DefaultConfig() GovernanceConfig {
	return GovernanceConfig{
		VotingDelayEpochs:         1,
		VotingPeriodEpochs:        5,
		ProposalThreshold:         100,
		QuorumBps:                 4000, // 40%
		CriticalSupermajorityBps:  6667, // 66.67%
		TimelockDelay:             5 * time.Second,
		CriticalTimelockDelay:     10 * time.Second,
		TimelockGracePeriod:       1 * time.Hour,
		TreasuryMaxPerProposal:    250_000,
		TreasuryMaxPerEpoch:       500_000,
		EmergencyMaxPauseDuration: 6 * time.Hour,
		EmergencyCooldown:         12 * time.Hour,
		AllowedEmergencyTargets:   []string{"inference_routing", "model_ingest"},
	}
}

// ProposalRequest is a proposer-signed submission to create a new proposal.
type ProposalRequest struct {
	Proposer    string           `json:"proposer"`
	Title       string           `json:"title"`
	Description string           `json:"description"`
	Actions     []ProposalAction `json:"actions"`
	Salt        string           `json:"salt"`
	Signature   string           `json:"signature"`
}

// Proposal records a governance proposal and its full lifecycle metadata.
type Proposal struct {
	ID              string           `json:"id"`
	Proposer        string           `json:"proposer"`
	Title           string           `json:"title"`
	Description     string           `json:"description"`
	DescriptionHash string           `json:"descriptionHash"`
	Actions         []ProposalAction `json:"actions"`
	ActionsHash     string           `json:"actionsHash"`
	Salt            string           `json:"salt"`
	Critical        bool             `json:"critical"`
	SnapshotEpoch   uint64           `json:"snapshotEpoch"`
	StartEpoch      uint64           `json:"startEpoch"`
	EndEpoch        uint64           `json:"endEpoch"`
	SnapshotSupply  uint64           `json:"snapshotSupply"`
	CreatedAt       time.Time        `json:"createdAt"`
	ForVotes        uint64           `json:"forVotes"`
	AgainstVotes    uint64           `json:"againstVotes"`
	AbstainVotes    uint64           `json:"abstainVotes"`
	VoterCount      int              `json:"voterCount"`
	State           ProposalState    `json:"state"`
	OperationID     string           `json:"operationId,omitempty"`
	QueuedAt        *time.Time       `json:"queuedAt,omitempty"`
	ETA             *time.Time       `json:"eta,omitempty"`
	ExecutedAt      *time.Time       `json:"executedAt,omitempty"`
	CanceledAt      *time.Time       `json:"canceledAt,omitempty"`
	Signature       string           `json:"signature"`
}

// SignedBallot is an EIP-712 secp256k1 signed vote cast by an authorized voter.
type SignedBallot struct {
	ProposalID    string      `json:"proposalId"`
	Voter         string      `json:"voter"`
	Support       VoteSupport `json:"support"`
	SnapshotEpoch uint64      `json:"snapshotEpoch"`
	Nonce         uint64      `json:"nonce"`
	Reason        string      `json:"reason,omitempty"`
	Signature     string      `json:"signature"`
}

// VoteReceipt records an accepted vote and its snapshot weight.
type VoteReceipt struct {
	ProposalID    string      `json:"proposalId"`
	Voter         string      `json:"voter"`
	Support       VoteSupport `json:"support"`
	Weight        uint64      `json:"weight"`
	SnapshotEpoch uint64      `json:"snapshotEpoch"`
	Epoch         uint64      `json:"epoch"`
	Timestamp     time.Time   `json:"timestamp"`
	Signature     string      `json:"signature"`
}

// EmergencyPauseRequest is a guardian-signed request to pause a bounded operational target.
type EmergencyPauseRequest struct {
	Guardian  string        `json:"guardian"`
	Target    string        `json:"target"`
	Duration  time.Duration `json:"duration"`
	Reason    string        `json:"reason"`
	Nonce     uint64        `json:"nonce"`
	Signature string        `json:"signature"`
}

// PauseState tracks an active or recently expired bounded emergency pause.
type PauseState struct {
	Target          string    `json:"target"`
	Guardian        string    `json:"guardian"`
	Reason          string    `json:"reason"`
	StartedAt       time.Time `json:"startedAt"`
	ExpiresAt       time.Time `json:"expiresAt"`
	CooldownUntil   time.Time `json:"cooldownUntil"`
	ManuallyCleared bool      `json:"manuallyCleared"`
}

// PowerCheckpoint records a voter's power at a specific epoch.
type PowerCheckpoint struct {
	Epoch uint64 `json:"epoch"`
	Power uint64 `json:"power"`
}

// TreasuryDisbursement records an executed timelocked treasury payout.
type TreasuryDisbursement struct {
	ProposalID string    `json:"proposalId"`
	Recipient  string    `json:"recipient"`
	Amount     uint64    `json:"amount"`
	Memo       string    `json:"memo"`
	Epoch      uint64    `json:"epoch"`
	ExecutedAt time.Time `json:"executedAt"`
}

// GenesisState captures the deterministic initial state of a DAO for replay and forking.
type GenesisState struct {
	ProtocolVersion string                      `json:"protocolVersion"`
	Domain          EIP712Domain                `json:"domain"`
	Config          GovernanceConfig            `json:"config"`
	GenesisTime     time.Time                   `json:"genesisTime"`
	InitialEpoch    uint64                      `json:"initialEpoch"`
	ProtocolVerTag  string                      `json:"protocolVerTag"`
	TreasuryBalance uint64                      `json:"treasuryBalance"`
	InitialVoters   map[string]uint64           `json:"initialVoters"`
	Guardians       []string                    `json:"guardians"`
	Parameters      map[string]ParameterSpec    `json:"parameters"`
	Verifiers       map[string]VerifierStandard `json:"verifiers"`
	Models          map[string]ModelEntry       `json:"models"`
}

// RecordEvent is a single immutable, hash-chained entry in the replayable governance log.
type RecordEvent struct {
	Seq        uint64          `json:"seq"`
	EventType  string          `json:"eventType"`
	Epoch      uint64          `json:"epoch"`
	Timestamp  time.Time       `json:"timestamp"`
	Actor      string          `json:"actor"`
	Payload    any             `json:"payload"`
	PrevHash   string          `json:"prevHash"`
	RecordHash string          `json:"recordHash"`
	StateRoot  string          `json:"stateRoot"`
}

// StateSnapshot represents the deterministic current state of the DAO.
type StateSnapshot struct {
	ProtocolVersion string                      `json:"protocolVersion"`
	Domain          EIP712Domain                `json:"domain"`
	CurrentEpoch    uint64                      `json:"currentEpoch"`
	CurrentTime     time.Time                   `json:"currentTime"`
	ProtocolVerTag  string                      `json:"protocolVerTag"`
	TreasuryBalance uint64                      `json:"treasuryBalance"`
	TotalSupply     uint64                      `json:"totalSupply"`
	Parameters      map[string]ParameterSpec    `json:"parameters"`
	Verifiers       map[string]VerifierStandard `json:"verifiers"`
	Models          map[string]ModelEntry       `json:"models"`
	Guardians       []string                    `json:"guardians"`
	ActivePauses    map[string]PauseState       `json:"activePauses"`
	Disbursements   []TreasuryDisbursement      `json:"disbursements"`
	ProposalCount   int                         `json:"proposalCount"`
	RecordCount     int                         `json:"recordCount"`
	LastRecordHash  string                      `json:"lastRecordHash"`
	StateRoot       string                      `json:"stateRoot"`
}

// ForkBundle is a portable, cryptographically signed export of a DAO's genesis,
// current state, voter checkpoints, and full replayable governance log so any
// community operator can fork without Hanzo infrastructure.
type ForkBundle struct {
	ProtocolVersion string                       `json:"protocolVersion"`
	ExportedAt      time.Time                    `json:"exportedAt"`
	SourceDomain    EIP712Domain                 `json:"sourceDomain"`
	Genesis         GenesisState                 `json:"genesis"`
	Snapshot        StateSnapshot                `json:"snapshot"`
	VoterBalances   map[string]uint64            `json:"voterBalances"`
	Records         []RecordEvent                `json:"records"`
	BundleDigest    string                       `json:"bundleDigest"`
	Exporter        string                       `json:"exporter"`
	Signature       string                       `json:"signature"`
}

// NegativeRegimeResult documents an honest boundary/adversarial regime trial.
type NegativeRegimeResult struct {
	Name        string  `json:"name"`
	Description string  `json:"description"`
	Trials      int     `json:"trials"`
	Rejected    int     `json:"rejected"`
	Passed      bool    `json:"passed"`
	RejectionRt float64 `json:"rejectionRate"`
	Detail      string  `json:"detail"`
}
