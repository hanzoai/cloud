// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package locus

import (
	"os"
	"strings"
)

// SkipBootMigrateEnv opts a serving replica out of automatic schema DDL / role
// provisioning during boot so replicas start 100% read-only and stateless while
// migrations run explicitly via `/cloud migrate` (Helm pre-upgrade hook / CLI).
const SkipBootMigrateEnv = "CLOUD_SKIP_BOOT_MIGRATE"

// BootMigrateDisabled reports whether automatic schema mutations on boot are
// disabled for this process (CLOUD_SKIP_BOOT_MIGRATE=true|1|yes).
func BootMigrateDisabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(SkipBootMigrateEnv))) {
	case "true", "1", "yes":
		return true
	}
	return false
}
