// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package host

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"strings"
	"unicode/utf8"

	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/secret"
	luxlog "lux.network/log"
)

const (
	// EnvKMSHydratePaths is a comma-separated list of KMS subpaths beneath
	// CLOUD_KMS_HYDRATE_ORG / CLOUD_KMS_HYDRATE_ENV to self-hydrate into the
	// process environment right after deps.KMS is constructed and before any
	// subsystem mounts (e.g. "/cloud,/cloud-api-secrets,/commerce-secrets,/iam").
	// Empty or unset ⇒ no-op (100% backward compatible).
	EnvKMSHydratePaths = "CLOUD_KMS_HYDRATE_PATHS"

	// EnvKMSHydrateOrg selects the KMS organization namespace to hydrate from.
	// Defaults to "hanzo".
	EnvKMSHydrateOrg = "CLOUD_KMS_HYDRATE_ORG"

	// EnvKMSHydrateEnv selects the KMS secret environment to hydrate from.
	// Defaults to "prod".
	EnvKMSHydrateEnv = "CLOUD_KMS_HYDRATE_ENV"

	// EnvKMSHydrateRequired is an optional comma-separated list of environment
	// variable names that MUST be present and non-empty after hydration; boot
	// fails closed if any listed key is absent.
	EnvKMSHydrateRequired = "CLOUD_KMS_HYDRATE_REQUIRED"

	defaultHydrateOrg = "hanzo"
	defaultHydrateEnv = "prod"
	maxHydrateEnvLen  = 63
)

// hydrateFromKMS performs Tier-1 in-process KMS self-hydration so Cloud can
// boot with zero static Kubernetes Secret env injection.
//
// When CLOUD_KMS_HYDRATE_PATHS is unset or empty, it is a no-op returning
// (false, nil). When set, it fails closed on any error:
//   - nil deps.KMS or a Store that does not implement secret.Lister (e.g. disabled stub),
//   - malformed org, env, or subpath,
//   - any KMS list or get error,
//   - any key named in CLOUD_KMS_HYDRATE_REQUIRED still missing or empty afterward.
//
// Values are written via os.Setenv ONLY for keys not already explicitly set in
// the process environment (so explicit bootstrap overrides such as CLOUD_SQL_DSN
// or CLOUD_KMS_MASTER_KEY_FILE always win). Secret values are NEVER logged.
func hydrateFromKMS(ctx context.Context, store secret.Store, log luxlog.Logger) (bool, error) {
	rawPaths := strings.TrimSpace(os.Getenv(EnvKMSHydratePaths))
	if rawPaths == "" {
		return false, nil
	}

	paths := parseCSV(rawPaths)
	if len(paths) == 0 {
		return false, fmt.Errorf("kms hydrate: %s is set but names no paths", EnvKMSHydratePaths)
	}
	if store == nil {
		return false, fmt.Errorf("kms hydrate: %s is set but deps.KMS is nil (failing closed)", EnvKMSHydratePaths)
	}
	lister, ok := store.(secret.Lister)
	if !ok {
		return false, fmt.Errorf("kms hydrate: deps.KMS does not support listing secrets (KMS unavailable or disabled)")
	}

	org := cmp.Or(strings.TrimSpace(os.Getenv(EnvKMSHydrateOrg)), defaultHydrateOrg)
	envName := cmp.Or(strings.TrimSpace(os.Getenv(EnvKMSHydrateEnv)), defaultHydrateEnv)
	if secret.OrgPath(org) == "" {
		return false, fmt.Errorf("kms hydrate: invalid %s %q", EnvKMSHydrateOrg, org)
	}
	if !validHydrateEnv(envName) {
		return false, fmt.Errorf("kms hydrate: invalid %s %q", EnvKMSHydrateEnv, envName)
	}
	for _, sub := range paths {
		if !secret.ValidSubpath(sub) {
			return false, fmt.Errorf("kms hydrate: invalid subpath %q in %s", sub, EnvKMSHydratePaths)
		}
	}

	if ctx == nil {
		ctx = context.Background()
	}
	orgCtx := cloud.For(ctx, org)

	totalHydrated := 0
	for _, sub := range paths {
		storePath := secret.OrgPath(org, sub)
		displayPath := normalizeHydrateSubpath(sub)
		names, err := lister.ListSecrets(orgCtx, storePath, envName)
		if err != nil {
			return false, fmt.Errorf("kms hydrate: list path %q (org=%s env=%s): %w", displayPath, org, envName, err)
		}

		hydrated := 0
		skipped := 0
		refPrefix := strings.TrimPrefix(storePath, "/")
		for _, name := range names {
			if !validHydrateEnvKey(name) {
				skipped++
				continue
			}
			if _, exists := os.LookupEnv(name); exists {
				skipped++
				continue
			}
			ref := refPrefix + "/" + name + "@" + envName
			val, err := store.GetSecret(orgCtx, ref)
			if err != nil {
				return false, fmt.Errorf("kms hydrate: read %q at path %q (org=%s env=%s): %w", name, displayPath, org, envName, err)
			}
			if err := os.Setenv(name, string(val)); err != nil {
				return false, fmt.Errorf("kms hydrate: set env %q from path %q: %w", name, displayPath, err)
			}
			hydrated++
		}
		totalHydrated += hydrated
		if log != nil {
			log.Info("kms self-hydration path loaded",
				"org", org,
				"env", envName,
				"path", displayPath,
				"listed", len(names),
				"hydrated", hydrated,
				"skipped_existing", skipped,
			)
		}
	}

	if missing := missingRequiredEnv(os.Getenv(EnvKMSHydrateRequired)); len(missing) > 0 {
		return false, fmt.Errorf("kms hydrate: missing required key(s) after hydration: %s", strings.Join(missing, ", "))
	}

	if log != nil {
		log.Info("kms self-hydration complete",
			"org", org,
			"env", envName,
			"paths", len(paths),
			"hydrated", totalHydrated,
		)
	}
	return true, nil
}

