// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package postgres

import (
	"strings"
	"testing"
	"time"
)

func TestBuildSchemaAuditReportAndPrunePlan(t *testing.T) {
	s1 := "s_" + strings.Repeat("a", 52)
	s2 := "s_" + strings.Repeat("b", 52)
	s3 := "s_" + strings.Repeat("c", 52)

	rep := BuildSchemaAuditReport("cloud", "cloud_app", []SchemaAuditRow{
		{Schema: s1, Subsystem: "webhooks", Namespace: "org/a", State: "moved", TableCount: 2, EstimatedLiveRows: 0, Empty: true},
		{Schema: s2, Subsystem: "webhooks", Namespace: "org/b", State: "moved", TableCount: 2, EstimatedLiveRows: 42, Empty: false},
		{Schema: s3, Subsystem: "flags", Namespace: "org/a", State: "moved", TableCount: 3, EstimatedLiveRows: 0, Empty: true},
		// Non-s_<base32> schemas must always be ignored.
		{Schema: "public", Subsystem: "system", TableCount: 3, EstimatedLiveRows: 0, Empty: true},
		{Schema: "studio", Subsystem: "studio", TableCount: 5, EstimatedLiveRows: 0, Empty: true},
	}, 1, 2*time.Second)

	if rep.TotalSchemas != 3 || rep.EmptySchemas != 2 || rep.NonEmptySchemas != 1 || rep.TotalTables != 7 {
		t.Fatalf("unexpected totals: %+v", rep)
	}
	if len(rep.BySubsystem) != 2 {
		t.Fatalf("BySubsystem len = %d, want 2", len(rep.BySubsystem))
	}
	if rep.BySubsystem[0].Subsystem != "webhooks" || rep.BySubsystem[0].TotalSchemas != 2 || rep.BySubsystem[0].EmptySchemas != 1 {
		t.Fatalf("unexpected webhooks summary: %+v", rep.BySubsystem[0])
	}
	if len(rep.PruneBatches) != 2 {
		t.Fatalf("PruneBatches len = %d, want 2 (batchSize=1)", len(rep.PruneBatches))
	}
	batch0 := strings.Join(rep.PruneBatches[0], "\n")
	for _, want := range []string{
		"SET LOCAL lock_timeout = '2000ms';",
		`DROP SCHEMA IF EXISTS "` + s1 + `" CASCADE;`,
		"DELETE FROM public.cloud_schemas WHERE schema IN ('" + s1 + "');",
	} {
		if !strings.Contains(batch0, want) {
			t.Errorf("batch0 missing %q:\n%s", want, batch0)
		}
	}
	if strings.Contains(batch0, `"public"`) || strings.Contains(batch0, `"studio"`) {
		t.Fatalf("prune plan must never touch non-s_<hash> schemas:\n%s", batch0)
	}
	hardening := strings.Join(rep.HardeningSQL, "\n")
	if !strings.Contains(hardening, `REVOKE CREATE ON DATABASE "cloud" FROM "cloud_app";`) {
		t.Fatalf("unexpected HardeningSQL:\n%s", hardening)
	}
}
