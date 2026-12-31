// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package locus

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"

	"hanzo.ai/namespace"
)

func TestDynamicSchemasDeniedDefaults(t *testing.T) {
	cases := []struct {
		name      string
		denyEnv   string
		stateless string
		cloudEnv  string
		want      bool
	}{
		{"dev default allows", "", "", "dev", false},
		{"test default allows", "", "", "test", false},
		{"local default allows", "", "", "local", false},
		{"unset default allows", "", "", "", false},
		{"mainnet denies by default", "", "", "mainnet", true},
		{"prod denies by default", "", "", "prod", true},
		{"production denies by default", "", "", "production", true},
		{"stateless denies by default", "", "true", "dev", true},
		{"explicit true overrides dev", "true", "", "dev", true},
		{"explicit false overrides mainnet", "false", "true", "mainnet", false},
		{"invalid non-empty fails closed", "bogus", "", "dev", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(DenyDynamicSchemasEnv, tc.denyEnv)
			t.Setenv("CLOUD_STATELESS", tc.stateless)
			t.Setenv("CLOUD_ENV", tc.cloudEnv)
			if got := DynamicSchemasDenied(); got != tc.want {
				t.Errorf("DynamicSchemasDenied() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAllowDynamicSchemaCreate(t *testing.T) {
	t.Setenv(DenyDynamicSchemasEnv, "true")

	if err := AllowDynamicSchemaCreate(namespace.System()); err != nil {
		t.Fatalf("System namespace must remain allowed: %v", err)
	}
	if err := AllowDynamicSchemaCreate(namespace.MustOrg("acme")); !errors.Is(err, ErrDynamicTenantSchemaForbidden) {
		t.Fatalf("Org namespace = %v, want ErrDynamicTenantSchemaForbidden", err)
	}
	if err := AllowDynamicSchemaCreate(namespace.MustUser("alice")); !errors.Is(err, ErrDynamicTenantSchemaForbidden) {
		t.Fatalf("User namespace = %v, want ErrDynamicTenantSchemaForbidden", err)
	}
}

func TestIsDynamicTenantSchema(t *testing.T) {
	valid := "s_" + strings.Repeat("a2b7", 13)
	if !IsDynamicTenantSchema(valid) {
		t.Fatalf("IsDynamicTenantSchema(%q) = false, want true", valid)
	}
	for _, bad := range []string{"", "studio", "public", "s_short", "s_" + strings.Repeat("0", 52)} {
		if IsDynamicTenantSchema(bad) {
			t.Errorf("IsDynamicTenantSchema(%q) = true, want false", bad)
		}
	}
}

func TestOpenExistingDoesNotCreateMissingStore(t *testing.T) {
	t.Setenv(Env, "")
	dir := t.TempDir()
	ns := namespace.MustOrg("ghost")

	db, ok, err := OpenExisting(ns, "webhooks", dir)
	if err != nil {
		t.Fatalf("OpenExisting: %v", err)
	}
	if ok || db != nil {
		t.Fatalf("OpenExisting on missing store = (%v, %v), want (nil, false)", db, ok)
	}
	path, err := namespace.Path(dir, ns, "webhooks")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("OpenExisting created file %q (stat err=%v)", path, err)
	}

	st, ok, err := UseExisting(context.Background(), nil, ns, "webhooks", dir, func(db *sql.DB) (*sql.DB, error) {
		t.Fatal("open callback must not be called for absent store")
		return db, nil
	})
	if err != nil || ok || st != nil {
		t.Fatalf("UseExisting on missing store = (%v, %v, %v), want (nil, false, nil)", st, ok, err)
	}
}
