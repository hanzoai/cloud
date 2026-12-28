// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

// quasar_lease.go implements the P0 Quasar-backed exclusive resource lease and
// monotonic fencing token authority for apps/compute.
//
// Canonical key scheme:
//   - /hanzo/ha/compute/leases/<device_id>
//   - /hanzo/ha/compute/reservations/<reservation_id>
//
// In production, QuasarLeaseAuthority is backed by hanzo.ai/ha/hanzodlease.NewStore
// over native Pure-PQ ZAP (zap+pq://). In local dev and unit tests (when no Quasar
// ZAP endpoints are configured), it falls back to hanzo.ai/ha/lease.MemoryStore
// enforcing the identical atomic CAS and strict monotonic epoch invariants.
// Multi-peer tests may inject hanzo.ai/ha/lease.QuorumStore to verify fail-closed
// quorum-loss safety deterministically.
package compute

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	"hanzo.ai/ha/hanzodlease"
	"hanzo.ai/ha/lease"
)

const (
	// QuasarDeviceLeasePrefix is the canonical Quasar key prefix for exclusive
	// per-device compute leases.
	QuasarDeviceLeasePrefix = "/hanzo/ha/compute/leases/"
	// QuasarReservationLeasePrefix is the canonical Quasar key prefix for
	// reservation-scoped coordination records.
	QuasarReservationLeasePrefix = "/hanzo/ha/compute/reservations/"

	maxQuasarCASRetries = 8
)

var (
	// ErrLeaseConflict indicates an active conflicting exclusive lease holds the device.
	ErrLeaseConflict = errors.New("compute: conflicting exclusive device lease")
	// ErrLeaseExpired indicates the lease has expired or been explicitly released.
	ErrLeaseExpired = errors.New("compute: device lease expired or released")
	// ErrStaleFencingToken indicates the presented fencing token is zero, regressive,
	// or superseded by a newer monotonic epoch.
	ErrStaleFencingToken = errors.New("compute: stale or invalid fencing token")
	// ErrLeaseNotFound indicates no lease exists for the requested key.
	ErrLeaseNotFound = errors.New("compute: lease not found")
	// ErrLeaseHolderMismatch indicates the caller or reservation id does not own the lease.
	ErrLeaseHolderMismatch = errors.New("compute: lease holder or reservation mismatch")
	// ErrLeaseQuorumLost indicates the Quasar consensus plane lost quorum (fail-closed).
	ErrLeaseQuorumLost = fmt.Errorf("compute: quasar lease quorum lost: %w", lease.ErrQuorumLost)
)

// LeaseConflictError is returned when an exclusive lease acquisition collides
// with an unexpired exclusive lease held by another reservation/holder.
type LeaseConflictError struct {
	DeviceID              string
	LeaseKey              string
	BlockingReservationID string
	Holder                string
	FencingToken          uint64
	ExpiresAt             time.Time
}

func (e *LeaseConflictError) Error() string {
	return fmt.Sprintf("device %s already leased by reservation %s (holder=%s, fencing_token=%d) until %s",
		e.DeviceID, e.BlockingReservationID, e.Holder, e.FencingToken, e.ExpiresAt.UTC().Format(time.RFC3339))
}

func (e *LeaseConflictError) Unwrap() error { return ErrLeaseConflict }

// ToReservationConflict converts a Quasar LeaseConflictError into the wire-compatible
// ReservationConflictError returned by HTTP reservation and job admission routes.
func (e *LeaseConflictError) ToReservationConflict(now time.Time) *ReservationConflictError {
	retry := max(int(math.Ceil(e.ExpiresAt.Sub(now).Seconds())), 1)
	var blocking []string
	if e.BlockingReservationID != "" {
		blocking = []string{e.BlockingReservationID}
	}
	var targets []string
	if e.DeviceID != "" {
		targets = []string{e.DeviceID}
	}
	return &ReservationConflictError{
		Blocking:          blocking,
		Targets:           targets,
		EarliestAvailable: e.ExpiresAt.UTC(),
		RetryAfterSeconds: retry,
	}
}

// QuasarDeviceLeaseKey returns the canonical Quasar lease key
// `/hanzo/ha/compute/leases/<device_id>` for a compute device.
func QuasarDeviceLeaseKey(deviceID string) (string, error) {
	id := strings.ToLower(strings.TrimSpace(deviceID))
	if id == "" || strings.ContainsAny(id, "/\\ \t\r\n") || strings.Contains(id, "..") {
		return "", fmt.Errorf("compute: invalid device id %q for lease key", deviceID)
	}
	return QuasarDeviceLeasePrefix + id, nil
}

