package functions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/orm/tenant"
)

var (
	errConflict = errors.New("functions: function already exists")
	errNotFound = errors.New("functions: function not found")
)

// orgKey parks the org a statement acts for. Unexported: only scoped sets it.
type orgKey struct{}

// scoped binds ctx to org for every statement made with it.
func scoped(ctx context.Context, org string) context.Context {
	return context.WithValue(ctx, orgKey{}, org)
}

// tenantOf is the resolver orm/tenant asks.
func tenantOf(ctx context.Context) (string, bool) {
	org, ok := ctx.Value(orgKey{}).(string)
	return org, ok && org != ""
}

var tables = []tenant.Table{
	{
		Name: "functions",
		Fields: []tenant.Field{
			{Name: "id", Type: tenant.Text},
			{Name: "name", Type: tenant.Text},
			{Name: "namespace", Type: tenant.Text, Default: "default"},
			{Name: "runtime", Type: tenant.Text, Default: ""},
			{Name: "image", Type: tenant.Text, Default: ""},
			{Name: "code", Type: tenant.Text, Default: ""},
			{Name: "handler", Type: tenant.Text, Default: ""},
			{Name: "target", Type: tenant.Text, Default: ""},
			{Name: "timeout_sec", Type: tenant.Int, Default: 30},
			{Name: "memory_limit", Type: tenant.Text, Default: "256Mi"},
			{Name: "env_names", Type: tenant.Text, Default: "[]"},
			{Name: "status", Type: tenant.Text, Default: "ready"},
			{Name: "deploy_version", Type: tenant.Int, Default: 1},
			{Name: "created_at", Type: tenant.Int},
			{Name: "last_deploy_at", Type: tenant.Int},
		},
		Key:    []string{"id"},
		Unique: [][]string{{"name"}},
		Index:  [][]string{{"last_deploy_at"}},
	},
	{
		Name: "invocations",
		Fields: []tenant.Field{
			{Name: "id", Type: tenant.Text},
			{Name: "function_name", Type: tenant.Text},
			{Name: "status", Type: tenant.Text},
			{Name: "status_code", Type: tenant.Int, Default: 0},
			{Name: "method", Type: tenant.Text, Default: "POST"},
			{Name: "duration_ms", Type: tenant.Int, Default: 0},
			{Name: "output", Type: tenant.Text, Default: ""},
			{Name: "error", Type: tenant.Text, Default: ""},
			{Name: "created_at", Type: tenant.Int},
		},
		Key:   []string{"id"},
		Index: [][]string{{"function_name", "created_at"}, {"created_at"}},
	},
}

type fnRow struct {
	ID           string `db:"id"`
	Name         string `db:"name"`
	Namespace    string `db:"namespace"`
	Runtime      string `db:"runtime"`
	Image        string `db:"image"`
	Code         string `db:"code"`
	Handler      string `db:"handler"`
	Target       string `db:"target"`
	TimeoutSec   int64  `db:"timeout_sec"`
	MemoryLimit  string `db:"memory_limit"`
	EnvNames     string `db:"env_names"`
	Status       string `db:"status"`
	DeployVer    int64  `db:"deploy_version"`
	CreatedAt    int64  `db:"created_at"`
	LastDeployAt int64  `db:"last_deploy_at"`
}

func (r fnRow) toFunction(org string) Function {
	return Function{
		ID:           r.ID,
		Org:          org,
		Name:         r.Name,
		Namespace:    r.Namespace,
		Runtime:      r.Runtime,
		Image:        r.Image,
		Code:         r.Code,
		Handler:      r.Handler,
		Target:       r.Target,
		TimeoutSec:   int(r.TimeoutSec),
		MemoryLimit:  r.MemoryLimit,
		EnvNames:     decodeList(r.EnvNames),
		Status:       r.Status,
		DeployVer:    int(r.DeployVer),
		CreatedAt:    r.CreatedAt,
		LastDeployAt: r.LastDeployAt,
	}
}

type invRow struct {
	ID           string `db:"id"`
	FunctionName string `db:"function_name"`
	Status       string `db:"status"`
	StatusCode   int64  `db:"status_code"`
	Method       string `db:"method"`
	DurationMs   int64  `db:"duration_ms"`
	Output       string `db:"output"`
	Error        string `db:"error"`
	CreatedAt    int64  `db:"created_at"`
}

func (r invRow) toInvocation(org string) Invocation {
	return Invocation{
		ID:           r.ID,
		Org:          org,
		FunctionName: r.FunctionName,
		Status:       r.Status,
		StatusCode:   int(r.StatusCode),
		Method:       r.Method,
		DurationMs:   r.DurationMs,
		Output:       r.Output,
		Error:        r.Error,
		CreatedAt:    r.CreatedAt,
	}
}

