# Permissionless x402 Payments and Provider Settlement — HIP-1350 Reference Implementation & Benchmark (`hanzoai/cloud#16`)

**Issue**: [hanzoai/cloud#16](https://github.com/hanzoai/cloud/issues/16) (`p0`, `bounty`, `hip-1350`, `payments`, `decentralized`)  
**Package**: [`apps/x402`](../../apps/x402) (`quote.go`, `facilitator.go`, `reconcile_facilitator.go`, `permissionless_test.go`)  
**Raw Measured Artifact**: [`results.json`](./results.json)  
**License**: `Apache-2.0 OR MIT` (zero new external Go dependencies; `go.mod` / `go.sum` untouched)

> **Financial Safety Notice**: All verification and benchmark runs use testnet-only parameters (`eip155:84532`, Base Sepolia). Security-critical settlement contracts and live mainnet facilitator keys require external audit and explicit financial approval before holding real funds.

---

## 1. Protocol Invariants & Architecture

Extends the canonical `apps/x402` subsystem and reuses `hanzo.ai/commerce/payment/x402` (`protocol.Facilitator`, `protocol.Remote`, `protocol.Sign`, `protocol.Verify`, `protocol.InWindow`) so an agent pays an independent inference provider in a stablecoin **without registering with Hanzo or giving the provider custody of the wallet**:

1. **Signed Exact Price Quotes (`apps/x402/quote.go`)**:
   - Providers issue time-bounded `Quote` commitments (`x402-quote/v1`) binding `quoteId`, `resource`, `model`, `network` (CAIP-2), `asset` (ERC-3009 contract), EIP-712 domain (`assetName`, `assetVersion`), exact atomic `amount`, `payTo`, `issuedAt`, `expiresAt`, and a 32-byte `nonce`.
   - `SignQuote` / `VerifyQuote` use domain-separated Keccak-256 digests (`hanzo:x402:quote:v1:`) and recoverable secp256k1 signatures via `lux.network/geth/crypto`.
   - `BindPaymentToQuote` enforces strict equality across network, asset, recipient, exact amount, EIP-3009 signature recovery, and validity window.
2. **Independent Multi-Facilitator Registry & Durable Replay Guard (`apps/x402/facilitator.go`)**:
   - `FacilitatorRegistry` supports any number of independent x402 v2 facilitators (`protocol.Remote` over HTTP `POST /verify` and `POST /settle`). Existing Circle or ledger facilitators can be registered alongside independent facilitators; none is mandatory.
   - `SQLReplayStore` persists claims, receipts, and reversals on SQLite or PostgreSQL using strict shared-dialect SQL (`$1..$n`, `ON CONFLICT (replay_key) DO NOTHING`).
   - `ReplayKey(network, asset, from, nonce)` binds chain, token contract, payer address, and 32-byte EIP-3009 nonce as the primary key — blocking concurrent duplicate requests (`409 duplicate_in_flight`), sequential replays (`402 replay_detected`), cross-resource replays, cross-replica replays, and **cross-facilitator replays** (Settled on Facilitator A -> replayed on Facilitator B).
   - `PermissionlessGate.Middleware` executes verify-before-serve and settle-after-serve: if inference fails (`HTTP >= 500`), `Settle` is never called and the claim is unclaimed so zero funds move and the payer may retry cleanly.
3. **Verifiable Receipts, Settlement Reversals & Sovereignty Export (`apps/x402/reconcile_facilitator.go`)**:
   - `ReconcileSettlements` queries each independent facilitator's status endpoint (`GET /tx/{txHash}`) and atomically transitions reversed/reorged transactions to `StatusReversed`, deducting them from `ProviderNetAtomic` and recording structured `ReconciliationDiscrepancy` entries.
   - `VerifyReceipt` performs offline, fail-closed verification of a `SettlementRecord` against its `SignedQuote` and `ReceiptDigest`, rejecting unsettled or reversed receipts.
   - `ExportReceiptsJSON` produces a portable `x402-receipts/v1` JSON archive so users and providers can audit, migrate, or fork without Hanzo infrastructure.

---

## 2. Acceptance Matrix

| Scenario | Test | Result |
|---|---|---|
| HTTP 402 -> signed quote -> EIP-3009 auth -> inference -> provider paid (2 independent HTTP facilitators) | `TestPermissionlessTwoIndependentFacilitatorsE2E` | PASS |
| Concurrent (12-goroutine race) & sequential duplicate requests | `TestPermissionlessDuplicateRequests` | PASS |
| Same-facilitator, cross-facilitator (A -> B), cross-resource, and cross-replica durable replay | `TestPermissionlessReplayedSignatures` | PASS |
| Failed inference (`500`) -> zero settlement -> clean retry after recovery | `TestPermissionlessFailedInferenceDoesNotSettle` | PASS |
| Facilitator settlement reversal / reorg -> reconciliation detection, net deduction, fail-closed receipt verify | `TestPermissionlessSettlementReversalAndReconciliation` | PASS |
| Tampered price, attacker-signed quote, expired quote | `TestPermissionlessQuoteTamperingRejected` | PASS |

---

## 3. Five-Dimension HIP-1350 Measurements (Raw from `results.json`)

| Dimension | Metric | Measured Value |
|---|---|---|
| **Cost** | Quoted price / 1M useful tokens (`$0.0025` / 512 tokens) | `$4.8828 / 1M tokens` (`$0.00` Hanzo intermediary fee) |
| **Performance** | Paid requests / completion rate | `40 / 40` (`100%`) |
| **Performance** | Throughput | `167.62 req/s` |
| **Performance** | Quote TTFT (p50 / p95) | `1.296 ms` / `1.708 ms` |
| **Performance** | End-to-end 402->sign->verify->infer->settle (p50 / p95 / p99) | `5.278 ms` / `6.460 ms` / `8.166 ms` |
| **Trust** | Adversarial & fault-injection detection (replay, cross-fac replay, tampered quote, failed inference, reversal) | `5 / 5` (`100%`; `39` confirmed, `1` reversed reconciled) |
| **Decentralization** | Independent HTTP facilitators / Hanzo-free work share | `2` (`fac-alpha: 20`, `fac-beta: 20`) / `100%` Hanzo-free (`0%` Hanzo dependency, no registration, non-custodial) |
| **Sovereignty** | Portable offline-verifiable receipt export (`x402-receipts/v1`) | `31,945 bytes` JSON exported; offline `VerifyReceipt` verified |

---

## 4. Reproduction

```bash
go vet ./apps/x402/...
go test -race -count=1 ./apps/x402/...
X402_WRITE_BENCH=1 go test -race -count=1 -v -run TestHIP1350X402Benchmark ./apps/x402/...
go build ./plugin/x402/...
go test -count=1 ./sdk -run "TestSQLGate|TestTypedRequestGate"
```