// QuasarReservationLeaseKey returns the canonical Quasar lease key
// `/hanzo/ha/compute/reservations/<reservation_id>` for a reservation.
func QuasarReservationLeaseKey(reservationID string) (string, error) {
	id := strings.TrimSpace(reservationID)
	if id == "" || strings.ContainsAny(id, "/\\ \t\r\n") || strings.Contains(id, "..") {
		return "", fmt.Errorf("compute: invalid reservation id %q for lease key", reservationID)
	}
	return QuasarReservationLeasePrefix + id, nil
}

// FencedLease represents one Quasar-certified lease grant with its strictly
// monotonic fencing token.
type FencedLease struct {
	LeaseKey       string    `json:"lease_key"`
	DeviceID       string    `json:"device_id,omitempty"`
	ReservationID  string    `json:"reservation_id"`
	Org            string    `json:"org"`
	Holder         string    `json:"holder"`
	Exclusive      bool      `json:"exclusive"`
	FencingToken   uint64    `json:"fencing_token"`
	ModRev         int64     `json:"mod_rev"`
	AcquiredAt     time.Time `json:"acquired_at"`
	ExpiresAt      time.Time `json:"expires_at"`
	Released       bool      `json:"released"`
	IdempotencyKey string    `json:"idempotency_key,omitempty"`
}

// DeviceLeaseRequest requests an exclusive or shared lease over one device.
type DeviceLeaseRequest struct {
	Org            string
	DeviceID       string
	ReservationID  string
	Holder         string
	Exclusive      bool
	TTL            time.Duration
	IdempotencyKey string
}

// ReservationLeaseRequest requests an atomic multi-device reservation lease.
type ReservationLeaseRequest struct {
	Org            string
	ReservationID  string
	Targets        []string
	Holder         string
	Exclusive      bool
	TTL            time.Duration
	IdempotencyKey string
}

// ReservationGrant summarizes a Quasar-certified reservation spanning 1..N devices.
type ReservationGrant struct {
	ReservationID string            `json:"reservation_id"`
	LeaseKey      string            `json:"lease_key"`
	FencingToken  uint64            `json:"fencing_token"`
	DeviceTokens  map[string]uint64 `json:"device_tokens"`
	AcquiredAt    time.Time         `json:"acquired_at"`
	ExpiresAt     time.Time         `json:"expires_at"`
}

type quasarLeasePayload struct {
	Org            string    `json:"org"`
	DeviceID       string    `json:"device_id,omitempty"`
	ReservationID  string    `json:"reservation_id"`
	Holder         string    `json:"holder"`
	Exclusive      bool      `json:"exclusive"`
	Targets        []string  `json:"targets,omitempty"`
	IdempotencyKey string    `json:"idempotency_key,omitempty"`
	AcquiredAt     time.Time `json:"acquired_at"`
	Released       bool      `json:"released"`
}

// QuasarLeaseAuthority coordinates exclusive device leases and monotonic fencing
// tokens against a linearizable/quorum hanzo.ai/ha/lease.Store.
type QuasarLeaseAuthority struct {
	store  lease.Store
	nodeID string
	clock  func() time.Time
	quasar bool
}

// NewQuasarLeaseAuthority creates a lease authority backed by store. If store is
// nil, a deterministic concurrency-safe hanzo.ai/ha/lease.MemoryStore is used.
func NewQuasarLeaseAuthority(store lease.Store, nodeID string, clock func() time.Time) *QuasarLeaseAuthority {
	node := strings.TrimSpace(nodeID)
	if node == "" {
		node = "cloud-compute"
	}
	quasarBacked := store != nil
	if store == nil {
		store = lease.NewMemoryStore("cloud-compute-" + node)
	}
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	return &QuasarLeaseAuthority{
		store:  store,
		nodeID: node,
		clock:  clock,
		quasar: quasarBacked,
	}
}

