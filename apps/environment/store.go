package environment

import (
	"context"
	"encoding/json"
	"fmt"

	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/orm/tenant"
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

var tables = []tenant.Table{{
	Name: "environments",
	Fields: []tenant.Field{
		{Name: "repo", Type: tenant.Text},
		{Name: "install", Type: tenant.Text, Default: ""},
		{Name: "start", Type: tenant.Text, Default: ""},
		{Name: "secrets", Type: tenant.Text, Default: "[]"},
		{Name: "proposal", Type: tenant.Text, Default: ""},
		{Name: "session", Type: tenant.Text, Default: ""},
		{Name: "updated_at", Type: tenant.Int},
	},
	Key: []string{"repo"},
}}

type dbRow struct {
	Repo      string `db:"repo"`
	Install   string `db:"install"`
	Start     string `db:"start"`
	Secrets   string `db:"secrets"`
	Proposal  string `db:"proposal"`
	Session   string `db:"session"`
	UpdatedAt int64  `db:"updated_at"`
}

func (d dbRow) toRow() row {
	r := row{
		repo:    d.Repo,
		install: d.Install,
		start:   d.Start,
		session: d.Session,
		updated: d.UpdatedAt,
	}
	_ = json.Unmarshal([]byte(d.Secrets), &r.secrets)
	if d.Proposal != "" {
		var p Proposal
		if json.Unmarshal([]byte(d.Proposal), &p) == nil {
			r.proposal = &p
		}
	}
	return r
}

// Store holds every org's environments in one shared locus.Tenants store:
// one schema on hanzo-sql with leading org_id and forced RLS, or one encrypted
// SQLite file off-cluster.
type Store struct {
	db      *tenant.DB
	closeFn func() error
}

// row is one codebase's environment as the store holds it.
type row struct {
	repo, install, start, session string
	secrets                       []string
	proposal                      *Proposal
	updated                       int64
}

func openStore(ctx context.Context, dataDir string) (*Store, error) {
	db, closeFn, err := locus.Tenants(ctx, locus.Tenancy{
		Name:    "environment",
		DataDir: dataDir,
		Tables:  tables,
		Tenant:  tenantOf,
	})
	if err != nil {
		return nil, fmt.Errorf("environment: open store: %w", err)
	}
	return &Store{db: db, closeFn: closeFn}, nil
}

// Close closes the store.
func (s *Store) Close() error {
	if s == nil || s.closeFn == nil {
		return nil
	}
	return s.closeFn()
}

func (s *Store) list(ctx context.Context) ([]row, error) {
	rows, err := s.db.Select[dbRow]("environments").OrderBy("repo ASC").All(ctx)
	if err != nil {
		return nil, fmt.Errorf("environment: list: %w", err)
	}
	out := make([]row, 0, len(rows))
	for _, d := range rows {
		out = append(out, d.toRow())
	}
	return out, nil
}

// get answers the codebase's row, and false for a codebase with none.
func (s *Store) get(ctx context.Context, repo string) (row, bool, error) {
	if dialect.Text(repo) != nil {
		return row{repo: repo}, false, nil // nothing is kept under text the store refuses
	}
	d, ok, err := s.db.Select[dbRow]("environments").Where(tenant.Eq("repo", repo)).First(ctx)
	if err != nil {
		return row{}, false, fmt.Errorf("environment: get: %w", err)
	}
	if !ok {
		return row{repo: repo}, false, nil
	}
	return d.toRow(), true, nil
}

// change reads a codebase's row, lets edit change it, and writes it back in one
// transaction — so a secret set while the scripts are saved is never lost to the
// other write.
func (s *Store) change(ctx context.Context, repo string, now int64, edit func(*row)) (row, error) {
	var out row
	err := s.db.Tx(ctx, func(tx *tenant.DB) error {
		d, ok, err := tx.Select[dbRow]("environments").Where(tenant.Eq("repo", repo)).First(ctx)
		if err != nil {
			return fmt.Errorf("environment: read: %w", err)
		}
		r := row{repo: repo}
		if ok {
			r = d.toRow()
		}
		edit(&r)
		r.updated = now
		secrets, _ := json.Marshal(names(r.secrets))
		proposal := ""
		if r.proposal != nil {
			b, _ := json.Marshal(r.proposal)
			proposal = string(b)
		}
		if err := dialect.Text(repo, r.install, r.start, string(secrets), proposal, r.session); err != nil {
			return fmt.Errorf("environment: write: %w", err)
		}
		if err := tx.Upsert(ctx, "environments", dbRow{
			Repo:      repo,
			Install:   r.install,
			Start:     r.start,
			Secrets:   string(secrets),
			Proposal:  proposal,
			Session:   r.session,
			UpdatedAt: r.updated,
		}, "repo"); err != nil {
			return fmt.Errorf("environment: write: %w", err)
		}
		out = r
		return nil
	})
	if err != nil {
		return row{}, err
	}
	return out, nil
}

func (s *Store) forget(ctx context.Context, repo string) error {
	if dialect.Text(repo) != nil {
		return nil
	}
	if _, err := s.db.Delete(ctx, "environments", tenant.Eq("repo", repo)); err != nil {
		return fmt.Errorf("environment: forget: %w", err)
	}
	return nil
}

// names is s, never nil, so the wire says [] rather than null.
func names(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
