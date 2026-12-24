// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.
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

package grants

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/namespace"

	_ "hanzo.ai/sqlite"
)

// Sentinel errors returned by Store operations so HTTP handlers map exact
// status codes without string-matching.
var (
	ErrNotFound        = errors.New("grant not found")
	ErrRevoked         = errors.New("grant revoked")
	ErrExpired         = errors.New("grant expired")
	ErrScopeDenied     = errors.New("grant scope denied")
	ErrBudgetExhausted = errors.New("grant budget exhausted")
)

// Status values computed for a Grant at read time.
const (
	StatusActive    = "active"
	StatusRevoked   = "revoked"
	StatusExpired   = "expired"
	StatusExhausted = "exhausted"
)

// Grant is a minted, org-scoped, budget-capped, expiring bearer grant.
// The raw token secret is never persisted; only TokenPrefix and SHA-256 hash
// are stored.
type Grant struct {
	ID              string   `json:"id"`
	Org             string   `json:"org"`
	CreatedBy       string   `json:"created_by"`
	Label           string   `json:"label,omitempty"`
	Subject         string   `json:"subject,omitempty"`
	TokenPrefix     string   `json:"token_prefix"`
	Scopes          []string `json:"scopes"`
	BudgetCap       int64    `json:"budget_cap"`
	BudgetUsed      int64    `json:"budget_used"`
	BudgetRemaining int64    `json:"budget_remaining"`
	BudgetUnit      string   `json:"budget_unit"`
	CreatedAt       string   `json:"created_at"`
	ExpiresAt       string   `json:"expires_at"`
	RevokedAt       string   `json:"revoked_at,omitempty"`
	RevokedBy       string   `json:"revoked_by,omitempty"`
	Status          string   `json:"status"`
}

// UsageRecord is one metered debit recorded against a Grant.
type UsageRecord struct {
	ID         int64  `json:"id"`
	GrantID    string `json:"grant_id"`
	Org        string `json:"org"`
	Method     string `json:"method"`
	Path       string `json:"path"`
	Cost       int64  `json:"cost"`
	RecordedAt string `json:"recorded_at"`
}

// MintParams holds validated inputs for creating a new Grant.
type MintParams struct {
	Org        string
	CreatedBy  string
	Label      string
	Subject    string
	Scopes     []string
	BudgetCap  int64
	BudgetUnit string
	Now        time.Time
	ExpiresAt  time.Time
}

// Store is the durable org-isolated metastore for scoped grants and their
// metered usage ledger.
type Store struct {
	db *sql.DB
}

func openStore(dir string) (*Store, error) {
	s, err := locus.Use(context.Background(), nil, namespace.System(), "grants", dir, func(db *sql.DB) (*Store, error) {
		st := &Store{db: db}
		if err := st.migrate(); err != nil {
			return nil, err
		}
		return st, nil
	})
	if err != nil {
		return nil, fmt.Errorf("open grants store: %w", err)
	}
	return s, nil
}

func (s *Store) migrate() error {
	const ddl = `
CREATE TABLE IF NOT EXISTS scoped_grants (
  id            TEXT PRIMARY KEY,
  org           TEXT NOT NULL,
  created_by    TEXT NOT NULL DEFAULT '',
  label         TEXT NOT NULL DEFAULT '',
  subject       TEXT NOT NULL DEFAULT '',
  token_hash    TEXT NOT NULL UNIQUE,
  token_prefix  TEXT NOT NULL,
  scopes_json   TEXT NOT NULL,
  budget_cap    BIGINT NOT NULL,
  budget_used   BIGINT NOT NULL DEFAULT 0,
  budget_unit   TEXT NOT NULL DEFAULT 'units',
  created_at    BIGINT NOT NULL,
  expires_at    BIGINT NOT NULL,
  revoked_at    BIGINT NOT NULL DEFAULT 0,
  revoked_by    TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS ix_scoped_grants_org ON scoped_grants(org, created_at DESC);
CREATE INDEX IF NOT EXISTS ix_scoped_grants_hash ON scoped_grants(token_hash);

CREATE TABLE IF NOT EXISTS scoped_grant_usage (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  grant_id    TEXT NOT NULL,
  org         TEXT NOT NULL,
  method      TEXT NOT NULL,
  path        TEXT NOT NULL,
  cost        BIGINT NOT NULL,
  recorded_at BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS ix_scoped_grant_usage_grant ON scoped_grant_usage(grant_id, id DESC);`

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := dialect.Of(s.db).Migrate(ctx, s.db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, ddl)
		return err
	}); err != nil {
		return fmt.Errorf("migrate grants: %w", err)
	}
	return nil
}