// NewQuasarLeaseAuthorityFromEnv builds a QuasarLeaseAuthority backed by
// hanzodlease.NewStore over Pure-PQ ZAP when HANZO_QUASAR_ZAP_ENDPOINTS or
// HANZO_QUASAR_LEASE_ENDPOINTS is set (or HANZO_QUASAR_ENDPOINTS uses zap+pq://).
// When unconfigured, it returns a deterministic in-memory authority for single-node
// dev and unit tests. When endpoints ARE configured but invalid or missing PQ TLS,
// it fails closed with an error rather than silently downgrading.
func NewQuasarLeaseAuthorityFromEnv(nodeID string, clock func() time.Time) (*QuasarLeaseAuthority, error) {
	raw := strings.TrimSpace(os.Getenv("HANZO_QUASAR_ZAP_ENDPOINTS"))
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("HANZO_QUASAR_LEASE_ENDPOINTS"))
	}
	if raw == "" {
		candidate := strings.TrimSpace(os.Getenv("HANZO_QUASAR_ENDPOINTS"))
		if strings.Contains(strings.ToLower(candidate), "zap+pq://") || strings.Contains(strings.ToLower(candidate), "zap://") {
			raw = candidate
		}
	}
	if raw == "" {
		return NewQuasarLeaseAuthority(nil, nodeID, clock), nil
	}

	var eps []string
	for _, part := range strings.Split(raw, ",") {
		if ep := strings.TrimSpace(part); ep != "" {
			eps = append(eps, ep)
		}
	}
	if len(eps) == 0 {
		return NewQuasarLeaseAuthority(nil, nodeID, clock), nil
	}

	tlsCfg, err := loadQuasarLeaseTLSFromEnv()
	if err != nil {
		return nil, fmt.Errorf("compute: quasar lease PQ TLS config failed (fail-closed): %w", err)
	}
	token := cmp.Or(
		strings.TrimSpace(os.Getenv("HANZO_QUASAR_HA_TOKEN")),
		strings.TrimSpace(os.Getenv("HA_TOKEN")),
	)
	tokenFile := cmp.Or(
		strings.TrimSpace(os.Getenv("HANZO_QUASAR_HA_TOKEN_FILE")),
		strings.TrimSpace(os.Getenv("HA_TOKEN_FILE")),
	)
	st, err := hanzodlease.NewStore(hanzodlease.Config{
		Endpoints: eps,
		Service:   "cloud-compute",
		Token:     token,
		TokenFile: tokenFile,
		TLSConfig: tlsCfg,
		RequirePQ: true,
		PurePQ:    true,
		UseZAP:    true,
	})
	if err != nil {
		return nil, fmt.Errorf("compute: hanzodlease store init failed (fail-closed): %w", err)
	}
	return NewQuasarLeaseAuthority(st, nodeID, clock), nil
}

// newFailClosedQuasarAuthority returns an authority whose store always fails
// closed with ErrLeaseQuorumLost (used when Quasar endpoints are configured in
// production but PQ TLS / store initialization fails).
func newFailClosedQuasarAuthority(nodeID string, clock func() time.Time, cause error) *QuasarLeaseAuthority {
	return NewQuasarLeaseAuthority(failClosedLeaseStore{err: cause}, nodeID, clock)
}

type failClosedLeaseStore struct{ err error }

func (f failClosedLeaseStore) Get(context.Context, string) (lease.Record, error) {
	return lease.Record{}, fmt.Errorf("%w: %v", lease.ErrQuorumLost, f.err)
}

func (f failClosedLeaseStore) Create(context.Context, string, lease.WriterLease) (bool, lease.Record, error) {
	return false, lease.Record{}, fmt.Errorf("%w: %v", lease.ErrQuorumLost, f.err)
}

func (f failClosedLeaseStore) CompareAndSwap(context.Context, string, int64, lease.WriterLease) (bool, lease.Record, error) {
	return false, lease.Record{}, fmt.Errorf("%w: %v", lease.ErrQuorumLost, f.err)
}

func loadQuasarLeaseTLSFromEnv() (*tls.Config, error) {
	caFile := strings.TrimSpace(os.Getenv("HANZO_QUASAR_CA_FILE"))
	certFile := strings.TrimSpace(os.Getenv("HANZO_QUASAR_CERT_FILE"))
	keyFile := strings.TrimSpace(os.Getenv("HANZO_QUASAR_KEY_FILE"))
	if caFile == "" && certFile == "" && keyFile == "" {
		return nil, nil
	}
	cfg := &tls.Config{
		MinVersion: tls.VersionTLS13,
		ServerName: strings.TrimSpace(os.Getenv("HANZO_QUASAR_SERVER_NAME")),
	}
	if caFile != "" {
		pemBytes, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("read CA %s: %w", caFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("parse CA PEM %s", caFile)
		}
		cfg.RootCAs = pool
	}
	if certFile != "" || keyFile != "" {
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, fmt.Errorf("load client keypair: %w", err)
		}
		cfg.Certificates = []tls.Certificate{cert}
	}
	return cfg, nil
}

// Close closes the underlying lease store if it holds persistent network resources.
func (a *QuasarLeaseAuthority) Close() error {
	if a == nil || a.store == nil {
		return nil
	}
	if c, ok := a.store.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

func (a *QuasarLeaseAuthority) now() time.Time {
	if a != nil && a.clock != nil {
		return a.clock().UTC()
	}
	return time.Now().UTC()
}

func leaseOwnerNode(authorityNode, org, holder, reservationID string) string {
	return strings.TrimSpace(authorityNode) + "|" + strings.TrimSpace(org) + "|" + strings.TrimSpace(holder) + "|" + strings.TrimSpace(reservationID)
}

func wrapStoreErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, lease.ErrQuorumLost) {
		return fmt.Errorf("%w: %v", ErrLeaseQuorumLost, err)
	}
	if errors.Is(err, lease.ErrStaleEpoch) {
		return fmt.Errorf("%w: %v", ErrStaleFencingToken, err)
	}
	return err
}

