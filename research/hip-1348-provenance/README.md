# Verifiable Agent-Produced Artifacts (SLSA v1.2 + Sigstore Cosign) — HIP-1348 Research & Reference Harness (`hanzoai/cloud#39`)

**Issue**: [hanzoai/cloud#39](https://github.com/hanzoai/cloud/issues/39) (`bounty`, `research`, `security`, `triaged`)  
**Umbrella HIP**: [HIP-1348: Reliable, Economical and Verifiable AI Infrastructure](https://hips.hanzo.ai/docs/hip-1348-reliable-economical-and-verifiable-ai-infrastructure/)  
**Baseline Commit**: `2776234d64642febfe7dfa6efe2dd9c94fbfc065` (`hanzoai/cloud` `main`)  
**Packages**: [`research/hip-1348-provenance`](./) · [`cmd/bench`](./cmd/bench)  
**Raw Measured Artifact**: [`results.json`](./results.json)  
**License**: `Apache-2.0 OR MIT` (zero new external Go dependencies; `go.mod` and `go.sum` untouched)

---

## 1. Paper & License Audit

| Primary Reference | Upstream Repository / Spec | Verified License | Release / Snapshot | Compatibility |
| --- | --- | --- | --- | --- |
| **SLSA v1.2 Tracks & Build Provenance v1** | [slsa.dev/spec/v1.2/tracks](https://slsa.dev/spec/v1.2/tracks) · [slsa-framework/slsa](https://github.com/slsa-framework/slsa) | Apache-2.0 (OpenSSF / Linux Foundation spec) | v1.2 (pushed 2026-12-07) | Compatible; clean-room data model |
| **Sigstore Cosign** | [sigstore/cosign](https://github.com/sigstore/cosign) | `Apache-2.0` | `v3.1.7` (2026-12-17) | Compatible (explicit Apache-2.0 patent grant) |
| **Sigstore Go SDK** | [sigstore/sigstore-go](https://github.com/sigstore/sigstore-go) | `Apache-2.0` | main (pushed 2026-12-23) | Compatible |
| **in-toto Attestation Statement v1** | [in-toto/attestation](https://github.com/in-toto/attestation) | `Apache-2.0` | v1 (pushed 2026-12-21) | Compatible |
| **DSSE v1 (Dead Simple Signing Envelope)** | [dsse-lf/dsse](https://github.com/dsse-lf/dsse) | `Apache-2.0` | v1 (pushed 2026-12-16) | Compatible |

### Design Summary & Patent / Clean-Room Assessment
- **SLSA v1.2** separates Build Track and Source Track verification while retaining the stable `https://slsa.dev/provenance/v1` predicate wrapped inside an `https://in-toto.io/Statement/v1` envelope. It binds the output artifact digest (`subject[].digest.sha256`) to `buildDefinition` (`externalParameters`, `internalParameters`, `resolvedDependencies`) and `runDetails.builder.id`.
- **Sigstore Cosign (Bundle v0.3)** eliminates static long-lived signing keys by pairing ephemeral ECDSA P-256 keys with short-lived (10-minute) Fulcio OIDC-bound X.509 certificates, DSSE v1 Pre-Authentication Encoding (`DSSEv1 <len(type)> <type> <len(payload)> <payload>`), and RFC 6962 SHA-256 Merkle transparency log inclusion proofs (Rekor) for offline verification after certificate expiry.
- **License & Patent Clearance**: All five upstream projects are Apache-2.0 (which includes an explicit patent grant) under Linux Foundation / OpenSSF governance. This harness is a **clean-room, zero-dependency Go standard-library implementation** (`crypto/ecdsa`, `crypto/ed25519`, `crypto/x509`, `crypto/sha256`, `crypto/subtle`), introducing zero transitive dependency or license surface into `hanzoai/cloud`.

---

## 2. Matched Baselines & Canonical Stack Boundaries

Canonical stack boundaries remain intact: `vfs -> hanzoai/s3 -> visor`, Cloud owning lifecycle and billing, Forge (`git.hanzo.ai`, `forge.Authority`) owning repositories and Actions runs, IAM (`https://hanzo.ai`) issuing OIDC assertions, Enso routing models, Zen generating outputs, and Kai returning structured decisions.

1. **Upstream Baseline (Unsigned SHA-256 Sidecar)**: `VerifyUnsignedSHA256Baseline` verifies only `sha256(artifact) == expectedHex`. It cannot detect storage-level artifact+checksum substitution, tampered `source_revision`, unapproved `toolchain` or `runtime_digest`, untrusted builders, or cross-tenant provenance replay.
2. **Matched Hanzo SLSA v1.2 + Cosign Baselines**:
   - **Keyed mode (`SignBundleKeyed`)**: Ed25519 or ECDSA P-256 DSSE v1 + RFC 6962 Merkle transparency log inclusion proof.
   - **Keyless mode (`SignBundleKeyless`)**: Ephemeral ECDSA P-256 key + Fulcio-style short-lived OIDC X.509 certificate binding Hanzo IAM `issuer`, `audience` (matching `forge.Authority.Audience`), `builder_id` SAN URI, and `tenant_id` extension + RFC 6962 Merkle transparency log inclusion proof.

---

## 3. Falsifiable Hypotheses & Expected Failure Modes

- **H1 (Tamper & Substitution Rejection)**: SLSA v1.2 + Cosign Bundle v0.3 verification achieves **12/12 (100%)** deterministic rejection with typed errors across a 12-vector tamper and unauthorized substitution matrix, versus **1/12 (8.3%)** for unsigned SHA-256 sidecars.
- **H2 (Latency & Concurrency Overhead)**: Fixed cryptographic verification overhead is **< 0.5 ms p50** (and **< 3% total wall-clock overhead** on 16 MB deliverables), scaling cleanly across concurrent multi-tenant verification with zero data races under `go test -race`.
- **H3 (Expected Failure Modes / Non-Goals)**:
  - Provenance does **not** prove semantic correctness or absence of logic bugs in agent-generated code; it proves *what* built the artifact, *from which* `source_revision`, `toolchain`, and `runtime_digest`, and *for which* tenant.
  - A compromised builder host *before* signing can still sign malicious outputs under its own builder identity (mitigated by Visor sandbox isolation, reproducible builds, and builder-ID policy pinning).
  - TOCTOU between verification and execution is prevented only if VFS/S3 consumers fetch by content-addressed digest or verify the exact bytes handed to execution.

---

## 4. Deliverable & Reproducible Commands

All code lives in `research/hip-1348-provenance/` with zero `go.mod` changes:
- `types.go` — in-toto v1, SLSA v1.2 provenance, DSSE v1, Sigstore Bundle v0.3, and Hanzo `DeliverableSpec` (`source_revision`, `toolchain_digest`, `runtime_digest`, `artifact_digest`, `tenant_id`, `forge_origin`, `iam_issuer`, `iam_audience`).
- `dsse.go` — Canonical DSSE PAE, ECDSA P-256 & Ed25519 signing/verification, Fulcio-style ephemeral OIDC X.509 CA, and RFC 6962 SHA-256 Merkle transparency log with offline inclusion-proof verification.
- `verifier.go` — Policy-driven verifier enforcing constant-time digest checks, tlog Merkle proof + checkpoint signature, X.509 chain & integrated-time validity, SLSA v1.2 fields, IAM issuer/audience binding, and strict multi-tenant isolation.
- `provenance_test.go` — Unit tests, 12-vector tamper/substitution matrix, concurrent 8-tenant `-race` isolation test, and Go microbenchmarks.
- `cmd/bench/main.go` — Reproducible CLI generating `results.json`.

### Reproduce Locally
```bash
go vet ./research/hip-1348-provenance/...
go test -v -race ./research/hip-1348-provenance/...
CGO_ENABLED=0 go build ./research/hip-1348-provenance/...
go test -bench=. -benchmem -benchtime=500ms ./research/hip-1348-provenance
go run ./research/hip-1348-provenance/cmd/bench -out research/hip-1348-provenance/results.json
```

---

## 5. Evidence & Safety (12-Vector Tamper & Substitution Matrix)

Measured on `go1.27.3` (`linux/amd64`, 8-vCPU Intel Xeon), `go test -v -race` PASS (0 races, 0 failures):

| Vector | Attack Scenario | Unsigned SHA-256 Baseline | SLSA v1.2 + Cosign | Typed Error |
| --- | --- | --- | --- | --- |
| `V01` | Artifact single-bit flip | Detected | **Rejected** | `ErrArtifactDigestMismatch` |
| `V02` | Unauthorized artifact substitution (storage tamper) | Missed | **Rejected** | `ErrArtifactDigestMismatch` |
| `V03` | `source_revision` commit SHA tamper | Missed | **Rejected** | `ErrSourceRevisionMismatch` |
| `V04` | `toolchain_digest` tamper | Missed | **Rejected** | `ErrToolchainDigestMismatch` |
| `V05` | Visor `runtime_digest` tamper | Missed | **Rejected** | `ErrRuntimeDigestMismatch` |
| `V06` | DSSE ECDSA signature bit-flip | Missed | **Rejected** | `ErrSignatureInvalid` |
| `V07` | DSSE `payloadType` confusion attack | Missed | **Rejected** | `ErrSignatureInvalid` |
| `V08` | Rogue CA / untrusted signer substitution | Missed | **Rejected** | `ErrCertificateInvalid` |
| `V09` | Expired ephemeral OIDC cert at tlog time | Missed | **Rejected** | `ErrCertificateInvalid` |
| `V10` | Cross-tenant provenance replay (Tenant B -> A) | Missed | **Rejected** | `ErrTenantIsolationViolation` |
| `V11` | RFC 6962 Merkle inclusion proof tamper | Missed | **Rejected** | `ErrTlogProofInvalid` |
| `V12` | Unauthorized builder-ID downgrade | Missed | **Rejected** | `ErrBuilderUnauthorized` |

**Result**: Unsigned baseline **1/12 (8.3%)** vs. SLSA v1.2 + Cosign **12/12 (100%)**.

---

## 6. Measurements & HIP-1348 Status Update

### Raw Latency & Overhead (`results.json`, 2026-12-24T01:05:56Z)

| Payload Size | Unsigned SHA-256 Verify (p50) | Keyed Ed25519 Verify (p50) | Keyless P-256 + Fulcio + Rekor Verify (p50 / p99) | Keyless Sign (p50) | Bundle Size |
| --- | ---: | ---: | ---: | ---: | ---: |
| **1 KB** | 0.84 µs | 122.87 µs | **237.92 µs** / 365.65 µs | 359.15 µs | 4,040 B |
| **64 KB** | 42.55 µs | 165.56 µs | **286.97 µs** / 447.56 µs | 537.03 µs | 4,383 B |
| **1 MB** | 680.88 µs | 806.14 µs | **932.66 µs** / 1,155.05 µs | 1,299.68 µs | 4,383 B |
| **16 MB** | 10,930.99 µs | 11,043.15 µs | **11,226.93 µs** / 11,439.06 µs | 11,681.17 µs | 4,251 B |

### Concurrency Scaling (64 KB Keyless Verification, 0 errors)

| Goroutines | Total Ops | Elapsed | Throughput |
| ---: | ---: | ---: | ---: |
| 1 | 250 | 74.51 ms | 3,355.29 ops/s |
| 4 | 1,000 | 84.05 ms | 11,897.13 ops/s |
| 8 | 2,000 | 104.25 ms | **19,184.23 ops/s** (5.72x) |
| 16 | 4,000 | 227.20 ms | 17,605.77 ops/s |

### Go Microbenchmarks (`go test -bench=. -benchmem`)
- `BenchmarkUnsignedSHA256_64KB-8`: `43,141 ns/op`, `128 B/op`, `2 allocs/op`
- `BenchmarkVerifyKeyedEd25519_64KB-8`: `166,859 ns/op`, `10,632 B/op`, `51 allocs/op`
- `BenchmarkVerifyKeylessP256_64KB-8`: `283,234 ns/op`, `19,468 B/op`, `165 allocs/op`
- `BenchmarkSignKeylessP256_64KB-8`: `611,083 ns/op`, `107,072 B/op`, `2,357 allocs/op`

### HIP-1348 Integration Recommendation
- **Status against HIP-1348**: Research contract **6/6 complete** (H1 and H2 confirmed).
- **Recommended Implementation Path**:
  1. Emit a ~4.3 KB `SigstoreBundle` sidecar (`<artifact>.sigstore.json`) from Hanzo Factory Actions runners (`forge/runner.go`) at build completion, binding `forge.Authority` (`Issuer`, `Audience`, `Origin`), `source_revision`, `toolchain_digest`, `runtime_digest`, and `tenant_id`.
  2. Store bundles alongside content-addressed deliverable blobs in `hanzoai/s3` (no second state store in `forge/`).
  3. Enforce `VerifyBundle` at Cloud deployment/promotion gates (`/v1/deploy`, `/v1/functions`) before executing or publishing any agent-produced deliverable.
