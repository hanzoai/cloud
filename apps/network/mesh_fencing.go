// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

// mesh_fencing.go implements the linearizable / quorum-backed monotonic fencing
// authority for HIP-1473 mesh replica placement and failover transitions.
//
// Canonical lease keys:
//   - /hanzo/network/mesh/<org>/<app>
//   - /hanzo/network/mesh/<org>/<app>/slots/<slot>
//
// Backed by hanzo.ai/ha/lease.Store (hanzo.ai/ha/lease.QuorumStore for CFT/BFT
// quorum testing; hanzo.ai/ha/lease.MemoryStore for single-node local mode).
// Enforces:
//   - strictly monotonic fencing tokens across placements, failovers, and restarts;
//   - single-winner atomic Create/CAS per slot/epoch under concurrent contention;
//   - fail-closed rejection of stale fencing tokens (ErrMeshStaleFencingToken);
//   - fail-closed rejection of cross-tenant org mismatches (ErrMeshOrgMismatch);
//   - fail-closed rejection on quorum loss or deadline expiry (ErrMeshQuorumLost).
package network

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"hanzo.ai/ha/lease"
)

const (
	meshLeasePrefix    = "/hanzo/network/mesh/"
	defaultMeshSlotTTL = 90 * time.Second
)

func normalizeMeshKeyPart(kind, raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" || strings.ContainsAny(v, "/\\ \t\r\n") || strings.Contains(v, "..") {
		return "", fmt.Errorf("network: invalid %s %q for mesh lease key", kind, raw)
	}
	return v, nil
}

// MeshAppLeaseKey returns the canonical org-scoped lease key
// `/hanzo/network/mesh/<org>/<app>` for a published mesh application.
func MeshAppLeaseKey(org, app string) (string, error) {
	o, err := normalizeMeshKeyPart("org", org)
	if err != nil {
		return "", err
	}
	a, err := normalizeMeshKeyPart("app", app)
	if err != nil {
		return "", err
	}
	return meshLeasePrefix + o + "/" + a, nil
}

// MeshSlotLeaseKey returns the canonical org-scoped lease key
// `/hanzo/network/mesh/<org>/<app>/slots/<slot>` for an exclusive replica slot.
func MeshSlotLeaseKey(org, app, slot string) (string, error) {
	base, err := MeshAppLeaseKey(org, app)
	if err != nil {
		return "", err
	}
	s, err := normalizeMeshKeyPart("slot", slot)
	if err != nil {
		return "", err
	}
	return base + "/slots/" + s, nil
}

type meshLeasePayload struct {
	Org       string `json:"org"`
	App       string `json:"app"`
	Slot      string `json:"slot,omitempty"`
	Holder    string `json:"holder"`
	EpochBase uint64 `json:"epoch_base"`
	EpochTop  uint64 `json:"epoch_top"`
}

// MeshFenceGrant represents an atomically acquired contiguous monotonic range
// [Base..Top] of fencing tokens for a mesh app or replica slot.
type MeshFenceGrant struct {
	LeaseKey  string
	Org       string
	App       string
	Slot      string
	Holder    string
	Base      uint64
	Top       uint64
	ModRev    int64
	ExpiresAt time.Time
}

// MeshFencingAuthority coordinates monotonic fencing epochs and exclusive
// replica slot claims against a linearizable/quorum hanzo.ai/ha/lease.Store.
type MeshFencingAuthority struct {
	store  lease.Store
	nodeID string
	nowFn  func() time.Time
}

// NewMeshFencingAuthority constructs a MeshFencingAuthority over store. When
// store is nil, a concurrency-safe hanzo.ai/ha/lease.MemoryStore is used.
func NewMeshFencingAuthority(store lease.Store, nodeID string, clock func() time.Time) *MeshFencingAuthority {
	if store == nil {
		if nodeID == "" {
			nodeID = "mesh-local"
		}
		store = lease.NewMemoryStore(nodeID)
	}
	if nodeID == "" {
		nodeID = "mesh-authority"
	}
	if clock == nil {
		clock = time.Now
	}
	return &MeshFencingAuthority{
		store:  store,
		nodeID: nodeID,
		nowFn:  clock,
	}
}

