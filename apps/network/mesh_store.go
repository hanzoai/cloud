package network

// mesh_store.go — durable per-org SQL store for HIP-1473 mesh nodes,
// published application manifests, active replica placements, and FIPS 204
// ML-DSA-65 signed failover/placement receipts. Opened lazily per organization
// via cloud.NewOrgStore (SQLite locally and in tests; hanzo-sql PostgreSQL in
// production via manifest.SQLStores).
//
// Each organization has its own isolated store namespace (HIP-0302, HIP-0527),
// and every write enforces strict tenant OrgID matching, monotonic fencing
// tokens, and fail-closed ML-DSA-65 receipt signing.

import (
	"context"
	"crypto/mldsa"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk/dialect"
)

var errMeshNotFound = errors.New("network: mesh resource not found")

type meshStore struct {
	db       *sql.DB
	d        dialect.Dialect
	signerMu sync.RWMutex
	signer   *MeshReceiptSigner
}

type meshNodeRow struct {
	NodeID               string
	Org                  string
	OwnerSubject         string
	FailureDomain        string
	ExecutionClasses     []string
	StorageGB            float64
	AvailableHoursPerDay float64
	TrustTier            string
	WorkloadTier         string
	NodeRole             string
	Network              string
	Status               string
	DisplayName          string
	Platform             string
	Version              string
	FencingToken         uint64
	MinFencingToken      uint64
	LastHeartbeatAt      time.Time
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

type meshManifestRow struct {
	App            string
	Org            string
	Revision       int64
	FencingToken   uint64
	Version        string
	ArtifactDigest string
	ManifestDigest string
	Manifest       MeshApplicationManifest
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

type meshPlacementRow struct {
	App            string
	NodeID         string
	FailureDomain  string
	ExecutionClass string
	TrustTier      string
	Status         string
	FencingToken   uint64
	PlacedAt       time.Time
	UpdatedAt      time.Time
}

// MeshPlaceOptions supplies optional fencing preconditions and an externally
// acquired monotonic epoch range [FenceBase..FenceTop] for PublishAndPlaceFenced.
type MeshPlaceOptions struct {
	PresentedFence uint64
	ExpectedFence  *uint64
	FenceBase      uint64
	FenceTop       uint64
}

// MeshReconcileOptions supplies optional fencing preconditions and an externally
// acquired monotonic epoch range [FenceBase..FenceTop] for ReconcileFenced.
type MeshReconcileOptions struct {
	PresentedFence uint64
	ExpectedFence  *uint64
	FenceBase      uint64
	FenceTop       uint64
}

func openMeshStore(db *sql.DB) (*meshStore, error) {
	signer, err := NewMeshReceiptSignerFromEnv()
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("network: mesh receipt signer: %w", err)
	}
	s := &meshStore{db: db, d: dialect.Of(db), signer: signer}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	err = s.d.Migrate(ctx, db, func(tx *sql.Tx) error {
		for _, ddl := range []string{`
CREATE TABLE IF NOT EXISTS mesh_nodes (
  node_id                 TEXT NOT NULL PRIMARY KEY,
  org                     TEXT NOT NULL,
  owner_subject           TEXT NOT NULL DEFAULT '',
  failure_domain          TEXT NOT NULL,
  execution_classes_json  TEXT NOT NULL,
  storage_gb              DOUBLE PRECISION NOT NULL DEFAULT 0,
  available_hours_per_day DOUBLE PRECISION NOT NULL DEFAULT 0,
  trust_tier              TEXT NOT NULL,
  workload_tier           TEXT NOT NULL DEFAULT '',
  node_role               TEXT NOT NULL DEFAULT '',
  network                 TEXT NOT NULL DEFAULT '',
  status                  TEXT NOT NULL,
  display_name            TEXT NOT NULL DEFAULT '',
  platform                TEXT NOT NULL DEFAULT '',
  version                 TEXT NOT NULL DEFAULT '',
  fencing_token           BIGINT NOT NULL DEFAULT 0,
  min_fencing_token       BIGINT NOT NULL DEFAULT 0,
  last_heartbeat_at       BIGINT NOT NULL,
  created_at              BIGINT NOT NULL,
  updated_at              BIGINT NOT NULL
)`, `
CREATE INDEX IF NOT EXISTS ix_mesh_nodes_domain ON mesh_nodes(failure_domain, node_id)`, `
CREATE TABLE IF NOT EXISTS mesh_manifests (
  app             TEXT NOT NULL PRIMARY KEY,
  org             TEXT NOT NULL,
  revision        BIGINT NOT NULL,
  fencing_token   BIGINT NOT NULL DEFAULT 0,
  version         TEXT NOT NULL DEFAULT '',
  artifact_digest TEXT NOT NULL DEFAULT '',
  manifest_digest TEXT NOT NULL,
  manifest_json   TEXT NOT NULL,
  created_at      BIGINT NOT NULL,
  updated_at      BIGINT NOT NULL
)`, `
CREATE TABLE IF NOT EXISTS mesh_placements (
  app             TEXT NOT NULL,
  node_id         TEXT NOT NULL,
  failure_domain  TEXT NOT NULL,
  execution_class TEXT NOT NULL,
  trust_tier      TEXT NOT NULL,
  status          TEXT NOT NULL,
  fencing_token   BIGINT NOT NULL DEFAULT 0,
  placed_at       BIGINT NOT NULL,
  updated_at      BIGINT NOT NULL,
  PRIMARY KEY (app, node_id)
)`, `
CREATE INDEX IF NOT EXISTS ix_mesh_placements_app ON mesh_placements(app, placed_at, node_id)`, `
CREATE TABLE IF NOT EXISTS mesh_failover_receipts (
  id               TEXT NOT NULL PRIMARY KEY,
  app              TEXT NOT NULL,
  evicted_node     TEXT NOT NULL,
  evicted_domain   TEXT NOT NULL DEFAULT '',
  replacement_node TEXT NOT NULL DEFAULT '',
  failure_domain   TEXT NOT NULL DEFAULT '',
  reason           TEXT NOT NULL,
  status           TEXT NOT NULL,
  fencing_token    BIGINT NOT NULL DEFAULT 0,
  receipt_id       TEXT NOT NULL DEFAULT '',
  reconciled_at    BIGINT NOT NULL,
  seq              BIGINT NOT NULL
)`, `
CREATE INDEX IF NOT EXISTS ix_mesh_failover_app ON mesh_failover_receipts(app, seq DESC)`, `
CREATE TABLE IF NOT EXISTS mesh_receipt_envelopes (
  receipt_id    TEXT NOT NULL PRIMARY KEY,
  app           TEXT NOT NULL,
  seq           BIGINT NOT NULL,
  service_kind  TEXT NOT NULL,
  fencing_token BIGINT NOT NULL DEFAULT 0,
  envelope_json TEXT NOT NULL,
  created_at    BIGINT NOT NULL
)`, `
CREATE INDEX IF NOT EXISTS ix_mesh_receipt_envelopes_app ON mesh_receipt_envelopes(app, seq ASC)`} {
			if _, err := tx.ExecContext(ctx, ddl); err != nil {
				return err
			}
		}
		// Backward-compatible additive column migrations across SQLite and PostgreSQL.
		for _, add := range []struct {
			table, column, def string
		}{
			{"mesh_nodes", "owner_subject", `TEXT NOT NULL DEFAULT ''`},
			{"mesh_nodes", "workload_tier", `TEXT NOT NULL DEFAULT ''`},
			{"mesh_nodes", "node_role", `TEXT NOT NULL DEFAULT ''`},
			{"mesh_nodes", "network", `TEXT NOT NULL DEFAULT ''`},
			{"mesh_nodes", "fencing_token", `BIGINT NOT NULL DEFAULT 0`},
			{"mesh_nodes", "min_fencing_token", `BIGINT NOT NULL DEFAULT 0`},
			{"mesh_manifests", "fencing_token", `BIGINT NOT NULL DEFAULT 0`},
			{"mesh_placements", "fencing_token", `BIGINT NOT NULL DEFAULT 0`},
			{"mesh_failover_receipts", "fencing_token", `BIGINT NOT NULL DEFAULT 0`},
			{"mesh_failover_receipts", "receipt_id", `TEXT NOT NULL DEFAULT ''`},
		} {
			has, err := s.d.HasColumn(ctx, tx, add.table, add.column)
			if err != nil {
				return fmt.Errorf("migrate check %s.%s: %w", add.table, add.column, err)
			}
			if has {
				continue
			}
			if _, err := tx.ExecContext(ctx, `ALTER TABLE `+add.table+` ADD COLUMN `+add.column+` `+add.def); err != nil {
				return fmt.Errorf("migrate alter %s.%s: %w", add.table, add.column, err)
			}
		}
		return nil
	})
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("network: mesh store migrate: %w", err)
	}
	return s, nil
}

