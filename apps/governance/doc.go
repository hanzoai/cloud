// Package governance is the canonical per-org governance surface for HIP-1352.
//
// It gives an organization a multi-party DAO over a small allowlisted set of
// noncritical integer parameters. The signing model has two explicit layers:
// creating the DAO once requires an org admin principal for the caller org
// (IAM's org-admin bit, checked only at genesis) together with Ed25519
// signatures from every founding member over the genesis document. After
// genesis, authority comes only from Ed25519 signatures made by the recorded
// DAO members: proposals, votes and emergency pauses are signed member actions,
// while queue and execute are permissionless keeper calls that can only advance
// an already-authorized proposal through its voting period and timelock. No
// org-admin or platform-admin flag grants post-genesis DAO authority, and no
// permanent Hanzo-admin override exists here.
//
// The surface holds no treasury custody and performs no treasury writes. Only
// the parameter allowlist in rules.go can ever be changed. Membership, weights,
// voting rules and timelock rules are immutable in v1, so there is no
// delegation, flash-loan or weight-mutation attack surface.
//
// Every mutation appends a SHA-256 hash-chained record containing the signed
// evidence. Replay verifies the chain, signatures, windows, quorum, threshold,
// timelock and emergency bounds. See research/hip-1352-governance/SPEC.md for
// the versioned profile, trust boundary and documented limits.
package governance