// Function is the org-scoped definition of a serverless function: a runtime
// (environment) + source code + resource limits + the NAMES of the secrets it
// mounts (values live in KMS, never here). Org isolation is enforced by
// locus.Tenants (leading org_id + forced PostgreSQL RLS).
type Function struct {
	ID           string
	Org          string
	Name         string
	Namespace    string
	Runtime      string
	Image        string
	Code         string
	Handler      string
	Target       string // "" = sandbox (default) | "fleet" = org GPU fleet (fn.run)
	TimeoutSec   int
	MemoryLimit  string
	EnvNames     []string
	Status       string
	DeployVer    int
	CreatedAt    int64
	LastDeployAt int64
}

// Invocation is one execution of a function: real history, one row per call.
type Invocation struct {
	ID           string
	Org          string
	FunctionName string
	Status       string // ok | error | timeout
	StatusCode   int
	Method       string
	DurationMs   int64
	Output       string
	Error        string
	CreatedAt    int64
}

// Store holds every org's functions and invocation history in one shared
// locus.Tenants store: one schema on hanzo-sql with leading org_id and forced
// RLS, or one encrypted SQLite file off-cluster.
type Store struct {
	db      *tenant.DB
	closeFn func() error
}

func openStore(ctx context.Context, dataDir string) (*Store, error) {
	db, closeFn, err := locus.Tenants(ctx, locus.Tenancy{
		Name:    "functions",
		DataDir: dataDir,
		Tables:  tables,
		Tenant:  tenantOf,
	})
	if err != nil {
		return nil, fmt.Errorf("functions: open store: %w", err)
	}
	return &Store{db: db, closeFn: closeFn}, nil
}

func (s *Store) Close() error {
	if s == nil || s.closeFn == nil {
		return nil
	}
	return s.closeFn()
}

func encodeList(xs []string) string {
	if len(xs) == 0 {
		return "[]"
	}
	b, err := json.Marshal(xs)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func decodeList(s string) []string {
	if s == "" {
		return nil
	}
	var xs []string
	if err := json.Unmarshal([]byte(s), &xs); err != nil {
		return nil
	}
	return xs
}

// Upsert creates a function at deploy version 1 or, when (org,name) already
// exists, redeploys it (advances deploy_version, updates the spec). One
// transaction so the record never drifts. Returns the post-write function.
func (s *Store) Upsert(ctx context.Context, f Function) (Function, error) {
	if err := dialect.Text(append([]string{f.ID, f.Org, f.Name, f.Namespace, f.Runtime, f.Image, f.Code, f.Handler, f.Target, f.MemoryLimit, f.Status}, f.EnvNames...)...); err != nil {
		return Function{}, fmt.Errorf("upsert function: %w", err)
	}
	sctx := scoped(ctx, f.Org)
	var saved Function
	err := s.db.Tx(sctx, func(tx *tenant.DB) error {
		cur, ok, err := tx.Select[fnRow]("functions").Where(tenant.Eq("name", f.Name)).First(sctx)
		if err != nil {
			return fmt.Errorf("lookup function: %w", err)
		}
		if !ok {
			f.DeployVer = 1
			f.CreatedAt = f.LastDeployAt
			if err := tx.Insert(sctx, "functions", fnRow{
				ID:           f.ID,
				Name:         f.Name,
				Namespace:    f.Namespace,
				Runtime:      f.Runtime,
				Image:        f.Image,
				Code:         f.Code,
				Handler:      f.Handler,
				Target:       f.Target,
				TimeoutSec:   int64(f.TimeoutSec),
				MemoryLimit:  f.MemoryLimit,
				EnvNames:     encodeList(f.EnvNames),
				Status:       f.Status,
				DeployVer:    int64(f.DeployVer),
				CreatedAt:    f.CreatedAt,
				LastDeployAt: f.LastDeployAt,
			}); err != nil {
				if tenant.Duplicate(err) {
					return errConflict
				}
				return fmt.Errorf("insert function: %w", err)
			}
		} else {
			f.ID = cur.ID
			f.DeployVer = int(cur.DeployVer) + 1
			f.CreatedAt = cur.CreatedAt
			if _, err := tx.Update(sctx, "functions", tenant.Row{
				"namespace":      f.Namespace,
				"runtime":        f.Runtime,
				"image":          f.Image,
				"code":           f.Code,
				"handler":        f.Handler,
				"target":         f.Target,
				"timeout_sec":    int64(f.TimeoutSec),
				"memory_limit":   f.MemoryLimit,
				"env_names":      encodeList(f.EnvNames),
				"status":         f.Status,
				"deploy_version": int64(f.DeployVer),
				"last_deploy_at": f.LastDeployAt,
			}, tenant.Eq("name", f.Name)); err != nil {
				return fmt.Errorf("update function: %w", err)
			}
		}
		saved = f
		return nil
	})
	if err != nil {
		return Function{}, err
	}
	return saved, nil
}

// Get returns the function for (org,name) or errNotFound.
func (s *Store) Get(ctx context.Context, org, name string) (Function, error) {
	r, ok, err := s.db.Select[fnRow]("functions").Where(tenant.Eq("name", name)).First(scoped(ctx, org))
	if err != nil {
		return Function{}, fmt.Errorf("get function: %w", err)
	}
	if !ok {
		return Function{}, errNotFound
	}
	return r.toFunction(org), nil
}

// List returns every function for org, most-recently-deployed first.
func (s *Store) List(ctx context.Context, org string) ([]Function, error) {
	rows, err := s.db.Select[fnRow]("functions").OrderBy("last_deploy_at DESC", "name ASC").All(scoped(ctx, org))
	if err != nil {
		return nil, fmt.Errorf("list functions: %w", err)
	}
	out := make([]Function, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.toFunction(org))
	}
	return out, nil
}

