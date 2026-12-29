package postgres

import (
	"context"
	"crypto/hkdf"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"hanzo.ai/orm/tenant"

	"github.com/hanzoai/pgx/v5"
	// The one PostgreSQL driver, registered as "pgx" — the one orm/tenant speaks.
	"github.com/hanzoai/pgx/v5/stdlib"

	"hanzo.ai/cloud/internal/driver/sqlzap"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/locus"
)

// AdminEnv names the hanzo-sql administrator's DSN.
const AdminEnv = locus.AdminEnv

// Tenants opens a shared store as a PostgreSQL database named for the app, reached
// as a login named for the app that holds no privilege of its own; tenant.Open
// refuses any other arrangement. The login's password is derived, not stored: HKDF
// over the deployment's data-plane master, which every process already holds, so
// every replica derives the same one and rotating the master rotates it. The
// administrator opens the door once at boot — provisioning the login and the
// database, idempotently — and no statement the app serves runs as it.
func (engine) Tenants(ctx context.Context, t locus.Tenancy) (*tenant.DB, func() error, bool, error) {
	admin := strings.TrimSpace(env.Or(AdminEnv, ""))
	if admin == "" {
		if DSN() != "" {
			return nil, nil, false, fmt.Errorf("%s: %s is set, so this deployment keeps its stores on hanzo-sql, and %s is not: "+
				"a shared store cannot provision its login without it, and would be a SQLite file private to this pod; set %s",
				t.Name, Env, AdminEnv, AdminEnv)
		}
		return nil, nil, false, nil
	}
	dsn, err := tenantDSN(admin, t.Name)
	if err != nil {
		return nil, nil, false, err
	}
	// Stateless fast path: derive the tenant login DSN directly in memory (HKDF)
	// and connect to the already-provisioned database without opening a superuser
	// connection or mutating pg_authid (ALTER ROLE) on every replica boot.
	mp, err := openTenantPool(dsn, t.Name)
	if err == nil {
		pingCtx, cancel := context.WithTimeout(ctx, dialBound())
		perr := mp.DB().PingContext(pingCtx)
		cancel()
		if perr == nil {
			st, oerr := tenant.Open(ctx, tenant.Config{Driver: "pgx", DB: mp.DB(), Schema: t.Name, Tables: t.Tables, Tenant: t.Tenant, Audit: t.Audit})
			if oerr == nil {
				return st, func() error { return nil }, true, nil
			}
			// If migration failed because boot migrations are disabled, surface directly.
			if locus.BootMigrateDisabled() {
				return nil, nil, false, fmt.Errorf("%s: open store (run `/cloud migrate` first): %w", t.Name, oerr)
			}
		}
	}
	if locus.BootMigrateDisabled() {
		return nil, nil, false, fmt.Errorf("%s: tenant store not provisioned while %s is set; run `/cloud migrate` first", t.Name, locus.SkipBootMigrateEnv)
	}
	dsn, err = provision(ctx, admin, t.Name)
	if err != nil {
		return nil, nil, false, err
	}
	mp, err = openTenantPool(dsn, t.Name)
	if err != nil {
		return nil, nil, false, fmt.Errorf("%s: open the store: %w", t.Name, err)
	}
	st, err := tenant.Open(ctx, tenant.Config{Driver: "pgx", DB: mp.DB(), Schema: t.Name, Tables: t.Tables, Tenant: t.Tenant, Audit: t.Audit})
	if err != nil {
		return nil, nil, false, err
	}
	// The underlying *sql.DB is owned by poolRegistry() and shared across callers
	// of this app's DSN, so individual shutdown hooks do not close the shared pool.
	return st, func() error { return nil }, true, nil
}

// tenantDSN derives the per-app PostgreSQL DSN in memory using HKDF without
// connecting as the cluster administrator or issuing DDL/ALTER ROLE statements.
func tenantDSN(admin, name string) (string, error) {
	u, ok := adminURL(admin)
	if !ok {
		return "", fmt.Errorf("%s: %s is not a postgres URL", name, AdminEnv)
	}
	secret, err := password(name)
	if err != nil {
		return "", err
	}
	u.User = url.UserPassword(name, secret)
	u.Path = "/" + name
	return u.String(), nil
}