func (s *meshStore) Close() error { return s.db.Close() }

// SetSigner binds the ML-DSA-65 signer used to sign newly emitted placement and
// failover receipts in this store.
func (s *meshStore) SetSigner(signer *MeshReceiptSigner) {
	if s == nil || signer == nil {
		return
	}
	s.signerMu.Lock()
	s.signer = signer
	s.signerMu.Unlock()
}

// Signer returns the store's active ML-DSA-65 receipt signer.
func (s *meshStore) Signer() *MeshReceiptSigner {
	if s == nil {
		return nil
	}
	s.signerMu.RLock()
	defer s.signerMu.RUnlock()
	return s.signer
}

// PublicKey returns the ML-DSA-65 public key verifying receipts signed by this store.
func (s *meshStore) PublicKey() *mldsa.PublicKey {
	if sg := s.Signer(); sg != nil {
		return sg.PublicKey()
	}
	return nil
}

type sqlQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (s *meshStore) UpsertNode(ctx context.Context, row meshNodeRow) (meshNodeRow, error) {
	return s.UpsertNodeGuarded(ctx, row, nil)
}

func (s *meshStore) UpsertNodeGuarded(ctx context.Context, row meshNodeRow, guard func(existing *meshNodeRow) error) (meshNodeRow, error) {
	if strings.TrimSpace(row.Org) == "" {
		return meshNodeRow{}, fmt.Errorf("%w: node org is required", ErrMeshOrgMismatch)
	}
	classesJSON, err := json.Marshal(row.ExecutionClasses)
	if err != nil {
		return meshNodeRow{}, fmt.Errorf("encode execution classes: %w", err)
	}
	if err := dialect.Text(
		row.NodeID, row.Org, row.OwnerSubject, row.FailureDomain, string(classesJSON),
		row.TrustTier, row.WorkloadTier, row.NodeRole, row.Network, row.Status,
		row.DisplayName, row.Platform, row.Version,
	); err != nil {
		return meshNodeRow{}, err
	}

	tx, err := s.d.BeginWrite(ctx, s.db)
	if err != nil {
		return meshNodeRow{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	existing, err := queryNode(ctx, tx, row.NodeID)
	switch {
	case err == nil:
		if strings.TrimSpace(existing.Org) != "" && existing.Org != row.Org {
			return meshNodeRow{}, fmt.Errorf("%w: node %s belongs to org %q, not %q", ErrMeshOrgMismatch, row.NodeID, existing.Org, row.Org)
		}
		if existing.MinFencingToken > 0 && row.FencingToken < existing.MinFencingToken {
			return meshNodeRow{}, fmt.Errorf("%w: node %s heartbeat token %d < eviction fence %d",
				ErrMeshStaleFencingToken, row.NodeID, row.FencingToken, existing.MinFencingToken)
		}
		if row.FencingToken > 0 && row.FencingToken < existing.FencingToken {
			return meshNodeRow{}, fmt.Errorf("%w: node %s heartbeat token %d < high-water %d",
				ErrMeshStaleFencingToken, row.NodeID, row.FencingToken, existing.FencingToken)
		}
		if guard != nil {
			if gerr := guard(&existing); gerr != nil {
				return meshNodeRow{}, gerr
			}
		}
		row.CreatedAt = existing.CreatedAt
		if existing.OwnerSubject != "" {
			row.OwnerSubject = existing.OwnerSubject
		}
		if existing.FencingToken > row.FencingToken {
			row.FencingToken = existing.FencingToken
		}
		if existing.MinFencingToken > row.MinFencingToken {
			row.MinFencingToken = existing.MinFencingToken
		}
	case errors.Is(err, errMeshNotFound):
		if guard != nil {
			if gerr := guard(nil); gerr != nil {
				return meshNodeRow{}, gerr
			}
		}
		if row.CreatedAt.IsZero() {
			row.CreatedAt = row.UpdatedAt
		}
	default:
		return meshNodeRow{}, fmt.Errorf("lookup node: %w", err)
	}

	_, err = tx.ExecContext(ctx, `
INSERT INTO mesh_nodes (
  node_id, org, owner_subject, failure_domain, execution_classes_json,
  storage_gb, available_hours_per_day, trust_tier, workload_tier, node_role, network, status,
  display_name, platform, version, fencing_token, min_fencing_token,
  last_heartbeat_at, created_at, updated_at
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20)
ON CONFLICT(node_id) DO UPDATE SET
  org = excluded.org,
  owner_subject = excluded.owner_subject,
  failure_domain = excluded.failure_domain,
  execution_classes_json = excluded.execution_classes_json,
  storage_gb = excluded.storage_gb,
  available_hours_per_day = excluded.available_hours_per_day,
  trust_tier = excluded.trust_tier,
  workload_tier = excluded.workload_tier,
  node_role = excluded.node_role,
  network = excluded.network,
  status = excluded.status,
  display_name = excluded.display_name,
  platform = excluded.platform,
  version = excluded.version,
  fencing_token = excluded.fencing_token,
  min_fencing_token = excluded.min_fencing_token,
  last_heartbeat_at = excluded.last_heartbeat_at,
  updated_at = excluded.updated_at`,
		row.NodeID, row.Org, row.OwnerSubject, row.FailureDomain, string(classesJSON),
		row.StorageGB, row.AvailableHoursPerDay, row.TrustTier, row.WorkloadTier, row.NodeRole, row.Network, row.Status,
		row.DisplayName, row.Platform, row.Version, int64(row.FencingToken), int64(row.MinFencingToken),
		row.LastHeartbeatAt.UTC().UnixMilli(), row.CreatedAt.UTC().UnixMilli(), row.UpdatedAt.UTC().UnixMilli())
	if err != nil {
		return meshNodeRow{}, fmt.Errorf("upsert node: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return meshNodeRow{}, fmt.Errorf("commit: %w", err)
	}
	return row, nil
}

func (s *meshStore) DeleteNode(ctx context.Context, nodeID string) error {
	return s.DeleteNodeGuarded(ctx, nodeID, nil)
}

func (s *meshStore) DeleteNodeGuarded(ctx context.Context, nodeID string, guard func(existing meshNodeRow) error) error {
	if err := dialect.Text(nodeID); err != nil {
		return err
	}
	tx, err := s.d.BeginWrite(ctx, s.db)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if guard != nil {
		existing, err := queryNode(ctx, tx, nodeID)
		if err != nil {
			return err
		}
		if gerr := guard(existing); gerr != nil {
			return gerr
		}
	}

	res, err := tx.ExecContext(ctx, `DELETE FROM mesh_nodes WHERE node_id=$1`, nodeID)
	if err != nil {
		return fmt.Errorf("delete node: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected: %w", err)
	}
	if n == 0 {
		return errMeshNotFound
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

func (s *meshStore) ListNodes(ctx context.Context) ([]meshNodeRow, error) {
	return queryNodes(ctx, s.db)
}

// AppFenceAndTarget reads the stored high-water fencing token, desired replica
// target, and current placement count for app while enforcing strict tenant org
// isolation.
func (s *meshStore) AppFenceAndTarget(ctx context.Context, app, org string) (fence uint64, desired int, existingCount int, exists bool, err error) {
	mRow, err := queryManifest(ctx, s.db, app)
	if errors.Is(err, errMeshNotFound) {
		return 0, 0, 0, false, nil
	}
	if err != nil {
		return 0, 0, 0, false, err
	}
	if strings.TrimSpace(org) != "" && mRow.Org != org {
		return 0, 0, 0, false, fmt.Errorf("%w: app %s belongs to org %q, not %q", ErrMeshOrgMismatch, app, mRow.Org, org)
	}
	placements, err := queryPlacements(ctx, s.db, app)
	if err != nil {
		return 0, 0, 0, false, err
	}
	return mRow.FencingToken, mRow.Manifest.Policy.Replication.Min, len(placements), true, nil
}

func queryNode(ctx context.Context, q sqlQuerier, nodeID string) (meshNodeRow, error) {
	var r meshNodeRow
	var classesJSON string
	var fence, minFence, lastHB, created, updated int64
	err := q.QueryRowContext(ctx, `
SELECT node_id, org, owner_subject, failure_domain, execution_classes_json,
       storage_gb, available_hours_per_day, trust_tier, workload_tier, node_role, network, status,
       display_name, platform, version, fencing_token, min_fencing_token,
       last_heartbeat_at, created_at, updated_at
FROM mesh_nodes WHERE node_id=$1`, nodeID).Scan(
		&r.NodeID, &r.Org, &r.OwnerSubject, &r.FailureDomain, &classesJSON,
		&r.StorageGB, &r.AvailableHoursPerDay, &r.TrustTier, &r.WorkloadTier, &r.NodeRole, &r.Network, &r.Status,
		&r.DisplayName, &r.Platform, &r.Version, &fence, &minFence, &lastHB, &created, &updated,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return meshNodeRow{}, errMeshNotFound
	}
	if err != nil {
		return meshNodeRow{}, fmt.Errorf("get node: %w", err)
	}
	if err := json.Unmarshal([]byte(classesJSON), &r.ExecutionClasses); err != nil {
		return meshNodeRow{}, fmt.Errorf("decode node execution classes: %w", err)
	}
	if fence > 0 {
		r.FencingToken = uint64(fence)
	}
	if minFence > 0 {
		r.MinFencingToken = uint64(minFence)
	}
	r.LastHeartbeatAt = time.UnixMilli(lastHB).UTC()
	r.CreatedAt = time.UnixMilli(created).UTC()
	r.UpdatedAt = time.UnixMilli(updated).UTC()
	return r, nil
}

func queryNodes(ctx context.Context, q sqlQuerier) ([]meshNodeRow, error) {
	rows, err := q.QueryContext(ctx, `
SELECT node_id, org, owner_subject, failure_domain, execution_classes_json,
       storage_gb, available_hours_per_day, trust_tier, workload_tier, node_role, network, status,
       display_name, platform, version, fencing_token, min_fencing_token,
       last_heartbeat_at, created_at, updated_at
FROM mesh_nodes ORDER BY node_id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]meshNodeRow, 0)
	for rows.Next() {
		var r meshNodeRow
		var classesJSON string
		var fence, minFence, lastHB, created, updated int64
		if err := rows.Scan(
			&r.NodeID, &r.Org, &r.OwnerSubject, &r.FailureDomain, &classesJSON,
			&r.StorageGB, &r.AvailableHoursPerDay, &r.TrustTier, &r.WorkloadTier, &r.NodeRole, &r.Network, &r.Status,
			&r.DisplayName, &r.Platform, &r.Version, &fence, &minFence, &lastHB, &created, &updated,
		); err != nil {
			return nil, fmt.Errorf("scan node: %w", err)
		}
		if err := json.Unmarshal([]byte(classesJSON), &r.ExecutionClasses); err != nil {
			return nil, fmt.Errorf("decode node execution classes: %w", err)
		}
		if fence > 0 {
			r.FencingToken = uint64(fence)
		}
		if minFence > 0 {
			r.MinFencingToken = uint64(minFence)
		}
		r.LastHeartbeatAt = time.UnixMilli(lastHB).UTC()
		r.CreatedAt = time.UnixMilli(created).UTC()
		r.UpdatedAt = time.UnixMilli(updated).UTC()
		out = append(out, r)
	}
	return out, rows.Err()
}

func queryManifest(ctx context.Context, q sqlQuerier, app string) (meshManifestRow, error) {
	var r meshManifestRow
	var manifestJSON string
	var fence, created, updated int64
	err := q.QueryRowContext(ctx, `
SELECT app, org, revision, fencing_token, version, artifact_digest, manifest_digest, manifest_json, created_at, updated_at
FROM mesh_manifests WHERE app=$1`, app).Scan(
		&r.App, &r.Org, &r.Revision, &fence, &r.Version, &r.ArtifactDigest,
		&r.ManifestDigest, &manifestJSON, &created, &updated,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return meshManifestRow{}, errMeshNotFound
	}
	if err != nil {
		return meshManifestRow{}, fmt.Errorf("get manifest: %w", err)
	}
	if err := json.Unmarshal([]byte(manifestJSON), &r.Manifest); err != nil {
		return meshManifestRow{}, fmt.Errorf("decode manifest: %w", err)
	}
	if fence > 0 {
		r.FencingToken = uint64(fence)
	}
	r.CreatedAt = time.UnixMilli(created).UTC()
	r.UpdatedAt = time.UnixMilli(updated).UTC()
	return r, nil
}

func queryManifests(ctx context.Context, q sqlQuerier) ([]meshManifestRow, error) {
	rows, err := q.QueryContext(ctx, `
SELECT app, org, revision, fencing_token, version, artifact_digest, manifest_digest, manifest_json, created_at, updated_at
FROM mesh_manifests ORDER BY app ASC`)
	if err != nil {
		return nil, fmt.Errorf("list manifests: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]meshManifestRow, 0)
	for rows.Next() {
		var r meshManifestRow
		var manifestJSON string
		var fence, created, updated int64
		if err := rows.Scan(
			&r.App, &r.Org, &r.Revision, &fence, &r.Version, &r.ArtifactDigest,
			&r.ManifestDigest, &manifestJSON, &created, &updated,
		); err != nil {
			return nil, fmt.Errorf("scan manifest: %w", err)
		}
		if err := json.Unmarshal([]byte(manifestJSON), &r.Manifest); err != nil {
			return nil, fmt.Errorf("decode manifest: %w", err)
		}
		if fence > 0 {
			r.FencingToken = uint64(fence)
		}
		r.CreatedAt = time.UnixMilli(created).UTC()
		r.UpdatedAt = time.UnixMilli(updated).UTC()
		out = append(out, r)
	}
	return out, rows.Err()
}

func queryPlacements(ctx context.Context, q sqlQuerier, app string) ([]meshPlacementRow, error) {
	rows, err := q.QueryContext(ctx, `
SELECT app, node_id, failure_domain, execution_class, trust_tier, status, fencing_token, placed_at, updated_at
FROM mesh_placements WHERE app=$1 ORDER BY node_id ASC`, app)
	if err != nil {
		return nil, fmt.Errorf("list placements: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]meshPlacementRow, 0)
	for rows.Next() {
		var r meshPlacementRow
		var fence, placed, updated int64
		if err := rows.Scan(
			&r.App, &r.NodeID, &r.FailureDomain, &r.ExecutionClass,
			&r.TrustTier, &r.Status, &fence, &placed, &updated,
		); err != nil {
			return nil, fmt.Errorf("scan placement: %w", err)
		}
		if fence > 0 {
			r.FencingToken = uint64(fence)
		}
		r.PlacedAt = time.UnixMilli(placed).UTC()
		r.UpdatedAt = time.UnixMilli(updated).UTC()
		out = append(out, r)
	}
	return out, rows.Err()
}

func queryReceipts(ctx context.Context, q sqlQuerier, app string) ([]MeshFailoverReceipt, error) {
	rows, err := q.QueryContext(ctx, `
SELECT id, app, evicted_node, evicted_domain, replacement_node, failure_domain, reason, status, fencing_token, receipt_id, reconciled_at
FROM mesh_failover_receipts WHERE app=$1 ORDER BY seq DESC`, app)
	if err != nil {
		return nil, fmt.Errorf("list failover receipts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]MeshFailoverReceipt, 0)
	for rows.Next() {
		var r MeshFailoverReceipt
		var fence, ts int64
		if err := rows.Scan(
			&r.ID, &r.App, &r.EvictedNode, &r.EvictedDomain,
			&r.ReplacementNode, &r.FailureDomain, &r.Reason, &r.Status, &fence, &r.ReceiptID, &ts,
		); err != nil {
			return nil, fmt.Errorf("scan failover receipt: %w", err)
		}
		if fence > 0 {
			r.FencingToken = uint64(fence)
		}
		r.ReconciledAt = time.UnixMilli(ts).UTC().Format(time.RFC3339Nano)
		out = append(out, r)
	}
	return out, rows.Err()
}

func replacePlacementsTx(ctx context.Context, tx *sql.Tx, app string, rows []meshPlacementRow) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM mesh_placements WHERE app=$1`, app); err != nil {
		return fmt.Errorf("clear placements: %w", err)
	}
	for _, r := range rows {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO mesh_placements (app, node_id, failure_domain, execution_class, trust_tier, status, fencing_token, placed_at, updated_at)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
			app, r.NodeID, r.FailureDomain, r.ExecutionClass, r.TrustTier, r.Status,
			int64(r.FencingToken), r.PlacedAt.UTC().UnixMilli(), r.UpdatedAt.UTC().UnixMilli(),
		); err != nil {
			return fmt.Errorf("insert placement: %w", err)
		}
	}
	return nil
}

func bumpNodeFenceTx(ctx context.Context, tx *sql.Tx, nodeID string, token uint64, fenceEviction bool) error {
	if strings.TrimSpace(nodeID) == "" || token == 0 {
		return nil
	}
	if fenceEviction {
		_, err := tx.ExecContext(ctx, `
UPDATE mesh_nodes
SET min_fencing_token = CASE WHEN min_fencing_token < $1 THEN $1 ELSE min_fencing_token END,
    fencing_token     = CASE WHEN fencing_token < $1 THEN $1 ELSE fencing_token END
WHERE node_id = $2`, int64(token), nodeID)
		return err
	}
	_, err := tx.ExecContext(ctx, `
UPDATE mesh_nodes
SET fencing_token = CASE WHEN fencing_token < $1 THEN $1 ELSE fencing_token END
WHERE node_id = $2`, int64(token), nodeID)
	return err
}

// PublishAndPlace atomically persists a validated manifest revision, assigns
// strictly monotonic fencing tokens, runs deterministic failure-domain-independent
// placement, and persists ML-DSA-65 signed hanzo.receipt/v1 placement receipts.
func (s *meshStore) PublishAndPlace(ctx context.Context, org string, manifest MeshApplicationManifest, digest string, now time.Time, ttl time.Duration) (meshManifestRow, []meshPlacementRow, []MeshFailoverReceipt, error) {
	return s.PublishAndPlaceFenced(ctx, org, manifest, digest, now, ttl, MeshPlaceOptions{})
}

// PublishAndPlaceFenced is the fenced variant of PublishAndPlace enforcing
// cross-tenant org isolation, optional presented/expected fencing preconditions,
// strictly monotonic fencing tokens, and ML-DSA-65 signed receipts.
func (s *meshStore) PublishAndPlaceFenced(ctx context.Context, org string, manifest MeshApplicationManifest, digest string, now time.Time, ttl time.Duration, opts MeshPlaceOptions) (meshManifestRow, []meshPlacementRow, []MeshFailoverReceipt, error) {
	if strings.TrimSpace(org) == "" {
		return meshManifestRow{}, nil, nil, fmt.Errorf("%w: org is required", ErrMeshOrgMismatch)
	}
	signer := s.Signer()
	if signer == nil {
		return meshManifestRow{}, nil, nil, fmt.Errorf("%w: mesh receipt signer not initialized", ErrMeshReceiptSignatureInvalid)
	}
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		return meshManifestRow{}, nil, nil, fmt.Errorf("encode manifest: %w", err)
	}
	if err := dialect.Text(manifest.App, org, manifest.Version, manifest.ArtifactDigest, digest, string(manifestJSON)); err != nil {
		return meshManifestRow{}, nil, nil, err
	}

	tx, err := s.d.BeginWrite(ctx, s.db)
	if err != nil {
		return meshManifestRow{}, nil, nil, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		rev      int64  = 1
		curFence uint64 = 0
	)
	createdAt := now.UTC()
	prev, err := queryManifest(ctx, tx, manifest.App)
	switch {
	case err == nil:
		if prev.Org != org {
			return meshManifestRow{}, nil, nil, fmt.Errorf("%w: app %s belongs to org %q, not %q", ErrMeshOrgMismatch, manifest.App, prev.Org, org)
		}
		rev = prev.Revision + 1
		curFence = prev.FencingToken
		createdAt = prev.CreatedAt
	case !errors.Is(err, errMeshNotFound):
		return meshManifestRow{}, nil, nil, err
	}

	if opts.PresentedFence > 0 && opts.PresentedFence < curFence {
		return meshManifestRow{}, nil, nil, fmt.Errorf("%w: presented=%d < current=%d for app %s", ErrMeshStaleFencingToken, opts.PresentedFence, curFence, manifest.App)
	}
	if opts.ExpectedFence != nil {
		if *opts.ExpectedFence < curFence {
			return meshManifestRow{}, nil, nil, fmt.Errorf("%w: expected=%d < current=%d for app %s", ErrMeshStaleFencingToken, *opts.ExpectedFence, curFence, manifest.App)
		}
		if *opts.ExpectedFence != curFence {
			return meshManifestRow{}, nil, nil, fmt.Errorf("%w: expected=%d != current=%d for app %s", ErrMeshPlacementConflict, *opts.ExpectedFence, curFence, manifest.App)
		}
	}

	var maxEnvFence int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(fencing_token), 0) FROM mesh_receipt_envelopes WHERE app=$1`, manifest.App).Scan(&maxEnvFence); err != nil {
		return meshManifestRow{}, nil, nil, fmt.Errorf("max envelope fence: %w", err)
	}
	if maxEnvFence > 0 && uint64(maxEnvFence) > curFence {
		curFence = uint64(maxEnvFence)
	}

	baseFence := curFence + 1
	if opts.FenceBase > 0 {
		if opts.FenceBase <= curFence {
			return meshManifestRow{}, nil, nil, fmt.Errorf("%w: allocated fence %d <= current %d for app %s", ErrMeshStaleFencingToken, opts.FenceBase, curFence, manifest.App)
		}
		baseFence = opts.FenceBase
	}

	nodes, err := queryNodes(ctx, tx)
	if err != nil {
		return meshManifestRow{}, nil, nil, err
	}
	existing, err := queryPlacements(ctx, tx, manifest.App)
	if err != nil {
		return meshManifestRow{}, nil, nil, err
	}

	plan := planPlacements(manifest.App, manifest, nodes, existing, now.UTC(), ttl)

	nextToken := baseFence
	for i := range plan.active {
		plan.active[i].FencingToken = nextToken
		nextToken++
	}
	evictTokens := make([]uint64, len(plan.evicted))
	for i := range plan.evicted {
		evictTokens[i] = nextToken
		nextToken++
	}
	appFence := baseFence
	if nextToken > baseFence {
		appFence = nextToken - 1
	}
	if opts.FenceTop > 0 && appFence > opts.FenceTop {
		return meshManifestRow{}, nil, nil, fmt.Errorf("%w: placement requires fence %d > allocated top %d for app %s",
			ErrMeshPlacementConflict, appFence, opts.FenceTop, manifest.App)
	}
	if opts.FenceTop > appFence {
		appFence = opts.FenceTop
	}

	mRow := meshManifestRow{
		App:            manifest.App,
		Org:            org,
		Revision:       rev,
		FencingToken:   appFence,
		Version:        manifest.Version,
		ArtifactDigest: manifest.ArtifactDigest,
		ManifestDigest: digest,
		Manifest:       manifest,
		CreatedAt:      createdAt,
		UpdatedAt:      now.UTC(),
	}
	_, err = tx.ExecContext(ctx, `
INSERT INTO mesh_manifests (app, org, revision, fencing_token, version, artifact_digest, manifest_digest, manifest_json, created_at, updated_at)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
ON CONFLICT(app) DO UPDATE SET
  org = excluded.org,
  revision = excluded.revision,
  fencing_token = excluded.fencing_token,
  version = excluded.version,
  artifact_digest = excluded.artifact_digest,
  manifest_digest = excluded.manifest_digest,
  manifest_json = excluded.manifest_json,
  updated_at = excluded.updated_at`,
		mRow.App, mRow.Org, mRow.Revision, int64(mRow.FencingToken), mRow.Version, mRow.ArtifactDigest,
		mRow.ManifestDigest, string(manifestJSON),
		mRow.CreatedAt.UnixMilli(), mRow.UpdatedAt.UnixMilli())
	if err != nil {
		return meshManifestRow{}, nil, nil, fmt.Errorf("upsert manifest: %w", err)
	}

	if err := replacePlacementsTx(ctx, tx, manifest.App, plan.active); err != nil {
		return meshManifestRow{}, nil, nil, err
	}

	var maxEnvSeq int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM mesh_receipt_envelopes WHERE app=$1`, manifest.App).Scan(&maxEnvSeq); err != nil {
		return meshManifestRow{}, nil, nil, fmt.Errorf("max envelope seq: %w", err)
	}
	for _, p := range plan.active {
		maxEnvSeq++
		if err := bumpNodeFenceTx(ctx, tx, p.NodeID, p.FencingToken, false); err != nil {
			return meshManifestRow{}, nil, nil, fmt.Errorf("bump placed node fence: %w", err)
		}
		env := buildMeshPlacementReceiptEnvelope(mRow, p, maxEnvSeq, now.UTC())
		if err := signer.Sign(&env); err != nil {
			return meshManifestRow{}, nil, nil, fmt.Errorf("sign placement receipt: %w", err)
		}
		if err := appendMeshReceiptEnvelopeTx(ctx, tx, manifest.App, maxEnvSeq, env); err != nil {
			return meshManifestRow{}, nil, nil, err
		}
	}
	for i, ev := range plan.evicted {
		maxEnvSeq++
		tok := evictTokens[i]
		if err := bumpNodeFenceTx(ctx, tx, ev.placement.NodeID, tok, true); err != nil {
			return meshManifestRow{}, nil, nil, fmt.Errorf("fence evicted node: %w", err)
		}
		env := buildMeshCancellationReceiptEnvelope(mRow, ev, tok, maxEnvSeq, now.UTC())
		if err := signer.Sign(&env); err != nil {
			return meshManifestRow{}, nil, nil, fmt.Errorf("sign cancellation receipt: %w", err)
		}
		if err := appendMeshReceiptEnvelopeTx(ctx, tx, manifest.App, maxEnvSeq, env); err != nil {
			return meshManifestRow{}, nil, nil, err
		}
	}

	receipts, err := queryReceipts(ctx, tx, manifest.App)
	if err != nil {
		return meshManifestRow{}, nil, nil, err
	}

	if err := tx.Commit(); err != nil {
		return meshManifestRow{}, nil, nil, fmt.Errorf("commit: %w", err)
	}
	return mRow, plan.active, receipts, nil
}

// Reconcile evaluates active placements against current node heartbeats and
// status, evicts unhealthy replicas, promotes replacement nodes in independent
// failure domains, advances monotonic fencing tokens, fences out evicted nodes,
// and durably appends ML-DSA-65 signed FailoverReceipts.
func (s *meshStore) Reconcile(ctx context.Context, app string, now time.Time, ttl time.Duration) (meshManifestRow, placementPlan, []MeshFailoverReceipt, error) {
	return s.ReconcileFenced(ctx, "", app, now, ttl, MeshReconcileOptions{})
}

// ReconcileFenced is the fenced variant of Reconcile enforcing tenant org
// isolation, optional presented/expected fencing preconditions, strictly
// monotonic fencing tokens, eviction fencing on failed primaries, and
// ML-DSA-65 signed failover receipt envelopes.
func (s *meshStore) ReconcileFenced(ctx context.Context, org, app string, now time.Time, ttl time.Duration, opts MeshReconcileOptions) (meshManifestRow, placementPlan, []MeshFailoverReceipt, error) {
	if err := dialect.Text(app); err != nil {
		return meshManifestRow{}, placementPlan{}, nil, err
	}
	signer := s.Signer()
	if signer == nil {
		return meshManifestRow{}, placementPlan{}, nil, fmt.Errorf("%w: mesh receipt signer not initialized", ErrMeshReceiptSignatureInvalid)
	}
	tx, err := s.d.BeginWrite(ctx, s.db)
	if err != nil {
		return meshManifestRow{}, placementPlan{}, nil, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	mRow, err := queryManifest(ctx, tx, app)
	if err != nil {
		return meshManifestRow{}, placementPlan{}, nil, err
	}
	if strings.TrimSpace(org) != "" && mRow.Org != org {
		return meshManifestRow{}, placementPlan{}, nil, fmt.Errorf("%w: app %s belongs to org %q, not %q", ErrMeshOrgMismatch, app, mRow.Org, org)
	}

	curFence := mRow.FencingToken
	var maxEnvFence int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(fencing_token), 0) FROM mesh_receipt_envelopes WHERE app=$1`, app).Scan(&maxEnvFence); err != nil {
		return meshManifestRow{}, placementPlan{}, nil, fmt.Errorf("max envelope fence: %w", err)
	}
	if maxEnvFence > 0 && uint64(maxEnvFence) > curFence {
		curFence = uint64(maxEnvFence)
	}

	if opts.PresentedFence > 0 && opts.PresentedFence < curFence {
		return meshManifestRow{}, placementPlan{}, nil, fmt.Errorf("%w: presented=%d < current=%d for app %s", ErrMeshStaleFencingToken, opts.PresentedFence, curFence, app)
	}
	if opts.ExpectedFence != nil {
		if *opts.ExpectedFence < curFence {
			return meshManifestRow{}, placementPlan{}, nil, fmt.Errorf("%w: expected=%d < current=%d for app %s", ErrMeshStaleFencingToken, *opts.ExpectedFence, curFence, app)
		}
		if *opts.ExpectedFence != curFence {
			return meshManifestRow{}, placementPlan{}, nil, fmt.Errorf("%w: expected=%d != current=%d for app %s", ErrMeshPlacementConflict, *opts.ExpectedFence, curFence, app)
		}
	}

	nodes, err := queryNodes(ctx, tx)
	if err != nil {
		return meshManifestRow{}, placementPlan{}, nil, err
	}
	existing, err := queryPlacements(ctx, tx, app)
	if err != nil {
		return meshManifestRow{}, placementPlan{}, nil, err
	}

	var maxSeq int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM mesh_failover_receipts WHERE app=$1`, app).Scan(&maxSeq); err != nil {
		return meshManifestRow{}, placementPlan{}, nil, fmt.Errorf("max receipt seq: %w", err)
	}

	nowUTC := now.UTC()
	plan := planPlacements(app, mRow.Manifest, nodes, existing, nowUTC, ttl)
	newReceipts := buildFailoverReceipts(app, plan, nowUTC, maxSeq)

	var maxEnvSeq int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM mesh_receipt_envelopes WHERE app=$1`, app).Scan(&maxEnvSeq); err != nil {
		return meshManifestRow{}, placementPlan{}, nil, fmt.Errorf("max envelope seq: %w", err)
	}

	appFence := curFence
	if len(newReceipts) > 0 {
		baseFence := curFence + 1
		if opts.FenceBase > 0 {
			if opts.FenceBase <= curFence {
				return meshManifestRow{}, placementPlan{}, nil, fmt.Errorf("%w: allocated fence %d <= current %d for app %s", ErrMeshStaleFencingToken, opts.FenceBase, curFence, app)
			}
			baseFence = opts.FenceBase
		}
		topNeeded := baseFence + uint64(len(newReceipts)) - 1
		if opts.FenceTop > 0 && topNeeded > opts.FenceTop {
			return meshManifestRow{}, placementPlan{}, nil, fmt.Errorf("%w: reconcile requires fence %d > allocated top %d for app %s",
				ErrMeshPlacementConflict, topNeeded, opts.FenceTop, app)
		}

		replacementFence := make(map[string]uint64, len(newReceipts))
		tsMilli := nowUTC.UnixMilli()
		for i := range newReceipts {
			token := baseFence + uint64(i)
			newReceipts[i].FencingToken = token
			newReceipts[i].ReconciledAt = time.UnixMilli(tsMilli).UTC().Format(time.RFC3339Nano)
			if newReceipts[i].ReplacementNode != "" {
				replacementFence[newReceipts[i].ReplacementNode] = token
			}

			envSeq := maxEnvSeq + int64(i+1)
			env := buildMeshFailoverReceiptEnvelope(mRow, newReceipts[i], token, envSeq, nowUTC)
			if err := signer.Sign(&env); err != nil {
				return meshManifestRow{}, placementPlan{}, nil, fmt.Errorf("sign failover receipt: %w", err)
			}
			newReceipts[i].ReceiptID = env.ReceiptID

			seq := maxSeq + int64(i+1)
			r := newReceipts[i]
			if _, err := tx.ExecContext(ctx, `
INSERT INTO mesh_failover_receipts (id, app, evicted_node, evicted_domain, replacement_node, failure_domain, reason, status, fencing_token, receipt_id, reconciled_at, seq)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
				r.ID, r.App, r.EvictedNode, r.EvictedDomain, r.ReplacementNode,
				r.FailureDomain, r.Reason, r.Status, int64(r.FencingToken), r.ReceiptID, tsMilli, seq,
			); err != nil {
				return meshManifestRow{}, placementPlan{}, nil, fmt.Errorf("insert failover receipt: %w", err)
			}
			if err := appendMeshReceiptEnvelopeTx(ctx, tx, app, envSeq, env); err != nil {
				return meshManifestRow{}, placementPlan{}, nil, err
			}
			if r.EvictedNode != "" {
				if err := bumpNodeFenceTx(ctx, tx, r.EvictedNode, token, true); err != nil {
					return meshManifestRow{}, placementPlan{}, nil, fmt.Errorf("fence evicted node: %w", err)
				}
			}
			if r.ReplacementNode != "" {
				if err := bumpNodeFenceTx(ctx, tx, r.ReplacementNode, token, false); err != nil {
					return meshManifestRow{}, placementPlan{}, nil, fmt.Errorf("bump replacement node fence: %w", err)
				}
			}
			if token > appFence {
				appFence = token
			}
		}

		for i := range plan.active {
			if tok, ok := replacementFence[plan.active[i].NodeID]; ok {
				plan.active[i].FencingToken = tok
			} else if plan.active[i].FencingToken == 0 {
				plan.active[i].FencingToken = appFence
			}
		}
	}
	if opts.FenceTop > 0 && appFence > opts.FenceTop {
		return meshManifestRow{}, placementPlan{}, nil, fmt.Errorf("%w: reconcile fence %d > allocated top %d for app %s",
			ErrMeshPlacementConflict, appFence, opts.FenceTop, app)
	}
	if opts.FenceTop > appFence {
		appFence = opts.FenceTop
	}

	if err := replacePlacementsTx(ctx, tx, app, plan.active); err != nil {
		return meshManifestRow{}, placementPlan{}, nil, err
	}

	if appFence > mRow.FencingToken {
		mRow.FencingToken = appFence
		mRow.UpdatedAt = nowUTC
		if _, err := tx.ExecContext(ctx, `UPDATE mesh_manifests SET fencing_token=$1, updated_at=$2 WHERE app=$3`,
			int64(mRow.FencingToken), mRow.UpdatedAt.UnixMilli(), app); err != nil {
			return meshManifestRow{}, placementPlan{}, nil, fmt.Errorf("update manifest fence: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return meshManifestRow{}, placementPlan{}, nil, fmt.Errorf("commit: %w", err)
	}
	return mRow, plan, newReceipts, nil
}

// GetApp returns one published app's manifest, stored placements, current node
// inventory (for live health computation), and durable failover history.
func (s *meshStore) GetApp(ctx context.Context, app string) (meshManifestRow, []meshPlacementRow, []meshNodeRow, []MeshFailoverReceipt, error) {
	mRow, err := queryManifest(ctx, s.db, app)
	if err != nil {
		return meshManifestRow{}, nil, nil, nil, err
	}
	placements, err := queryPlacements(ctx, s.db, app)
	if err != nil {
		return meshManifestRow{}, nil, nil, nil, err
	}
	nodes, err := queryNodes(ctx, s.db)
	if err != nil {
		return meshManifestRow{}, nil, nil, nil, err
	}
	receipts, err := queryReceipts(ctx, s.db, app)
	if err != nil {
		return meshManifestRow{}, nil, nil, nil, err
	}
	return mRow, placements, nodes, receipts, nil
}

// ListApps returns all published manifests alongside their placements and the
// current node pool for live status computation.
func (s *meshStore) ListApps(ctx context.Context) ([]meshManifestRow, map[string][]meshPlacementRow, []meshNodeRow, error) {
	manifests, err := queryManifests(ctx, s.db)
	if err != nil {
		return nil, nil, nil, err
	}
	nodes, err := queryNodes(ctx, s.db)
	if err != nil {
		return nil, nil, nil, err
	}
	byApp := make(map[string][]meshPlacementRow, len(manifests))
	for _, m := range manifests {
		ps, err := queryPlacements(ctx, s.db, m.App)
		if err != nil {
			return nil, nil, nil, err
		}
		byApp[m.App] = ps
	}
	return manifests, byApp, nodes, nil
}

func buildMeshPlacementReceiptEnvelope(mRow meshManifestRow, p meshPlacementRow, seq int64, now time.Time) MeshReceiptEnvelope {
	inBytes, _ := json.Marshal(map[string]any{
		"app":             mRow.App,
		"revision":        mRow.Revision,
		"manifest_digest": mRow.ManifestDigest,
		"fencing_token":   p.FencingToken,
		"seq":             seq,
	})
	outBytes, _ := json.Marshal(map[string]any{
		"node_id":         p.NodeID,
		"failure_domain":  p.FailureDomain,
		"execution_class": p.ExecutionClass,
		"trust_tier":      p.TrustTier,
		"status":          p.Status,
		"fencing_token":   p.FencingToken,
	})
	workBytes, _ := json.Marshal(mRow.Manifest)
	leaseKey, err := MeshAppLeaseKey(mRow.Org, mRow.App)
	if err != nil {
		leaseKey = fmt.Sprintf("/hanzo/network/mesh/%s/%s", mRow.Org, mRow.App)
	}
	return MeshReceiptEnvelope{
		ProtocolVersion:    MeshReceiptProtocolVersionV1,
		ServiceKind:        MeshReceiptKindPlacement,
		NetworkID:          meshReceiptNetworkID,
		OrgID:              mRow.Org,
		ProviderID:         meshReceiptProviderID,
		WorkerID:           p.NodeID,
		JobID:              fmt.Sprintf("%s:rev-%d:seq-%d", mRow.App, mRow.Revision, seq),
		AttemptID:          fmt.Sprintf("%d", seq),
		LeaseKey:           leaseKey,
		FencingToken:       p.FencingToken,
		InputCommitment:    MeshSHA3Commitment(inBytes),
		OutputCommitment:   MeshSHA3Commitment(outBytes),
		WorkloadCommitment: MeshSHA3Commitment(workBytes),
		Outcome:            MeshReceiptOutcomePlaced,
		Verification: MeshReceiptVerification{
			Method:         "mesh-fenced-mldsa65",
			QuasarEpoch:    p.FencingToken,
			EvidenceDigest: mRow.ManifestDigest,
			Placement: &MeshPlacementEvidence{
				App:            mRow.App,
				Revision:       mRow.Revision,
				ManifestDigest: mRow.ManifestDigest,
				NodeID:         p.NodeID,
				FailureDomain:  p.FailureDomain,
				ExecutionClass: p.ExecutionClass,
				TrustTier:      p.TrustTier,
				Seq:            seq,
			},
		},
		Finality: MeshReceiptFinalityRecorded,
		IssuedAt: now.UTC(),
	}
}

func buildMeshCancellationReceiptEnvelope(mRow meshManifestRow, ev evictedReplica, token uint64, seq int64, now time.Time) MeshReceiptEnvelope {
	inBytes, _ := json.Marshal(map[string]any{
		"app":           mRow.App,
		"revision":      mRow.Revision,
		"evicted_node":  ev.placement.NodeID,
		"reason":        ev.reason,
		"fencing_token": token,
		"seq":           seq,
	})
	outBytes, _ := json.Marshal(map[string]any{
		"evicted_node":   ev.placement.NodeID,
		"evicted_domain": ev.placement.FailureDomain,
		"status":         "canceled",
		"fencing_token":  token,
	})
	workBytes, _ := json.Marshal(mRow.Manifest)
	leaseKey, err := MeshAppLeaseKey(mRow.Org, mRow.App)
	if err != nil {
		leaseKey = fmt.Sprintf("/hanzo/network/mesh/%s/%s", mRow.Org, mRow.App)
	}
	return MeshReceiptEnvelope{
		ProtocolVersion:    MeshReceiptProtocolVersionV1,
		ServiceKind:        MeshReceiptKindCancellation,
		NetworkID:          meshReceiptNetworkID,
		OrgID:              mRow.Org,
		ProviderID:         meshReceiptProviderID,
		WorkerID:           ev.placement.NodeID,
		JobID:              fmt.Sprintf("%s:rev-%d:evict-%d", mRow.App, mRow.Revision, seq),
		AttemptID:          fmt.Sprintf("%d", seq),
		LeaseKey:           leaseKey,
		FencingToken:       token,
		InputCommitment:    MeshSHA3Commitment(inBytes),
		OutputCommitment:   MeshSHA3Commitment(outBytes),
		WorkloadCommitment: MeshSHA3Commitment(workBytes),
		Outcome:            MeshReceiptOutcomeCanceled,
		Verification: MeshReceiptVerification{
			Method:         "mesh-fenced-mldsa65",
			QuasarEpoch:    token,
			EvidenceDigest: mRow.ManifestDigest,
			Placement: &MeshPlacementEvidence{
				App:            mRow.App,
				Revision:       mRow.Revision,
				ManifestDigest: mRow.ManifestDigest,
				NodeID:         ev.placement.NodeID,
				EvictedNode:    ev.placement.NodeID,
				EvictedDomain:  ev.placement.FailureDomain,
				Reason:         ev.reason,
				Seq:            seq,
			},
		},
		Finality: MeshReceiptFinalityRecorded,
		IssuedAt: now.UTC(),
	}
}

func buildMeshFailoverReceiptEnvelope(mRow meshManifestRow, r MeshFailoverReceipt, token uint64, seq int64, now time.Time) MeshReceiptEnvelope {
	inBytes, _ := json.Marshal(map[string]any{
		"failover_id":    r.ID,
		"app":            r.App,
		"evicted_node":   r.EvictedNode,
		"evicted_domain": r.EvictedDomain,
		"reason":         r.Reason,
		"fencing_token":  token,
		"seq":            seq,
	})
	outBytes, _ := json.Marshal(map[string]any{
		"replacement_node": r.ReplacementNode,
		"failure_domain":   r.FailureDomain,
		"status":           r.Status,
		"fencing_token":    token,
	})
	workBytes, _ := json.Marshal(mRow.Manifest)
	outcome := MeshReceiptOutcomeReplaced
	switch r.Status {
	case FailoverStatusUnreplaced:
		outcome = MeshReceiptOutcomeUnreplaced
	case FailoverStatusPlaced:
		outcome = MeshReceiptOutcomePlaced
	}
	leaseKey, err := MeshAppLeaseKey(mRow.Org, mRow.App)
	if err != nil {
		leaseKey = fmt.Sprintf("/hanzo/network/mesh/%s/%s", mRow.Org, mRow.App)
	}
	return MeshReceiptEnvelope{
		ProtocolVersion:    MeshReceiptProtocolVersionV1,
		ServiceKind:        MeshReceiptKindFailover,
		NetworkID:          meshReceiptNetworkID,
		OrgID:              mRow.Org,
		ProviderID:         meshReceiptProviderID,
		WorkerID:           r.ReplacementNode,
		JobID:              r.ID,
		AttemptID:          fmt.Sprintf("%d", seq),
		LeaseKey:           leaseKey,
		FencingToken:       token,
		InputCommitment:    MeshSHA3Commitment(inBytes),
		OutputCommitment:   MeshSHA3Commitment(outBytes),
		WorkloadCommitment: MeshSHA3Commitment(workBytes),
		Outcome:            outcome,
		Verification: MeshReceiptVerification{
			Method:         "mesh-failover-fenced-mldsa65",
			QuasarEpoch:    token,
			EvidenceDigest: mRow.ManifestDigest,
			Placement: &MeshPlacementEvidence{
				App:             r.App,
				Revision:        mRow.Revision,
				ManifestDigest:  mRow.ManifestDigest,
				EvictedNode:     r.EvictedNode,
				EvictedDomain:   r.EvictedDomain,
				ReplacementNode: r.ReplacementNode,
				FailureDomain:   r.FailureDomain,
				Reason:          r.Reason,
				Seq:             seq,
			},
		},
		Finality: MeshReceiptFinalityRecorded,
		IssuedAt: now.UTC(),
	}
}

func appendMeshReceiptEnvelopeTx(ctx context.Context, tx *sql.Tx, app string, seq int64, env MeshReceiptEnvelope) error {
	raw, err := json.Marshal(env)
	if err != nil {
		return fmt.Errorf("encode receipt envelope: %w", err)
	}
	_, err = tx.ExecContext(ctx, `
INSERT INTO mesh_receipt_envelopes (receipt_id, app, seq, service_kind, fencing_token, envelope_json, created_at)
VALUES ($1,$2,$3,$4,$5,$6,$7)
ON CONFLICT(receipt_id) DO NOTHING`,
		env.ReceiptID, app, seq, string(env.ServiceKind), int64(env.FencingToken), string(raw), env.IssuedAt.UTC().UnixMilli())
	if err != nil {
		return fmt.Errorf("insert receipt envelope: %w", err)
	}
	return nil
}

// ListReceiptEnvelopes returns the ordered canonical ML-DSA-65 signed
// MeshReceiptEnvelope log for app (or all apps in the org when app is empty).
func (s *meshStore) ListReceiptEnvelopes(ctx context.Context, app string) ([]MeshReceiptEnvelope, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if app != "" {
		rows, err = s.db.QueryContext(ctx, `SELECT envelope_json FROM mesh_receipt_envelopes WHERE app=$1 ORDER BY seq ASC`, app)
	} else {
		rows, err = s.db.QueryContext(ctx, `SELECT envelope_json FROM mesh_receipt_envelopes ORDER BY app ASC, seq ASC`)
	}
	if err != nil {
		return nil, fmt.Errorf("list receipt envelopes: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]MeshReceiptEnvelope, 0)
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("scan receipt envelope: %w", err)
		}
		var env MeshReceiptEnvelope
		if err := json.Unmarshal([]byte(raw), &env); err != nil {
			return nil, fmt.Errorf("decode receipt envelope: %w", err)
		}
		out = append(out, env)
	}
	return out, rows.Err()
}

// ReplayFromReceipts deterministically rebuilds placement and failover state
// directly from the authoritative ML-DSA-65 signed mesh_receipt_envelopes log,
// verifying every envelope against the store's active ML-DSA-65 public key.
func (s *meshStore) ReplayFromReceipts(ctx context.Context, app string) (*MeshReplayState, error) {
	return s.ReplayVerifiedFromReceipts(ctx, app, s.PublicKey(), "")
}

// ReplayVerifiedFromReceipts verifies every persisted receipt envelope offline
// against expectedPub (fail-closed on nil/wrong key or tampered Finality) and
// expectedOrg before deterministically reconstructing placement state.
func (s *meshStore) ReplayVerifiedFromReceipts(ctx context.Context, app string, expectedPub *mldsa.PublicKey, expectedOrg string) (*MeshReplayState, error) {
	receipts, err := s.ListReceiptEnvelopes(ctx, app)
	if err != nil {
		return nil, err
	}
	return ReplayMeshReceipts(receipts, expectedPub, expectedOrg)
}
