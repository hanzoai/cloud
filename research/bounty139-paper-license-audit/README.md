# Bounty #39 — Requirement 1: Paper & License Audit

Research-only deliverable against `hanzoai/cloud` issue #39, acceptance contract
requirement **1/6 (Paper & License Audit)**. This is deliberately scoped to the
audit only; it does **not** overlap the verification implementation in PR #52.

## 1. Primary sources (verified reachable 2026-11-30)

| Source | Link | What it provides |
|---|---|---|
| SLSA v1.2 spec (tracks) | https://slsa.dev/spec/v1.2/tracks | Build/Source tracks, provenance model, `source_revision` + toolchain + digest concepts |
| SLSA reference repo | https://github.com/slsa-framework/slsa | Spec source, schema, requirements docs |
| Sigstore Cosign | https://github.com/sigstore/cosign | Artifact signing/verification, keyless + transparency log |

All three links returned HTTP 200 / valid API metadata during preparation.

## 2. Design summary (from primary sources, not assembled from secondary claims)

- **SLSA v1.2** defines *provenance* as attested metadata describing *what entity built
  an artifact, by which process, and from which inputs*. The Build track scales
  trustworthiness of that provenance across levels; higher levels add tamper
  protection for provenance and artifact. Verification compares an artifact's
  actual provenance against consumer-defined expectations (`verifying-artifacts`).
- **Cosign** makes signatures "invisible infrastructure" for OCI containers and other
  artifacts, supports keyless signing via Sigstore and records signatures in a
  transparency log (Rekor), enabling verification without long-lived key management.
- Together they cover the issue's four target fields: `source_revision` (SLSA source
  track / provenance), toolchain & runtime digest (SLSA build provenance), and output
  artifact digest (Cosign signature over the artifact digest).

## 3. License compatibility audit

| Component | License (as reported by GitHub API / repo LICENSE) | Production-merge compatibility |
|---|---|---|
| `hanzoai/cloud` (this repo) | dual **Apache-2.0 OR MIT** (root `LICENSE` verified: "licensed under either of Apache License 2.0 ... or MIT ... at your option") | reference baseline |
| `sigstore/cosign` | **Apache-2.0** | ✅ compatible — same license family; Apache-2.0 includes an express patent grant (§3) |
| `slsa-framework/slsa` | GitHub API `license.spdx_id = NOASSERTION` (reported as "Other"); no explicit license line found on the fetched `/spec/v1.2/tracks` page | ⚠️ **needs maintainer confirmation** — see §4 |

**Conclusion for a clean-room / research-only path**: because Cosign is Apache-2.0
and this repo is Apache-2.0 OR MIT, an implementation that *re-implements the
verification behaviour* rather than copying source can be merged under Apache-2.0
without license conflict. The SLSA **specification** is normative documentation; the
provenance *format* is derived from the published spec/schema. Its repo metadata is
`NOASSERTION`, so this audit does **not** claim a specific SPDX license for SLSA
source code — that determination is explicitly left to maintainers.

## 4. Patent / restriction note

- Apache-2.0 (Cosign, and this repo's option A) contains an express patent grant and
  patent-retaliation clause (§3) — favorable for production merge.
- MIT (this repo's option B) has no explicit patent clause.
- No CLA or additional patent restriction was found in the fetched `hanzoai/cloud`
  root LICENSE text.
- **Open question for maintainers**: confirm the intended SPDX license of
  `slsa-framework/slsa` spec source, and confirm whether referencing the SLSA
  provenance schema in a clean-room implementation requires attribution beyond a
  documentation link.

## 5. Falsifiable statement & limits

- Claim: "Requirement 1 is satisfiable by a research-only report; the two executable
  dependencies (Cosign, this repo) are license-compatible for production merge; the
  only unresolved item is SLSA spec-source SPDX classification."
- This claim is falsifiable by pointing to an Apache-2.0-incompatible term in Cosign,
  a CLA/patent restriction in this repo, or an explicit restrictive license on SLSA
  spec source. None was found in the sources checked above.
- Limits: this audit reflects metadata and license text retrieved on 2026-11-30. It
  is not legal advice and does not substitute for maintainer/legal sign-off.

## 6. Out of scope (intentionally)

Implementation code, baselines (req 2), measurements (req 6), and the SLSA/Cosign
verification harness in PR #52 are out of scope for this requirement-1 audit.