// Delete removes a function and its invocation history. Reports whether a row went.
func (s *Store) Delete(ctx context.Context, org, name string) (bool, error) {
	sctx := scoped(ctx, org)
	var deleted bool
	err := s.db.Tx(sctx, func(tx *tenant.DB) error {
		n, err := tx.Delete(sctx, "functions", tenant.Eq("name", name))
		if err != nil {
			return fmt.Errorf("delete function: %w", err)
		}
		if _, err := tx.Delete(sctx, "invocations", tenant.Eq("function_name", name)); err != nil {
			return fmt.Errorf("delete invocations: %w", err)
		}
		deleted = n > 0
		return nil
	})
	return deleted, err
}

// InsertInvocation records one function execution.
func (s *Store) InsertInvocation(ctx context.Context, iv Invocation) error {
	if err := dialect.Text(iv.ID, iv.Org, iv.FunctionName, iv.Status, iv.Method, iv.Output, iv.Error); err != nil {
		return fmt.Errorf("insert invocation: %w", err)
	}
	if err := s.db.Insert(scoped(ctx, iv.Org), "invocations", invRow{
		ID:           iv.ID,
		FunctionName: iv.FunctionName,
		Status:       iv.Status,
		StatusCode:   int64(iv.StatusCode),
		Method:       iv.Method,
		DurationMs:   iv.DurationMs,
		Output:       iv.Output,
		Error:        iv.Error,
		CreatedAt:    iv.CreatedAt,
	}); err != nil {
		return fmt.Errorf("insert invocation: %w", err)
	}
	return nil
}

// ListInvocations returns invocation history for (org,function), newest first.
func (s *Store) ListInvocations(ctx context.Context, org, fn string, limit int) ([]Invocation, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.db.Select[invRow]("invocations").
		Where(tenant.Eq("function_name", fn)).
		OrderBy("created_at DESC").
		Limit(limit).
		All(scoped(ctx, org))
	if err != nil {
		return nil, fmt.Errorf("list invocations: %w", err)
	}
	out := make([]Invocation, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.toInvocation(org))
	}
	return out, nil
}

// InvocationsSince returns raw invocation rows for an org since a unix time
// (newest first, capped) — the real basis for the metrics chart. One query
// across all the org's functions; bucketing happens in memory.
func (s *Store) InvocationsSince(ctx context.Context, org string, since int64, limit int) ([]Invocation, error) {
	if limit <= 0 || limit > 5000 {
		limit = 2000
	}
	rows, err := s.db.Select[invRow]("invocations").
		Where(tenant.Ge("created_at", since)).
		OrderBy("created_at DESC").
		Limit(limit).
		All(scoped(ctx, org))
	if err != nil {
		return nil, fmt.Errorf("invocations since: %w", err)
	}
	out := make([]Invocation, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.toInvocation(org))
	}
	return out, nil
}

// InvStats is a real per-function rollup over a time window (since unix).
type InvStats struct {
	Count       int
	Errors      int
	SumDuration int64
}

type statGroup struct {
	Status      string        `db:"status"`
	Count       int64         `db:"cnt"`
	SumDuration sql.NullInt64 `db:"dur"`
}

// StatsSince returns invocation aggregates for (org,function) since a unix time
// — the REAL basis for invocations7d / successRate / avgDurationMs. Never a
// fabricated rollup.
func (s *Store) StatsSince(ctx context.Context, org, fn string, since int64) (InvStats, error) {
	rows, err := s.db.Select[statGroup]("invocations", "status", "COUNT(*) AS cnt", "SUM(duration_ms) AS dur").
		Where(tenant.And(tenant.Eq("function_name", fn), tenant.Ge("created_at", since))).
		GroupBy("status").
		All(scoped(ctx, org))
	if err != nil {
		return InvStats{}, fmt.Errorf("stats: %w", err)
	}
	var st InvStats
	for _, r := range rows {
		st.Count += int(r.Count)
		st.SumDuration += r.SumDuration.Int64
		if r.Status != "ok" {
			st.Errors += int(r.Count)
		}
	}
	return st, nil
}
