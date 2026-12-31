// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

// quasar_lease.go implements the P0 Quasar-backed exclusive resource lease and
// monotonic fencing token authority for apps/compute.
//
// Canonical key scheme:
//   - /hanzo/ha/compute/leases/<device_id>
//   - /hanzo/ha/compute/orgs/<org>/reservations/<reservation_id>
//   - /hanzo/ha/compute/orgs/<org>/jobs/<job_id>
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

	"hanzo.ai/cloud/sdk/zt"
	"hanzo.ai/ha/hanzodlease"
	"hanzo.ai/ha/lease"
)

const (
	// QuasarDeviceLeasePrefix is the canonical Quasar key prefix for exclusive
	// per-device compute leases.
	QuasarDeviceLeasePrefix = "/hanzo/ha/compute/leases/"
	// QuasarOrgPrefix is the canonical Quasar key prefix for org-scoped
	// compute coordination records (reservations and GPU jobs).
	QuasarOrgPrefix = "/hanzo/ha/compute/orgs/"
	// QuasarReservationLeasePrefix is the legacy unscoped reservation prefix
	// retained for constant compatibility; canonical keys are org-scoped via
	// QuasarReservationLeaseKey(org, reservationID).
	QuasarReservationLeasePrefix = "/hanzo/ha/compute/reservations/"
	// QuasarJobLeasePrefix is the legacy unscoped job prefix retained for
	// constant compatibility; canonical keys are org-scoped via
	// QuasarJobLeaseKey(org, jobID).
	QuasarJobLeasePrefix = "/hanzo/ha/compute/jobs/"

	maxQuasarCASRetries = 8
)

