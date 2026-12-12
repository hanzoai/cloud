package flow

// store.go — the run ledger: one row per (org, workflow, stage), the natural key of
// a workflow event, so a stage runs once however it is delivered.
//
// TENANCY IS A COLUMN, as in apps/studio: every table leads with org_id, the org a
// statement acts for is parked by scoped from the validated principal and nowhere
// else, and nothing a caller sends names one.

import (
	"context"
	"sync"

	"hanzo.ai/orm/tenant"

	"hanzo.ai/cloud/sdk/locus"
)

type orgKey struct{}

// scoped binds ctx to org for every ledger statement made with it.
func scoped(ctx context.Context, org string) context.Context {
	return context.WithValue(ctx, orgKey{}, org)
}

func tenantOf(ctx context.Context) (string, bool) {
	org, ok := ctx.Value(orgKey{}).(string)
	return org, ok && org != ""
}

// The states a stage row is in. claimed: this event holds the stage and nothing
// is spent. spent: its approval was consumed and the run is not recorded yet.
// done: the run finished and its answer is stored.
const (
	stageClaimed = "claimed"
	stageSpent   = "spent"
	stageDone    = "done"
)

var tables = []tenant.Table{{
	Name: "stages",
	Fields: []tenant.Field{
		{Name: "workflow", Type: tenant.Text},
		{Name: "stage", Type: tenant.Text},
		// key is the Idempotency-Key that claimed the stage, "" when none did.
		{Name: "key", Type: tenant.Text, Default: ""},
		// fingerprint is the digest of the request that claimed it, so a key
		// reused for a different request is refused instead of replayed.
		{Name: "fingerprint", Type: tenant.Text},
		{Name: "approval", Type: tenant.Text, Default: ""},
		{Name: "state", Type: tenant.Text},
		{Name: "result", Type: tenant.Text, Default: ""},
		{Name: "created", Type: tenant.Int},
	},
	Key:   []string{"workflow", "stage"},
	Index: [][]string{{"key"}},
}}

type stageRow struct {
	Workflow    string `db:"workflow"`
	Stage       string `db:"stage"`
	Key         string `db:"key"`
	Fingerprint string `db:"fingerprint"`
	Approval    string `db:"approval"`
	State       string `db:"state"`
	Result      string `db:"result"`
	Created     int64  `db:"created"`
}

var (
	ledgerMu    sync.Mutex
	ledgerClose func() error
)

// Shutdown closes the run ledger so what it holds is on disk before the process
// ends. Idempotent: safe when nothing is open.
func Shutdown(_ context.Context) error {
	ledgerMu.Lock()
	defer ledgerMu.Unlock()
	if ledgerClose == nil {
		return nil
	}
	err := ledgerClose()
	ledgerClose = nil
	return err
}

func openLedger(ctx context.Context, dataDir string) (*tenant.DB, func() error, error) {
	return locus.Tenants(ctx, locus.Tenancy{Name: "flow", DataDir: dataDir, Tables: tables, Tenant: tenantOf})
}