func decodeFencedLease(key string, rec lease.Record) (FencedLease, quasarLeasePayload, error) {
	var meta quasarLeasePayload
	if strings.TrimSpace(rec.Lease.Payload) != "" {
		if err := json.Unmarshal([]byte(rec.Lease.Payload), &meta); err != nil {
			return FencedLease{}, quasarLeasePayload{}, fmt.Errorf("compute: decode lease payload %s: %w", key, err)
		}
	}
	return FencedLease{
		LeaseKey:       key,
		DeviceID:       meta.DeviceID,
		ReservationID:  meta.ReservationID,
		Org:            meta.Org,
		Holder:         meta.Holder,
		Exclusive:      meta.Exclusive,
		FencingToken:   rec.Lease.Epoch,
		ModRev:         rec.ModRev,
		AcquiredAt:     meta.AcquiredAt.UTC(),
		ExpiresAt:      rec.Lease.ExpiresAt.UTC(),
		Released:       meta.Released,
		IdempotencyKey: meta.IdempotencyKey,
	}, meta, nil
}

func isLeaseActive(rec lease.Record, meta quasarLeasePayload, now time.Time) bool {
	return rec.Exists && !meta.Released && now.Before(rec.Lease.ExpiresAt.UTC())
}

// AcquireDeviceLease atomically acquires a monotonically fenced lease on
// `/hanzo/ha/compute/leases/<device_id>`. Any active conflicting exclusive lease is
// deterministically rejected with *LeaseConflictError; quorum loss fails closed
// with ErrLeaseQuorumLost.
func (a *QuasarLeaseAuthority) AcquireDeviceLease(ctx context.Context, req DeviceLeaseRequest) (FencedLease, error) {
	if a == nil || a.store == nil {
		return FencedLease{}, ErrLeaseQuorumLost
	}
	key, err := QuasarDeviceLeaseKey(req.DeviceID)
	if err != nil {
		return FencedLease{}, err
	}
	if strings.TrimSpace(req.ReservationID) == "" {
		return FencedLease{}, errors.New("compute: reservation id is required for lease acquisition")
	}
	if strings.TrimSpace(req.Holder) == "" {
		return FencedLease{}, errors.New("compute: holder is required for lease acquisition")
	}
	ttl := req.TTL
	if ttl <= 0 {
		ttl = DefaultLeaseDuration
	}
	normDev := strings.ToLower(strings.TrimSpace(req.DeviceID))

	for attempt := 0; attempt < maxQuasarCASRetries; attempt++ {
		now := a.now()
		rec, err := a.store.Get(ctx, key)
		if err != nil {
			return FencedLease{}, wrapStoreErr(err)
		}

		var nextEpoch uint64 = 1
		if rec.Exists {
			fl, meta, decErr := decodeFencedLease(key, rec)
			if decErr != nil {
				return FencedLease{}, decErr
			}
			if isLeaseActive(rec, meta, now) {
				// Idempotent retry by the same caller + reservation or idempotency key.
				if meta.Org == req.Org && meta.Holder == req.Holder &&
					(meta.ReservationID == req.ReservationID || (req.IdempotencyKey != "" && meta.IdempotencyKey == req.IdempotencyKey)) {
					if meta.Exclusive == req.Exclusive {
						return fl, nil
					}
					return FencedLease{}, &LeaseConflictError{
						DeviceID:              normDev,
						LeaseKey:              key,
						BlockingReservationID: meta.ReservationID,
						Holder:                meta.Holder,
						FencingToken:          rec.Lease.Epoch,
						ExpiresAt:             rec.Lease.ExpiresAt.UTC(),
					}
				}
				if req.Exclusive || meta.Exclusive {
					return FencedLease{}, &LeaseConflictError{
						DeviceID:              normDev,
						LeaseKey:              key,
						BlockingReservationID: meta.ReservationID,
						Holder:                meta.Holder,
						FencingToken:          rec.Lease.Epoch,
						ExpiresAt:             rec.Lease.ExpiresAt.UTC(),
					}
				}
			}
			nextEpoch = rec.Lease.Epoch + 1
		}

		payload := quasarLeasePayload{
			Org:            req.Org,
			DeviceID:       normDev,
			ReservationID:  req.ReservationID,
			Holder:         req.Holder,
			Exclusive:      req.Exclusive,
			IdempotencyKey: req.IdempotencyKey,
			AcquiredAt:     now,
			Released:       false,
		}
		payloadBytes, err := json.Marshal(payload)
		if err != nil {
			return FencedLease{}, err
		}

		wl := lease.WriterLease{
			Key:       key,
			Node:      leaseOwnerNode(a.nodeID, req.Org, req.Holder, req.ReservationID),
			Addr:      a.nodeID,
			Epoch:     nextEpoch,
			TTLSec:    max(int(math.Ceil(ttl.Seconds())), 1),
			ExpiresAt: now.Add(ttl),
			UpdatedAt: now,
			Payload:   string(payloadBytes),
		}

		var (
			ok      bool
			written lease.Record
		)
		if !rec.Exists {
			ok, written, err = a.store.Create(ctx, key, wl)
		} else {
			ok, written, err = a.store.CompareAndSwap(ctx, key, rec.ModRev, wl)
		}
		if err != nil {
			if errors.Is(err, lease.ErrStaleEpoch) || errors.Is(err, lease.ErrNotLeaseHolder) {
				// Re-check whether a concurrent winner now holds an active exclusive lease.
				if latest, gerr := a.store.Get(ctx, key); gerr == nil && latest.Exists {
					if _, lmeta, derr := decodeFencedLease(key, latest); derr == nil && isLeaseActive(latest, lmeta, a.now()) && (req.Exclusive || lmeta.Exclusive) {
						return FencedLease{}, &LeaseConflictError{
							DeviceID:              normDev,
							LeaseKey:              key,
							BlockingReservationID: lmeta.ReservationID,
							Holder:                lmeta.Holder,
							FencingToken:          latest.Lease.Epoch,
							ExpiresAt:             latest.Lease.ExpiresAt.UTC(),
						}
					}
				}
				continue
			}
			return FencedLease{}, wrapStoreErr(err)
		}
		if ok {
			fl, _, decErr := decodeFencedLease(key, written)
			return fl, decErr
		}
		// Lost CAS race: check if the winner holds an active conflicting exclusive lease.
		if written.Exists {
			if _, lmeta, derr := decodeFencedLease(key, written); derr == nil && isLeaseActive(written, lmeta, a.now()) && (req.Exclusive || lmeta.Exclusive) {
				return FencedLease{}, &LeaseConflictError{
					DeviceID:              normDev,
					LeaseKey:              key,
					BlockingReservationID: lmeta.ReservationID,
					Holder:                lmeta.Holder,
					FencingToken:          written.Lease.Epoch,
					ExpiresAt:             written.Lease.ExpiresAt.UTC(),
				}
			}
		}
	}

	return FencedLease{}, fmt.Errorf("%w: exhausted CAS retries on %s", ErrLeaseConflict, key)
}

