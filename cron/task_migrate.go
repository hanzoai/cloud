// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package cron

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"hanzo.ai/cloud/internal/driver/postgres"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/locus"
)

type cloudMigrateParams struct {
	Stores []string `json:"stores,omitempty"`
}

var defaultCloudMigrateStores = []string{"library", "studio"}

// runCloudMigrate provisions shared hanzoai/orm/tenant PostgreSQL databases and
// HKDF logins idempotently on demand or on schedule via hanzoai/tasks. Full
// release-time schema DDL runs via `/cloud migrate` in the Helm pre-upgrade
// hook; this task keeps tenant-store provisioning observable and replayable
// from admin.hanzo.ai without spawning ad-hoc pods.
func runCloudMigrate(ctx context.Context, raw json.RawMessage) (string, error) {
	var cfg cloudMigrateParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return "", fmt.Errorf("cloud-migrate params: %w", err)
		}
	}
	stores := cfg.Stores
	if len(stores) == 0 {
		stores = defaultCloudMigrateStores
	}
	if strings.TrimSpace(env.Or(locus.AdminEnv, "")) == "" {
		return fmt.Sprintf("cloud-migrate ok: skipped (%s unset; stores=%s)", locus.AdminEnv, strings.Join(stores, ",")), nil
	}
	provisioned := make([]string, 0, len(stores))
	for _, name := range stores {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if err := postgres.ProvisionTenant(ctx, name); err != nil {
			return "", fmt.Errorf("cloud-migrate: provision tenant store %s: %w", name, err)
		}
		provisioned = append(provisioned, name)
	}
	return fmt.Sprintf("cloud-migrate ok: provisioned %d tenant stores (%s)", len(provisioned), strings.Join(provisioned, ",")), nil
}