func (a *MeshFencingAuthority) now() time.Time {
	return a.nowFn().UTC()
}

func classifyMeshLeaseErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrMeshQuorumLost) || errors.Is(err, ErrMeshStaleFencingToken) ||
		errors.Is(err, ErrMeshOrgMismatch) || errors.Is(err, ErrMeshPlacementConflict) {
		return err
	}
	if errors.Is(err, lease.ErrQuorumLost) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return fmt.Errorf("%w: %v", ErrMeshQuorumLost, err)
	}
	if errors.Is(err, lease.ErrStaleEpoch) || errors.Is(err, lease.ErrNotLeaseHolder) {
		return fmt.Errorf("%w: %v", ErrMeshStaleFencingToken, err)
	}
	return fmt.Errorf("%w: %v", ErrMeshQuorumLost, err)
}

func decodeMeshLeasePayload(raw string) (meshLeasePayload, bool) {
	if strings.TrimSpace(raw) == "" {
		return meshLeasePayload{}, false
	}
	var p meshLeasePayload
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return meshLeasePayload{}, false
	}
	return p, true
}

// AcquirePlacementEpoch atomically advances the monotonic fencing epoch for
// (org, app) by stride (>= 1) using a single linearizable Create or CAS.
//
// Enforces:
//   - fail-closed ErrMeshQuorumLost on quorum loss or deadline exceeded;
//   - fail-closed ErrMeshOrgMismatch if stored metadata belongs to another org;
//   - fail-closed ErrMeshStaleFencingToken if presentedFence > 0 and < current;
//   - fail-closed ErrMeshPlacementConflict (or ErrMeshStaleFencingToken) if
//     expectedFence is non-nil and != current, OR if a concurrent contender wins
//     the atomic Create/CAS first;
//   - strict monotonicity above both the lease store's epoch and sqlFloor so
//     cold restarts can never regress fencing tokens.
func (a *MeshFencingAuthority) AcquirePlacementEpoch(
	ctx context.Context,
	org, app, holder string,
	presentedFence uint64,
	expectedFence *uint64,
	sqlFloor uint64,
	stride uint64,
	ttl time.Duration,
) (MeshFenceGrant, error) {
	if a == nil || a.store == nil {
		return MeshFenceGrant{}, fmt.Errorf("%w: mesh fencing authority not initialized", ErrMeshQuorumLost)
	}
	key, err := MeshAppLeaseKey(org, app)
	if err != nil {
		return MeshFenceGrant{}, fmt.Errorf("%w: %v", ErrMeshOrgMismatch, err)
	}
	normOrg, _ := normalizeMeshKeyPart("org", org)
	normApp, _ := normalizeMeshKeyPart("app", app)
	if strings.TrimSpace(holder) == "" {
		holder = a.nodeID
	}
	if stride == 0 {
		stride = 1
	}
	if ttl <= 0 {
		ttl = defaultMeshSlotTTL
	}

	rec, err := a.store.Get(ctx, key)
	if err != nil {
		return MeshFenceGrant{}, classifyMeshLeaseErr(err)
	}

	curEpoch := sqlFloor
	if rec.Exists {
		if meta, ok := decodeMeshLeasePayload(rec.Lease.Payload); ok && meta.Org != "" && meta.Org != normOrg {
			return MeshFenceGrant{}, fmt.Errorf("%w: lease %s owned by org %q, not %q", ErrMeshOrgMismatch, key, meta.Org, normOrg)
		}
		if rec.Lease.Epoch > curEpoch {
			curEpoch = rec.Lease.Epoch
		}
	}

	if presentedFence > 0 && presentedFence < curEpoch {
		return MeshFenceGrant{}, fmt.Errorf("%w: presented=%d < current=%d for %s", ErrMeshStaleFencingToken, presentedFence, curEpoch, key)
	}
	if expectedFence != nil {
		if *expectedFence < curEpoch {
			return MeshFenceGrant{}, fmt.Errorf("%w: expected=%d < current=%d for %s", ErrMeshStaleFencingToken, *expectedFence, curEpoch, key)
		}
		if *expectedFence != curEpoch {
			return MeshFenceGrant{}, fmt.Errorf("%w: expected=%d != current=%d for %s", ErrMeshPlacementConflict, *expectedFence, curEpoch, key)
		}
	}

	base := curEpoch + 1
	top := base + stride - 1
	now := a.now()
	expiresAt := now.Add(ttl)

	payloadBytes, err := json.Marshal(meshLeasePayload{
		Org:       normOrg,
		App:       normApp,
		Holder:    holder,
		EpochBase: base,
		EpochTop:  top,
	})
	if err != nil {
		return MeshFenceGrant{}, err
	}
	next := lease.WriterLease{
		Key:       key,
		Node:      holder,
		Epoch:     top,
		TTLSec:    int(ttl.Seconds()),
		ExpiresAt: expiresAt,
		UpdatedAt: now,
		Payload:   string(payloadBytes),
	}

	var (
		ok      bool
		updated lease.Record
	)
	if !rec.Exists {
		ok, updated, err = a.store.Create(ctx, key, next)
	} else {
		ok, updated, err = a.store.CompareAndSwap(ctx, key, rec.ModRev, next)
	}
	if err != nil {
		if errors.Is(err, lease.ErrNotLeaseHolder) || errors.Is(err, lease.ErrStaleEpoch) {
			return MeshFenceGrant{}, fmt.Errorf("%w: concurrent epoch transition on %s: %v", ErrMeshPlacementConflict, key, err)
		}
		return MeshFenceGrant{}, classifyMeshLeaseErr(err)
	}
	if !ok {
		return MeshFenceGrant{}, fmt.Errorf("%w: concurrent epoch transition on %s (current=%d)", ErrMeshPlacementConflict, key, updated.Lease.Epoch)
	}

	return MeshFenceGrant{
		LeaseKey:  key,
		Org:       normOrg,
		App:       normApp,
		Holder:    holder,
		Base:      base,
		Top:       top,
		ModRev:    updated.ModRev,
		ExpiresAt: expiresAt,
	}, nil
}

