# HIP-1352 governance scorecard - `hanzoai/cloud#19`

Pre-registration: `research/hip-1352-governance/PREREGISTRATION.md`; specification: `SPEC.md`; harness: `scripts/governance_prereg.py`; raw data: `raw_results.json`.

## Decision

**POSITIVE_IMPLEMENTATION_ONLY**

The pre-registered implementation gates pass on a clean tree. This is a test-contract and benchmark receipt for the v1 governance profile, not production authorization.

**Production authorization: NOT_GRANTED.** Requirement from maintainer triage: explicit governance approval, independent audit of timelock/quorum/delegation/replay/treasury/emergency constraints, no live treasury writes, and exact current-main CI and reproducible test receipts before merge. v1 has no treasury custody or treasury writes; the other prerequisites are outside this harness.

## Measured environment and clean-tree receipt

| field | value |
|---|---|
| measured_at_utc | `2026-12-28T06:08:55+00:00` |
| commit | `599dace3` (`599dace343c63bcc1feb98835dcd9be5f1872c49`) |
| dirty | `False` |
| base_ref | `2776234d` |
| go.mod/go.sum changed vs base | `[]` |
| platform | `Windows-10-10.0.19045-SP0` |
| machine / processor | `AMD64` / `Intel64 Family 6 Model 94 Stepping 3, GenuineIntel` |
| go version | `go version go1.27.1 windows/amd64` |
| go env | `{'GOOS': 'windows', 'GOARCH': 'amd64', 'CGO_ENABLED': '0', 'GOWORK': 'off'}` |
| python | `3.12.8` |
| harness elapsed_ms | `140766.8` |
| harness sha256 | `e63a99627dfa9965577570c9ee8f3a8c2acabf76d2718854d76f031fbe7242b4` |

## Pre-registered gates

| gate | measured | status |
|---|---|---|
| tests: top-level passed / total | 18 / 18 | PASS |
| tests: subtests passed / total | 80 / 80 | PASS |
| tests: failed / skipped / not terminal | 0 / 0 / 0 | PASS |
| go test exit code | 0 | PASS |
| benchmarks: 5 samples each | ReplayChain=5, VerifyMemberSignature=5, AppendRecord=5 | PASS |
| license check | `license: 737 modules checked, 11462 source files scanned for the AGPL, 0 denied, 0 to review` (exit 0) | PASS |
| go.mod/go.sum unchanged vs base | `[]` | PASS |
| clean tree (`dirty=false`) | `False` | PASS |

## Contract test receipt

All top-level tests (the contract inventory fixed in the pre-registration):

| top-level test | status | elapsed_s |
|---|---|---:|
| `TestAdminFlagsDoNotGrantGovernanceAuthority` | pass | 0.1000 |
| `TestCrossOrgIsolation` | pass | 0.0300 |
| `TestDeterministicHashesAcrossDatabases` | pass | 0.0800 |
| `TestEmergencyPauseBoundsAndAbuse` | pass | 0.0600 |
| `TestGenesisBoundaryValuesAccepted` | pass | 0.0300 |
| `TestGenesisRequiresOrgAdminAndMemberSignatures` | pass | 0.0300 |
| `TestGenesisValidation` | pass | 0.0400 |
| `TestGovernanceStateSurvivesReopen` | pass | 0.0600 |
| `TestMultiPartyTimelockedParamChange` | pass | 0.0300 |
| `TestOutcomeBoundaryExactness` | pass | 0 |
| `TestProposalValidation` | pass | 0.1000 |
| `TestQueueExecuteStalenessAndDoubleExecution` | pass | 0.0500 |
| `TestRecordCapsAndTimeMath` | pass | 0 |
| `TestReplayRejectsTamperedChains` | pass | 0.0400 |
| `TestRequestsRequireValidatedOrgPrincipal` | pass | 0.0300 |
| `TestStoreContractAndConcurrency` | pass | 0.0200 |
| `TestUseMountsAndShutdown` | pass | 0.0400 |
| `TestVoteValidationAndWeightedOutcomes` | pass | 0.0500 |

Table-driven subtest groups (each subtest is a named case in the committed test source; positive and negative cases are both counted here):

| test function | subtests | passed | failed | skipped |
|---|---:|---:|---:|---:|
| `TestProposalValidation` | 16 | 16 | 0 | 0 |
| `TestOutcomeBoundaryExactness` | 5 | 5 | 0 | 0 |
| `TestEmergencyPauseBoundsAndAbuse` | 9 | 9 | 0 | 0 |
| `TestReplayRejectsTamperedChains` | 17 | 17 | 0 | 0 |
| `TestGenesisValidation` | 33 | 33 | 0 | 0 |

## Benchmark results (measured, `-cpu=1`, `-count=5`)

