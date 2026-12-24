# Generated from typed ops. Do not edit.
# Every struct and method below is derived from one op's In and Out, and
# every offset from the layout the op-call plane encodes against.

package node

struct callNodeIn {
    ID             text  @0
    Command        text  @8
    Params         bytes @16
    TimeoutMs      i64   @24
    IdempotencyKey text  @32
}

struct invokeView {
    OK      bool  @0
    Payload bytes @8
    Code    text  @16
    Message text  @24
}

struct nodesView {
    Nodes list<bytes> @0
}

struct siAtHomeBindIn {
    NodeID        text @0
    WalletAddress text @8
}

struct siAtHomeBindOut {
    NodeID             text @0
    WalletAddress      text @8
    PairingURI         text @16
    SettlementContract text @24
    ChainID            u64  @32
    BoundAt            text @40
}

struct siAtHomeEvoCommitIn {
    NodeID              text @0
    Recipient           text @8
    ParentEpochID       u64  @16
    BaseBackboneSHA256  text @24
    ParentDeltaSHA256   text @32
    DeltaSHA256         text @40
    ExpertDiffCount     u32  @48
    L2NormMicro         u32  @52
    CosineTrustBPS      i16  @56
    OrthoLeakPPM        u32  @60
    VerifierReceiptHash text @64
    PQAttestationHash   text @72
    ExpectedDigest      text @80
}

struct siAtHomeEvoCommitOut {
    ContributionDigest text @0
    RegistryContract   text @8
    ParentEpochID      u64  @16
    Accepted           bool @24
}

struct siAtHomeMarketRatesOut {
    Schema                        text @0
    Protocol                      text @8
    ChainID                       u64  @16
    GPUUSDPerVRAMGBHr             f64  @24
    CPUUSDPerCoreHr               f64  @32
    NPUUSDPerDeviceHr             f64  @40
    RAMUSDPerGBHr                 f64  @48
    StorageUSDPerGBDay            f64  @56
    DiskIOUSDPerTB                f64  @64
    BandwidthUSDPerGB             f64  @72
    FalsificationToDiscoveryRatio f64  @80
}

struct siAtHomeReceiptIn {
    NodeID                 text @0
    Recipient              text @8
    WalletAddress          text @16
    WorkClass              i64  @24
    ModelSHA256            text @32
    InputDigest            text @40
    OutputDigest           text @48
    VerifiedTokens         u64  @56
    VerifiedRolloutsPassed u32  @64
    SpotCheckSeed          text @72
    SpotCheckPassed        bool @80
    PQAttestationHash      text @88
    ExpectedDigest         text @96
}

struct siAtHomeReceiptOut {
    ReceiptDigest      text @0
    RewardMicroUnits   u64  @8
    WorkClass          i64  @16
    WorkClassTag       text @24
    SettlementContract text @32
    Accepted           bool @40
}

struct siAtHomeStatusOut {
    Protocol              text  @0
    ChainID               u64   @8
    Contracts             bytes @16
    Subspace              bytes @24
    BoundNodes            u64   @32
    SettledReceipts       u64   @40
    EvoContributions      u64   @48
    TotalRewardMicroUnits u64   @56
}

interface node {
    # Returns the caller org's currently connected bot nodes: what each one
    # calls itself, the platform it runs on, its agent version, when its socket was
    # established, and the capabilities and commands it reported.
    # Only this org's nodes are listed — the org is half of every key in the table it
    # reads — and only nodes attached to THIS replica, because the list is of live
    # sockets rather than of registrations. The capability and command lists are the
    # node's own self-report: useful to show, never load-bearing, because what a node
    # may actually be asked to do is decided at the socket against the deployment's
    # allowlist.
    get_node() returns (rep: nodesView)
    # Returns the canonical HIP-0310 §6.1 hanzo-open-ai-market-rates/v1
    # 7-resource reference rate schedule used by SI @ Home nodes and PoUI verifiers.
    # Safe for anonymous read.
    get_node_si_at_home_market_rates() returns (rep: siAtHomeMarketRatesOut)
    # Returns the HIP-0310 / ZIP-0095 SI @ Home & Uniform-Subspace Evo
    # public relay status, canonical Hanzo Mainnet (chainID 36963) contract addresses,
    # uniform-subspace invariants, and live aggregate counters. Safe for anonymous read.
    get_node_si_at_home_status() returns (rep: siAtHomeStatusOut)
    # Asks one of the caller org's connected machines to execute a declared
    # command (such as computer control, browser proxy, or local MCP tool call) and
    # returns the node's JSON answer. Projected into POST /v1/mcp so mobile apps,
    # cloud agents, and third-party MCP clients can control linked machines securely
    # under the caller's IAM-validated organization.
    post_node_by_id_call(req: callNodeIn) returns (rep: invokeView)
    # Validates a node identifier and public payout wallet address (0x 40-hex
    # EVM or hanzo1... Bech32, rejecting private keys, mnemonics, and whitespace), records
    # the binding on the relay, and returns a QR pairing URI for PouiSettlement.
    post_node_si_at_home_bind(req: siAtHomeBindIn) returns (rep: siAtHomeBindOut)
    # Validates a Uniform-Subspace Evo contribution (zero routed-expert
    # diffs, orthogonal leak <= 10 ppm, cosine trust >= 2500 bps, valid node ID, 20-byte
    # EVM recipient, non-zero hashes), computes its exact 241+N byte SHA-256 digest
    # matching EvoEpochRegistry.sol and hanzod byte-for-byte, and rejects duplicate
    # replays with 409 Conflict.
    post_node_si_at_home_evo_commit(req: siAtHomeEvoCommitIn) returns (rep: siAtHomeEvoCommitOut)
    # Validates a Proof-of-Useful-Intelligence (PoUI) work receipt,
    # computes its canonical SHA-256 PouiReceiptDomain digest matching PouiSettlement.sol
    # and hanzod byte-for-byte, rejects duplicate replays with 409 Conflict, and accounts
    # the deterministic capped $AI micro-unit reward.
    post_node_si_at_home_receipts(req: siAtHomeReceiptIn) returns (rep: siAtHomeReceiptOut)
}

# ---------------------------------------------------------------------
# 7 op(s) here. What follows is what this schema does not carry.
#
# opaque (3) — crosses, arrives without its name:
#   nodesView.Nodes  node.nodeView (list element)
#   siAtHomeStatusOut.Contracts  node.siAtHomeContractsView
#   siAtHomeStatusOut.Subspace  node.siAtHomeSubspaceView
#
# renamed (5) — spelled differently here than on every other surface:
#   get_node_si-at-home_market-rates  ->  get_node_si_at_home_market_rates
#   get_node_si-at-home_status  ->  get_node_si_at_home_status
#   post_node_si-at-home_bind  ->  post_node_si_at_home_bind
#   post_node_si-at-home_evo_commit  ->  post_node_si_at_home_evo_commit
#   post_node_si-at-home_receipts  ->  post_node_si_at_home_receipts