// Close closes the underlying database.
func (s *Store) Close() error { return s.db.Close() }

func generateID() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "grt_" + hex.EncodeToString(b[:]), nil
}

func generateToken() (raw, hash, prefix string, err error) {
	var b [32]byte
	if _, err = rand.Read(b[:]); err != nil {
		return "", "", "", err
	}
	raw = "hsg_" + base64.RawURLEncoding.EncodeToString(b[:])
	sum := sha256.Sum256([]byte(raw))
	hash = hex.EncodeToString(sum[:])
	prefix = raw[:12]
	return raw, hash, prefix, nil
}

func hashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func deriveStatus(budgetCap, budgetUsed, expiresAtUnix, revokedAtUnix int64, now time.Time) string {
	if revokedAtUnix > 0 {
		return StatusRevoked
	}
	if !now.Before(time.Unix(expiresAtUnix, 0).UTC()) {
		return StatusExpired
	}
	if budgetUsed >= budgetCap {
		return StatusExhausted
	}
	return StatusActive
}

func buildGrant(
	id, org, createdBy, label, subject, tokenPrefix, scopesJSON string,
	budgetCap, budgetUsed int64, budgetUnit string,
	createdAtUnix, expiresAtUnix, revokedAtUnix int64, revokedBy string,
	now time.Time,
) (Grant, error) {
	var scopes []string
	if err := json.Unmarshal([]byte(scopesJSON), &scopes); err != nil {
		return Grant{}, fmt.Errorf("decode scopes: %w", err)
	}
	rem := budgetCap - budgetUsed
	if rem < 0 {
		rem = 0
	}
	g := Grant{
		ID:              id,
		Org:             org,
		CreatedBy:       createdBy,
		Label:           label,
		Subject:         subject,
		TokenPrefix:     tokenPrefix,
		Scopes:          scopes,
		BudgetCap:       budgetCap,
		BudgetUsed:      budgetUsed,
		BudgetRemaining: rem,
		BudgetUnit:      budgetUnit,
		CreatedAt:       time.Unix(createdAtUnix, 0).UTC().Format(time.RFC3339),
		ExpiresAt:       time.Unix(expiresAtUnix, 0).UTC().Format(time.RFC3339),
		RevokedBy:       revokedBy,
		Status:          deriveStatus(budgetCap, budgetUsed, expiresAtUnix, revokedAtUnix, now),
	}
	if revokedAtUnix > 0 {
		g.RevokedAt = time.Unix(revokedAtUnix, 0).UTC().Format(time.RFC3339)
	}
	return g, nil
}

// Mint creates and persists a new scoped grant, returning the Grant record and
// its one-time raw bearer token.
func (s *Store) Mint(ctx context.Context, p MintParams) (Grant, string, error) {
	if err := dialect.Text(p.Org, p.CreatedBy, p.Label, p.Subject, p.BudgetUnit); err != nil {
		return Grant{}, "", fmt.Errorf("mint grant: %w", err)
	}
	id, err := generateID()
	if err != nil {
		return Grant{}, "", fmt.Errorf("generate grant id: %w", err)
	}
	rawToken, tokHash, tokPrefix, err := generateToken()
	if err != nil {
		return Grant{}, "", fmt.Errorf("generate grant token: %w", err)
	}
	scopesBytes, err := json.Marshal(p.Scopes)
	if err != nil {
		return Grant{}, "", fmt.Errorf("encode scopes: %w", err)
	}
	createdUnix := p.Now.UTC().Unix()
	expiresUnix := p.ExpiresAt.UTC().Unix()

	_, err = s.db.ExecContext(ctx, `
INSERT INTO scoped_grants
  (id, org, created_by, label, subject, token_hash, token_prefix, scopes_json, budget_cap, budget_used, budget_unit, created_at, expires_at)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,0,$10,$11,$12)`,
		id, p.Org, p.CreatedBy, p.Label, p.Subject, tokHash, tokPrefix, string(scopesBytes),
		p.BudgetCap, p.BudgetUnit, createdUnix, expiresUnix,
	)
	if err != nil {
		return Grant{}, "", fmt.Errorf("insert grant: %w", err)
	}
	g, err := buildGrant(id, p.Org, p.CreatedBy, p.Label, p.Subject, tokPrefix, string(scopesBytes),
		p.BudgetCap, 0, p.BudgetUnit, createdUnix, expiresUnix, 0, "", p.Now)
	if err != nil {
		return Grant{}, "", err
	}
	return g, rawToken, nil
}