// AcquireReservation atomically acquires exclusive Quasar leases across all
// requested devices in canonical sorted order and records the parent reservation
// key `/hanzo/ha/compute/reservations/<reservation_id>`. Any conflict or quorum
// failure rolls back previously acquired device leases in this call (zero partial
// holds, zero oversell).
func (a *QuasarLeaseAuthority) AcquireReservation(ctx context.Context, req ReservationLeaseRequest) (ReservationGrant, error) {
	if a == nil || a.store == nil {
		return ReservationGrant{}, ErrLeaseQuorumLost
	}
	if len(req.Targets) == 0 {
		return ReservationGrant{}, errors.New("compute: at least one target device is required")
	}
	resKey, err := QuasarReservationLeaseKey(req.ReservationID)
	if err != nil {
		return ReservationGrant{}, err
	}
	ttl := req.TTL
	if ttl <= 0 {
		ttl = DefaultLeaseDuration
	}

	sortedTargets := make([]string, 0, len(req.Targets))
	seen := make(map[string]struct{}, len(req.Targets))
	for _, raw := range req.Targets {
		t := strings.ToLower(strings.TrimSpace(raw))
		if t == "" {
			continue
		}
		if _, dup := seen[t]; dup {
			continue
		}
		seen[t] = struct{}{}
		sortedTargets = append(sortedTargets, t)
	}
	if len(sortedTargets) == 0 {
		return ReservationGrant{}, errors.New("compute: at least one valid target device is required")
	}
	slices.Sort(sortedTargets)

	acquired := make([]FencedLease, 0, len(sortedTargets))
	deviceTokens := make(map[string]uint64, len(sortedTargets))
	var maxToken uint64

	rollback := func() {
		for i := len(acquired) - 1; i >= 0; i-- {
			_ = a.ReleaseDeviceLease(ctx, acquired[i].DeviceID, req.Holder, req.ReservationID, true)
		}
	}

	for _, dev := range sortedTargets {
		fl, acqErr := a.AcquireDeviceLease(ctx, DeviceLeaseRequest{
			Org:            req.Org,
			DeviceID:       dev,
			ReservationID:  req.ReservationID,
			Holder:         req.Holder,
			Exclusive:      req.Exclusive,
			TTL:            ttl,
			IdempotencyKey: req.IdempotencyKey,
		})
		if acqErr != nil {
			rollback()
			return ReservationGrant{}, acqErr
		}
		// Idempotent replay hit an existing active lease with the original reservation id.
		if req.IdempotencyKey != "" && fl.ReservationID != "" && fl.ReservationID != req.ReservationID {
			if existingKey, kerr := QuasarReservationLeaseKey(fl.ReservationID); kerr == nil {
				if existingRec, gerr := a.store.Get(ctx, existingKey); gerr == nil && existingRec.Exists {
					if _, emeta, derr := decodeFencedLease(existingKey, existingRec); derr == nil &&
						isLeaseActive(existingRec, emeta, a.now()) && slices.Equal(emeta.Targets, sortedTargets) {
						return ReservationGrant{
							ReservationID: fl.ReservationID,
							LeaseKey:      existingKey,
							FencingToken:  existingRec.Lease.Epoch,
							DeviceTokens:  map[string]uint64{dev: fl.FencingToken},
							AcquiredAt:    emeta.AcquiredAt.UTC(),
							ExpiresAt:     existingRec.Lease.ExpiresAt.UTC(),
						}, nil
					}
				}
			}
			rollback()
			return ReservationGrant{}, &LeaseConflictError{
				DeviceID:              dev,
				LeaseKey:              fl.LeaseKey,
				BlockingReservationID: fl.ReservationID,
				Holder:                fl.Holder,
				FencingToken:          fl.FencingToken,
				ExpiresAt:             fl.ExpiresAt,
			}
		}
		acquired = append(acquired, fl)
		deviceTokens[dev] = fl.FencingToken
		if fl.FencingToken > maxToken {
			maxToken = fl.FencingToken
		}
	}

	now := a.now()
	resPayloadBytes, err := json.Marshal(quasarLeasePayload{
		Org:            req.Org,
		ReservationID:  req.ReservationID,
		Holder:         req.Holder,
		Exclusive:      req.Exclusive,
		Targets:        sortedTargets,
		IdempotencyKey: req.IdempotencyKey,
		AcquiredAt:     now,
		Released:       false,
	})
	if err != nil {
		rollback()
		return ReservationGrant{}, err
	}

	resRec, err := a.store.Get(ctx, resKey)
	if err != nil {
		rollback()
		return ReservationGrant{}, wrapStoreErr(err)
	}
	resEpoch := max(maxToken, resRec.Lease.Epoch+1)
	resLease := lease.WriterLease{
		Key:       resKey,
		Node:      leaseOwnerNode(a.nodeID, req.Org, req.Holder, req.ReservationID),
		Addr:      a.nodeID,
		Epoch:     resEpoch,
		TTLSec:    max(int(math.Ceil(ttl.Seconds())), 1),
		ExpiresAt: now.Add(ttl),
		UpdatedAt: now,
		Payload:   string(resPayloadBytes),
	}
	var ok bool
	if !resRec.Exists {
		ok, resRec, err = a.store.Create(ctx, resKey, resLease)
	} else {
		ok, resRec, err = a.store.CompareAndSwap(ctx, resKey, resRec.ModRev, resLease)
	}
	if err != nil || !ok {
		rollback()
		if err != nil {
			return ReservationGrant{}, wrapStoreErr(err)
		}
		return ReservationGrant{}, fmt.Errorf("%w: reservation key %s conflicted", ErrLeaseConflict, resKey)
	}

	return ReservationGrant{
		ReservationID: req.ReservationID,
		LeaseKey:      resKey,
		FencingToken:  resRec.Lease.Epoch,
		DeviceTokens:  deviceTokens,
		AcquiredAt:    now,
		ExpiresAt:     resRec.Lease.ExpiresAt.UTC(),
	}, nil
}

