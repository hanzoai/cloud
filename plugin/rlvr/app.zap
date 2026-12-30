# Generated from typed ops. Do not edit.
# Every struct and method below is derived from one op's In and Out, and
# every offset from the layout the op-call plane encodes against.

package rlvr

struct CreditsOut {
    ContributorID        text        @0
    OrgID                text        @8
    RecipientAddress     text        @16
    TotalCreditWei       text        @24
    PendingCreditWei     text        @32
    FinalizedCreditWei   text        @40
    VerifiedRolloutCount i64         @48
    SpotCheckedCount     i64         @56
    Epochs               list<bytes> @64
    SignedAt             text        @72
    SignatureAlg         text        @80
    SignatureDomain      text        @88
    LedgerPublicKeyB64   text        @96
    LedgerSignatureB64   text        @104
}

struct EpochProofIn {
    ID        text @0
    Recipient text @8
}

struct EpochProofOut {
    EpochID             u64        @0
    ChainID             u64        @8
    ContractPlaceholder text       @16
    RecipientAddress    text       @24
    AmountWei           text       @32
    LeafIndex           i64        @40
    Leaf                text       @48
    Proof               list<text> @56
    Root                text       @64
}

struct EpochsOut {
    ActiveEpochID u64         @0
    Data          list<bytes> @8
    Total         i64         @16
}

struct HealthOut {
    OK        bool @0
    Subsystem text @8
    Status    text @16
}

struct LeaseTaskIn {
    NodeID           text @0
    Domain           text @8
    PreferredModelID text @16
    WalletAddress    text @24
}

struct LeaseTaskOut {
    LeaseID        text @0
    TaskID         text @8
    Domain         text @16
    Prompt         text @24
    PinnedModelID  text @32
    PinnedModelSHA text @40
    EpochID        u64  @48
    IssuedAt       text @56
    ExpiresAt      text @64
    SigningDomain  text @72
}

struct SealEpochOut {
    SealedEpoch bytes @0
    NextEpochID u64   @8
}

struct StatusOut {
    OK                   bool        @0
    Status               text        @8
    Subsystem            text        @16
    ActiveEpochID        u64         @24
    PinnedCheckpoints    list<bytes> @32
    VerifierPolicy       bytes       @40
    ActiveContributors   i64         @48
    VerifiedRollouts     i64         @56
    ActiveLeases         i64         @64
    SealedEpochs         i64         @72
    TaskPoolSize         i64         @80
    StakeOracleMode      text        @88
    StakeContract        text        @96
    SettlementConfigured bool        @104
    TotalCreditsWei      text        @112
}

struct SubmitRolloutIn {
    LeaseID         text @0
    NodeID          text @8
    PublicKeyB64    text @16
    SignatureAlg    text @24
    SignatureB64    text @32
    ModelSHA        text @40
    ReasoningTrace  text @48
    FinalAnswer     text @56
    VerifierWitness text @64
    StakeAmount     f64  @72
    WalletAddress   text @80
}

struct SubmitRolloutOut {
    RolloutID         text @0
    LeaseID           text @8
    TaskID            text @16
    EpochID           u64  @24
    Verified          bool @32
    PromotionState    text @40
    SpotCheckRequired bool @48
    SpotCheckSeed     text @56
    ReceiptDigest     text @64
    WitnessSHA256     text @72
    RecipientAddress  text @80
    StakeEffective    f64  @88
    StakeMultiplier   f64  @96
    CreditAwardedWei  text @104
    VerifiedAt        text @112
}

interface rlvr {
    # Returns the authenticated contributor's ML-DSA-65 signed PoAI credit
    # balance, verified rollout count, and pending vs finalized epoch breakdown.
    getRLVRCredits() returns (rep: CreditsOut)
    # Returns the Solidity-compatible Keccak-256 Merkle inclusion proof
    # for a sealed PoAI epoch and recipient address.
    getRLVREpochProof(req: EpochProofIn) returns (rep: EpochProofOut)
    # Reports liveness of the isolated /v1/rlvr task broker subsystem.
    getRLVRHealth() returns (rep: HealthOut)
    # Returns public broker health, active epoch ID, pinned Zen 8
    # checkpoints, deterministic verifier policy, and verified rollout counts.
    getRLVRStatus() returns (rep: StatusOut)
    # Issues a time-bounded, pull-only verifiable RLVR task lease for an
    # authenticated contributor, returning 204 No Content when no eligible tasks
    # remain in the active epoch.
    leaseRLVRTask(req: LeaseTaskIn) returns (rep: LeaseTaskOut)
    # Returns all sealed and active PoAI settlement epochs.
    listRLVREpochs() returns (rep: EpochsOut)
    # Seals the active PoAI epoch into a Keccak-256 Merkle root and opens
    # the next epoch (SuperAdmin only).
    sealRLVREpoch() returns (rep: SealEpochOut)
    # Verifies a contributor's ML-DSA-65 signed hanzo-rlvr-submit-v2
    # rollout receipt, checks lease validity, pinned checkpoint SHA, node_id key
    # binding, replay protection, and deterministic answer correctness, quarantines
    # the rollout for offline hanzo-gate review, and awards PoAI credit via the
    # server-side StakeOracle.
    submitRLVRRollout(req: SubmitRolloutIn) returns (rep: SubmitRolloutOut)
}

# ---------------------------------------------------------------------
# 8 op(s) here. What follows is what this schema does not carry.
#
# opaque (5) — crosses, arrives without its name:
#   CreditsOut.Epochs  rlvr.EpochCreditBreakdown (list element)
#   EpochsOut.Data  rlvr.EpochSummary (list element)
#   SealEpochOut.SealedEpoch  rlvr.EpochSummary
#   StatusOut.PinnedCheckpoints  rlvr.PinnedCheckpoint (list element)
#   StatusOut.VerifierPolicy  rlvr.VerifierPolicy
