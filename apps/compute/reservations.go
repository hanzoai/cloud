package compute

// reservations.go — atomic, timeboxed, multi-node exclusive fleet machine leases
// (/v1/compute/fleet/reservations, aliased flat at /v1/fleet/reservations).
//
// A reservation holds a device, by the id the device registry issued it and by nothing
// its owner typed: a name is display, two machines may carry one, and a lease that went
// by a name would hold every machine that does. Only the device's owner, or an org admin
// for the org's own fleet, may hold it.
//
// Invalid states are unrepresentable at construction: TargetSet is a canonically
// sorted, unique, non-empty slice of device ids (1..16); LeaseDuration
// is bounded to [60s, 3600s]; LeaseStatus is a closed enum (active|released|expired).
// Multi-node acquisition runs inside a single serialized SQL transaction
// (dialect.BeginWrite: SQLite single-writer or PostgreSQL pg_advisory_xact_lock),
// making deadlock across nodes and across replicas impossible.

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

const (
	// DefaultLeaseDuration is the default reservation window (15 minutes).
	DefaultLeaseDuration = 15 * time.Minute
	// MinLeaseDuration is the shortest allowed reservation window (60 seconds).
	MinLeaseDuration = 60 * time.Second
	// MaxLeaseDuration is the hard upper cap on any reservation window (1 hour).
	MaxLeaseDuration = time.Hour
	// MaxReservationTargets bounds how many machines one reservation may lock.
	MaxReservationTargets = 16
	maxReservationReason  = 256
)

// LeaseStatus is the closed lifecycle state of a fleet machine reservation.
type LeaseStatus string

const (
	LeaseActive   LeaseStatus = "active"
	LeaseReleased LeaseStatus = "released"
	LeaseExpired  LeaseStatus = "expired"
)

// TargetSet is a validated, deduplicated, canonically sorted non-empty set of
// device ids (1..16). Canonical ordering eliminates lock-order
// inversion and makes multi-node deadlocks impossible by construction.
type TargetSet struct {
	nodes []string
}