// refreshConfigFromEnv backfills still-empty env-backed fields on cfg after
// Tier-1 KMS self-hydration populates the process environment, so downstream
// client builders in buildDepsWithCoordErr (AI M2M, metering, MPC) observe
// hydrated values without overriding any field already set on cfg.
func refreshConfigFromEnv(cfg *cloud.Config) {
	if cfg == nil {
		return
	}
	if cfg.CommerceHTTPURL == "" {
		cfg.CommerceHTTPURL = strings.TrimSpace(os.Getenv("CLOUD_COMMERCE_HTTP_URL"))
	}
	if cfg.AIAPIKey == "" {
		cfg.AIAPIKey = strings.TrimSpace(os.Getenv("CLOUD_AI_API_KEY"))
	}
	if cfg.AIAuthClientID == "" {
		cfg.AIAuthClientID = strings.TrimSpace(os.Getenv("IAM_CLIENT_ID"))
	}
	if cfg.AIAuthClientSecret == "" {
		cfg.AIAuthClientSecret = strings.TrimSpace(os.Getenv("IAM_CLIENT_SECRET"))
	}
	if cfg.KMSMPCAddr == "" {
		cfg.KMSMPCAddr = strings.TrimSpace(os.Getenv("CLOUD_KMS_MPC_ADDR"))
	}
	if cfg.KMSMPCVaultID == "" {
		cfg.KMSMPCVaultID = strings.TrimSpace(os.Getenv("CLOUD_KMS_MPC_VAULT_ID"))
	}
}

func parseCSV(raw string) []string {
	var out []string
	for part := range strings.SplitSeq(raw, ",") {
		if s := strings.TrimSpace(part); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func normalizeHydrateSubpath(sub string) string {
	trimmed := strings.Trim(strings.TrimSpace(sub), "/")
	if trimmed == "" {
		return "/"
	}
	return "/" + trimmed
}

func validHydrateEnv(s string) bool {
	if s == "" || len(s) > maxHydrateEnvLen || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r == '/' || r == 0 || r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func validHydrateEnvKey(k string) bool {
	if k == "" || !utf8.ValidString(k) {
		return false
	}
	return !strings.ContainsAny(k, "=\x00")
}

func missingRequiredEnv(raw string) []string {
	req := parseCSV(raw)
	if len(req) == 0 {
		return nil
	}
	var missing []string
	for _, key := range req {
		val, ok := os.LookupEnv(key)
		if !ok || strings.TrimSpace(val) == "" {
			missing = append(missing, key)
		}
	}
	return missing
}
