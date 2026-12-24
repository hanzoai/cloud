# Open Protocol Governance, Treasury and Forkability — HIP-1352 Reference Implementation & Benchmark (`hanzoai/cloud#19`)

**Issue**: [hanzoai/cloud#19](https://github.com/hanzoai/cloud/issues/19) (`p1`, `bounty`, `hip-1352`, `decentralized`, `governance`)  
**Packages**: [`apps/governance`](../../apps/governance) (host-independent `zip` app, Governor + Timelock state machine, replayable record log & fork exporter) · [`cmd/governance-bench`](../../cmd/governance-bench) (acceptance & 5-dimension benchmark CLI)  
**Raw Measured Artifact**: [`results.json`](./results.json)  
**License**: `Apache-2.0 OR MIT` (clean-room pure Go; zero new external Go dependencies; `go.mod` / `go.sum` untouched)

---

## 1. Reference & License Audit

- **OpenZeppelin Governor / TimelockController** (`MIT`): Adopted lifecycle semantics (`Pending -> Active -> Succeeded -> Queued -> Executed / Expired / Defeated`), checkpointed snapshot voting power, `For / Against / Abstain` counting, quorum basis-point threshold, and `operationId`-bound delayed execution with `minDelay` + grace period.
- **Zoo DAO Operating System** (`zoo-apps/papers#2`): Multi-stakeholder parameter, treasury, verifier-standard, and model-registry governance with bounded emergency safeguards and non-custodial community forkability.
- **Clean-Room Implementation**: Written in pure Go (`CGO_ENABLED=0` compatible) reusing only `hanzoai/cloud`'s existing dependencies (`zap-proto.io/zip`, `lux.network/crypto/secp256k1`, `lux.network/log`, `golang.org/x/crypto/sha3`, and Go stdlib).
- **Defensible Proof Boundary**: `VerificationClass = ecdsa_secp256k1_eip712_sha256_hashchain`. Cryptographic guarantees (EIP-712 domain-separated secp256k1 signatures with EIP-2 low-S enforcement + SHA-256 hash-chained state-root replay) are strictly separated from economic governance assumptions (stake distribution, quorum participation) and hardware attestations. Security-critical contracts require external audit before holding real funds.

---

## 2. Core Acceptance Invariant & Architecture

> **Acceptance Criterion (`hanzoai/cloud#19`)**:  
> *A multi-party test DAO changes a noncritical parameter through a timelocked vote; invalid proposals, quorum attacks and emergency-action abuse are rejected by test contracts and replayable governance records.*

1. **No Permanent Hanzo-Admin Override (`apps/governance/governor.go`)**:
   - `ActionAdminOverride` and `AttemptAdminOverride` unconditionally return `ErrAdminOverrideForbidden`. Every parameter change, treasury disbursement, verifier-standard update, model-registry change, and protocol upgrade must pass a checkpointed vote and timelock delay.
2. **Checkpointed Voting & Quorum Protection (`apps/governance/governor.go`, `apps/governance/crypto.go`)**:
   - Proposals bind to `SnapshotEpoch = currentEpoch`. Post-snapshot token minting or flash-loan transfers do not increase voting power (`VotingPowerAt(voter, proposal.SnapshotEpoch)`).
   - Ballots are EIP-712 domain-separated secp256k1 signatures enforcing EIP-2 low-S non-malleability. Double votes (`ErrAlreadyVoted`), zero-weight Sybils (`ErrZeroVotingPower`), and quorum shortfalls (`ErrQuorumNotReached`) are rejected.
   - Critical actions (treasury disbursements, verifier standards, protocol upgrades, guardian revocation, critical parameters) require both quorum and `CriticalSupermajorityBps` (66.67%) plus `CriticalTimelockDelay`.
3. **Bounded Emergency Safeguards (`apps/governance/governor.go`)**:
   - Guardians may only pause explicitly allow-listed non-governance operational surfaces (`inference_routing`, `model_ingest`).
   - Attempting to pause `governance`, `timelock`, `treasury`, or `fork` is rejected (`ErrEmergencyAbuse`).
   - Pauses are strictly duration-capped (`<= EmergencyMaxPauseDuration <= 24h`), auto-expire without manual action, enforce a mandatory cooldown (`EmergencyCooldown`) to block rolling permanent pauses, and can be cleared or revoked by DAO vote.
4. **Hash-Chained Replayable Governance Records (`VerifyAndReplay`)**:
   - Every state transition appends a `RecordEvent` chained via `PrevHash -> RecordHash` and committed to a deterministic `StateRoot`.
   - `VerifyAndReplay(genesis, records)` replays the entire history from genesis in a clean DAO, re-verifying every EIP-712 signature, hash-chain link, and `StateRoot` (`ErrReplayTampered` on any mutation).
5. **Standalone `zip` HTTP Surface (`apps/governance/service.go`)**:
   - Mounts `/v1/governance/*` (`/health`, `/state`, `/proposals`, `/proposals/:id`, `/proposals/:id/vote`, `/proposals/:id/queue`, `/proposals/:id/execute`, `/emergency/pause`, `/records`, `/records/replay`, `/fork/export`, `/fork/verify`) via `zip`'s typed operation registry with zero host imports.

---

## 3. Documented Fork Procedure

Any community operator can fork the DAO without Hanzo infrastructure:

1. **Export**: Call `dao.ExportForkBundle(exporterKey)` (or `GET /v1/governance/fork/export`) to produce a signed `ForkBundle` containing `GenesisState`, current `StateSnapshot`, `VoterBalances`, and the complete hash-chained `Records` log.
2. **Offline Verify**: Call `VerifyForkBundleOffline(bundle)` (or `POST /v1/governance/fork/verify`) with zero network calls to verify `BundleDigest`, exporter EIP-712 signature, full deterministic log replay, and `StateRoot` equality.
3. **Hydrate Independent Fork**: Call `HydrateFromFork(bundle, newDomain)` with a distinct `ChainID` / `VerifyingContract`. This preserves 100% of parameters, treasury balances, verifier standards, model registry entries, guardians, and voter balances while isolating future EIP-712 signatures so parent-chain proposals/ballots cannot be replayed on the fork.

---

## 4. Five-Dimension Measured Results (`results.json`)

Measured via `CGO_ENABLED=0 go run ./cmd/governance-bench -iters 500 -regime-trials 50 -out research/hip-1352-governance/results.json`:

| Dimension | Metric | Measured Value |
| --- | --- | --- |
| **1. Cost** | Measured local CPU / full cycle + replay | `0.002114 s` (`~$0.000000 / 1M tokens` @ $0.05/vCPU-hr) |
| **1. Cost** | Amortized L2 calldata + local verify (100M tokens/proposal) | `$0.000200 / 1M useful tokens` (assuming $0.02/cycle L2 calldata) |
| **2. Performance** | Proposal sign & validate (n=500) | p50 `262.90 µs`, p95 `306.08 µs`, p99 `473.32 µs` (`3,537.27 ops/s`) |
| **2. Performance** | Ballot EIP-712 sign & verify (n=500) | p50 `255.15 µs`, p95 `285.18 µs`, p99 `354.74 µs` (`3,837.73 ops/s`) |
| **2. Performance** | Full timelocked governance cycle (n=500) | p50 `1,107.03 µs`, p95 `1,372.35 µs`, p99 `1,612.76 µs` (`870.42 ops/s`, `100%` completion) |
| **2. Performance** | Deterministic full log replay (n=500) | p50 `935.30 µs`, p95 `1,247.28 µs`, p99 `1,337.38 µs` (`1,035.90 ops/s`) |
| **2. Performance** | Fork export + offline verify + hydrate (n=100) | p50 `2,425.58 µs`, p95 `2,862.44 µs`, p99 `3,266.75 µs` (`401.62 ops/s`) |
| **3. Trust** | Adversarial attack detection & rejection | **14 / 14 (100.0%)** (admin override, invalid proposals, flash loans, double votes, EIP-2 high-S, quorum shortfall, premature timelock, emergency abuse, tampered replay) |
| **4. Decentralization** | Critical functions independent of Hanzo | **6 / 6 (100.0%)**, `hanzoAdminOverridePresent = false` |
| **5. Sovereignty** | Fork export, offline verify, hydration & replay isolation | **100.0% state fidelity**, cross-fork replay blocked, `sourceStateRoot == replayedStateRoot` |

### Negative & Boundary Regimes (50 trials each)

- `quorum_shortfall_minority_capture`: **50 / 50 (100.0%) rejected**
- `flash_loan_post_snapshot_vote`: **50 / 50 (100.0%) rejected**
- `rolling_emergency_pause_cooldown_abuse`: **50 / 50 (100.0%) rejected**

---

## 5. Reproduction

```bash
# Run unit, acceptance, adversarial, replay, fork, HTTP, and 16-goroutine -race tests
go test -race -v -count=1 ./apps/governance/... ./cmd/governance-bench/...

# Verify static CGO_ENABLED=0 tests, vet, and binary build
CGO_ENABLED=0 go test -count=1 ./apps/governance/... ./cmd/governance-bench/...
CGO_ENABLED=0 go vet ./apps/governance/... ./cmd/governance-bench/...
CGO_ENABLED=0 go build -o /dev/null ./cmd/governance-bench

# Regenerate raw HIP-1352 benchmark JSON
CGO_ENABLED=0 go run ./cmd/governance-bench -iters 500 -regime-trials 50 -out research/hip-1352-governance/results.json
```
