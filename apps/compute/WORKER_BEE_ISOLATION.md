# Worker-Bee Isolation: Plane-0 (`corp-private`) vs Plane-1 (`community-oss`)

## Overview

Hanzo Cloud enforces a strict, fail-closed **2-Plane Trust Split** so external community operators running local `hanzod` + `hanzo-vm` worker bees can execute **public OSS CI**, **open research**, and **free-tier sandbox** workloads with **zero access** to corporate/production Hanzo/Lux/Zoo cloud, private org IAM, KMS secrets, private repositories, kubeconfigs, or the internal `.zt` fabric.

## Trust Planes

| Plane | Canonical ID | Transport & Network | Isolation | Eligible Workloads |
| --- | --- | --- | --- | --- |
| **Plane 0** | `corp-private` | IAM-attested prod fleet on `.zt` | Prod fleet / KVM / TEE | All corporate, private-repo, secret-bearing, and production workloads (and fallback for public workloads) |
| **Plane 1** | `community-oss` | Outbound-only HTTPS / PQ-ZAP, zero `.zt`, zero prod IAM/KMS/kubeconfig | Mandatory ephemeral `hanzo-vm` microVM (`host_mounts=false`, `wipe_on_exit=true`, `zt_access=false`) | Strictly public, secret-free jobs in `{oss-ci, open-research, free-sandbox}` outside private/corp scopes |

## Fail-Closed Invariants

1. **Zero Spillover (`ClassifyJobPlane` / `CheckDispatchToWorker` / `CanDispatchToWorker`):**
   - Any job with `visibility != "public"`, `repo_visibility != "public"`, `has_secrets == true`, private/corp org or repository (`hanzo-inc`, `lux-private`, `zoo-private`, private `hanzo/*`, `lux/*`, `zoo/*`, `hanzoai/{plans,pricing,licensing,newsletter,git}`, `luxfi/{aml,private}`), `confidentiality != "public"`, or `workload_class` outside `{oss-ci, open-research, free-sandbox}` is pinned to `corp-private`.
   - Even when Plane 0 is completely saturated (0 available corp-private workers), `corp-private` jobs **NEVER** spill to `community-oss`.
   - Community workers attempting to claim `/v1/gpus/queue/:id/claim` are rejected fail-closed with `403 Forbidden`.
2. **Mandatory `hanzo-vm` MicroVM Sandbox:**
   - Every `community-oss` worker MUST advertise `sandbox: "hanzo-vm"` (and `ephemeral: true` in `apps/ci`), `host_mounts: false`, `zt_access: false`, and outbound-only transport (`https` / `pq-zap`). Any unisolated worker (`""`, `docker`, `runc`, `host`, host mounts, or `.zt`) is rejected fail-closed (`403 Forbidden`).
3. **Scoped `<= 15m` Secret-Stripped Leases (`BuildScopedCommunityLease` / `ValidateScopedCommunityLease`):**
   - Returned by `POST /v1/compute/worker-bees/claim`.
   - Hard TTL cap: `<= 900s` (`15m`), default `600s` (`10m`).
   - Read-only public HTTPS clone descriptor (`read_only: true`, embedded `user:pass@` stripped).
   - Short-lived pre-signed HTTPS artifact/log upload targets (`upload.expires_at <= lease.expires_at`).
   - Rejects all `.zt`, `.internal`, `.local`, `.svc.cluster.local`, loopback, RFC1918, and CGNAT (`100.64.0.0/10`) URLs.
   - Strips all secret/credential/IAM/KMS/kubeconfig/DB/internal-fabric environment variables.
4. **FIPS 204 `ML-DSA-65` Receipt Verification & 2-of-2 Deterministic Digest Quorum (`RequireQuorum` / `VerifyQuorum`):**
   - Non-release PR checks (`oss-ci` + `pr-check`): single verified `ML-DSA-65` `ComputeReceiptEnvelope` is promotable.
   - Release (`promotion_kind: "release"`) and open-research (`workload_class: "open-research"` / `promotion_kind: "open-research"`) promotion and PoAI credit require EITHER:
     - **2-of-2 independent distinct workers** with matching 64-hex SHA3-256 `output_commitment` and valid FIPS 204 `ML-DSA-65` signatures (same-worker self-quorum is rejected; digest mismatch fails closed with `409 Conflict`; invalid/untrusted signatures fail closed with `422 Unprocessable Entity`), OR
     - **Hardware TEE single-run exemption**: verified `attestation_ready: true` worker at `tee_tier: "confidential-cc"` or `"confidential-tee-io"`.

## Endpoints

- `POST /v1/compute/worker-bees/claim` — Outbound-only Plane-1 job claim returning a `<= 15m` secret-stripped `ScopedCommunityLease` + signed `ML-DSA-65` claim receipt.
- `POST /v1/compute/worker-bees/receipts` — Outbound-only completion submission gated by Quasar fencing token; mints `ML-DSA-65` receipt and evaluates live 2-of-2 deterministic digest quorum.
- `POST /v1/compute/worker-bees/quorum/verify` — Stateless offline quorum verification over signed `ComputeReceiptEnvelope`s against the compute plane's trusted `ML-DSA-65` public key.
- `GET /v1/ci/runners?plane=corp-private|community-oss` — Surfaces runner `trustPlane` and ephemeral `sandbox` classification on Hanzo Factory CI runners.