// CheckQuorumAndFence validates quorum reachability and verifies that
// presentedFence (when non-zero) is not stale relative to the current lease
// epoch for (org, app), without mutating state.
func (a *MeshFencingAuthority) CheckQuorumAndFence(ctx context.Context, org, app string, presentedFence uint64) (uint64, error) {
	if a == nil || a.store == nil {
		return 0, fmt.Errorf("%w: mesh fencing authority not initialized", ErrMeshQuorumLost)
	}
	key, err := MeshAppLeaseKey(org, app)
	if err != nil {
		return 0, fmt.Errorf("%w: %v", ErrMeshOrgMismatch, err)
	}
	normOrg, _ := normalizeMeshKeyPart("org", org)
	rec, err := a.store.Get(ctx, key)
	if err != nil {
		return 0, classifyMeshLeaseErr(err)
	}
	if !rec.Exists {
		return 0, nil
	}
	if meta, ok := decodeMeshLeasePayload(rec.Lease.Payload); ok && meta.Org != "" && meta.Org != normOrg {
		return 0, fmt.Errorf("%w: lease %s owned by org %q, not %q", ErrMeshOrgMismatch, key, meta.Org, normOrg)
	}
	if presentedFence > 0 && presentedFence < rec.Lease.Epoch {
		return rec.Lease.Epoch, fmt.Errorf("%w: presented=%d < current=%d for %s", ErrMeshStaleFencingToken, presentedFence, rec.Lease.Epoch, key)
	}
	return rec.Lease.Epoch, nil
}