// Get returns one grant belonging to org.
func (s *Store) Get(ctx context.Context, org, id string, now time.Time) (Grant, error) {
	var (
		gid, gorg, createdBy, label, subject, tokPrefix, scopesJSON, budgetUnit, revokedBy string
		budgetCap, budgetUsed, createdAt, expiresAt, revokedAt                             int64
	)
	err := s.db.QueryRowContext(ctx, `
SELECT id, org, created_by, label, subject, token_prefix, scopes_json,
       budget_cap, budget_used, budget_unit, created_at, expires_at, revoked_at, revoked_by
FROM scoped_grants
WHERE org=$1 AND id=$2`, org, id).Scan(
		&gid, &gorg, &createdBy, &label, &subject, &tokPrefix, &scopesJSON,
		&budgetCap, &budgetUsed, &budgetUnit, &createdAt, &expiresAt, &revokedAt, &revokedBy,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Grant{}, ErrNotFound
	}
	if err != nil {
		return Grant{}, fmt.Errorf("get grant: %w", err)
	}
	return buildGrant(gid, gorg, createdBy, label, subject, tokPrefix, scopesJSON,
		budgetCap, budgetUsed, budgetUnit, createdAt, expiresAt, revokedAt, revokedBy, now)
}

// List returns grants belonging to org, newest-first, optionally filtered by
// derived status and/or required scope.
func (s *Store) List(ctx context.Context, org, statusFilter, scopeFilter string, now time.Time) ([]Grant, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, org, created_by, label, subject, token_prefix, scopes_json,
       budget_cap, budget_used, budget_unit, created_at, expires_at, revoked_at, revoked_by
FROM scoped_grants
WHERE org=$1
ORDER BY created_at DESC, id DESC`, org)
	if err != nil {
		return nil, fmt.Errorf("list grants: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := []Grant{}
	for rows.Next() {
		var (
			gid, gorg, createdBy, label, subject, tokPrefix, scopesJSON, budgetUnit, revokedBy string
			budgetCap, budgetUsed, createdAt, expiresAt, revokedAt                             int64
		)
		if err := rows.Scan(
			&gid, &gorg, &createdBy, &label, &subject, &tokPrefix, &scopesJSON,
			&budgetCap, &budgetUsed, &budgetUnit, &createdAt, &expiresAt, &revokedAt, &revokedBy,
		); err != nil {
			return nil, fmt.Errorf("scan grant: %w", err)
		}
		g, err := buildGrant(gid, gorg, createdBy, label, subject, tokPrefix, scopesJSON,
			budgetCap, budgetUsed, budgetUnit, createdAt, expiresAt, revokedAt, revokedBy, now)
		if err != nil {
			return nil, err
		}
		if statusFilter != "" && g.Status != statusFilter {
			continue
		}
		if scopeFilter != "" && !slices.Contains(g.Scopes, scopeFilter) {
			continue
		}
		out = append(out, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate grants: %w", err)
	}
	return out, nil
}

// Revoke marks an org's grant revoked (idempotent if already revoked).
func (s *Store) Revoke(ctx context.Context, org, id, by string, now time.Time) (Grant, error) {
	if err := dialect.Text(org, id, by); err != nil {
		return Grant{}, fmt.Errorf("revoke grant: %w", err)
	}
	res, err := s.db.ExecContext(ctx, `
UPDATE scoped_grants
SET revoked_at = CASE WHEN revoked_at = 0 THEN $1 ELSE revoked_at END,
    revoked_by = CASE WHEN revoked_at = 0 THEN $2 ELSE revoked_by END
WHERE org=$3 AND id=$4`, now.UTC().Unix(), by, org, id)
	if err != nil {
		return Grant{}, fmt.Errorf("revoke grant: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return Grant{}, fmt.Errorf("revoke rows affected: %w", err)
	}
	if n == 0 {
		return Grant{}, ErrNotFound
	}
	return s.Get(ctx, org, id, now)
}

// AuthorizeAndMeter validates a raw bearer token (or, when rawToken is empty,
// a grant by org+id), checks revocation, expiry, scope enforcement for
// (method, reqPath), and atomically debits cost against budget_cap.
//
// If any check fails, zero budget is debited and the corresponding sentinel
// error (ErrNotFound, ErrRevoked, ErrExpired, ErrScopeDenied,
// ErrBudgetExhausted) is returned.
func (s *Store) AuthorizeAndMeter(
	ctx context.Context,
	rawToken, org, id, method, reqPath string,
	cost int64,
	now time.Time,
) (Grant, error) {
	if cost < 0 {
		return Grant{}, fmt.Errorf("cost must be non-negative")
	}
	tx, err := dialect.Of(s.db).BeginWrite(ctx, s.db)
	if err != nil {
		return Grant{}, fmt.Errorf("begin meter tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		gid, gorg, createdBy, label, subject, tokPrefix, scopesJSON, budgetUnit, revokedBy string
		budgetCap, budgetUsed, createdAt, expiresAt, revokedAt                             int64
	)
	var row *sql.Row
	if rawToken != "" {
		row = tx.QueryRowContext(ctx, `
SELECT id, org, created_by, label, subject, token_prefix, scopes_json,
       budget_cap, budget_used, budget_unit, created_at, expires_at, revoked_at, revoked_by
FROM scoped_grants
WHERE token_hash=$1`, hashToken(rawToken))
	} else {
		row = tx.QueryRowContext(ctx, `
SELECT id, org, created_by, label, subject, token_prefix, scopes_json,
       budget_cap, budget_used, budget_unit, created_at, expires_at, revoked_at, revoked_by
FROM scoped_grants
WHERE org=$1 AND id=$2`, org, id)
	}
	if err := row.Scan(
		&gid, &gorg, &createdBy, &label, &subject, &tokPrefix, &scopesJSON,
		&budgetCap, &budgetUsed, &budgetUnit, &createdAt, &expiresAt, &revokedAt, &revokedBy,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Grant{}, ErrNotFound
		}
		return Grant{}, fmt.Errorf("lookup grant: %w", err)
	}

	g, err := buildGrant(gid, gorg, createdBy, label, subject, tokPrefix, scopesJSON,
		budgetCap, budgetUsed, budgetUnit, createdAt, expiresAt, revokedAt, revokedBy, now)
	if err != nil {
		return Grant{}, err
	}
	if revokedAt > 0 {
		return g, ErrRevoked
	}
	if !now.Before(time.Unix(expiresAt, 0).UTC()) {
		return g, ErrExpired
	}
	if !ScopeAllows(g.Scopes, method, reqPath) {
		return g, ErrScopeDenied
	}
	if budgetUsed+cost > budgetCap {
		return g, ErrBudgetExhausted
	}

	newUsed := budgetUsed + cost
	nowUnix := now.UTC().Unix()
	if cost > 0 {
		res, err := tx.ExecContext(ctx, `
UPDATE scoped_grants
SET budget_used = budget_used + $1
WHERE id=$2 AND revoked_at=0 AND expires_at > $3 AND budget_used + $1 <= budget_cap`,
			cost, gid, nowUnix)
		if err != nil {
			return Grant{}, fmt.Errorf("debit grant budget: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return Grant{}, fmt.Errorf("debit rows affected: %w", err)
		}
		if n == 0 {
			return g, ErrBudgetExhausted
		}
		cleanPath := CleanRequestPath(reqPath)
		if err := dialect.Text(gid, gorg, method, cleanPath); err != nil {
			return Grant{}, fmt.Errorf("record usage text: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO scoped_grant_usage (grant_id, org, method, path, cost, recorded_at)
VALUES ($1,$2,$3,$4,$5,$6)`,
			gid, gorg, method, cleanPath, cost, nowUnix); err != nil {
			return Grant{}, fmt.Errorf("insert grant usage: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return Grant{}, fmt.Errorf("commit meter tx: %w", err)
	}
	return buildGrant(gid, gorg, createdBy, label, subject, tokPrefix, scopesJSON,
		budgetCap, newUsed, budgetUnit, createdAt, expiresAt, revokedAt, revokedBy, now)
}

// ListUsage returns metered usage records for an org's grant, newest-first.
func (s *Store) ListUsage(ctx context.Context, org, grantID string, limit int) ([]UsageRecord, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var exists int
	if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM scoped_grants WHERE org=$1 AND id=$2`, org, grantID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("check grant for usage: %w", err)
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, grant_id, org, method, path, cost, recorded_at
FROM scoped_grant_usage
WHERE org=$1 AND grant_id=$2
ORDER BY id DESC
LIMIT $3`, org, grantID, limit)
	if err != nil {
		return nil, fmt.Errorf("list usage: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := []UsageRecord{}
	for rows.Next() {
		var r UsageRecord
		var recUnix int64
		if err := rows.Scan(&r.ID, &r.GrantID, &r.Org, &r.Method, &r.Path, &r.Cost, &recUnix); err != nil {
			return nil, fmt.Errorf("scan usage: %w", err)
		}
		r.RecordedAt = time.Unix(recUnix, 0).UTC().Format(time.RFC3339)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate usage: %w", err)
	}
	return out, nil
}
