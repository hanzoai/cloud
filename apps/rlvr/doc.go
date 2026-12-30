// Copyright 2026 Hanzo AI, Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package rlvr implements the isolated, zero-trust Public RLVR Task Broker,
// Deterministic Verifier, and Proof-of-AI (PoAI) Credit Ledger mounted at
// /v1/rlvr.
//
// Security and isolation boundaries:
//   - Zero shared authority, storage, or execution path with private
//     /v1/compute/fleet/* scheduling or cluster control planes.
//   - Strictly pull-only task leasing: contributors pull declarative,
//     verifiable RLVR prompts (math, code, tool, reasoning) pinned to
//     canonical Zen checkpoints and never receive arbitrary commands.
//   - Quotas, rate limits, ground-truth grinding caps, and per-epoch task
//     deduplication are keyed by authenticated (org_id, contributor_id), never
//     by caller-supplied node_id, defeating node_id Sybil farming and cross-user
//     quota squatting.
//   - Every submitted rollout is authenticated with FIPS 204 ML-DSA-65 over the
//     canonical hanzo-rlvr-submit-v2 payload with cryptographic node_id binding
//     (node_id == "node-" + hex(sha256(pubRaw)[:8])) and TOFU key pinning,
//     verified deterministically server-side outside the global mutex, scheduled
//     for anti-cheat logprob spot-checking via per-epoch HMAC seeds, and
//     quarantined with promotion_state = "quarantined_for_gate" (never
//     auto-merged into model weights).
//   - PoAI credits use a server-side StakeOracle (default ZeroStakeOracle ->
//     multiplier 1.0, never trusting self-reported stake_amount) with concave
//     capped Stake-for-SI multiplier (1.0 + 0.25 * ln(1 + min(stake, MAX_STAKE)))
//     and seal transactionally into deterministic Keccak-256 Merkle epochs
//     matching Solidity PoAISettlementV1.sol:
//     keccak256(keccak256(abi.encode(chainId, settlementContract, epochId, recipientAddress, amountWei))).
package rlvr