// RenewDeviceLease extends an active device lease and strictly advances its
// monotonic fencing token. Rejects expired leases, mismatched holders/reservations,
// stale fencing tokens, and quorum loss.
func (a *QuasarLeaseAuthority) RenewDeviceLease(ctx context.Context, deviceID, holder, reservationID string, presentedToken uint64, ttl time.Duration) (FencedLease, error) {
	if a == nil || a.store == nil {
		return FencedLease{}, ErrLeaseQuorumLost
	}
	key, err := QuasarDeviceLeaseKey(deviceID)
	if err != nil {
		return FencedLease{}, err
	}
	if presentedToken == 0 {
		return FencedLease{}, ErrStaleFencingToken
	}
	if ttl <= 0 {
		ttl = DefaultLeaseDuration
	}

	now := a.now()
	rec, err := a.store.Get(ctx, key)
	if err != nil {
		return FencedLease{}, wrapStoreErr(err)
	}
	if !rec.Exists {
		return FencedLease{}, ErrLeaseNotFound
	}
	_, meta, err := decodeFencedLease(key, rec)
	if err != nil {
		return FencedLease{}, err
	}
	if meta.Released || !now.Before(rec.Lease.ExpiresAt.UTC()) {
		return FencedLease{}, ErrLeaseExpired
	}
	if rec.Lease.Epoch != presentedToken {
		return FencedLease{}, fmt.Errorf("%w: presented=%d current=%d", ErrStaleFencingToken, presentedToken, rec.Lease.Epoch)
	}
	if meta.Holder != holder || (reservationID != "" && meta.ReservationID != reservationID) {
		return FencedLease{}, ErrLeaseHolderMismatch
	}

	next := rec.Lease
	next.Epoch = rec.Lease.Epoch + 1
	next.TTLSec = max(int(math.Ceil(ttl.Seconds())), 1)
	next.ExpiresAt = now.Add(ttl)
	next.UpdatedAt = now

	ok, written, err := a.store.CompareAndSwap(ctx, key, rec.ModRev, next)
	if err != nil {
		return FencedLease{}, wrapStoreErr(err)
	}
	if !ok {
		return FencedLease{}, fmt.Errorf("%w: concurrent lease transition on %s", ErrStaleFencingToken, key)
	}
	fl, _, decErr := decodeFencedLease(key, written)
	return fl, decErr
}

