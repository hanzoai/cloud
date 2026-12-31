// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hanzoai/pgx/v5"
	"github.com/hanzoai/pgx/v5/stdlib"

	"hanzo.ai/cloud/internal/driver/sqlzap"
	"hanzo.ai/cloud/sdk/locus"
)

// SchemaAuditRow describes one s_<base32> PostgreSQL schema discovered in
// pg_catalog.pg_namespace joined with public.cloud_schemas and
// pg_catalog.pg_stat_user_tables.
type SchemaAuditRow struct {
	Schema            string `json:"schema"`
	Subsystem         string `json:"subsystem"`
	Namespace         string `json:"namespace,omitempty"`
	State             string `json:"state,omitempty"`
	TableCount        int64  `json:"table_count"`
	EstimatedLiveRows int64  `json:"estimated_live_rows"`
	Empty             bool   `json:"empty"`
}

// SubsystemSchemaSummary aggregates s_<hash> schema counts per subsystem.
type SubsystemSchemaSummary struct {
	Subsystem         string `json:"subsystem"`
	TotalSchemas      int    `json:"total_schemas"`
	EmptySchemas      int    `json:"empty_schemas"`
	NonEmptySchemas   int    `json:"non_empty_schemas"`
	TotalTables       int64  `json:"total_tables"`
	EstimatedLiveRows int64  `json:"estimated_live_rows"`
}

// SchemaAuditReport is the read-only catalog audit report for s_<hash> schemas.
type SchemaAuditReport struct {
	Database        string                   `json:"database"`
	AppRole         string                   `json:"app_role"`
	TotalSchemas    int                      `json:"total_schemas"`
	EmptySchemas    int                      `json:"empty_schemas"`
	NonEmptySchemas int                      `json:"non_empty_schemas"`
	TotalTables     int64                    `json:"total_tables"`
	BySubsystem     []SubsystemSchemaSummary `json:"by_subsystem"`
	EmptyList       []SchemaAuditRow         `json:"empty_schemas_list,omitempty"`
	NonEmptyList    []SchemaAuditRow         `json:"non_empty_schemas_list,omitempty"`
	PruneBatches    [][]string               `json:"prune_batches,omitempty"`
	HardeningSQL    []string                 `json:"hardening_sql"`
}

// PruneOptions controls explicit --prune-empty execution.
type PruneOptions struct {
	BatchSize   int
	LockTimeout time.Duration
}

// PruneReport summarizes what an explicit --prune-empty execution did.
type PruneReport struct {
	Dropped         []string `json:"dropped"`
	SkippedNonEmpty []string `json:"skipped_non_empty,omitempty"`
	Errors          []string `json:"errors,omitempty"`
}

// OpenAuditDB opens a single-connection handle for explicit CLI audit/prune
// commands without touching process-global serving pools or mutating schema state.
func OpenAuditDB(ctx context.Context, dsn string) (*sql.DB, error) {
	trimmed := strings.TrimSpace(dsn)
	if trimmed == "" {
		return nil, fmt.Errorf("postgres audit: empty DSN")
	}
	var db *sql.DB
	var err error
	if sqlzap.IsZAPDSN(trimmed) {
		db, err = sqlzap.Open(trimmed)
		if err != nil {
			return nil, fmt.Errorf("postgres audit: open sql+pq DSN: %w", err)
		}
	} else {
		norm, _ := prepareZTDSN(trimmed)
		cfg, perr := pgx.ParseConfig(norm)
		if perr != nil {
			return nil, fmt.Errorf("postgres audit: parse DSN: %w", perr)
		}
		if err := requireTLS(cfg); err != nil {
			return nil, err
		}
		configureZTDial(cfg)
		db = stdlib.OpenDB(*cfg)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(0)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("postgres audit: ping: %w", err)
	}
	return db, nil
}

