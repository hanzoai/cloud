// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package host

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"hanzo.ai/cloud/internal/driver/postgres"
	inthost "hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/manifest"
	"hanzo.ai/cloud/manifest/profile"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/locus"
	luxlog "lux.network/log"
)

// defaultTenantStores names the shared hanzoai/orm/tenant PostgreSQL stores
// provisioned by `/cloud migrate` ahead of stateless replica startup.
var defaultTenantStores = []string{"environment", "functions", "library", "plugins", "reference", "studio", "webhooks"}

// runMigrate runs explicit one-shot schema and tenant-store migrations
// (hanzoai/orm + dialect.Migrate + audit) and exits. Intended for Helm
// pre-upgrade hooks and `hanzo` CLI upgrades so serving replicas boot 100%
// read-only/stateless with CLOUD_SKIP_BOOT_MIGRATE=1.
func runMigrate(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	brandFlag := fs.String("brand", "", "white-label brand → CLOUD_BRAND")
	domainFlag := fs.String("domain", "", "primary public domain → CLOUD_DOMAIN")
	dataDirFlag := fs.String("data-dir", "", "on-disk data root → CLOUD_DATA_DIR")
	iamIssuerFlag := fs.String("iam-issuer", "", "OIDC issuer → CLOUD_IAM_ISSUER")
	onlyFlag := fs.String("only", "", "optional comma-separated subset of subsystems to migrate")
	timeoutFlag := fs.Duration("timeout", 5*time.Minute, "migration deadline")
	if err := fs.Parse(args); err != nil {
		return err
	}
	forward(map[string]string{
		"CLOUD_BRAND":      *brandFlag,
		"CLOUD_DOMAIN":     *domainFlag,
		"CLOUD_DATA_DIR":   *dataDirFlag,
		"CLOUD_IAM_ISSUER": *iamIssuerFlag,
	})

	// Explicit migrate command ALWAYS runs schema migrations, overriding any
	// inherited CLOUD_SKIP_BOOT_MIGRATE from shared pod env templates.
	_ = os.Unsetenv(locus.SkipBootMigrateEnv)

	ctx, cancel := context.WithTimeout(ctx, *timeoutFlag)
	defer cancel()

	log := luxlog.Default().New("cmd", "migrate")
	start := time.Now()
	cloud.BootMaster(env.DataDir())

	// Provision shared hanzoai/orm/tenant PostgreSQL databases/roles upfront
	// when SQL_ADMIN_DSN is configured.
	if strings.TrimSpace(env.Or(locus.AdminEnv, "")) != "" {
		for _, name := range defaultTenantStores {
			if err := postgres.ProvisionTenant(ctx, name); err != nil {
				return fmt.Errorf("migrate: provision tenant store %s: %w", name, err)
			}
			log.Info("tenant store provisioned", "store", name)
		}
	}

	selectedProfile, err := profile.Parse(os.Getenv("CLOUD_PROFILE"), getDefaultProfile())
	if err != nil {
		return err
	}
	specStr := os.Getenv("CLOUD_PLUGINS")
	if strings.TrimSpace(*onlyFlag) != "" {
		specStr = strings.TrimSpace(*onlyFlag)
	}
	selectedApps, err := selectApps(manifest.Apps, selectedProfile, specStr)
	if err != nil {
		return err
	}
	_, embeddedPlugins := activeEmbedded(selectedApps)
	if len(embeddedPlugins) == 0 {
		log.Info("no embedded subsystems selected for migration", "took", time.Since(start).Round(time.Millisecond))
		return nil
	}

	// Mount embedded subsystems once in-process to run their idempotent
	// hanzoai/orm and dialect.Migrate hooks, then tear down cleanly without
	// binding public HTTP/ZAP listeners.
	emb, err := inthost.MountEmbedded(embeddedPlugins, inthost.EmbeddedOptions{
		Logger: log,
	})
	if err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	sdCtx, sdCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer sdCancel()
	if err := emb.Shutdown(sdCtx); err != nil {
		log.Warn("migrate: shutdown warning", "err", err)
	}
	log.Info("migrations complete", "subsystems", len(embeddedPlugins), "took", time.Since(start).Round(time.Millisecond))
	return nil
}