func parseTargetSet(raw []string) (TargetSet, error) {
	if len(raw) == 0 {
		return TargetSet{}, zip.ErrBadRequest("targets must contain at least 1 machine")
	}
	seen := make(map[string]struct{}, len(raw))
	nodes := make([]string, 0, len(raw))
	for _, entry := range raw {
		norm, err := jobTarget(entry)
		if err != nil || norm == "" {
			return TargetSet{}, zip.ErrBadRequest(fmt.Sprintf("invalid reservation target %q: a machine is reserved by its device id (dev_…)", entry))
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		nodes = append(nodes, norm)
	}
	if len(nodes) == 0 {
		return TargetSet{}, zip.ErrBadRequest("targets must contain at least 1 valid machine")
	}
	if len(nodes) > MaxReservationTargets {
		return TargetSet{}, zip.ErrBadRequest(fmt.Sprintf("targets exceeds maximum of %d machines", MaxReservationTargets))
	}
	slices.Sort(nodes)
	return TargetSet{nodes: nodes}, nil
}

// Nodes returns a defensive copy of the canonically sorted node names.
func (t TargetSet) Nodes() []string { return slices.Clone(t.nodes) }

// Contains reports whether device id node is in t.
func (t TargetSet) Contains(node string) bool {
	_, ok := slices.BinarySearch(t.nodes, node)
	return ok
}

// Overlaps returns the sorted intersection of t and other.
func (t TargetSet) Overlaps(other TargetSet) []string {
	var hit []string
	for _, n := range t.nodes {
		if other.Contains(n) {
			hit = append(hit, n)
		}
	}
	return hit
}

// LeaseDuration is a validated reservation duration bounded to [60s, 3600s].
type LeaseDuration struct {
	d time.Duration
}

func parseLeaseDuration(seconds int) (LeaseDuration, error) {
	if seconds == 0 {
		return LeaseDuration{d: DefaultLeaseDuration}, nil
	}
	d := time.Duration(seconds) * time.Second
	if d < MinLeaseDuration || d > MaxLeaseDuration {
		return LeaseDuration{}, zip.ErrBadRequest(
			fmt.Sprintf("duration_seconds must be between %d and %d", int(MinLeaseDuration.Seconds()), int(MaxLeaseDuration.Seconds())),
		)
	}
	return LeaseDuration{d: d}, nil
}

// ReservationConflictError is the typed refusal returned when one or more requested
// targets are already held by an active exclusive reservation.
type ReservationConflictError struct {
	Blocking          []string
	Targets           []string
	EarliestAvailable time.Time
	RetryAfterSeconds int
}

func (e *ReservationConflictError) Error() string {
	return fmt.Sprintf("targets %s reserved by %s until %s",
		strings.Join(e.Targets, ", "),
		strings.Join(e.Blocking, ", "),
		e.EarliestAvailable.UTC().Format(time.RFC3339))
}

// HTTPError renders e as an RFC 9457 409 Conflict problem document carrying the
// blocking reservation IDs, conflicting targets, and next free slot.
func (e *ReservationConflictError) HTTPError() *zip.HTTPError {
	return (&zip.HTTPError{
		Status: http.StatusConflict,
		Code:   "target_reserved",
		Msg:    e.Error(),
	}).With(map[string]any{
		"blocking_reservation_ids": e.Blocking,
		"conflicting_targets":      e.Targets,
		"earliest_available_at":    e.EarliestAvailable.UTC().Format(time.RFC3339),
		"retry_after_seconds":      e.RetryAfterSeconds,
	})
}

// ── Wire types (every field described for zipdoc / OpenAPI / MCP) ─────────────

// createReservationIn is the request body for acquiring a multi-node fleet lease.
type createReservationIn struct {
	// Targets lists 1 to 16 device ids to lock atomically (sorted canonically): the ids the device registry issued, never what the machines are called. The caller owns each, or is an admin of the org whose fleet it is.
	Targets []string `json:"targets" validate:"required"`
	// DurationSeconds bounds the lease window in seconds (default 900, min 60, max 3600).
	DurationSeconds int `json:"duration_seconds,omitempty"`
	// Exclusive requests exclusive machine access when true (default true).
	Exclusive *bool `json:"exclusive,omitempty"`
	// Reason is an optional human-readable note explaining why the machines are reserved.
	Reason string `json:"reason,omitempty"`
	// IdempotencyKey makes duplicate acquire requests by the same caller return the existing active lease instead of 409.
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

// FleetReservation is one timeboxed reservation lease over 1 to 16 fleet machines.
type FleetReservation struct {
	// ID is the unique reservation identifier (res-...).
	ID string `json:"id"`
	// Org is the owning IAM organization slug.
	Org string `json:"org"`
	// Holder is the authenticated IAM caller (email or user id) holding this lease.
	Holder string `json:"holder"`
	// Targets is the canonically sorted unique list of reserved device ids.
	Targets []string `json:"targets"`
	// Exclusive is true when this lease blocks contending exclusive leases and unheld jobs on these targets.
	Exclusive bool `json:"exclusive"`
	// Reason is the optional caller-supplied purpose for the reservation.
	Reason string `json:"reason,omitempty"`
	// CreatedAt is the RFC3339 UTC timestamp when the lease was created.
	CreatedAt string `json:"created_at"`
	// ExpiresAt is the RFC3339 UTC timestamp when the lease automatically expires.
	ExpiresAt string `json:"expires_at"`
	// ReleasedAt is the RFC3339 UTC timestamp when the lease was released early, omitted otherwise.
	ReleasedAt string `json:"released_at,omitempty"`
	// Status is the current lifecycle state of the lease: active, released, or expired.
	Status LeaseStatus `json:"status"`
	// FencingToken is the strictly monotonic Quasar fencing epoch bound to this lease.
	FencingToken uint64 `json:"fencing_token,omitempty"`
	// LeaseKey is the canonical Quasar key holding this reservation lease.
	LeaseKey string `json:"lease_key,omitempty"`
	// Receipt is the FIPS 204 ML-DSA-65 signed execution receipt attesting to this lease transition.
	Receipt *ComputeReceiptEnvelope `json:"receipt,omitempty"`
}

// renewReservationIn extends an active fleet reservation while enforcing the
// caller's current monotonic Quasar fencing token.
type renewReservationIn struct {
	// ID is the reservation identifier bound from the URL path.
	ID string `json:"id"`
	// FencingToken is the current monotonic Quasar fencing token for this reservation; stale or zero tokens are rejected fail-closed.
	FencingToken uint64 `json:"fencing_token" validate:"required"`
	// DurationSeconds bounds the renewed lease window in seconds (default 900, min 60, max 3600).
	DurationSeconds int `json:"duration_seconds,omitempty"`
}

// computeReceiptFilter narrows GET /v1/compute/receipts within the caller's validated tenant org.
type computeReceiptFilter struct {
	// ServiceKind narrows results to one receipt class ("reservation", "compute", or "cancellation").
	ServiceKind string `json:"service_kind,omitempty"`
	// LeaseID narrows results to one reservation id or job id.
	LeaseID string `json:"lease_id,omitempty"`
	// JobID narrows results to one GPU job id.
	JobID string `json:"job_id,omitempty"`
	// DeviceID narrows results to one compute device id.
	DeviceID string `json:"device_id,omitempty"`
	// Limit bounds the maximum number of signed receipts returned (default 100, max 500).
	Limit int `json:"limit,omitempty"`
}

// computeReceiptList is the response returned when querying the org's signed compute execution receipts.
type computeReceiptList struct {
	// Receipts lists verified ML-DSA-65 signed execution receipts ordered newest-first.
	Receipts []ComputeReceiptEnvelope `json:"receipts"`
	// Total is the number of signed receipts returned.
	Total int `json:"total"`
}

// listReservationsIn filters the org's fleet machine reservations.
type listReservationsIn struct {
	// IncludeExpired includes released and expired reservations alongside active ones when true.
	IncludeExpired bool `json:"include_expired,omitempty"`
	// Target narrows results and availability to one device id.
	Target string `json:"target,omitempty"`
}

// TargetAvailability summarizes whether one fleet machine is free now or when its
// current exclusive reservation expires.
type TargetAvailability struct {
	// Target is the device id.
	Target string `json:"target"`
	// AvailableNow is true when no active exclusive reservation currently holds this machine.
	AvailableNow bool `json:"available_now"`
	// NextFreeAt is the RFC3339 UTC timestamp when the active exclusive lease expires; omitted when available now.
	NextFreeAt string `json:"next_free_at,omitempty"`
	// BlockingReservationID is the active exclusive reservation holding this machine; omitted when available now.
	BlockingReservationID string `json:"blocking_reservation_id,omitempty"`
}

// reservationList is the response returned when listing fleet machine reservations.
type reservationList struct {
	// Reservations lists matching fleet leases ordered newest-first.
	Reservations []FleetReservation `json:"reservations"`
	// Availability reports per-target availability computed from active exclusive leases.
	Availability []TargetAvailability `json:"availability"`
	// Total is the number of reservations returned.
	Total int `json:"total"`
}

// reservationRef addresses one fleet machine reservation by its path id.
type reservationRef struct {
	// ID is the reservation identifier bound from the URL path.
	ID string `json:"id"`
	// FencingToken is the current monotonic Quasar fencing token required for non-SuperAdmin release (also accepted via X-Fencing-Token header).
	FencingToken uint64 `json:"fencing_token,omitempty"`
}

// ── SQLite + PostgreSQL reservation store (shared dialect via cloud.OrgStore) ─

type reservationRow struct {
	id             string
	org            string
	holderUser     string
	holderLabel    string
	targets        TargetSet
	exclusive      bool
	reason         string
	idempotencyKey string
	status         LeaseStatus
	fencingToken   uint64
	createdAt      time.Time
	expiresAt      time.Time
	releasedAt     time.Time
}

func (r reservationRow) effectiveStatus(now time.Time) LeaseStatus {
	if r.status == LeaseActive && !now.Before(r.expiresAt) {
		return LeaseExpired
	}
	return r.status
}

func (r reservationRow) wire(now time.Time) FleetReservation {
	out := FleetReservation{
		ID:           r.id,
		Org:          r.org,
		Holder:       r.holderLabel,
		Targets:      r.targets.Nodes(),
		Exclusive:    r.exclusive,
		Reason:       r.reason,
		CreatedAt:    r.createdAt.UTC().Format(time.RFC3339),
		ExpiresAt:    r.expiresAt.UTC().Format(time.RFC3339),
		Status:       r.effectiveStatus(now),
		FencingToken: r.fencingToken,
	}
	if r.fencingToken > 0 && r.id != "" {
		if k, err := QuasarReservationLeaseKey(r.org, r.id); err == nil {
			out.LeaseKey = k
		}
	}
	if !r.releasedAt.IsZero() {
		out.ReleasedAt = r.releasedAt.UTC().Format(time.RFC3339)
	}
	return out
}

type reservationStore struct {
	db *sql.DB
}

func openReservationStore(db *sql.DB) (*reservationStore, error) {
	s := &reservationStore{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *reservationStore) Close() error { return s.db.Close() }

func (s *reservationStore) migrate() error {
	const ddl = `
CREATE TABLE IF NOT EXISTS fleet_reservation (
  id              TEXT PRIMARY KEY,
  org             TEXT NOT NULL,
  holder_user     TEXT NOT NULL,
  holder_label    TEXT NOT NULL,
  targets_json    TEXT NOT NULL,
  exclusive       INTEGER NOT NULL DEFAULT 1,
  reason          TEXT NOT NULL DEFAULT '',
  idempotency_key TEXT NOT NULL DEFAULT '',
  status          TEXT NOT NULL DEFAULT 'active',
  created_at      BIGINT NOT NULL,
  expires_at      BIGINT NOT NULL,
  released_at     BIGINT NOT NULL DEFAULT 0,
  fencing_token   BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS ix_fleet_reservation_active
  ON fleet_reservation (status, expires_at);
CREATE INDEX IF NOT EXISTS ix_fleet_reservation_idem
  ON fleet_reservation (holder_user, idempotency_key);
CREATE TABLE IF NOT EXISTS compute_receipt (
  receipt_id    TEXT PRIMARY KEY,
  org           TEXT NOT NULL,
  service_kind  TEXT NOT NULL,
  lease_id      TEXT NOT NULL DEFAULT '',
  lease_key     TEXT NOT NULL DEFAULT '',
  job_id        TEXT NOT NULL DEFAULT '',
  device_id     TEXT NOT NULL DEFAULT '',
  worker_id     TEXT NOT NULL DEFAULT '',
  fencing_token BIGINT NOT NULL DEFAULT 0,
  outcome       TEXT NOT NULL DEFAULT '',
  issued_at     BIGINT NOT NULL,
  envelope_json TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS ix_compute_receipt_lookup
  ON compute_receipt (org, issued_at DESC);
CREATE INDEX IF NOT EXISTS ix_compute_receipt_lease
  ON compute_receipt (lease_id, fencing_token DESC);
CREATE TABLE IF NOT EXISTS gpu_job_lease (
  job_id               TEXT PRIMARY KEY,
  run_id               TEXT NOT NULL DEFAULT '',
  org                  TEXT NOT NULL,
  device_id            TEXT NOT NULL DEFAULT '',
  reservation_id       TEXT NOT NULL DEFAULT '',
  worker_id            TEXT NOT NULL DEFAULT '',
  attempt              INTEGER NOT NULL DEFAULT 0,
  fencing_token        BIGINT NOT NULL DEFAULT 0,
  committed_token      BIGINT NOT NULL DEFAULT 0,
  device_fencing_token BIGINT NOT NULL DEFAULT 0,
  state                TEXT NOT NULL,
  claimed_at           BIGINT NOT NULL DEFAULT 0,
  expires_at           BIGINT NOT NULL DEFAULT 0,
  completed_at         BIGINT NOT NULL DEFAULT 0,
  result_digest        TEXT NOT NULL DEFAULT '',
  reason               TEXT NOT NULL DEFAULT '',
  lease_key            TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS ix_gpu_job_lease_org
  ON gpu_job_lease (org, state, expires_at);`
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	// The machines' store (store.go) shares this schema and may have made it first.
	d := dialect.Of(s.db)
	return d.Migrate(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			return err
		}
		has, err := d.HasColumn(ctx, tx, "fleet_reservation", "fencing_token")
		if err != nil {
			return err
		}
		if !has {
			if _, err := tx.ExecContext(ctx, `ALTER TABLE fleet_reservation ADD COLUMN fencing_token BIGINT NOT NULL DEFAULT 0`); err != nil {
				return err
			}
		}
		return nil
	},
		dialect.Column{Table: "fleet_reservation", Name: "fencing_token"},
		dialect.Column{Table: "compute_receipt", Name: "receipt_id"},
		dialect.Column{Table: "gpu_job_lease", Name: "fencing_token"},
	)
}

type acquireReq struct {
	id             string
	org            string
	holderUser     string
	holderLabel    string
	targets        TargetSet
	duration       LeaseDuration
	exclusive      bool
	reason         string
	idempotencyKey string
	fencingToken   uint64
	now            time.Time
}

func (s *reservationStore) acquire(ctx context.Context, req acquireReq) (FleetReservation, error) {
	if err := dialect.Text(req.org, req.holderUser, req.holderLabel, req.reason, req.idempotencyKey); err != nil {
		return FleetReservation{}, zip.ErrBadRequest(err.Error())
	}
	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return FleetReservation{}, err
	}
	defer func() { _ = tx.Rollback() }()

	nowNS := req.now.UTC().UnixNano()
	if _, err := tx.ExecContext(ctx,
		`UPDATE fleet_reservation SET status=$1 WHERE status=$2 AND expires_at<=$3`,
		string(LeaseExpired), string(LeaseActive), nowNS); err != nil {
		return FleetReservation{}, err
	}

	active, err := scanReservations(ctx, tx,
		`SELECT id, org, holder_user, holder_label, targets_json, exclusive, reason, idempotency_key, status, created_at, expires_at, released_at, fencing_token
		 FROM fleet_reservation WHERE status=$1 AND expires_at>$2 ORDER BY created_at DESC`,
		string(LeaseActive), nowNS)
	if err != nil {
		return FleetReservation{}, err
	}

	if req.idempotencyKey != "" {
		for _, r := range active {
			if r.holderUser == req.holderUser && r.idempotencyKey == req.idempotencyKey {
				if slices.Equal(r.targets.nodes, req.targets.nodes) && r.exclusive == req.exclusive {
					if err := tx.Commit(); err != nil {
						return FleetReservation{}, err
					}
					return r.wire(req.now), nil
				}
				return FleetReservation{}, zip.ErrConflict("idempotency_key already bound to a different active reservation")
			}
		}
	}

	if conflict := findConflict(active, req.targets, req.exclusive, req.now); conflict != nil {
		return FleetReservation{}, conflict
	}

	id := strings.TrimSpace(req.id)
	if id == "" {
		id = mintReservationID()
	}
	targetsJSON, err := json.Marshal(req.targets.Nodes())
	if err != nil {
		return FleetReservation{}, err
	}
	expiresAt := req.now.UTC().Add(req.duration.d)
	excl := 0
	if req.exclusive {
		excl = 1
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO fleet_reservation (id, org, holder_user, holder_label, targets_json, exclusive, reason, idempotency_key, status, created_at, expires_at, released_at, fencing_token)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,0,$12)`,
		id, req.org, req.holderUser, req.holderLabel, string(targetsJSON), excl,
		req.reason, req.idempotencyKey, string(LeaseActive), nowNS, expiresAt.UnixNano(), int64(req.fencingToken)); err != nil {
		return FleetReservation{}, err
	}
	if err := tx.Commit(); err != nil {
		return FleetReservation{}, err
	}
	return reservationRow{
		id:           id,
		org:          req.org,
		holderUser:   req.holderUser,
		holderLabel:  req.holderLabel,
		targets:      req.targets,
		exclusive:    req.exclusive,
		reason:       req.reason,
		status:       LeaseActive,
		fencingToken: req.fencingToken,
		createdAt:    req.now.UTC(),
		expiresAt:    expiresAt,
	}.wire(req.now), nil
}

func (s *reservationStore) list(ctx context.Context, now time.Time, target string, includeExpired bool) (reservationList, error) {
	rows, err := scanReservations(ctx, s.db,
		`SELECT id, org, holder_user, holder_label, targets_json, exclusive, reason, idempotency_key, status, created_at, expires_at, released_at, fencing_token
		 FROM fleet_reservation ORDER BY created_at DESC`)
	if err != nil {
		return reservationList{}, err
	}

	out := make([]FleetReservation, 0, len(rows))
	blockingByTarget := map[string]reservationRow{}
	for _, r := range rows {
		st := r.effectiveStatus(now)
		if st == LeaseActive && r.exclusive {
			for _, n := range r.targets.nodes {
				if prev, ok := blockingByTarget[n]; !ok || r.expiresAt.After(prev.expiresAt) {
					blockingByTarget[n] = r
				}
			}
		}
		if target != "" && !r.targets.Contains(target) {
			continue
		}
		if !includeExpired && st != LeaseActive {
			continue
		}
		out = append(out, r.wire(now))
	}

	avail := computeAvailability(blockingByTarget, target)
	return reservationList{
		Reservations: out,
		Availability: avail,
		Total:        len(out),
	}, nil
}

func (s *reservationStore) get(ctx context.Context, id string) (reservationRow, bool, error) {
	rows, err := scanReservations(ctx, s.db,
		`SELECT id, org, holder_user, holder_label, targets_json, exclusive, reason, idempotency_key, status, created_at, expires_at, released_at, fencing_token
		 FROM fleet_reservation WHERE id=$1`, id)
	if err != nil {
		return reservationRow{}, false, err
	}
	if len(rows) == 0 {
		return reservationRow{}, false, nil
	}
	return rows[0], true, nil
}

func (s *reservationStore) renew(ctx context.Context, id, callerUser string, isSuper bool, newExpiresAt time.Time, newFencingToken uint64, now time.Time) (FleetReservation, error) {
	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return FleetReservation{}, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := scanReservations(ctx, tx,
		`SELECT id, org, holder_user, holder_label, targets_json, exclusive, reason, idempotency_key, status, created_at, expires_at, released_at, fencing_token
		 FROM fleet_reservation WHERE id=$1`, id)
	if err != nil {
		return FleetReservation{}, err
	}
	if len(rows) == 0 {
		return FleetReservation{}, zip.ErrNotFound("reservation not found")
	}
	r := rows[0]
	if r.holderUser != callerUser && !isSuper {
		return FleetReservation{}, zip.ErrForbidden("only the reservation holder or a SuperAdmin may renew this reservation")
	}
	if newFencingToken <= r.fencingToken {
		return FleetReservation{}, fmt.Errorf("%w: sql projection reject token=%d <= stored=%d", ErrStaleFencingToken, newFencingToken, r.fencingToken)
	}
	expUTC := newExpiresAt.UTC()
	if _, err := tx.ExecContext(ctx,
		`UPDATE fleet_reservation SET status=$1, expires_at=$2, fencing_token=$3 WHERE id=$4 AND fencing_token<$5`,
		string(LeaseActive), expUTC.UnixNano(), int64(newFencingToken), id, int64(newFencingToken)); err != nil {
		return FleetReservation{}, err
	}
	if err := tx.Commit(); err != nil {
		return FleetReservation{}, err
	}
	r.status = LeaseActive
	r.expiresAt = expUTC
	r.fencingToken = newFencingToken
	return r.wire(now), nil
}

func (s *reservationStore) release(ctx context.Context, id, callerUser string, isSuper bool, newFencingToken uint64, now time.Time) (FleetReservation, error) {
	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return FleetReservation{}, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := scanReservations(ctx, tx,
		`SELECT id, org, holder_user, holder_label, targets_json, exclusive, reason, idempotency_key, status, created_at, expires_at, released_at, fencing_token
		 FROM fleet_reservation WHERE id=$1`, id)
	if err != nil {
		return FleetReservation{}, err
	}
	if len(rows) == 0 {
		return FleetReservation{}, zip.ErrNotFound("reservation not found")
	}
	r := rows[0]
	if r.holderUser != callerUser && !isSuper {
		return FleetReservation{}, zip.ErrForbidden("only the reservation holder or a SuperAdmin may release this reservation")
	}
	tok := max(r.fencingToken, newFencingToken)

	switch r.effectiveStatus(now) {
	case LeaseReleased:
		if tok > r.fencingToken {
			if _, err := tx.ExecContext(ctx,
				`UPDATE fleet_reservation SET fencing_token=$1 WHERE id=$2 AND fencing_token<$3`,
				int64(tok), id, int64(tok)); err != nil {
				return FleetReservation{}, err
			}
			r.fencingToken = tok
		}
		if err := tx.Commit(); err != nil {
			return FleetReservation{}, err
		}
		return r.wire(now), nil
	case LeaseExpired:
		if r.status == LeaseActive || tok > r.fencingToken {
			if _, err := tx.ExecContext(ctx,
				`UPDATE fleet_reservation SET status=$1, fencing_token=$2 WHERE id=$3`,
				string(LeaseExpired), int64(tok), id); err != nil {
				return FleetReservation{}, err
			}
		}
		if err := tx.Commit(); err != nil {
			return FleetReservation{}, err
		}
		r.status = LeaseExpired
		r.fencingToken = tok
		return r.wire(now), nil
	default:
		nowUTC := now.UTC()
		if _, err := tx.ExecContext(ctx,
			`UPDATE fleet_reservation SET status=$1, released_at=$2, fencing_token=$3 WHERE id=$4`,
			string(LeaseReleased), nowUTC.UnixNano(), int64(tok), id); err != nil {
			return FleetReservation{}, err
		}
		if err := tx.Commit(); err != nil {
			return FleetReservation{}, err
		}
		r.status = LeaseReleased
		r.releasedAt = nowUTC
		r.fencingToken = tok
		return r.wire(now), nil
	}
}

func (s *reservationStore) recordReceipt(ctx context.Context, env ComputeReceiptEnvelope) error {
	if s == nil || env.ReceiptID == "" {
		return nil
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return err
	}
	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `
INSERT INTO compute_receipt (
  receipt_id, org, service_kind, lease_id, lease_key, job_id, device_id,
  worker_id, fencing_token, outcome, issued_at, envelope_json
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
ON CONFLICT(receipt_id) DO NOTHING`,
		env.ReceiptID, env.OrgID, string(env.ServiceKind), env.LeaseID, env.LeaseKey,
		env.JobID, env.DeviceID, env.WorkerID, int64(env.FencingToken),
		string(env.Outcome), env.IssuedAt.UTC().UnixNano(), string(raw))
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *reservationStore) listReceipts(ctx context.Context, org string, f computeReceiptFilter) ([]ComputeReceiptEnvelope, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	var (
		clauses = []string{"org=$1"}
		args    = []any{org}
	)
	if sk := strings.TrimSpace(f.ServiceKind); sk != "" {
		args = append(args, sk)
		clauses = append(clauses, fmt.Sprintf("service_kind=$%d", len(args)))
	}
	if lid := strings.TrimSpace(f.LeaseID); lid != "" {
		args = append(args, lid)
		clauses = append(clauses, fmt.Sprintf("lease_id=$%d", len(args)))
	}
	if jid := strings.TrimSpace(f.JobID); jid != "" {
		args = append(args, jid)
		clauses = append(clauses, fmt.Sprintf("job_id=$%d", len(args)))
	}
	if did := strings.ToLower(strings.TrimSpace(f.DeviceID)); did != "" {
		args = append(args, did)
		clauses = append(clauses, fmt.Sprintf("device_id=$%d", len(args)))
	}
	args = append(args, limit)
	q := fmt.Sprintf(`SELECT envelope_json FROM compute_receipt WHERE %s ORDER BY issued_at DESC, fencing_token DESC LIMIT $%d`,
		strings.Join(clauses, " AND "), len(args))
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]ComputeReceiptEnvelope, 0)
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var env ComputeReceiptEnvelope
		if err := json.Unmarshal([]byte(raw), &env); err != nil {
			return nil, err
		}
		out = append(out, env)
	}
	return out, rows.Err()
}

// upsertJobLease projects a Quasar-certified GPU job lease into the SQL read-side
// index, refusing regressive fencing tokens fail-closed so stale writers can never
// corrupt the projection.
func (s *reservationStore) upsertJobLease(ctx context.Context, jl JobLease) error {
	if s == nil || jl.JobID == "" {
		return nil
	}
	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var existing int64
	err = tx.QueryRowContext(ctx, `SELECT fencing_token FROM gpu_job_lease WHERE job_id=$1`, jl.JobID).Scan(&existing)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && int64(jl.FencingToken) < existing {
		return fmt.Errorf("%w: gpu_job_lease projection reject token=%d < stored=%d", ErrStaleFencingToken, jl.FencingToken, existing)
	}

	var claimedNS, expiresNS, completedNS int64
	if !jl.ClaimedAt.IsZero() {
		claimedNS = jl.ClaimedAt.UTC().UnixNano()
	}
	if !jl.ExpiresAt.IsZero() {
		expiresNS = jl.ExpiresAt.UTC().UnixNano()
	}
	if !jl.CompletedAt.IsZero() {
		completedNS = jl.CompletedAt.UTC().UnixNano()
	}
	_, err = tx.ExecContext(ctx, `
INSERT INTO gpu_job_lease (
  job_id, run_id, org, device_id, reservation_id, worker_id, attempt,
  fencing_token, committed_token, device_fencing_token, state,
  claimed_at, expires_at, completed_at, result_digest, reason, lease_key
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)
ON CONFLICT(job_id) DO UPDATE SET
  run_id=excluded.run_id,
  org=excluded.org,
  device_id=excluded.device_id,
  reservation_id=excluded.reservation_id,
  worker_id=excluded.worker_id,
  attempt=excluded.attempt,
  fencing_token=excluded.fencing_token,
  committed_token=excluded.committed_token,
  device_fencing_token=excluded.device_fencing_token,
  state=excluded.state,
  claimed_at=excluded.claimed_at,
  expires_at=excluded.expires_at,
  completed_at=excluded.completed_at,
  result_digest=excluded.result_digest,
  reason=excluded.reason,
  lease_key=excluded.lease_key
WHERE excluded.fencing_token >= gpu_job_lease.fencing_token`,
		jl.JobID, jl.RunID, jl.Org, jl.DeviceID, jl.ReservationID, jl.WorkerID, jl.Attempt,
		int64(jl.FencingToken), int64(jl.CommittedToken), int64(jl.DeviceFencingToken),
		string(jl.State), claimedNS, expiresNS, completedNS, jl.ResultDigest, jl.Reason, jl.LeaseKey)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *reservationStore) getJobLease(ctx context.Context, jobID string) (JobLease, bool, error) {
	var (
		jl                                JobLease
		state                             string
		fencing, committed, devFence      int64
		claimedNS, expiresNS, completedNS int64
	)
	err := s.db.QueryRowContext(ctx, `
SELECT job_id, run_id, org, device_id, reservation_id, worker_id, attempt,
       fencing_token, committed_token, device_fencing_token, state,
       claimed_at, expires_at, completed_at, result_digest, reason, lease_key
FROM gpu_job_lease WHERE job_id=$1`, jobID).Scan(
		&jl.JobID, &jl.RunID, &jl.Org, &jl.DeviceID, &jl.ReservationID, &jl.WorkerID, &jl.Attempt,
		&fencing, &committed, &devFence, &state,
		&claimedNS, &expiresNS, &completedNS, &jl.ResultDigest, &jl.Reason, &jl.LeaseKey)
	if errors.Is(err, sql.ErrNoRows) {
		return JobLease{}, false, nil
	}
	if err != nil {
		return JobLease{}, false, err
	}
	if fencing > 0 {
		jl.FencingToken = uint64(fencing)
	}
	if committed > 0 {
		jl.CommittedToken = uint64(committed)
	}
	if devFence > 0 {
		jl.DeviceFencingToken = uint64(devFence)
	}
	jl.State = JobLeaseState(state)
	if claimedNS > 0 {
		jl.ClaimedAt = time.Unix(0, claimedNS).UTC()
	}
	if expiresNS > 0 {
		jl.ExpiresAt = time.Unix(0, expiresNS).UTC()
	}
	if completedNS > 0 {
		jl.CompletedAt = time.Unix(0, completedNS).UTC()
	}
	return jl, true, nil
}

func (s *reservationStore) checkJobAdmission(ctx context.Context, target, reservationID, callerUser string, isSuper, whenIdleOnly bool, now time.Time) error {
	nowNS := now.UTC().UnixNano()
	active, err := scanReservations(ctx, s.db,
		`SELECT id, org, holder_user, holder_label, targets_json, exclusive, reason, idempotency_key, status, created_at, expires_at, released_at, fencing_token
		 FROM fleet_reservation WHERE status=$1 AND exclusive=1 AND expires_at>$2 ORDER BY expires_at ASC`,
		string(LeaseActive), nowNS)
	if err != nil {
		return err
	}
	if len(active) == 0 {
		return nil
	}

	if target != "" {
		want := TargetSet{nodes: []string{target}}
		var blockers []reservationRow
		for _, r := range active {
			if !r.targets.Contains(target) {
				continue
			}
			if reservationID != "" && r.id == reservationID && (r.holderUser == callerUser || isSuper) {
				return nil
			}
			blockers = append(blockers, r)
		}
		if len(blockers) > 0 {
			return findConflict(blockers, want, true, now)
		}
		return nil
	}

	if !whenIdleOnly {
		return nil
	}
	var allTargets []string
	var blockers []reservationRow
	for _, r := range active {
		if reservationID != "" && r.id == reservationID && (r.holderUser == callerUser || isSuper) {
			continue
		}
		blockers = append(blockers, r)
		allTargets = append(allTargets, r.targets.nodes...)
	}
	if len(blockers) == 0 {
		return nil
	}
	slices.Sort(allTargets)
	allTargets = slices.Compact(allTargets)
	return findConflict(blockers, TargetSet{nodes: allTargets}, true, now)
}

// ── Pure helpers ──────────────────────────────────────────────────────────────

func findConflict(active []reservationRow, want TargetSet, wantExclusive bool, now time.Time) *ReservationConflictError {
	var (
		blockingIDs []string
		hitTargets  []string
		earliest    time.Time
	)
	for _, r := range active {
		if r.effectiveStatus(now) != LeaseActive {
			continue
		}
		if !wantExclusive && !r.exclusive {
			continue
		}
		overlap := want.Overlaps(r.targets)
		if len(overlap) == 0 {
			continue
		}
		blockingIDs = append(blockingIDs, r.id)
		hitTargets = append(hitTargets, overlap...)
		if r.expiresAt.After(earliest) {
			earliest = r.expiresAt
		}
	}
	if len(blockingIDs) == 0 {
		return nil
	}
	slices.Sort(blockingIDs)
	blockingIDs = slices.Compact(blockingIDs)
	slices.Sort(hitTargets)
	hitTargets = slices.Compact(hitTargets)
	retry := max(int(math.Ceil(earliest.Sub(now).Seconds())), 1)
	return &ReservationConflictError{
		Blocking:          blockingIDs,
		Targets:           hitTargets,
		EarliestAvailable: earliest.UTC(),
		RetryAfterSeconds: retry,
	}
}

func computeAvailability(blockingByTarget map[string]reservationRow, filterTarget string) []TargetAvailability {
	targets := make([]string, 0, len(blockingByTarget)+1)
	if filterTarget != "" {
		targets = append(targets, filterTarget)
	} else {
		for t := range blockingByTarget {
			targets = append(targets, t)
		}
		slices.Sort(targets)
	}
	out := make([]TargetAvailability, 0, len(targets))
	for _, t := range targets {
		if r, busy := blockingByTarget[t]; busy {
			out = append(out, TargetAvailability{
				Target:                t,
				AvailableNow:          false,
				NextFreeAt:            r.expiresAt.UTC().Format(time.RFC3339),
				BlockingReservationID: r.id,
			})
		} else {
			out = append(out, TargetAvailability{
				Target:       t,
				AvailableNow: true,
			})
		}
	}
	return out
}

type sqlRowsQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func scanReservations(ctx context.Context, q sqlRowsQuerier, query string, args ...any) ([]reservationRow, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []reservationRow
	for rows.Next() {
		var (
			r                    reservationRow
			targetsJSON, st      string
			excl                 int
			createdNS, expiresNS int64
			releasedNS           int64
			fencingToken         int64
		)
		if err := rows.Scan(
			&r.id, &r.org, &r.holderUser, &r.holderLabel,
			&targetsJSON, &excl, &r.reason, &r.idempotencyKey,
			&st, &createdNS, &expiresNS, &releasedNS, &fencingToken,
		); err != nil {
			return nil, err
		}
		if fencingToken > 0 {
			r.fencingToken = uint64(fencingToken)
		}
		var nodes []string
		if err := json.Unmarshal([]byte(targetsJSON), &nodes); err != nil {
			return nil, err
		}
		slices.Sort(nodes)
		r.targets = TargetSet{nodes: nodes}
		r.exclusive = excl != 0
		r.status = LeaseStatus(st)
		r.createdAt = time.Unix(0, createdNS).UTC()
		r.expiresAt = time.Unix(0, expiresNS).UTC()
		if releasedNS > 0 {
			r.releasedAt = time.Unix(0, releasedNS).UTC()
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func mintReservationID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "res-" + hex.EncodeToString(b[:])
}

func reservationHolder(c *zip.Ctx) (userID, label string) {
	userID = strings.TrimSpace(c.User())
	if email := strings.TrimSpace(c.UserEmail()); email != "" {
		return userID, email
	}
	return userID, userID
}

// ── Typed HTTP handlers ───────────────────────────────────────────────────────

// mayReserve says whether the caller may hold device d: it is the caller's own, or it is
// the org's fleet and the caller is a person who administers that org. A person's private
// machine is theirs alone, an org admin's included, as it is at the workflow gate.
func mayReserve(c *zip.Ctx, org, user string, d client.HostDevice) bool {
	switch {
	case user != "" && user == d.Owner:
		return true
	case d.Fleet:
		return principal.IsOrgAdmin(c) && !principal.IsApp(c) && principal.Owner(c) == org
	}
	return false
}

func (o ops) reservationsFor(org string) (*reservationStore, error) {
	if o.State.reservations == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "fleet reservation store not mounted")
	}
	ns, err := principal.OrgNamespace(org, "")
	if err != nil {
		return nil, err
	}
	return o.State.reservations.For(ns)
}

func (o ops) now() time.Time {
	if o.State.clock != nil {
		return o.State.clock().UTC()
	}
	return time.Now().UTC()
}

func (o ops) verifierID() string {
	if o.State.leases != nil && strings.TrimSpace(o.State.leases.nodeID) != "" {
		return o.State.leases.nodeID
	}
	return "cloud-compute"
}

func (o ops) emitComputeReceipt(ctx context.Context, st *reservationStore, env ComputeReceiptEnvelope) (*ComputeReceiptEnvelope, error) {
	signer := o.State.receipts
	if signer == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "compute receipt signer unavailable (fail-closed)")
	}
	signed, _, err := signer.Emit(ctx, env)
	if err != nil {
		return nil, err
	}
	if st != nil {
		if rerr := st.recordReceipt(ctx, signed); rerr != nil {
			return nil, rerr
		}
	}
	return &signed, nil
}

// createFleetReservation atomically acquires a timeboxed reservation across 1 to 16
// fleet machines in the caller's org, each named by its device id. The caller must own
// each machine, or be an admin of the org for a machine of the org's fleet; a machine
// of another person is refused 403 and an id the org does not hold 400.
//
// Targets are sorted canonically before lock acquisition inside a
// single serialized transaction, so contending multi-node requests (the same ids in
// either order) never deadlock: one receives 201 Created and the other receives
// 409 Conflict carrying blocking_reservation_ids, conflicting_targets,
// earliest_available_at, and retry_after_seconds. Expired leases auto-evict on access.
//
// Example: {"targets":["dev_0123456789abcdef0123456789abcdef"],"duration_seconds":900,"exclusive":true,"reason":"15m benchmark window"}
// Response: {"id":"res-a1b2c3d4e5f60708","org":"hanzo","holder":"z@hanzo.ai","targets":["dev_0123456789abcdef0123456789abcdef"],"exclusive":true,"reason":"15m benchmark window","created_at":"2026-12-19T09:00:00Z","expires_at":"2026-12-19T09:15:00Z","status":"active"}
func (o ops) createFleetReservation(ctx context.Context, in *createReservationIn) (*FleetReservation, error) {
	c, org, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	targets, err := parseTargetSet(in.Targets)
	if err != nil {
		return nil, err
	}
	dur, err := parseLeaseDuration(in.DurationSeconds)
	if err != nil {
		return nil, err
	}
	exclusive := true
	if in.Exclusive != nil {
		exclusive = *in.Exclusive
	}
	reason := strings.TrimSpace(in.Reason)
	if len(reason) > maxReservationReason {
		return nil, zip.ErrBadRequest(fmt.Sprintf("reason exceeds %d bytes", maxReservationReason))
	}
	idem := strings.TrimSpace(in.IdempotencyKey)
	if idem == "" {
		idem = strings.TrimSpace(c.Header("Idempotency-Key"))
	}
	userID, label := reservationHolder(c)
	for _, id := range targets.nodes {
		d, err := deviceOf(ctx, org, id)
		if err != nil {
			return nil, err
		}
		if !mayReserve(c, org, userID, d) {
			return nil, zip.ErrForbidden("a machine is reserved by its owner, or by an admin of the org for the org's fleet: " + id)
		}
	}
	if o.State.leases == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "quasar lease authority unavailable (fail-closed)")
	}
	st, err := o.reservationsFor(org)
	if err != nil {
		return nil, err
	}
	now := o.now()
	resID := mintReservationID()
	grant, qerr := o.State.leases.AcquireReservation(ctx, ReservationLeaseRequest{
		Org:            org,
		ReservationID:  resID,
		Targets:        targets.Nodes(),
		Holder:         userID,
		Exclusive:      exclusive,
		TTL:            dur.d,
		IdempotencyKey: idem,
	})
	if qerr != nil {
		var qConflict *LeaseConflictError
		if errors.As(qerr, &qConflict) {
			conflict := qConflict.ToReservationConflict(now)
			c.SetHeader("Retry-After", strconv.Itoa(conflict.RetryAfterSeconds))
			return nil, conflict.HTTPError()
		}
		if errors.Is(qerr, ErrLeaseQuorumLost) {
			return nil, zip.Errorf(http.StatusServiceUnavailable, "quasar lease authority unavailable (fail-closed)")
		}
		return nil, qerr
	}
	resID = grant.ReservationID
	fencingToken := grant.FencingToken

	res, err := st.acquire(ctx, acquireReq{
		id:             resID,
		org:            org,
		holderUser:     userID,
		holderLabel:    label,
		targets:        targets,
		duration:       dur,
		exclusive:      exclusive,
		reason:         reason,
		idempotencyKey: idem,
		fencingToken:   fencingToken,
		now:            now,
	})
	if err != nil {
		if !grant.Idempotent {
			rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			_ = o.State.leases.ReleaseReservation(rbCtx, org, resID, targets.Nodes(), userID, true)
			cancel()
		}
		var conflict *ReservationConflictError
		if errors.As(err, &conflict) {
			c.SetHeader("Retry-After", strconv.Itoa(conflict.RetryAfterSeconds))
			return nil, conflict.HTTPError()
		}
		return nil, err
	}

	rcpt, rerr := o.emitComputeReceipt(ctx, st, buildReservationGrantReceipt(
		o.verifierID(), org, userID, res.ID, grant.LeaseKey,
		res.Targets, exclusive, fencingToken, grant.AcquiredAt, grant.ExpiresAt, reason,
	))
	if rerr != nil {
		if !grant.Idempotent {
			rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			_ = o.State.leases.ReleaseReservation(rbCtx, org, resID, targets.Nodes(), userID, true)
			_, _ = st.release(rbCtx, resID, userID, true, fencingToken, o.now())
			cancel()
		}
		if he, ok := errors.AsType[*zip.HTTPError](rerr); ok {
			return nil, he
		}
		return nil, zip.Errorf(http.StatusInternalServerError, "sign reservation receipt: %v", rerr)
	}
	res.Receipt = rcpt
	return &res, nil
}

// renewFleetReservation extends an active fleet machine reservation in Quasar and
// strictly advances its monotonic fencing token. A caller presenting a zero, stale,
// or superseded fencing token is rejected fail-closed with 409 Conflict; expired
// reservations are rejected 409 Conflict; non-holders receive 403 Forbidden; quorum
// loss fails closed with 503 Service Unavailable.
//
// Example: {"fencing_token":1,"duration_seconds":900}
// Response: {"id":"res-a1b2c3d4e5f60708","org":"hanzo","holder":"z@hanzo.ai","targets":["dev_0123456789abcdef0123456789abcdef"],"exclusive":true,"created_at":"2026-12-19T09:00:00Z","expires_at":"2026-12-19T09:30:00Z","status":"active","fencing_token":2,"lease_key":"/hanzo/ha/compute/orgs/hanzo/reservations/res-a1b2c3d4e5f60708"}
func (o ops) renewFleetReservation(ctx context.Context, in *renewReservationIn) (*FleetReservation, error) {
	c, org, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	if o.State.leases == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "quasar lease authority unavailable (fail-closed)")
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return nil, zip.ErrBadRequest("reservation id is required")
	}
	dur, err := parseLeaseDuration(in.DurationSeconds)
	if err != nil {
		return nil, err
	}
	st, err := o.reservationsFor(org)
	if err != nil {
		return nil, err
	}
	row, found, err := st.get(ctx, id)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, zip.ErrNotFound("reservation not found")
	}
	userID, _ := reservationHolder(c)
	isSuper := principal.Super(c)
	if row.holderUser != userID && !isSuper {
		return nil, zip.ErrForbidden("only the reservation holder or a SuperAdmin may renew this reservation")
	}

	grant, qerr := o.State.leases.RenewReservation(ctx, org, id, userID, isSuper, in.FencingToken, dur.d)
	if qerr != nil {
		switch {
		case errors.Is(qerr, ErrLeaseQuorumLost):
			return nil, zip.Errorf(http.StatusServiceUnavailable, "quasar lease authority unavailable (fail-closed)")
		case errors.Is(qerr, ErrLeaseNotFound):
			return nil, zip.ErrNotFound("reservation lease not found in quasar")
		case errors.Is(qerr, ErrLeaseHolderMismatch):
			return nil, zip.ErrForbidden("only the reservation holder or a SuperAdmin may renew this reservation")
		case errors.Is(qerr, ErrStaleFencingToken):
			return nil, (&zip.HTTPError{Status: http.StatusConflict, Code: "stale_fencing_token", Msg: "stale or invalid fencing token"})
		case errors.Is(qerr, ErrLeaseExpired):
			return nil, (&zip.HTTPError{Status: http.StatusConflict, Code: "lease_expired", Msg: qerr.Error()})
		default:
			return nil, qerr
		}
	}

	now := o.now()
	res, err := st.renew(ctx, id, userID, isSuper, grant.ExpiresAt, grant.FencingToken, now)
	if err != nil {
		if errors.Is(err, ErrStaleFencingToken) {
			return nil, (&zip.HTTPError{Status: http.StatusConflict, Code: "stale_fencing_token", Msg: "stale or invalid fencing token"})
		}
		return nil, err
	}
	rcpt, rerr := o.emitComputeReceipt(ctx, st, buildReservationRenewReceipt(
		o.verifierID(), org, userID, res.ID, grant.LeaseKey,
		res.Targets, res.Exclusive, grant.FencingToken, grant.RenewedAt, grant.ExpiresAt,
	))
	if rerr != nil {
		if he, ok := errors.AsType[*zip.HTTPError](rerr); ok {
			return nil, he
		}
		return nil, zip.Errorf(http.StatusInternalServerError, "sign reservation renew receipt: %v", rerr)
	}
	res.Receipt = rcpt
	return &res, nil
}

// listFleetReservations returns the caller org's active fleet machine reservations
// (or full history when include_expired=true) alongside computed per-target
// availability and next_free_at timestamps.
//
// Response: {"reservations":[{"id":"res-a1b2c3d4e5f60708","org":"hanzo","holder":"z@hanzo.ai","targets":["dev_0123456789abcdef0123456789abcdef"],"exclusive":true,"created_at":"2026-12-19T09:00:00Z","expires_at":"2026-12-19T09:15:00Z","status":"active"}],"availability":[{"target":"dev_0123456789abcdef0123456789abcdef","available_now":false,"next_free_at":"2026-12-19T09:15:00Z","blocking_reservation_id":"res-a1b2c3d4e5f60708"}],"total":1}
func (o ops) listFleetReservations(ctx context.Context, in *listReservationsIn) (*reservationList, error) {
	_, org, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	target := ""
	if raw := strings.TrimSpace(in.Target); raw != "" {
		var err error
		target, err = jobTarget(raw)
		if err != nil || target == "" {
			return nil, zip.ErrBadRequest(fmt.Sprintf("invalid reservation target %q", raw))
		}
	}
	st, err := o.reservationsFor(org)
	if err != nil {
		return nil, err
	}
	list, err := st.list(ctx, o.now(), target, in.IncludeExpired)
	if err != nil {
		return nil, err
	}
	return &list, nil
}

// deleteFleetReservation immediately releases an active fleet machine reservation.
//
// Only the authenticated holder who acquired the reservation or a platform SuperAdmin
// may release it; other callers receive 403 Forbidden. Releasing an already-released
// or expired reservation is idempotent.
//
// Response: {"id":"res-a1b2c3d4e5f60708","org":"hanzo","holder":"z@hanzo.ai","targets":["dev_0123456789abcdef0123456789abcdef"],"exclusive":true,"created_at":"2026-12-19T09:00:00Z","expires_at":"2026-12-19T09:15:00Z","released_at":"2026-12-19T09:04:00Z","status":"released"}
func (o ops) deleteFleetReservation(ctx context.Context, in *reservationRef) (*FleetReservation, error) {
	c, org, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	if o.State.leases == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "quasar lease authority unavailable (fail-closed)")
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return nil, zip.ErrBadRequest("reservation id is required")
	}
	st, err := o.reservationsFor(org)
	if err != nil {
		return nil, err
	}
	row, found, err := st.get(ctx, id)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, zip.ErrNotFound("reservation not found")
	}
	userID, _ := reservationHolder(c)
	isSuper := principal.Super(c)
	if row.holderUser != userID && !isSuper {
		return nil, zip.ErrForbidden("only the reservation holder or a SuperAdmin may release this reservation")
	}

	presentedToken := in.FencingToken
	if rawTok := strings.TrimSpace(c.Header("X-Fencing-Token")); rawTok != "" {
		tok, perr := strconv.ParseUint(rawTok, 10, 64)
		if perr != nil || tok == 0 {
			return nil, zip.ErrBadRequest("X-Fencing-Token must be a positive integer")
		}
		if presentedToken > 0 && presentedToken != tok {
			return nil, zip.ErrBadRequest("X-Fencing-Token does not match fencing_token")
		}
		presentedToken = tok
	}
	if presentedToken == 0 && !isSuper {
		return nil, zip.ErrBadRequest("fencing_token (or X-Fencing-Token header) is required to release a reservation")
	}

	// Release in Quasar FIRST (fail-closed on quorum loss or stale fencing token)
	// before updating the SQL read-side projection.
	newToken, qerr := o.State.leases.ReleaseReservationFenced(ctx, org, row.id, row.targets.Nodes(), userID, isSuper, presentedToken)
	if qerr != nil {
		switch {
		case errors.Is(qerr, ErrLeaseQuorumLost):
			return nil, zip.Errorf(http.StatusServiceUnavailable, "quasar lease authority unavailable during release")
		case errors.Is(qerr, ErrStaleFencingToken):
			return nil, (&zip.HTTPError{Status: http.StatusConflict, Code: "stale_fencing_token", Msg: "stale or invalid fencing token"})
		case errors.Is(qerr, ErrLeaseExpired):
			return nil, (&zip.HTTPError{Status: http.StatusConflict, Code: "lease_expired", Msg: qerr.Error()})
		case errors.Is(qerr, ErrLeaseHolderMismatch):
			return nil, zip.ErrForbidden("only the reservation holder or a SuperAdmin may release this reservation")
		default:
			return nil, qerr
		}
	}

	now := o.now()
	res, err := st.release(ctx, id, userID, isSuper, newToken, now)
	if err != nil {
		return nil, err
	}
	if res.Status == LeaseReleased && res.FencingToken > 0 {
		releasedAt := now
		if res.ReleasedAt != "" {
			if parsed, perr := time.Parse(time.RFC3339, res.ReleasedAt); perr == nil {
				releasedAt = parsed
			}
		}
		leaseKey := res.LeaseKey
		if leaseKey == "" {
			if k, kerr := QuasarReservationLeaseKey(org, res.ID); kerr == nil {
				leaseKey = k
			}
		}
		rcpt, rerr := o.emitComputeReceipt(ctx, st, buildReservationReleaseReceipt(
			o.verifierID(), org, userID, res.ID, leaseKey, res.Targets, res.FencingToken, releasedAt,
		))
		if rerr != nil {
			if he, ok := errors.AsType[*zip.HTTPError](rerr); ok {
				return nil, he
			}
			return nil, zip.Errorf(http.StatusInternalServerError, "sign reservation release receipt: %v", rerr)
		}
		res.Receipt = rcpt
	}
	return &res, nil
}

// listComputeReceipts returns the caller org's cryptographically signed ML-DSA-65
// compute execution receipts (reservation grants, renewals, releases, GPU job
// claims, execution completions, and cancellations) from the read-side index.
// Each returned envelope is self-verifying offline via VerifyMLDSA65 without SQL.
//
// Response: {"receipts":[],"total":0}
func (o ops) listComputeReceipts(ctx context.Context, in *computeReceiptFilter) (*computeReceiptList, error) {
	_, org, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	st, err := o.reservationsFor(org)
	if err != nil {
		return nil, err
	}
	var f computeReceiptFilter
	if in != nil {
		f = *in
	}
	receipts, err := st.listReceipts(ctx, org, f)
	if err != nil {
		return nil, err
	}
	return &computeReceiptList{Receipts: receipts, Total: len(receipts)}, nil
}

// fleetJobLeaseHints extracts optional reservation_id, when_idle_only, and
// fencing_token hints from top-level gpuRunReq fields with fallback to the job's JSON input object.
func fleetJobLeaseHints(in *gpuRunReq, rawInput []byte) (reservationID string, whenIdleOnly bool, fencingToken uint64) {
	reservationID = strings.TrimSpace(in.ReservationID)
	whenIdleOnly = in.WhenIdleOnly
	fencingToken = in.FencingToken
	if reservationID != "" && whenIdleOnly && fencingToken > 0 {
		return reservationID, whenIdleOnly, fencingToken
	}
	var obj struct {
		ReservationID string `json:"reservation_id"`
		WhenIdleOnly  bool   `json:"when_idle_only"`
		FencingToken  uint64 `json:"fencing_token"`
	}
	if json.Unmarshal(rawInput, &obj) == nil {
		if reservationID == "" {
			reservationID = strings.TrimSpace(obj.ReservationID)
		}
		if !whenIdleOnly && obj.WhenIdleOnly {
			whenIdleOnly = true
		}
		if fencingToken == 0 && obj.FencingToken > 0 {
			fencingToken = obj.FencingToken
		}
	}
	return reservationID, whenIdleOnly, fencingToken
}

// ── Internal plane RPC (shared predicate for workflow enqueue & worker claim) ─

var (
	mountedRes    atomic.Pointer[cloud.OrgStore[*reservationStore]]
	mountedLeases atomic.Pointer[QuasarLeaseAuthority]
)

func exposeReservationCheck(stores *cloud.OrgStore[*reservationStore]) {
	mountedRes.Store(stores)
	cloud.Plane().Post("/compute/reservation-check", planeReservationCheck,
		zip.WithOperationID(client.ComputeReservationCheck),
		zip.WithSummary("Check whether a fleet machine is held under an active exclusive reservation"))
}

// planeReservationCheck answers whether a fleet machine (or shared lane under
// when_idle_only) is currently held by an active exclusive reservation in the
// caller's org. It uses the same checkJobAdmission predicate as POST /v1/gpus/runs so
// job submission and worker claim never disagree.
func planeReservationCheck(ctx context.Context, in *client.FleetReservationCheckIn) (*client.FleetReservationCheckOut, error) {
	org := cloud.Who(ctx).Org
	if org == "" {
		return nil, zip.ErrForbidden("reservation-check: no org on the call")
	}
	stores := mountedRes.Load()
	if stores == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "fleet reservation store unavailable (fail-closed)")
	}
	target := ""
	if raw := strings.TrimSpace(in.Target); raw != "" {
		var err error
		if target, err = jobTarget(raw); err != nil {
			return nil, err
		}
	}
	ns, err := principal.OrgNamespace(org, "")
	if err != nil {
		return nil, err
	}
	st, err := stores.For(ns)
	if err != nil {
		return nil, err
	}
	ql := mountedLeases.Load()
	if target != "" && ql == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "quasar lease authority unavailable (fail-closed)")
	}
	if ql != nil && target != "" {
		if _, qerr := ql.CheckDeviceAdmission(ctx, org, target, strings.TrimSpace(in.ReservationID),
			strings.TrimSpace(in.CallerUser), in.IsSuper, 0); qerr != nil {
			var conflict *ReservationConflictError
			if errors.As(qerr, &conflict) {
				return &client.FleetReservationCheckOut{
					Reserved:            true,
					BlockingIDs:         conflict.Blocking,
					Targets:             conflict.Targets,
					EarliestAvailableAt: conflict.EarliestAvailable.UTC().Format(time.RFC3339),
					RetryAfterSeconds:   conflict.RetryAfterSeconds,
				}, nil
			}
			if errors.Is(qerr, ErrLeaseQuorumLost) {
				return nil, zip.Errorf(http.StatusServiceUnavailable, "quasar lease authority unavailable (fail-closed)")
			}
			return nil, qerr
		}
	}
	err = st.checkJobAdmission(cloud.AsSystem(ctx, "background"), target, strings.TrimSpace(in.ReservationID),
		strings.TrimSpace(in.CallerUser), in.IsSuper, in.WhenIdleOnly, time.Now().UTC())
	if err == nil {
		return &client.FleetReservationCheckOut{Reserved: false}, nil
	}
	var conflict *ReservationConflictError
	if errors.As(err, &conflict) {
		return &client.FleetReservationCheckOut{
			Reserved:            true,
			BlockingIDs:         conflict.Blocking,
			Targets:             conflict.Targets,
			EarliestAvailableAt: conflict.EarliestAvailable.UTC().Format(time.RFC3339),
			RetryAfterSeconds:   conflict.RetryAfterSeconds,
		}, nil
	}
	return nil, err
}