// ProvisionTenant explicitly provisions the role, password, and database for a
// shared tenant store using AdminEnv (called by `/cloud migrate`).
func ProvisionTenant(ctx context.Context, name string) error {
	admin := strings.TrimSpace(env.Or(AdminEnv, ""))
	if admin == "" {
		return nil
	}
	_, err := provision(ctx, admin, name)
	return err
}

// adminURL reads the administrator's DSN as the URL pgx or sqlzap dials. The estate
// keeps one PostgreSQL credential per cluster and spells its scheme for whichever
// client reads it — postgres://, postgresql://, a SQLAlchemy dialect such as
// postgresql+asyncpg://, or Pure-PQ binary ZAP (sql+pq://, sql+purepq://,
// sql+pq+zt://, zap+pq://) — so every spelling of that one URL is read, and
// anything else is refused rather than guessed at.
func adminURL(admin string) (*url.URL, bool) {
	trimmed := strings.TrimSpace(admin)
	if sqlzap.IsZAPDSN(trimmed) {
		u, err := url.Parse(trimmed)
		if err != nil || u.Host == "" {
			return nil, false
		}
		return u, true
	}
	norm, _ := prepareZTDSN(trimmed)
	u, err := url.Parse(norm)
	if err != nil || u.Host == "" || u.User == nil {
		return nil, false
	}
	scheme, _, _ := strings.Cut(strings.ToLower(u.Scheme), "+")
	if scheme != "postgres" && scheme != "postgresql" {
		return nil, false
	}
	u.Scheme = "postgres"
	return u, true
}

// provision makes the app's login and database on hanzo-sql, as the
// administrator, and answers the DSN the app connects with.
func provision(ctx context.Context, admin, name string) (string, error) {
	u, ok := adminURL(admin)
	if !ok {
		return "", fmt.Errorf("%s: %s is not a postgres URL", name, AdminEnv)
	}
	admin = u.String()
	secret, err := password(name)
	if err != nil {
		return "", err
	}
	var super *sql.DB
	if sqlzap.IsZAPDSN(admin) {
		super, err = sqlzap.Open(admin)
		if err != nil {
			return "", fmt.Errorf("%s: open %s: %w", name, AdminEnv, err)
		}
	} else {
		cfg, err := pgx.ParseConfig(admin)
		if err != nil {
			return "", fmt.Errorf("%s: parse %s: %w", name, AdminEnv, err)
		}
		if err := requireTLS(cfg); err != nil {
			return "", err
		}
		configureZTDial(cfg)
		super = stdlib.OpenDB(*cfg)
	}
	super.SetMaxOpenConns(1)
	super.SetMaxIdleConns(0)
	defer func() { _ = super.Close() }()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := tenant.Provision(ctx, super, name, name); err != nil {
		return "", fmt.Errorf("%s: provision: %w", name, err)
	}
	// The password is base64url — [A-Za-z0-9_-] — so it is a safe literal, and
	// the name was held to an identifier above; ALTER ROLE takes no parameter.
	if _, err := super.ExecContext(ctx, `ALTER ROLE "`+name+`" PASSWORD '`+secret+`'`); err != nil {
		return "", fmt.Errorf("%s: set the login's password: %w", name, err)
	}
	u.User = url.UserPassword(name, secret)
	u.Path = "/" + name
	return u.String(), nil
}

// password derives the app's login password from the data-plane master.
func password(name string) (string, error) {
	master := locus.Master()
	if len(master) == 0 {
		return "", errors.New(name + ": no data-plane master to derive the store's credential from")
	}
	key, err := hkdf.Key(sha256.New, master, nil, "hanzo/"+name+"/sql/login", 32)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(key), nil
}