// ReleaseDeviceLease releases a device lease and increments its epoch so any
// previously issued fencing token is permanently fenced out.
func (a *QuasarLeaseAuthority) ReleaseDeviceLease(ctx context.Context, deviceID, holder, reservationID string, isSuper bool) error {
	if a == nil || a.store == nil {
		return ErrLeaseQuorumLost
	}
	key, err := QuasarDeviceLeaseKey(deviceID)
	if err != nil {
		return err
	}

	for attempt := 0; attempt < maxQuasarCASRetries; attempt++ {
		now := a.now()
		rec, err := a.store.Get(ctx, key)
		if err != nil {
			return wrapStoreErr(err)
		}
		if !rec.Exists {
			return nil
		}
		_, meta, err := decodeFencedLease(key, rec)
		if err != nil {
			return err
		}
		if reservationID != "" && meta.ReservationID != reservationID {
			// Already superseded by another reservation; nothing to release for this id.
			return nil
		}
		if !isSuper && meta.Holder != holder {
			return ErrLeaseHolderMismatch
		}
		if meta.Released {
			return nil
		}
		meta.Released = true
		payloadBytes, err := json.Marshal(meta)
		if err != nil {
			return err
		}
		next := rec.Lease
		next.Epoch = rec.Lease.Epoch + 1
		next.ExpiresAt = now
		next.UpdatedAt = now
		next.Payload = string(payloadBytes)

		ok, _, err := a.store.CompareAndSwap(ctx, key, rec.ModRev, next)
		if err != nil {
			return wrapStoreErr(err)
		}
		if ok {
			return nil
		}
	}
	return fmt.Errorf("%w: release CAS contention on %s", ErrStaleFencingToken, key)
}

// ReleaseReservation releases the reservation key and all associated device leases.
func (a *QuasarLeaseAuthority) ReleaseReservation(ctx context.Context, reservationID string, devices []string, holder string, isSuper bool) error {
	if a == nil || a.store == nil {
		return ErrLeaseQuorumLost
	}
	var errs []error
	for _, dev := range devices {
		if err := a.ReleaseDeviceLease(ctx, dev, holder, reservationID, isSuper); err != nil {
			errs = append(errs, err)
		}
	}
	if resKey, err := QuasarReservationLeaseKey(reservationID); err == nil {
		now := a.now()
		if rec, gerr := a.store.Get(ctx, resKey); gerr != nil {
			errs = append(errs, wrapStoreErr(gerr))
		} else if rec.Exists {
			if _, meta, derr := decodeFencedLease(resKey, rec); derr == nil && !meta.Released {
				if isSuper || meta.Holder == holder {
					meta.Released = true
					if b, merr := json.Marshal(meta); merr == nil {
						next := rec.Lease
						next.Epoch = rec.Lease.Epoch + 1
						next.ExpiresAt = now
						next.UpdatedAt = now
						next.Payload = string(b)
						if _, _, cerr := a.store.CompareAndSwap(ctx, resKey, rec.ModRev, next); cerr != nil {
							errs = append(errs, wrapStoreErr(cerr))
						}
					}
				}
			}
		}
	}
	return errors.Join(errs...)
}

