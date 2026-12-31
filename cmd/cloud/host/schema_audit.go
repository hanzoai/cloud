// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package host

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"hanzo.ai/cloud/internal/driver/postgres"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/locus"
)

// runSchemaAudit inspects pg_namespace, pg_stat_user_tables, and
// public.cloud_schemas to report per-tenant s_<hash> schema proliferation,
// verified 0-row prune plans, consolidation targets, and database-kernel
// REVOKE CREATE hardening SQL.
//
// Strictly READ-ONLY by default. Never runs automatically on pod boot.
// Mutations execute ONLY when --prune-empty is explicitly supplied, and each
// candidate schema is live-verified to have 0 rows across all tables inside a
// lock_timeout-bounded transaction before DROP SCHEMA ... CASCADE runs.
func runSchemaAudit(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("schema-audit", flag.ContinueOnError)
	dsnFlag := fs.String("dsn", "", "PostgreSQL DSN (defaults to CLOUD_SQL_DSN, then SQL_ADMIN_DSN)")
	appRoleFlag := fs.String("app-role", "", "PostgreSQL app role for REVOKE CREATE hardening SQL (defaults to current_user)")
	batchSizeFlag := fs.Int("batch-size", 50, "schemas per lock-safe DROP SCHEMA batch")
	lockTimeoutFlag := fs.Duration("lock-timeout", 2*time.Second, "per-transaction PostgreSQL lock_timeout")
	timeoutFlag := fs.Duration("timeout", 2*time.Minute, "overall command timeout")
	jsonFlag := fs.Bool("json", false, "output report as JSON")
	pruneEmptyFlag := fs.Bool("prune-empty", false, "EXPLICIT OPT-IN: live-verify and drop 0-row s_<hash> schemas in lock-safe batches")
	consolidateFlag := fs.Bool("consolidate", false, "emit non-empty s_<hash> -> orm/tenant consolidation plan and DB hardening SQL")
	if err := fs.Parse(args); err != nil {
		return err
	}

	dsn := strings.TrimSpace(*dsnFlag)
	if dsn == "" {
		dsn = strings.TrimSpace(env.Or(locus.Env, ""))
	}
	if dsn == "" {
		dsn = strings.TrimSpace(env.Or(locus.AdminEnv, ""))
	}
	if dsn == "" {
		return fmt.Errorf("schema-audit: set --dsn, %s, or %s", locus.Env, locus.AdminEnv)
	}

	ctx, cancel := context.WithTimeout(ctx, *timeoutFlag)
	defer cancel()

	db, err := postgres.OpenAuditDB(ctx, dsn)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	report, err := postgres.AuditSchemas(ctx, db, *appRoleFlag, *batchSizeFlag, *lockTimeoutFlag)
	if err != nil {
		return err
	}

	var pruneReport *postgres.PruneReport
	if *pruneEmptyFlag {
		candidates := make([]string, 0, len(report.EmptyList))
		for _, r := range report.EmptyList {
			candidates = append(candidates, r.Schema)
		}
		pruneReport, err = postgres.PruneEmptySchemas(ctx, db, candidates, postgres.PruneOptions{
			BatchSize:   *batchSizeFlag,
			LockTimeout: *lockTimeoutFlag,
		})
		if err != nil {
			return err
		}
	}

	if *jsonFlag {
		out := struct {
			Audit *postgres.SchemaAuditReport `json:"audit"`
			Prune *postgres.PruneReport       `json:"prune,omitempty"`
		}{Audit: report, Prune: pruneReport}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}

	fmt.Printf("Database: %s (app_role=%s)\n", report.Database, report.AppRole)
	fmt.Printf("Total s_<hash> schemas: %d | 0-row empty: %d | non-empty: %d | total tables: %d\n\n",
		report.TotalSchemas, report.EmptySchemas, report.NonEmptySchemas, report.TotalTables)

	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "SUBSYSTEM\tTOTAL\tEMPTY(0-ROW)\tNON-EMPTY\tTABLES\tEST_ROWS")
	for _, s := range report.BySubsystem {
		_, _ = fmt.Fprintf(tw, "%s\t%d\t%d\t%d\t%d\t%d\n",
			s.Subsystem, s.TotalSchemas, s.EmptySchemas, s.NonEmptySchemas, s.TotalTables, s.EstimatedLiveRows)
	}
	_ = tw.Flush()

	if len(report.PruneBatches) > 0 && !*pruneEmptyFlag {
		fmt.Printf("\nDry-run DROP SCHEMA plan (%d batches, batch_size=%d, lock_timeout=%s; pass --prune-empty to execute):\n",
			len(report.PruneBatches), *batchSizeFlag, *lockTimeoutFlag)
		for idx, batch := range report.PruneBatches {
			fmt.Printf("-- Batch %d/%d\n%s\n", idx+1, len(report.PruneBatches), strings.Join(batch, "\n"))
		}
	}

	if *consolidateFlag {
		fmt.Println("\nConsolidation plan (non-empty s_<hash> schemas -> orm/tenant shared schema + org_id + forced RLS):")
		for _, s := range report.BySubsystem {
			if s.NonEmptySchemas == 0 {
				continue
			}
			fmt.Printf("  - subsystem=%s non_empty_schemas=%d est_rows=%d -> migrate to locus.Tenants(%q) or ZapDB KV\n",
				s.Subsystem, s.NonEmptySchemas, s.EstimatedLiveRows, s.Subsystem)
		}
	}

	fmt.Println("\nDatabase-kernel hardening SQL (run AFTER legacy s_<hash> consolidation finishes):")
	for _, stmt := range report.HardeningSQL {
		fmt.Println("  " + stmt)
	}

	if pruneReport != nil {
		fmt.Printf("\nPrune result: dropped=%d skipped_non_empty=%d errors=%d\n",
			len(pruneReport.Dropped), len(pruneReport.SkippedNonEmpty), len(pruneReport.Errors))
		for _, e := range pruneReport.Errors {
			fmt.Fprintln(os.Stderr, "  error:", e)
		}
	}
	return nil
}