// ClaimPlacementSlot atomically claims an exclusive replica slot for
// (org, app, slot) on behalf of candidateNode.
//
// While an active, non-expired lease is held by another node, contending
// callers fail closed with ErrMeshPlacementConflict so strictly ONE contender
// wins each slot/epoch under concurrent contention. Once the holder's lease
// expires (or forceTakeover is true after primary failure), the single winning
// failover contender acquires the slot with a strictly higher fencing token
// (T2 = T1 + 1).
func (a *MeshFencingAuthority) ClaimPlacementSlot(
	ctx context.Context,
	org, app, slot, candidateNode string,
	forceTakeover bool,
	ttl time.Duration,
) (MeshFenceGrant, error) {
	if a == nil || a.store == nil {
		return MeshFenceGrant{}, fmt.Errorf("%w: mesh fencing authority not initialized", ErrMeshQuorumLost)
	}
	key, err := MeshSlotLeaseKey(org, app, slot)
	if err != nil {
		return MeshFenceGrant{}, fmt.Errorf("%w: %v", ErrMeshOrgMismatch, err)
	}
	normOrg, _ := normalizeMeshKeyPart("org", org)
	normApp, _ := normalizeMeshKeyPart("app", app)
	normSlot, _ := normalizeMeshKeyPart("slot", slot)
	candidateNode = strings.TrimSpace(candidateNode)
	if candidateNode == "" {
		return MeshFenceGrant{}, fmt.Errorf("%w: candidate node id is required", ErrInvalidMeshReceipt)
	}
	if ttl <= 0 {
		ttl = defaultMeshSlotTTL
	}

	rec, err := a.store.Get(ctx, key)
	if err != nil {
		return MeshFenceGrant{}, classifyMeshLeaseErr(err)
	}

	now := a.now()
	var nextEpoch uint64 = 1
	if rec.Exists {
		if meta, ok := decodeMeshLeasePayload(rec.Lease.Payload); ok && meta.Org != "" && meta.Org != normOrg {
			return MeshFenceGrant{}, fmt.Errorf("%w: slot %s owned by org %q, not %q", ErrMeshOrgMismatch, key, meta.Org, normOrg)
		}
		active := now.Before(rec.Lease.ExpiresAt)
		if active && !forceTakeover {
			return MeshFenceGrant{}, fmt.Errorf("%w: slot %s already held by %s at epoch %d until %s",
				ErrMeshPlacementConflict, key, rec.Lease.Node, rec.Lease.Epoch, rec.Lease.ExpiresAt.UTC().Format(time.RFC3339))
		}
		nextEpoch = rec.Lease.Epoch + 1
	}

	expiresAt := now.Add(ttl)
	payloadBytes, err := json.Marshal(meshLeasePayload{
		Org:       normOrg,
		App:       normApp,
		Slot:      normSlot,
		Holder:    candidateNode,
		EpochBase: nextEpoch,
		EpochTop:  nextEpoch,
	})
	if err != nil {
		return MeshFenceGrant{}, err
	}
	next := lease.WriterLease{
		Key:       key,
		Node:      candidateNode,
		Epoch:     nextEpoch,
		TTLSec:    int(ttl.Seconds()),
		ExpiresAt: expiresAt,
		UpdatedAt: now,
		Payload:   string(payloadBytes),
	}

	var (
		ok      bool
		updated lease.Record
	)
	if !rec.Exists {
		ok, updated, err = a.store.Create(ctx, key, next)
	} else {
		ok, updated, err = a.store.CompareAndSwap(ctx, key, rec.ModRev, next)
	}
	if err != nil {
		if errors.Is(err, lease.ErrNotLeaseHolder) || errors.Is(err, lease.ErrStaleEpoch) {
			return MeshFenceGrant{}, fmt.Errorf("%w: concurrent slot claim lost on %s: %v", ErrMeshPlacementConflict, key, err)
		}
		return MeshFenceGrant{}, classifyMeshLeaseErr(err)
	}
	if !ok {
		return MeshFenceGrant{}, fmt.Errorf("%w: concurrent slot claim lost on %s (current=%d)", ErrMeshPlacementConflict, key, updated.Lease.Epoch)
	}

	return MeshFenceGrant{
		LeaseKey:  key,
		Org:       normOrg,
		App:       normApp,
		Slot:      normSlot,
		Holder:    candidateNode,
		Base:      nextEpoch,
		Top:       nextEpoch,
		ModRev:    updated.ModRev,
		ExpiresAt: expiresAt,
	}, nil
}