// ValidateFencingToken is the fail-closed fencing gate for worker result commits,
// job dispatch, and billing settlement. It rejects:
//   - quorum loss (ErrLeaseQuorumLost)
//   - missing leases (ErrLeaseNotFound)
//   - zero or stale/superseded fencing tokens (ErrStaleFencingToken)
//   - expired or released leases (ErrLeaseExpired)
//   - mismatched reservation IDs (ErrLeaseHolderMismatch)
func (a *QuasarLeaseAuthority) ValidateFencingToken(ctx context.Context, deviceID, reservationID string, presentedToken uint64) (FencedLease, error) {
	if a == nil || a.store == nil {
		return FencedLease{}, ErrLeaseQuorumLost
	}
	key, err := QuasarDeviceLeaseKey(deviceID)
	if err != nil {
		return FencedLease{}, err
	}
	if presentedToken == 0 {
		return FencedLease{}, ErrStaleFencingToken
	}
	now := a.now()
	rec, err := a.store.Get(ctx, key)
	if err != nil {
		return FencedLease{}, wrapStoreErr(err)
	}
	if !rec.Exists {
		return FencedLease{}, ErrLeaseNotFound
	}
	fl, meta, err := decodeFencedLease(key, rec)
	if err != nil {
		return FencedLease{}, err
	}
	if presentedToken != rec.Lease.Epoch {
		return FencedLease{}, fmt.Errorf("%w: presented=%d current=%d", ErrStaleFencingToken, presentedToken, rec.Lease.Epoch)
	}
	if meta.Released || !now.Before(rec.Lease.ExpiresAt.UTC()) {
		return FencedLease{}, ErrLeaseExpired
	}
	if reservationID != "" && meta.ReservationID != reservationID {
		return FencedLease{}, ErrLeaseHolderMismatch
	}
	return fl, nil
}

// CheckDeviceAdmission verifies against Quasar whether a job targeting deviceID
// may be admitted and returns the authoritative fencing token when an active
// matching lease holds the device.
func (a *QuasarLeaseAuthority) CheckDeviceAdmission(ctx context.Context, deviceID, reservationID, callerUser string, isSuper bool, presentedToken uint64) (uint64, error) {
	if a == nil || a.store == nil {
		return 0, ErrLeaseQuorumLost
	}
	if strings.TrimSpace(deviceID) == "" {
		return 0, nil
	}
	key, err := QuasarDeviceLeaseKey(deviceID)
	if err != nil {
		return 0, err
	}
	now := a.now()
	rec, err := a.store.Get(ctx, key)
	if err != nil {
		return 0, wrapStoreErr(err)
	}
	if !rec.Exists {
		if presentedToken > 0 {
			return 0, ErrLeaseExpired
		}
		return 0, nil
	}
	_, meta, err := decodeFencedLease(key, rec)
	if err != nil {
		return 0, err
	}
	if !isLeaseActive(rec, meta, now) {
		if presentedToken > 0 {
			return 0, ErrLeaseExpired
		}
		return 0, nil
	}
	if !meta.Exclusive {
		if presentedToken > 0 && presentedToken != rec.Lease.Epoch {
			return 0, fmt.Errorf("%w: presented=%d current=%d", ErrStaleFencingToken, presentedToken, rec.Lease.Epoch)
		}
		return rec.Lease.Epoch, nil
	}
	if reservationID == "" || meta.ReservationID != reservationID || (meta.Holder != callerUser && !isSuper) {
		return 0, (&LeaseConflictError{
			DeviceID:              strings.ToLower(strings.TrimSpace(deviceID)),
			LeaseKey:              key,
			BlockingReservationID: meta.ReservationID,
			Holder:                meta.Holder,
			FencingToken:          rec.Lease.Epoch,
			ExpiresAt:             rec.Lease.ExpiresAt.UTC(),
		}).ToReservationConflict(now)
	}
	if presentedToken > 0 && presentedToken != rec.Lease.Epoch {
		return 0, fmt.Errorf("%w: presented=%d current=%d", ErrStaleFencingToken, presentedToken, rec.Lease.Epoch)
	}
	return rec.Lease.Epoch, nil
}

// InspectDeviceLease returns the current Quasar lease state for deviceID.
func (a *QuasarLeaseAuthority) InspectDeviceLease(ctx context.Context, deviceID string) (FencedLease, bool, error) {
	if a == nil || a.store == nil {
		return FencedLease{}, false, ErrLeaseQuorumLost
	}
	key, err := QuasarDeviceLeaseKey(deviceID)
	if err != nil {
		return FencedLease{}, false, err
	}
	rec, err := a.store.Get(ctx, key)
	if err != nil {
		return FencedLease{}, false, wrapStoreErr(err)
	}
	if !rec.Exists {
		return FencedLease{}, false, nil
	}
	fl, _, err := decodeFencedLease(key, rec)
	if err != nil {
		return FencedLease{}, false, err
	}
	return fl, true, nil
}