var (
	// ErrLeaseConflict indicates an active conflicting exclusive lease holds the device or job.
	ErrLeaseConflict = errors.New("compute: conflicting exclusive lease")
	// ErrLeaseExpired indicates the lease has expired or been explicitly released.
	ErrLeaseExpired = errors.New("compute: lease expired or released")
	// ErrStaleFencingToken indicates the presented fencing token is zero, regressive,
	// or superseded by a newer monotonic epoch.
	ErrStaleFencingToken = errors.New("compute: stale or invalid fencing token")
	// ErrLeaseNotFound indicates no lease exists for the requested key.
	ErrLeaseNotFound = errors.New("compute: lease not found")
	// ErrLeaseHolderMismatch indicates the caller, worker, or reservation id does not own the lease.
	ErrLeaseHolderMismatch = errors.New("compute: lease holder or reservation mismatch")
	// ErrJobLeaseTerminal indicates a GPU job lease has already reached a terminal state
	// (completed, failed, or canceled) and cannot be claimed, renewed, or overwritten.
	ErrJobLeaseTerminal = errors.New("compute: gpu job lease is terminal")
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
	return fmt.Sprintf("device %s already leased until %s",
		e.DeviceID, e.ExpiresAt.UTC().Format(time.RFC3339))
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

func normalizeQuasarOrg(org string) (string, error) {
	o := strings.ToLower(strings.TrimSpace(org))
	if o == "" || strings.ContainsAny(o, "/\\ \t\r\n") || strings.Contains(o, "..") {
		return "", fmt.Errorf("compute: invalid org %q for lease key", org)
	}
	return o, nil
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

// QuasarReservationLeaseKey returns the canonical org-scoped Quasar lease key
// `/hanzo/ha/compute/orgs/<org>/reservations/<reservation_id>` for a reservation.
func QuasarReservationLeaseKey(org, reservationID string) (string, error) {
	normOrg, err := normalizeQuasarOrg(org)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(reservationID)
	if id == "" || strings.ContainsAny(id, "/\\ \t\r\n") || strings.Contains(id, "..") {
		return "", fmt.Errorf("compute: invalid reservation id %q for lease key", reservationID)
	}
	return QuasarOrgPrefix + normOrg + "/reservations/" + id, nil
}

// QuasarJobLeaseKey returns the canonical org-scoped Quasar lease key
// `/hanzo/ha/compute/orgs/<org>/jobs/<job_id>` for a GPU execution job.
func QuasarJobLeaseKey(org, jobID string) (string, error) {
	normOrg, err := normalizeQuasarOrg(org)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(jobID)
	if id == "" || strings.ContainsAny(id, "/\\ \t\r\n") || strings.Contains(id, "..") {
		return "", fmt.Errorf("compute: invalid job id %q for lease key", jobID)
	}
	return QuasarOrgPrefix + normOrg + "/jobs/" + id, nil
}

// JobLeaseConflictError is returned when a worker attempts to claim a GPU job
// that is already actively claimed by another worker.
type JobLeaseConflictError struct {
	JobID        string
	LeaseKey     string
	ActiveWorker string
	FencingToken uint64
	ExpiresAt    time.Time
}

func (e *JobLeaseConflictError) Error() string {
	return fmt.Sprintf("job %s already claimed until %s",
		e.JobID, e.ExpiresAt.UTC().Format(time.RFC3339))
}

func (e *JobLeaseConflictError) Unwrap() error { return ErrLeaseConflict }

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
	Targets       []string          `json:"targets,omitempty"`
	FencingToken  uint64            `json:"fencing_token"`
	DeviceTokens  map[string]uint64 `json:"device_tokens"`
	AcquiredAt    time.Time         `json:"acquired_at"`
	RenewedAt     time.Time         `json:"renewed_at,omitempty"`
	ExpiresAt     time.Time         `json:"expires_at"`
	Idempotent    bool              `json:"idempotent,omitempty"`
}

// JobLeaseState is the closed lifecycle state of a Quasar-backed GPU job lease.
type JobLeaseState string

const (
	JobLeaseClaimed   JobLeaseState = "claimed"
	JobLeaseCompleted JobLeaseState = "completed"
	JobLeaseFailed    JobLeaseState = "failed"
	JobLeaseCanceled  JobLeaseState = "canceled"
)

func (s JobLeaseState) isTerminal() bool {
	return s == JobLeaseCompleted || s == JobLeaseFailed || s == JobLeaseCanceled
}

// JobLease represents one Quasar-certified exclusive GPU job execution lease
// and its strictly monotonic fencing token.
type JobLease struct {
	LeaseKey           string        `json:"lease_key"`
	JobID              string        `json:"job_id"`
	RunID              string        `json:"run_id,omitempty"`
	Org                string        `json:"org"`
	DeviceID           string        `json:"device_id,omitempty"`
	ReservationID      string        `json:"reservation_id,omitempty"`
	WorkerID           string        `json:"worker_id,omitempty"`
	Attempt            int           `json:"attempt"`
	FencingToken       uint64        `json:"fencing_token"`
	CommittedToken     uint64        `json:"committed_token,omitempty"`
	DeviceFencingToken uint64        `json:"device_fencing_token,omitempty"`
	ModRev             int64         `json:"mod_rev"`
	State              JobLeaseState `json:"state"`
	ClaimedAt          time.Time     `json:"claimed_at,omitempty"`
	ExpiresAt          time.Time     `json:"expires_at,omitempty"`
	CompletedAt        time.Time     `json:"completed_at,omitempty"`
	ResultDigest       string        `json:"result_digest,omitempty"`
	Reason             string        `json:"reason,omitempty"`
	IdempotencyKey     string        `json:"idempotency_key,omitempty"`
}

// JobClaimRequest requests an exclusive Quasar lease to execute a GPU job.
type JobClaimRequest struct {
	Org                string
	JobID              string
	RunID              string
	DeviceID           string
	ReservationID      string
	Holder             string
	IsSuper            bool
	WorkerID           string
	DeviceFencingToken uint64
	TTL                time.Duration
	IdempotencyKey     string
}

// JobRenewRequest extends an active GPU job lease while presenting the exact
// current monotonic fencing token.
type JobRenewRequest struct {
	Org            string
	JobID          string
	WorkerID       string
	PresentedToken uint64
	TTL            time.Duration
}

// JobCompleteRequest commits a terminal execution outcome gated by the worker's
// current monotonic fencing token.
type JobCompleteRequest struct {
	Org            string
	JobID          string
	WorkerID       string
	PresentedToken uint64
	Failed         bool
	ResultDigest   string
	Reason         string
	IdempotencyKey string
}

// JobCancelRequest cancels a GPU job lease, advancing its epoch to fence out
// any active worker holding an earlier token.
type JobCancelRequest struct {
	Org            string
	JobID          string
	RunID          string
	DeviceID       string
	PresentedToken uint64
	IsSuper        bool
	Reason         string
}

type quasarJobLeasePayload struct {
	Org                    string        `json:"org"`
	JobID                  string        `json:"job_id"`
	RunID                  string        `json:"run_id,omitempty"`
	DeviceID               string        `json:"device_id,omitempty"`
	ReservationID          string        `json:"reservation_id,omitempty"`
	WorkerID               string        `json:"worker_id,omitempty"`
	Attempt                int           `json:"attempt"`
	CommittedToken         uint64        `json:"committed_token,omitempty"`
	DeviceFencingToken     uint64        `json:"device_fencing_token,omitempty"`
	State                  JobLeaseState `json:"state"`
	ClaimedAt              time.Time     `json:"claimed_at,omitempty"`
	CompletedAt            time.Time     `json:"completed_at,omitempty"`
	ResultDigest           string        `json:"result_digest,omitempty"`
	Reason                 string        `json:"reason,omitempty"`
	IdempotencyKey         string        `json:"idempotency_key,omitempty"`
	CompleteIdempotencyKey string        `json:"complete_idempotency_key,omitempty"`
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
// hanzodlease.NewStore over Pure-PQ ZAP when QUASAR_ZAP_ENDPOINTS or
// QUASAR_LEASE_ENDPOINTS is set (or QUASAR_ENDPOINTS uses zap+pq://).
// When unconfigured, it returns a deterministic in-memory authority for single-node
// dev and unit tests. When endpoints ARE configured but invalid or missing PQ TLS,
// it fails closed with an error rather than silently downgrading.
func NewQuasarLeaseAuthorityFromEnv(nodeID string, clock func() time.Time) (*QuasarLeaseAuthority, error) {
	raw := strings.TrimSpace(os.Getenv("QUASAR_ZAP_ENDPOINTS"))
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("QUASAR_LEASE_ENDPOINTS"))
	}
	if raw == "" {
		candidate := strings.TrimSpace(os.Getenv("QUASAR_ENDPOINTS"))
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
		strings.TrimSpace(os.Getenv("QUASAR_HA_TOKEN")),
		strings.TrimSpace(os.Getenv("HA_TOKEN")),
	)
	tokenFile := cmp.Or(
		strings.TrimSpace(os.Getenv("QUASAR_HA_TOKEN_FILE")),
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
	resolved, err := zt.ResolvePQTLSFiles(zt.PQTLSFiles{
		CAFile:     strings.TrimSpace(os.Getenv("QUASAR_CA_FILE")),
		CertFile:   strings.TrimSpace(os.Getenv("QUASAR_CERT_FILE")),
		KeyFile:    strings.TrimSpace(os.Getenv("QUASAR_KEY_FILE")),
		ServerName: strings.TrimSpace(os.Getenv("QUASAR_SERVER_NAME")),
	})
	if err != nil {
		return nil, err
	}
	caFile, certFile, keyFile := resolved.CAFile, resolved.CertFile, resolved.KeyFile
	if caFile == "" && certFile == "" && keyFile == "" {
		return nil, nil
	}
	serverName := cmp.Or(resolved.ServerName, zt.DefaultPQTLSServerName)
	cfg := &tls.Config{
		MinVersion: tls.VersionTLS13,
		ServerName: serverName,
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
	if errors.Is(err, lease.ErrQuorumLost) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return fmt.Errorf("%w: %w", ErrLeaseQuorumLost, err)
	}
	if errors.Is(err, lease.ErrStaleEpoch) {
		return fmt.Errorf("%w: %w", ErrStaleFencingToken, err)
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
	org, err := normalizeQuasarOrg(req.Org)
	if err != nil {
		return FencedLease{}, err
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
	conflictFor := func(meta quasarLeasePayload, rec lease.Record) *LeaseConflictError {
		ce := &LeaseConflictError{
			DeviceID:     normDev,
			LeaseKey:     key,
			FencingToken: rec.Lease.Epoch,
			ExpiresAt:    rec.Lease.ExpiresAt.UTC(),
		}
		if strings.EqualFold(strings.TrimSpace(meta.Org), org) {
			ce.BlockingReservationID = meta.ReservationID
			ce.Holder = meta.Holder
		}
		return ce
	}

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
				if strings.EqualFold(strings.TrimSpace(meta.Org), org) && meta.Holder == req.Holder &&
					(meta.ReservationID == req.ReservationID || (req.IdempotencyKey != "" && meta.IdempotencyKey == req.IdempotencyKey)) {
					if meta.Exclusive == req.Exclusive {
						return fl, nil
					}
					return FencedLease{}, conflictFor(meta, rec)
				}
				if req.Exclusive || meta.Exclusive {
					return FencedLease{}, conflictFor(meta, rec)
				}
			}
			nextEpoch = rec.Lease.Epoch + 1
		}

		payload := quasarLeasePayload{
			Org:            org,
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
			Node:      leaseOwnerNode(a.nodeID, org, req.Holder, req.ReservationID),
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
						return FencedLease{}, conflictFor(lmeta, latest)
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
				return FencedLease{}, conflictFor(lmeta, written)
			}
		}
	}

	return FencedLease{}, fmt.Errorf("%w: exhausted CAS retries on %s", ErrLeaseConflict, key)
}