// RenewPlacementSlot renews an active replica slot lease iff the caller owns
// the slot and presents the exact current fencing token (fail-closed on stale
// former primary or expired/superseded epoch).
func (a *MeshFencingAuthority) RenewPlacementSlot(
	ctx context.Context,
	org, app, slot, holder string,
	fencingToken uint64,
	ttl time.Duration,
) (MeshFenceGrant, error) {
	if a == nil || a.store == nil {
		return MeshFenceGrant{}, fmt.Errorf("%w: mesh fencing authority not initialized", ErrMeshQuorumLost)
	}
	if fencingToken == 0 {
		return MeshFenceGrant{}, fmt.Errorf("%w: zero fencing token", ErrMeshStaleFencingToken)
	}
	key, err := MeshSlotLeaseKey(org, app, slot)
	if err != nil {
		return MeshFenceGrant{}, fmt.Errorf("%w: %v", ErrMeshOrgMismatch, err)
	}
	normOrg, _ := normalizeMeshKeyPart("org", org)
	normApp, _ := normalizeMeshKeyPart("app", app)
	normSlot, _ := normalizeMeshKeyPart("slot", slot)
	if ttl <= 0 {
		ttl = defaultMeshSlotTTL
	}

	rec, err := a.store.Get(ctx, key)
	if err != nil {
		return MeshFenceGrant{}, classifyMeshLeaseErr(err)
	}
	if !rec.Exists {
		return MeshFenceGrant{}, fmt.Errorf("%w: slot %s not held", ErrMeshStaleFencingToken, key)
	}
	if meta, ok := decodeMeshLeasePayload(rec.Lease.Payload); ok && meta.Org != "" && meta.Org != normOrg {
		return MeshFenceGrant{}, fmt.Errorf("%w: slot %s owned by org %q, not %q", ErrMeshOrgMismatch, key, meta.Org, normOrg)
	}
	if fencingToken != rec.Lease.Epoch || rec.Lease.Node != holder || !a.now().Before(rec.Lease.ExpiresAt) {
		return MeshFenceGrant{}, fmt.Errorf("%w: stale slot renewal by %s token=%d (active holder=%s epoch=%d)",
			ErrMeshStaleFencingToken, holder, fencingToken, rec.Lease.Node, rec.Lease.Epoch)
	}

	now := a.now()
	expiresAt := now.Add(ttl)
	next := rec.Lease
	next.ExpiresAt = expiresAt
	next.UpdatedAt = now
	next.TTLSec = int(ttl.Seconds())

	ok, updated, err := a.store.CompareAndSwap(ctx, key, rec.ModRev, next)
	if err != nil {
		return MeshFenceGrant{}, classifyMeshLeaseErr(err)
	}
	if !ok {
		return MeshFenceGrant{}, fmt.Errorf("%w: slot %s superseded during renewal (current=%d)", ErrMeshStaleFencingToken, key, updated.Lease.Epoch)
	}

	return MeshFenceGrant{
		LeaseKey:  key,
		Org:       normOrg,
		App:       normApp,
		Slot:      normSlot,
		Holder:    holder,
		Base:      rec.Lease.Epoch,
		Top:       rec.Lease.Epoch,
		ModRev:    updated.ModRev,
		ExpiresAt: expiresAt,
	}, nil
}