// AuditSchemas inspects pg_namespace, pg_class, pg_stat_user_tables, and
// public.cloud_schemas in strictly read-only mode to enumerate every s_<hash>
// schema, classify verified 0-row candidates vs non-empty schemas grouped by
// subsystem, and generate both the batched DROP SCHEMA plan and the database-
// kernel REVOKE CREATE hardening SQL.
func AuditSchemas(ctx context.Context, db *sql.DB, appRole string, batchSize int, lockTimeout time.Duration) (*SchemaAuditReport, error) {
	if batchSize <= 0 {
		batchSize = 50
	}
	if lockTimeout <= 0 {
		lockTimeout = 2 * time.Second
	}
	var dbName, currentUser string
	if err := db.QueryRowContext(ctx, `SELECT current_database(), current_user`).Scan(&dbName, &currentUser); err != nil {
		return nil, fmt.Errorf("postgres audit: inspect session: %w", err)
	}
	if strings.TrimSpace(appRole) == "" {
		appRole = currentUser
	}

	var hasRegistry bool
	if err := db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM pg_catalog.pg_class c
			JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'public' AND c.relname = 'cloud_schemas' AND c.relkind IN ('r', 'p')
		)`).Scan(&hasRegistry); err != nil {
		return nil, fmt.Errorf("postgres audit: check registry: %w", err)
	}

	var q string
	if hasRegistry {
		q = `
		SELECT
			n.nspname,
			COALESCE(cs.subsystem, 'unregistered') AS subsystem,
			COALESCE(cs.namespace, '') AS namespace,
			COALESCE(cs.state, '') AS state,
			COALESCE((
				SELECT COUNT(*)::bigint
				FROM pg_catalog.pg_class c
				WHERE c.relnamespace = n.oid AND c.relkind IN ('r', 'p')
			), 0) AS table_count,
			COALESCE((
				SELECT SUM(st.n_live_tup)::bigint
				FROM pg_catalog.pg_stat_user_tables st
				WHERE st.schemaname = n.nspname
			), 0) AS est_live_rows
		FROM pg_catalog.pg_namespace n
		LEFT JOIN ` + registry + ` cs ON cs.schema = n.nspname
		WHERE n.nspname ~ '^s_[a-z2-7]{52}$'
		ORDER BY subsystem, n.nspname`
	} else {
		q = `
		SELECT
			n.nspname,
			'unregistered' AS subsystem,
			'' AS namespace,
			'' AS state,
			COALESCE((
				SELECT COUNT(*)::bigint
				FROM pg_catalog.pg_class c
				WHERE c.relnamespace = n.oid AND c.relkind IN ('r', 'p')
			), 0) AS table_count,
			COALESCE((
				SELECT SUM(st.n_live_tup)::bigint
				FROM pg_catalog.pg_stat_user_tables st
				WHERE st.schemaname = n.nspname
			), 0) AS est_live_rows
		FROM pg_catalog.pg_namespace n
		WHERE n.nspname ~ '^s_[a-z2-7]{52}$'
		ORDER BY n.nspname`
	}

	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("postgres audit: query schemas: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var all []SchemaAuditRow
	for rows.Next() {
		var r SchemaAuditRow
		if err := rows.Scan(&r.Schema, &r.Subsystem, &r.Namespace, &r.State, &r.TableCount, &r.EstimatedLiveRows); err != nil {
			return nil, fmt.Errorf("postgres audit: scan row: %w", err)
		}
		if !locus.IsDynamicTenantSchema(r.Schema) {
			continue
		}
		r.Empty = r.EstimatedLiveRows == 0
		all = append(all, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres audit: iterate rows: %w", err)
	}

	return BuildSchemaAuditReport(dbName, appRole, all, batchSize, lockTimeout), nil
}

// BuildSchemaAuditReport builds a deterministic audit report, batched drop plan,
// and database-kernel hardening SQL from scanned catalog rows.
func BuildSchemaAuditReport(dbName, appRole string, rows []SchemaAuditRow, batchSize int, lockTimeout time.Duration) *SchemaAuditReport {
	if batchSize <= 0 {
		batchSize = 50
	}
	if lockTimeout <= 0 {
		lockTimeout = 2 * time.Second
	}
	rep := &SchemaAuditReport{
		Database:     dbName,
		AppRole:      appRole,
		HardeningSQL: HardeningSQL(dbName, appRole),
	}

	bySub := map[string]*SubsystemSchemaSummary{}
	var emptySchemas []string

	for _, r := range rows {
		if !locus.IsDynamicTenantSchema(r.Schema) {
			continue
		}
		sub := r.Subsystem
		if sub == "" {
			sub = "unregistered"
		}
		s := bySub[sub]
		if s == nil {
			s = &SubsystemSchemaSummary{Subsystem: sub}
			bySub[sub] = s
		}
		s.TotalSchemas++
		s.TotalTables += r.TableCount
		s.EstimatedLiveRows += r.EstimatedLiveRows
		rep.TotalSchemas++
		rep.TotalTables += r.TableCount

		if r.Empty {
			s.EmptySchemas++
			rep.EmptySchemas++
			rep.EmptyList = append(rep.EmptyList, r)
			emptySchemas = append(emptySchemas, r.Schema)
		} else {
			s.NonEmptySchemas++
			rep.NonEmptySchemas++
			rep.NonEmptyList = append(rep.NonEmptyList, r)
		}
	}

	for _, s := range bySub {
		rep.BySubsystem = append(rep.BySubsystem, *s)
	}
	slices.SortFunc(rep.BySubsystem, func(a, b SubsystemSchemaSummary) int {
		if a.TotalSchemas != b.TotalSchemas {
			if a.TotalSchemas > b.TotalSchemas {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Subsystem, b.Subsystem)
	})

	rep.PruneBatches = BuildPrunePlanSQL(emptySchemas, batchSize, lockTimeout)
	return rep
}

// BuildPrunePlanSQL renders batched, lock-safe DROP SCHEMA ... CASCADE
// statements (plus public.cloud_schemas cleanup) for verified 0-row s_<hash>
// schemas.
func BuildPrunePlanSQL(schemas []string, batchSize int, lockTimeout time.Duration) [][]string {
	if batchSize <= 0 {
		batchSize = 50
	}
	if lockTimeout <= 0 {
		lockTimeout = 2 * time.Second
	}
	lockMS := max(int64(1), lockTimeout.Milliseconds())
	var filtered []string
	for _, s := range schemas {
		if locus.IsDynamicTenantSchema(s) {
			filtered = append(filtered, s)
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	var batches [][]string
	for i := 0; i < len(filtered); i += batchSize {
		end := min(i+batchSize, len(filtered))
		chunk := filtered[i:end]
		stmts := make([]string, 0, len(chunk)+4)
		stmts = append(stmts,
			"BEGIN;",
			fmt.Sprintf("SET LOCAL lock_timeout = '%dms';", lockMS),
			"SET LOCAL statement_timeout = '30s';",
		)
		quotedLiterals := make([]string, 0, len(chunk))
		for _, s := range chunk {
			stmts = append(stmts, "DROP SCHEMA IF EXISTS "+quoteIdent(s)+" CASCADE;")
			quotedLiterals = append(quotedLiterals, "'"+s+"'")
		}
		inList := strings.Join(quotedLiterals, ", ")
		stmts = append(stmts,
			"DELETE FROM "+registry+" WHERE schema IN ("+inList+");",
			"DELETE FROM "+leases+" WHERE schema IN ("+inList+");",
			"COMMIT;",
		)
		batches = append(batches, stmts)
	}
	return batches
}

// HardeningSQL returns the exact PostgreSQL kernel hardening statements that
// make dynamic CREATE SCHEMA structurally impossible for appRole once legacy
// s_<hash> consolidation finishes.
func HardeningSQL(dbName, appRole string) []string {
	if strings.TrimSpace(dbName) == "" {
		dbName = "cloud"
	}
	if strings.TrimSpace(appRole) == "" {
		appRole = "cloud"
	}
	roleLit := strings.ReplaceAll(appRole, "'", "''")
	dbLit := strings.ReplaceAll(dbName, "'", "''")
	return []string{
		fmt.Sprintf("REVOKE CREATE ON DATABASE %s FROM %s;", quoteIdent(dbName), quoteIdent(appRole)),
		"REVOKE CREATE ON SCHEMA public FROM PUBLIC;",
		fmt.Sprintf("SELECT has_database_privilege('%s', '%s', 'CREATE') AS can_create_schema;", roleLit, dbLit),
	}
}

// PruneEmptySchemas executes batched, lock-safe DROP SCHEMA ... CASCADE for
// candidate s_<hash> schemas ONLY after live-verifying that every table in each
// schema currently contains 0 rows (never trusting pg_stat_user_tables alone).
//
// This function MUST only be called from an explicit operator opt-in flag
// (`cloud schema-audit --prune-empty`) and NEVER during pod boot.
func PruneEmptySchemas(ctx context.Context, db *sql.DB, candidates []string, opts PruneOptions) (*PruneReport, error) {
	if opts.BatchSize <= 0 {
		opts.BatchSize = 50
	}
	if opts.LockTimeout <= 0 {
		opts.LockTimeout = 2 * time.Second
	}
	lockMS := max(int64(1), opts.LockTimeout.Milliseconds())
	rep := &PruneReport{}

	var valid []string
	for _, s := range candidates {
		if !locus.IsDynamicTenantSchema(s) {
			rep.Errors = append(rep.Errors, fmt.Sprintf("refused non-dynamic schema %q", s))
			continue
		}
		valid = append(valid, s)
	}

	for i := 0; i < len(valid); i += opts.BatchSize {
		end := min(i+opts.BatchSize, len(valid))
		batch := valid[i:end]
		for _, schema := range batch {
			if err := ctx.Err(); err != nil {
				return rep, err
			}
			empty, err := pruneOneIfVerifiedEmpty(ctx, db, schema, lockMS)
			if err != nil {
				rep.Errors = append(rep.Errors, fmt.Sprintf("%s: %v", schema, err))
				continue
			}
			if !empty {
				rep.SkippedNonEmpty = append(rep.SkippedNonEmpty, schema)
				continue
			}
			rep.Dropped = append(rep.Dropped, schema)
		}
	}
	return rep, nil
}

func pruneOneIfVerifiedEmpty(ctx context.Context, db *sql.DB, schema string, lockMS int64) (dropped bool, err error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, fmt.Sprintf("SET LOCAL lock_timeout = '%dms'", lockMS)); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, "SET LOCAL statement_timeout = '30s'"); err != nil {
		return false, err
	}

	// Enumerate every base/partitioned table in schema and verify live 0 rows.
	rows, err := tx.QueryContext(ctx, `
		SELECT c.relname
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relkind IN ('r', 'p')
		ORDER BY c.relname`, schema)
	if err != nil {
		return false, err
	}
	var tables []string
	for rows.Next() {
		var tbl string
		if err := rows.Scan(&tbl); err != nil {
			_ = rows.Close()
			return false, err
		}
		tables = append(tables, tbl)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	_ = rows.Close()

	for _, tbl := range tables {
		var hasRow bool
		q := "SELECT EXISTS (SELECT 1 FROM " + quoteIdent(schema) + "." + quoteIdent(tbl) + " LIMIT 1)"
		if err := tx.QueryRowContext(ctx, q).Scan(&hasRow); err != nil {
			return false, fmt.Errorf("verify empty %s.%s: %w", schema, tbl, err)
		}
		if hasRow {
			return false, nil
		}
	}

	if _, err := tx.ExecContext(ctx, "DROP SCHEMA IF EXISTS "+quoteIdent(schema)+" CASCADE"); err != nil {
		return false, fmt.Errorf("drop schema: %w", err)
	}
	_, _ = tx.ExecContext(ctx, "DELETE FROM "+registry+" WHERE schema = $1", schema)
	_, _ = tx.ExecContext(ctx, "DELETE FROM "+leases+" WHERE schema = $1", schema)

	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}