// AcquireReservation atomically acquires exclusive Quasar leases across all
// requested devices in canonical sorted order and records the parent reservation
// key `/hanzo/ha/compute/orgs/<org>/reservations/<reservation_id>`. Any conflict or
// quorum failure rolls back previously acquired device leases in this call (zero
// partial holds, zero oversell).
func (a *QuasarLeaseAuthority) AcquireReservation(ctx context.Context, req ReservationLeaseRequest) (ReservationGrant, error) {
	if a == nil || a.store == nil {
		return ReservationGrant{}, ErrLeaseQuorumLost
	}
	if len(req.Targets) == 0 {
		return ReservationGrant{}, errors.New("compute: at least one target device is required")
	}
	org, err := normalizeQuasarOrg(req.Org)
	if err != nil {
		return ReservationGrant{}, err
	}
	resKey, err := QuasarReservationLeaseKey(org, req.ReservationID)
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
		rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		for i := len(acquired) - 1; i >= 0; i-- {
			_ = a.ReleaseDeviceLease(rbCtx, org, acquired[i].DeviceID, req.Holder, req.ReservationID, true)
		}
	}

	for _, dev := range sortedTargets {
		fl, acqErr := a.AcquireDeviceLease(ctx, DeviceLeaseRequest{
			Org:            org,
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
			if existingKey, kerr := QuasarReservationLeaseKey(org, fl.ReservationID); kerr == nil {
				if existingRec, gerr := a.store.Get(ctx, existingKey); gerr == nil && existingRec.Exists {
					if _, emeta, derr := decodeFencedLease(existingKey, existingRec); derr == nil &&
						isLeaseActive(existingRec, emeta, a.now()) &&
						strings.EqualFold(strings.TrimSpace(emeta.Org), org) && emeta.Holder == req.Holder && emeta.Exclusive == req.Exclusive &&
						slices.Equal(emeta.Targets, sortedTargets) {
						existingTokens := make(map[string]uint64, len(sortedTargets))
						existingTokens[dev] = fl.FencingToken
						for _, t := range sortedTargets {
							if t == dev {
								continue
							}
							if tfl, tok, terr := a.InspectDeviceLease(ctx, t); terr == nil && tok && tfl.ReservationID == fl.ReservationID {
								existingTokens[t] = tfl.FencingToken
							}
						}
						return ReservationGrant{
							ReservationID: fl.ReservationID,
							LeaseKey:      existingKey,
							Targets:       slices.Clone(emeta.Targets),
							FencingToken:  existingRec.Lease.Epoch,
							DeviceTokens:  existingTokens,
							AcquiredAt:    emeta.AcquiredAt.UTC(),
							ExpiresAt:     existingRec.Lease.ExpiresAt.UTC(),
							Idempotent:    true,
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
		Org:            org,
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
		Node:      leaseOwnerNode(a.nodeID, org, req.Holder, req.ReservationID),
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
		Targets:       sortedTargets,
		FencingToken:  resRec.Lease.Epoch,
		DeviceTokens:  deviceTokens,
		AcquiredAt:    now,
		ExpiresAt:     resRec.Lease.ExpiresAt.UTC(),
	}, nil
}

// RenewReservation atomically extends an active multi-device reservation and
// strictly advances its monotonic fencing token and every target device's epoch.
// Rejects zero/stale fencing tokens, expired/released reservations, cross-org or
// mismatched holders, and quorum loss fail-closed. If any device or parent CAS
// fails mid-renewal, previously updated devices are compensated back to their
// prior expiration window so multi-device split-brain cannot occur.
func (a *QuasarLeaseAuthority) RenewReservation(ctx context.Context, org, reservationID, holder string, isSuper bool, presentedToken uint64, ttl time.Duration) (ReservationGrant, error) {
	if a == nil || a.store == nil {
		return ReservationGrant{}, ErrLeaseQuorumLost
	}
	normOrg, err := normalizeQuasarOrg(org)
	if err != nil {
		return ReservationGrant{}, err
	}
	resKey, err := QuasarReservationLeaseKey(normOrg, reservationID)
	if err != nil {
		return ReservationGrant{}, err
	}
	if presentedToken == 0 {
		return ReservationGrant{}, ErrStaleFencingToken
	}
	if ttl <= 0 {
		ttl = DefaultLeaseDuration
	}

	now := a.now()
	resRec, err := a.store.Get(ctx, resKey)
	if err != nil {
		return ReservationGrant{}, wrapStoreErr(err)
	}
	if !resRec.Exists {
		return ReservationGrant{}, ErrLeaseNotFound
	}
	_, meta, err := decodeFencedLease(resKey, resRec)
	if err != nil {
		return ReservationGrant{}, err
	}
	if !strings.EqualFold(strings.TrimSpace(meta.Org), normOrg) {
		return ReservationGrant{}, ErrLeaseHolderMismatch
	}
	if resRec.Lease.Epoch != presentedToken {
		return ReservationGrant{}, fmt.Errorf("%w: presented=%d current=%d", ErrStaleFencingToken, presentedToken, resRec.Lease.Epoch)
	}
	if meta.Released || !now.Before(resRec.Lease.ExpiresAt.UTC()) {
		return ReservationGrant{}, ErrLeaseExpired
	}
	if !isSuper && meta.Holder != holder {
		return ReservationGrant{}, ErrLeaseHolderMismatch
	}

	// Preflight-verify every target device before mutating any device lease.
	type devPreflight struct {
		dev    string
		devKey string
		rec    lease.Record
	}
	preflight := make([]devPreflight, 0, len(meta.Targets))
	for _, dev := range meta.Targets {
		devKey, kerr := QuasarDeviceLeaseKey(dev)
		if kerr != nil {
			return ReservationGrant{}, kerr
		}
		drec, gerr := a.store.Get(ctx, devKey)
		if gerr != nil {
			return ReservationGrant{}, wrapStoreErr(gerr)
		}
		if !drec.Exists {
			return ReservationGrant{}, ErrLeaseExpired
		}
		_, dmeta, derr := decodeFencedLease(devKey, drec)
		if derr != nil {
			return ReservationGrant{}, derr
		}
		if !strings.EqualFold(strings.TrimSpace(dmeta.Org), normOrg) {
			return ReservationGrant{}, ErrLeaseHolderMismatch
		}
		if dmeta.Released || !now.Before(drec.Lease.ExpiresAt.UTC()) {
			return ReservationGrant{}, ErrLeaseExpired
		}
		if dmeta.ReservationID != reservationID {
			return ReservationGrant{}, ErrStaleFencingToken
		}
		preflight = append(preflight, devPreflight{dev: dev, devKey: devKey, rec: drec})
	}

	type renewedDevSnapshot struct {
		devKey        string
		prevLease     lease.WriterLease
		writtenModRev int64
		writtenEpoch  uint64
	}
	renewed := make([]renewedDevSnapshot, 0, len(preflight))
	rollbackDevices := func() {
		rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		for i := len(renewed) - 1; i >= 0; i-- {
			snap := renewed[i]
			restored := snap.prevLease
			// Preserve non-regressive monotonic epoch while restoring the exact
			// prior expiration window and metadata for the same owner.
			restored.Epoch = snap.writtenEpoch
			_, _, _ = a.store.CompareAndSwap(rbCtx, snap.devKey, snap.writtenModRev, restored)
		}
	}

	deviceTokens := make(map[string]uint64, len(preflight))
	var maxDevToken uint64
	for _, pf := range preflight {
		dnext := pf.rec.Lease
		dnext.Epoch = pf.rec.Lease.Epoch + 1
		dnext.TTLSec = max(int(math.Ceil(ttl.Seconds())), 1)
		dnext.ExpiresAt = now.Add(ttl)
		dnext.UpdatedAt = now
		ok, written, cerr := a.store.CompareAndSwap(ctx, pf.devKey, pf.rec.ModRev, dnext)
		if cerr != nil {
			rollbackDevices()
			return ReservationGrant{}, wrapStoreErr(cerr)
		}
		if !ok {
			rollbackDevices()
			return ReservationGrant{}, fmt.Errorf("%w: concurrent renew contention on %s", ErrStaleFencingToken, pf.devKey)
		}
		renewed = append(renewed, renewedDevSnapshot{
			devKey:        pf.devKey,
			prevLease:     pf.rec.Lease,
			writtenModRev: written.ModRev,
			writtenEpoch:  written.Lease.Epoch,
		})
		deviceTokens[pf.dev] = written.Lease.Epoch
		if written.Lease.Epoch > maxDevToken {
			maxDevToken = written.Lease.Epoch
		}
	}

	nextRes := resRec.Lease
	nextRes.Epoch = max(maxDevToken, resRec.Lease.Epoch+1)
	nextRes.TTLSec = max(int(math.Ceil(ttl.Seconds())), 1)
	nextRes.ExpiresAt = now.Add(ttl)
	nextRes.UpdatedAt = now
	ok, writtenRes, err := a.store.CompareAndSwap(ctx, resKey, resRec.ModRev, nextRes)
	if err != nil {
		rollbackDevices()
		return ReservationGrant{}, wrapStoreErr(err)
	}
	if !ok {
		rollbackDevices()
		return ReservationGrant{}, fmt.Errorf("%w: concurrent reservation renew on %s", ErrStaleFencingToken, resKey)
	}
	return ReservationGrant{
		ReservationID: reservationID,
		LeaseKey:      resKey,
		Targets:       slices.Clone(meta.Targets),
		FencingToken:  writtenRes.Lease.Epoch,
		DeviceTokens:  deviceTokens,
		AcquiredAt:    meta.AcquiredAt.UTC(),
		RenewedAt:     now,
		ExpiresAt:     writtenRes.Lease.ExpiresAt.UTC(),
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
func (a *QuasarLeaseAuthority) ReleaseDeviceLease(ctx context.Context, org, deviceID, holder, reservationID string, isSuper bool) error {
	if a == nil || a.store == nil {
		return ErrLeaseQuorumLost
	}
	normOrg, err := normalizeQuasarOrg(org)
	if err != nil {
		return err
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
		if !strings.EqualFold(strings.TrimSpace(meta.Org), normOrg) {
			return ErrLeaseHolderMismatch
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
func (a *QuasarLeaseAuthority) ReleaseReservation(ctx context.Context, org, reservationID string, devices []string, holder string, isSuper bool) error {
	_, err := a.ReleaseReservationFenced(ctx, org, reservationID, devices, holder, isSuper, 0)
	return err
}

// ReleaseReservationFenced verifies org ownership, holder authorization, quorum,
// and fencing token against Quasar BEFORE releasing the reservation and its target
// devices, returning the authoritative post-release monotonic fencing epoch.
// Non-SuperAdmin callers MUST present a positive matching fencing token.
func (a *QuasarLeaseAuthority) ReleaseReservationFenced(ctx context.Context, org, reservationID string, devices []string, holder string, isSuper bool, presentedToken uint64) (uint64, error) {
	if a == nil || a.store == nil {
		return 0, ErrLeaseQuorumLost
	}
	normOrg, err := normalizeQuasarOrg(org)
	if err != nil {
		return 0, err
	}
	resKey, err := QuasarReservationLeaseKey(normOrg, reservationID)
	if err != nil {
		return 0, err
	}
	if presentedToken == 0 && !isSuper {
		return 0, ErrStaleFencingToken
	}
	rec, err := a.store.Get(ctx, resKey)
	if err != nil {
		return 0, wrapStoreErr(err)
	}

	var (
		hasRes   = rec.Exists
		resMeta  quasarLeasePayload
		resEpoch uint64
	)
	if hasRes {
		_, resMeta, err = decodeFencedLease(resKey, rec)
		if err != nil {
			return 0, err
		}
		resEpoch = rec.Lease.Epoch
		if !strings.EqualFold(strings.TrimSpace(resMeta.Org), normOrg) {
			return 0, ErrLeaseHolderMismatch
		}
		if !isSuper && resMeta.Holder != holder {
			return 0, ErrLeaseHolderMismatch
		}
		if presentedToken > 0 {
			if !resMeta.Released && presentedToken != rec.Lease.Epoch {
				return 0, fmt.Errorf("%w: presented=%d current=%d", ErrStaleFencingToken, presentedToken, rec.Lease.Epoch)
			}
			if resMeta.Released && presentedToken < rec.Lease.Epoch {
				return 0, fmt.Errorf("%w: presented=%d current=%d", ErrStaleFencingToken, presentedToken, rec.Lease.Epoch)
			}
		}
		if len(devices) == 0 {
			devices = resMeta.Targets
		}
		if !isSuper && !resMeta.Released && !a.now().Before(rec.Lease.ExpiresAt.UTC()) {
			for _, dev := range devices {
				if devKey, kerr := QuasarDeviceLeaseKey(dev); kerr == nil {
					drec, gerr := a.store.Get(ctx, devKey)
					if gerr != nil {
						return 0, wrapStoreErr(gerr)
					}
					if drec.Exists {
						if _, dmeta, derr := decodeFencedLease(devKey, drec); derr == nil {
							if dmeta.ReservationID != reservationID || (presentedToken > 0 && drec.Lease.Epoch > presentedToken) {
								return 0, fmt.Errorf("%w: reservation %s expired and superseded on %s", ErrStaleFencingToken, reservationID, dev)
							}
						}
					}
				}
			}
			return 0, ErrLeaseExpired
		}
	}

	var errs []error
	for _, dev := range devices {
		if err := a.ReleaseDeviceLease(ctx, normOrg, dev, holder, reservationID, isSuper); err != nil {
			errs = append(errs, err)
		}
	}
	if hasRes && !resMeta.Released {
		for attempt := 0; attempt < maxQuasarCASRetries; attempt++ {
			cur, gerr := a.store.Get(ctx, resKey)
			if gerr != nil {
				errs = append(errs, wrapStoreErr(gerr))
				break
			}
			if !cur.Exists {
				break
			}
			_, curMeta, derr := decodeFencedLease(resKey, cur)
			if derr != nil {
				errs = append(errs, derr)
				break
			}
			if curMeta.Released {
				resEpoch = cur.Lease.Epoch
				break
			}
			now := a.now()
			curMeta.Released = true
			b, merr := json.Marshal(curMeta)
			if merr != nil {
				errs = append(errs, merr)
				break
			}
			next := cur.Lease
			next.Epoch = cur.Lease.Epoch + 1
			next.ExpiresAt = now
			next.UpdatedAt = now
			next.Payload = string(b)
			ok, written, cerr := a.store.CompareAndSwap(ctx, resKey, cur.ModRev, next)
			if cerr != nil {
				errs = append(errs, wrapStoreErr(cerr))
				break
			}
			if ok {
				resEpoch = written.Lease.Epoch
				break
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		return 0, err
	}
	return resEpoch, nil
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
// may be admitted for org and returns the authoritative fencing token when an
// active matching lease holds the device.
func (a *QuasarLeaseAuthority) CheckDeviceAdmission(ctx context.Context, org, deviceID, reservationID, callerUser string, isSuper bool, presentedToken uint64) (uint64, error) {
	if a == nil || a.store == nil {
		return 0, ErrLeaseQuorumLost
	}
	if strings.TrimSpace(deviceID) == "" {
		return 0, nil
	}
	normOrg, err := normalizeQuasarOrg(org)
	if err != nil {
		return 0, err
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
	sameOrg := strings.EqualFold(strings.TrimSpace(meta.Org), normOrg)
	if !sameOrg {
		// Never admit a cross-org caller or leak the owning org's reservation metadata.
		return 0, (&LeaseConflictError{
			DeviceID:  strings.ToLower(strings.TrimSpace(deviceID)),
			LeaseKey:  key,
			ExpiresAt: rec.Lease.ExpiresAt.UTC(),
		}).ToReservationConflict(now)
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

// ── GPU Job Exclusive Leases (/hanzo/ha/compute/orgs/<org>/jobs/<job_id>) ────

func decodeJobLease(key string, rec lease.Record) (JobLease, quasarJobLeasePayload, error) {
	var meta quasarJobLeasePayload
	if strings.TrimSpace(rec.Lease.Payload) != "" {
		if err := json.Unmarshal([]byte(rec.Lease.Payload), &meta); err != nil {
			return JobLease{}, quasarJobLeasePayload{}, fmt.Errorf("compute: decode job lease %s: %w", key, err)
		}
	}
	return JobLease{
		LeaseKey:           key,
		JobID:              meta.JobID,
		RunID:              meta.RunID,
		Org:                meta.Org,
		DeviceID:           meta.DeviceID,
		ReservationID:      meta.ReservationID,
		WorkerID:           meta.WorkerID,
		Attempt:            meta.Attempt,
		FencingToken:       rec.Lease.Epoch,
		CommittedToken:     meta.CommittedToken,
		DeviceFencingToken: meta.DeviceFencingToken,
		ModRev:             rec.ModRev,
		State:              meta.State,
		ClaimedAt:          meta.ClaimedAt.UTC(),
		ExpiresAt:          rec.Lease.ExpiresAt.UTC(),
		CompletedAt:        meta.CompletedAt.UTC(),
		ResultDigest:       meta.ResultDigest,
		Reason:             meta.Reason,
		IdempotencyKey:     meta.IdempotencyKey,
	}, meta, nil
}

// ClaimJobLease atomically claims an exclusive Quasar lease on
// `/hanzo/ha/compute/orgs/<org>/jobs/<job_id>` with a strictly monotonic fencing token.
//
// Guarantees:
//   - Strictly isolated per org in both Quasar key namespace and payload Org check.
//   - Prevents duplicate claims while an active lease is unexpired (returns *JobLeaseConflictError),
//     except for idempotent retries with matching (org, worker_id, idempotency_key).
//   - When the previous worker's lease has expired, re-claim succeeds with
//     Attempt+1 and strictly higher FencingToken, permanently fencing out the old worker.
//   - When targeting a device, enforces Quasar device admission and optional device
//     fencing token before granting the job lease.
//   - Rejects claims on terminal jobs (ErrJobLeaseTerminal) and quorum loss (ErrLeaseQuorumLost).
func (a *QuasarLeaseAuthority) ClaimJobLease(ctx context.Context, req JobClaimRequest) (JobLease, bool, error) {
	if a == nil || a.store == nil {
		return JobLease{}, false, ErrLeaseQuorumLost
	}
	org, err := normalizeQuasarOrg(req.Org)
	if err != nil {
		return JobLease{}, false, err
	}
	key, err := QuasarJobLeaseKey(org, req.JobID)
	if err != nil {
		return JobLease{}, false, err
	}
	workerID := strings.TrimSpace(req.WorkerID)
	if workerID == "" {
		return JobLease{}, false, errors.New("compute: worker_id is required to claim a gpu job")
	}
	ttl := req.TTL
	if ttl <= 0 {
		ttl = defaultJobHeartbeat
	}
	normDev := strings.ToLower(strings.TrimSpace(req.DeviceID))
	var devToken uint64
	if normDev != "" {
		holder := cmp.Or(strings.TrimSpace(req.Holder), workerID)
		tok, derr := a.CheckDeviceAdmission(ctx, org, normDev, strings.TrimSpace(req.ReservationID), holder, req.IsSuper, req.DeviceFencingToken)
		if derr != nil {
			return JobLease{}, false, derr
		}
		devToken = tok
	}

	jobID := strings.TrimSpace(req.JobID)
	runID := cmp.Or(strings.TrimSpace(req.RunID), jobID)
	idem := strings.TrimSpace(req.IdempotencyKey)

	for attempt := 0; attempt < maxQuasarCASRetries; attempt++ {
		now := a.now()
		rec, err := a.store.Get(ctx, key)
		if err != nil {
			return JobLease{}, false, wrapStoreErr(err)
		}

		var (
			nextEpoch   uint64 = 1
			nextAttempt int    = 1
		)
		if rec.Exists {
			jl, meta, decErr := decodeJobLease(key, rec)
			if decErr != nil {
				return JobLease{}, false, decErr
			}
			if !strings.EqualFold(strings.TrimSpace(meta.Org), org) {
				return JobLease{}, false, ErrLeaseHolderMismatch
			}
			if meta.State.isTerminal() {
				return JobLease{}, false, fmt.Errorf("%w: job %s is %s", ErrJobLeaseTerminal, jobID, meta.State)
			}
			if meta.State == JobLeaseClaimed && now.Before(rec.Lease.ExpiresAt.UTC()) {
				if meta.WorkerID == workerID && idem != "" && meta.IdempotencyKey == idem {
					return jl, true, nil
				}
				return JobLease{}, false, &JobLeaseConflictError{
					JobID:        jobID,
					LeaseKey:     key,
					ActiveWorker: meta.WorkerID,
					FencingToken: rec.Lease.Epoch,
					ExpiresAt:    rec.Lease.ExpiresAt.UTC(),
				}
			}
			nextEpoch = rec.Lease.Epoch + 1
			nextAttempt = meta.Attempt + 1
		}

		payload := quasarJobLeasePayload{
			Org:                org,
			JobID:              jobID,
			RunID:              runID,
			DeviceID:           normDev,
			ReservationID:      strings.TrimSpace(req.ReservationID),
			WorkerID:           workerID,
			Attempt:            nextAttempt,
			DeviceFencingToken: devToken,
			State:              JobLeaseClaimed,
			ClaimedAt:          now,
			IdempotencyKey:     idem,
		}
		payloadBytes, err := json.Marshal(payload)
		if err != nil {
			return JobLease{}, false, err
		}

		wl := lease.WriterLease{
			Key:       key,
			Node:      leaseOwnerNode(a.nodeID, org, workerID, jobID),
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
				if latest, gerr := a.store.Get(ctx, key); gerr == nil && latest.Exists {
					if _, lmeta, derr := decodeJobLease(key, latest); derr == nil {
						if !strings.EqualFold(strings.TrimSpace(lmeta.Org), org) {
							return JobLease{}, false, ErrLeaseHolderMismatch
						}
						if lmeta.State.isTerminal() {
							return JobLease{}, false, fmt.Errorf("%w: job %s is %s", ErrJobLeaseTerminal, jobID, lmeta.State)
						}
						if lmeta.State == JobLeaseClaimed && a.now().Before(latest.Lease.ExpiresAt.UTC()) {
							return JobLease{}, false, &JobLeaseConflictError{
								JobID:        jobID,
								LeaseKey:     key,
								ActiveWorker: lmeta.WorkerID,
								FencingToken: latest.Lease.Epoch,
								ExpiresAt:    latest.Lease.ExpiresAt.UTC(),
							}
						}
					}
				}
				continue
			}
			return JobLease{}, false, wrapStoreErr(err)
		}
		if ok {
			jl, _, decErr := decodeJobLease(key, written)
			return jl, false, decErr
		}
		if written.Exists {
			if _, lmeta, derr := decodeJobLease(key, written); derr == nil {
				if !strings.EqualFold(strings.TrimSpace(lmeta.Org), org) {
					return JobLease{}, false, ErrLeaseHolderMismatch
				}
				if lmeta.State.isTerminal() {
					return JobLease{}, false, fmt.Errorf("%w: job %s is %s", ErrJobLeaseTerminal, jobID, lmeta.State)
				}
				if lmeta.State == JobLeaseClaimed && a.now().Before(written.Lease.ExpiresAt.UTC()) {
					return JobLease{}, false, &JobLeaseConflictError{
						JobID:        jobID,
						LeaseKey:     key,
						ActiveWorker: lmeta.WorkerID,
						FencingToken: written.Lease.Epoch,
						ExpiresAt:    written.Lease.ExpiresAt.UTC(),
					}
				}
			}
		}
	}
	return JobLease{}, false, fmt.Errorf("%w: exhausted CAS retries claiming %s", ErrLeaseConflict, key)
}

// RenewJobLease extends an active GPU job lease and strictly advances its
// monotonic fencing token. Rejects zero/stale fencing tokens, expired leases,
// terminal jobs, cross-org or mismatched workers, and quorum loss fail-closed.
func (a *QuasarLeaseAuthority) RenewJobLease(ctx context.Context, req JobRenewRequest) (JobLease, error) {
	if a == nil || a.store == nil {
		return JobLease{}, ErrLeaseQuorumLost
	}
	org, err := normalizeQuasarOrg(req.Org)
	if err != nil {
		return JobLease{}, err
	}
	key, err := QuasarJobLeaseKey(org, req.JobID)
	if err != nil {
		return JobLease{}, err
	}
	if req.PresentedToken == 0 {
		return JobLease{}, ErrStaleFencingToken
	}
	workerID := strings.TrimSpace(req.WorkerID)
	if workerID == "" {
		return JobLease{}, errors.New("compute: worker_id is required to renew a gpu job lease")
	}
	ttl := req.TTL
	if ttl <= 0 {
		ttl = defaultJobHeartbeat
	}

	now := a.now()
	rec, err := a.store.Get(ctx, key)
	if err != nil {
		return JobLease{}, wrapStoreErr(err)
	}
	if !rec.Exists {
		return JobLease{}, ErrLeaseNotFound
	}
	_, meta, err := decodeJobLease(key, rec)
	if err != nil {
		return JobLease{}, err
	}
	if !strings.EqualFold(strings.TrimSpace(meta.Org), org) {
		return JobLease{}, ErrLeaseHolderMismatch
	}
	if meta.State.isTerminal() {
		if req.PresentedToken < rec.Lease.Epoch {
			return JobLease{}, fmt.Errorf("%w: job %s is %s (presented=%d current=%d)", ErrStaleFencingToken, req.JobID, meta.State, req.PresentedToken, rec.Lease.Epoch)
		}
		return JobLease{}, fmt.Errorf("%w: job %s is %s", ErrJobLeaseTerminal, req.JobID, meta.State)
	}
	if rec.Lease.Epoch != req.PresentedToken {
		return JobLease{}, fmt.Errorf("%w: presented=%d current=%d", ErrStaleFencingToken, req.PresentedToken, rec.Lease.Epoch)
	}
	if !now.Before(rec.Lease.ExpiresAt.UTC()) {
		return JobLease{}, ErrLeaseExpired
	}
	if meta.WorkerID != workerID {
		return JobLease{}, ErrLeaseHolderMismatch
	}

	next := rec.Lease
	next.Epoch = rec.Lease.Epoch + 1
	next.TTLSec = max(int(math.Ceil(ttl.Seconds())), 1)
	next.ExpiresAt = now.Add(ttl)
	next.UpdatedAt = now

	ok, written, err := a.store.CompareAndSwap(ctx, key, rec.ModRev, next)
	if err != nil {
		return JobLease{}, wrapStoreErr(err)
	}
	if !ok {
		return JobLease{}, fmt.Errorf("%w: concurrent job lease transition on %s", ErrStaleFencingToken, key)
	}
	jl, _, decErr := decodeJobLease(key, written)
	return jl, decErr
}

// CompleteJobLease atomically commits a terminal GPU job outcome (completed or
// failed) gated by the worker's current monotonic fencing token.
//
// Split-brain workers presenting a lower/stale token or an expired lease are
// rejected fail-closed with ErrStaleFencingToken / ErrLeaseExpired. Identical
// retries by the committing worker return (lease, true, nil) idempotently.
func (a *QuasarLeaseAuthority) CompleteJobLease(ctx context.Context, req JobCompleteRequest) (JobLease, bool, error) {
	if a == nil || a.store == nil {
		return JobLease{}, false, ErrLeaseQuorumLost
	}
	org, err := normalizeQuasarOrg(req.Org)
	if err != nil {
		return JobLease{}, false, err
	}
	key, err := QuasarJobLeaseKey(org, req.JobID)
	if err != nil {
		return JobLease{}, false, err
	}
	if req.PresentedToken == 0 {
		return JobLease{}, false, ErrStaleFencingToken
	}
	workerID := strings.TrimSpace(req.WorkerID)
	if workerID == "" {
		return JobLease{}, false, errors.New("compute: worker_id is required to complete a gpu job")
	}
	targetState := JobLeaseCompleted
	if req.Failed {
		targetState = JobLeaseFailed
	}

	now := a.now()
	rec, err := a.store.Get(ctx, key)
	if err != nil {
		return JobLease{}, false, wrapStoreErr(err)
	}
	if !rec.Exists {
		return JobLease{}, false, ErrLeaseNotFound
	}
	jl, meta, err := decodeJobLease(key, rec)
	if err != nil {
		return JobLease{}, false, err
	}
	if !strings.EqualFold(strings.TrimSpace(meta.Org), org) {
		return JobLease{}, false, ErrLeaseHolderMismatch
	}
	if meta.State.isTerminal() {
		idem := strings.TrimSpace(req.IdempotencyKey)
		if meta.State == targetState &&
			meta.WorkerID == workerID &&
			meta.CommittedToken == req.PresentedToken &&
			(meta.ResultDigest == strings.TrimSpace(req.ResultDigest) || (idem != "" && meta.CompleteIdempotencyKey == idem)) {
			return jl, true, nil
		}
		if req.PresentedToken < rec.Lease.Epoch {
			return JobLease{}, false, fmt.Errorf("%w: job %s already %s (presented=%d current=%d)", ErrStaleFencingToken, req.JobID, meta.State, req.PresentedToken, rec.Lease.Epoch)
		}
		return JobLease{}, false, fmt.Errorf("%w: job %s already %s", ErrJobLeaseTerminal, req.JobID, meta.State)
	}
	if rec.Lease.Epoch != req.PresentedToken {
		return JobLease{}, false, fmt.Errorf("%w: presented=%d current=%d", ErrStaleFencingToken, req.PresentedToken, rec.Lease.Epoch)
	}
	if meta.WorkerID != workerID {
		return JobLease{}, false, ErrLeaseHolderMismatch
	}
	if !now.Before(rec.Lease.ExpiresAt.UTC()) {
		return JobLease{}, false, ErrLeaseExpired
	}

	meta.State = targetState
	meta.CommittedToken = req.PresentedToken
	meta.CompletedAt = now
	meta.ResultDigest = strings.TrimSpace(req.ResultDigest)
	meta.Reason = strings.TrimSpace(req.Reason)
	meta.CompleteIdempotencyKey = strings.TrimSpace(req.IdempotencyKey)
	payloadBytes, err := json.Marshal(meta)
	if err != nil {
		return JobLease{}, false, err
	}

	next := rec.Lease
	next.Epoch = rec.Lease.Epoch + 1
	next.ExpiresAt = now
	next.UpdatedAt = now
	next.Payload = string(payloadBytes)

	ok, written, err := a.store.CompareAndSwap(ctx, key, rec.ModRev, next)
	if err != nil {
		return JobLease{}, false, wrapStoreErr(err)
	}
	if !ok {
		return JobLease{}, false, fmt.Errorf("%w: concurrent completion race on %s", ErrStaleFencingToken, key)
	}
	done, _, decErr := decodeJobLease(key, written)
	return done, false, decErr
}

// CancelJobLease cancels a GPU job lease in Quasar, strictly advancing its epoch
// so any active worker holding an older fencing token is permanently fenced out.
// Enforces org ownership and requires a positive matching fencing token when an
// existing lease is present unless req.IsSuper is true.
func (a *QuasarLeaseAuthority) CancelJobLease(ctx context.Context, req JobCancelRequest) (JobLease, bool, error) {
	if a == nil || a.store == nil {
		return JobLease{}, false, ErrLeaseQuorumLost
	}
	org, err := normalizeQuasarOrg(req.Org)
	if err != nil {
		return JobLease{}, false, err
	}
	key, err := QuasarJobLeaseKey(org, req.JobID)
	if err != nil {
		return JobLease{}, false, err
	}
	jobID := strings.TrimSpace(req.JobID)
	runID := cmp.Or(strings.TrimSpace(req.RunID), jobID)

	for attempt := 0; attempt < maxQuasarCASRetries; attempt++ {
		now := a.now()
		rec, err := a.store.Get(ctx, key)
		if err != nil {
			return JobLease{}, false, wrapStoreErr(err)
		}
		if rec.Exists {
			jl, meta, decErr := decodeJobLease(key, rec)
			if decErr != nil {
				return JobLease{}, false, decErr
			}
			if !strings.EqualFold(strings.TrimSpace(meta.Org), org) {
				return JobLease{}, false, ErrLeaseHolderMismatch
			}
			if meta.State == JobLeaseCompleted || meta.State == JobLeaseFailed {
				return JobLease{}, false, fmt.Errorf("%w: job %s already %s", ErrJobLeaseTerminal, jobID, meta.State)
			}
			if !req.IsSuper && req.PresentedToken == 0 {
				return JobLease{}, false, ErrStaleFencingToken
			}
			if req.PresentedToken > 0 {
				if meta.State != JobLeaseCanceled && req.PresentedToken != rec.Lease.Epoch {
					return JobLease{}, false, fmt.Errorf("%w: presented=%d current=%d", ErrStaleFencingToken, req.PresentedToken, rec.Lease.Epoch)
				}
				if meta.State == JobLeaseCanceled && req.PresentedToken < rec.Lease.Epoch {
					return JobLease{}, false, fmt.Errorf("%w: presented=%d current=%d", ErrStaleFencingToken, req.PresentedToken, rec.Lease.Epoch)
				}
			}
			if meta.State == JobLeaseCanceled {
				return jl, true, nil
			}
			meta.State = JobLeaseCanceled
			meta.CompletedAt = now
			meta.Reason = strings.TrimSpace(req.Reason)
			b, merr := json.Marshal(meta)
			if merr != nil {
				return JobLease{}, false, merr
			}
			next := rec.Lease
			next.Epoch = rec.Lease.Epoch + 1
			next.ExpiresAt = now
			next.UpdatedAt = now
			next.Payload = string(b)
			ok, written, cerr := a.store.CompareAndSwap(ctx, key, rec.ModRev, next)
			if cerr != nil {
				return JobLease{}, false, wrapStoreErr(cerr)
			}
			if ok {
				canceled, _, derr := decodeJobLease(key, written)
				return canceled, false, derr
			}
			continue
		}

		// No worker had claimed the job yet: write a canceled tombstone at epoch 1
		// so late claims are rejected deterministically.
		meta := quasarJobLeasePayload{
			Org:         org,
			JobID:       jobID,
			RunID:       runID,
			DeviceID:    strings.ToLower(strings.TrimSpace(req.DeviceID)),
			State:       JobLeaseCanceled,
			CompletedAt: now,
			Reason:      strings.TrimSpace(req.Reason),
		}
		b, merr := json.Marshal(meta)
		if merr != nil {
			return JobLease{}, false, merr
		}
		wl := lease.WriterLease{
			Key:       key,
			Node:      leaseOwnerNode(a.nodeID, org, "cancel", jobID),
			Addr:      a.nodeID,
			Epoch:     1,
			TTLSec:    1,
			ExpiresAt: now,
			UpdatedAt: now,
			Payload:   string(b),
		}
		ok, written, cerr := a.store.Create(ctx, key, wl)
		if cerr != nil {
			if errors.Is(cerr, lease.ErrStaleEpoch) || errors.Is(cerr, lease.ErrNotLeaseHolder) {
				continue
			}
			return JobLease{}, false, wrapStoreErr(cerr)
		}
		if ok {
			canceled, _, derr := decodeJobLease(key, written)
			return canceled, false, derr
		}
	}
	return JobLease{}, false, fmt.Errorf("%w: exhausted CAS retries canceling %s", ErrStaleFencingToken, key)
}

// InspectJobLease returns the current org-scoped Quasar job lease state for jobID.
func (a *QuasarLeaseAuthority) InspectJobLease(ctx context.Context, org, jobID string) (JobLease, bool, error) {
	if a == nil || a.store == nil {
		return JobLease{}, false, ErrLeaseQuorumLost
	}
	normOrg, err := normalizeQuasarOrg(org)
	if err != nil {
		return JobLease{}, false, err
	}
	key, err := QuasarJobLeaseKey(normOrg, jobID)
	if err != nil {
		return JobLease{}, false, err
	}
	rec, err := a.store.Get(ctx, key)
	if err != nil {
		return JobLease{}, false, wrapStoreErr(err)
	}
	if !rec.Exists {
		return JobLease{}, false, nil
	}
	jl, _, err := decodeJobLease(key, rec)
	if err != nil {
		return JobLease{}, false, err
	}
	if !strings.EqualFold(strings.TrimSpace(jl.Org), normOrg) {
		return JobLease{}, false, ErrLeaseHolderMismatch
	}
	return jl, true, nil
}