| benchmark | samples | median ns/op | min ns/op | max ns/op | ops/s (from median) | median B/op | median allocs/op |
|---|---:|---:|---:|---:|---:|---:|---:|
| `BenchmarkReplayChain` | 5 | 708301.00 | 673225.00 | 815457.00 | 1411.83 | 27638.0 | 229 |
| `BenchmarkVerifyMemberSignature` | 5 | 83785.00 | 73605.00 | 84514.00 | 11935.31 | 272.0 | 3 |
| `BenchmarkAppendRecord` | 5 | 4121.00 | 3632.00 | 6650.00 | 242659.55 | 688.0 | 9 |

Raw sample lines are preserved in `raw_results.json` under `benchmarks.benchmarks.<name>.raw_samples`.

## Five-dimension scorecard

| dimension | metric | measured / declared value | status |
|---|---|---|---|
| **Cost** | treasury custody / treasury writes / on-chain gas / token reward | none exist in v1; no funds move | NOT_APPLICABLE_BY_DESIGN |
| **Cost** | local verifier compute for 1,000 replays (illustrative host rate $0.04/vCPU-hr) | 0.708301 CPU-s = $7.87e-06 | MEASURED (derived from median replay; assumption stated) |
| **Performance** | `ReplayChain` (7-record chain incl. Ed25519 checks) | 708301.00 ns/op median, 1411.83 ops/s | MEASURED (CPU, local host) |
| **Performance** | `VerifyMemberSignature` | 83785.00 ns/op median, 11935.31 ops/s | MEASURED (CPU, local host) |
| **Performance** | `AppendRecord` | 4121.00 ns/op median, 242659.55 ops/s | MEASURED (CPU, local host) |
| **Performance** | end-to-end multi-party timelocked change test | 0.0300 s | MEASURED (test wall time) |
| **Trust** | test contract pass rate (top-level + subtests) | 98 / 98 passed; 0 failed; 0 skipped | MEASURED |
| **Trust** | proposal/vote/quorum/timelock/emergency abuse rejections | asserted case-by-case in committed tests; all named cases pass | MEASURED BY TEST CONTRACT |
| **Trust** | tampered/rehashed/reordered/forged record chains rejected by `Replay` | all `TestReplayRejectsTamperedChains` subtests pass; genuine chains replay valid | MEASURED BY TEST CONTRACT |
| **Decentralization** | admin headers grant no DAO authority; validated org principal required | `TestAdminFlagsDoNotGrantGovernanceAuthority`, `TestRequestsRequireValidatedOrgPrincipal` pass | MEASURED BY TEST CONTRACT |
| **Decentralization** | offline replay depends on no Hanzo-operated service | `Replay` is pure Go with exported record views; no network or store call | DESIGN FACT (code-reviewed) |
| **Sovereignty** | export / reopen / deterministic replay / org isolation | `TestGovernanceStateSurvivesReopen`, `TestDeterministicHashesAcrossDatabases`, `TestCrossOrgIsolation` pass | MEASURED BY TEST CONTRACT |
| **Sovereignty** | fork without admin override; versioned profile; Apache-2.0/MIT repo | documented in `SPEC.md` section 11; no new external dependencies | DOCUMENTED / MEASURED |

## What remains unproven / limits (declared before the run)

- **Not production authorization.** Independent security review of timelock/quorum/replay/storage/emergency logic and explicit governance approval are required before production authority or real funds.
- **No external anchoring.** The service operator chooses timestamps and availability and can censor calls or rewrite the unsigned envelope chain with backdated timestamps into a different internally consistent history. Publish `genesisHash`/`headHash` externally and obtain an independent audit if that threat matters.
- **No treasury custody or treasury writes** are implemented; treasury disbursement governance and emergency treasury constraints remain outside v1 and are unmeasured.
- **No network consensus, multi-replica failover, on-chain verification, gas cost, privacy, key recovery, delegation, flash-loan or post-quantum claim** is made. The local store concurrency test is single-process SQLite only.
- **No hardware attestation, economic bond, ZK proof or whole-AI-output proof** is involved; this is a governance and record-replay contract, and cryptographic proofs, hardware attestations and economic incentives are not conflated.
- **The five dimensions are not a token-cost claim.** There is no token sale or settlement; the only cost number is an explicitly labeled compute estimate derived from the median replay benchmark.
- **AI assistance.** This implementation and harness were prepared by an AI assistant. It does not redefine voting rules, authorize treasury spending, or declare its own experiments valid; maintainers and independent reviewers decide acceptance.

## Reproduce

```bash
# from the repository root, on a clean tree
CGO_ENABLED=0 GOWORK=off python scripts/governance_prereg.py --out-dir <temp-dir>
# generated files: <temp-dir>/raw_results.json and <temp-dir>/scorecard.md
CGO_ENABLED=0 GOWORK=off go test -count=1 -v ./apps/governance
CGO_ENABLED=0 GOWORK=off go test -run '^$' -bench '^Benchmark(ReplayChain|VerifyMemberSignature|AppendRecord)$' -benchmem -benchtime=1s -cpu=1 -count=5 ./apps/governance
CGO_ENABLED=0 GOWORK=off go run ./cmd/license ./cmd/cloud ./plugin/...
```
