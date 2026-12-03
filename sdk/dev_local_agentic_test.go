package cloud

import (
	"context"
	"testing"

	"github.com/hanzoai/account"
)

func TestTierAllows_DevBootstrapOnlyNonProd(t *testing.T) {
	payer := account.Org("hanzo")

	t.Setenv("IAM_DEV_BOOTSTRAP", "1")
	t.Setenv("CLOUD_ENV", "local")
	if !TierAllows(context.Background(), "hanzo", payer) {
		t.Fatal("TierAllows must admit authenticated local dev payer under IAM_DEV_BOOTSTRAP=1")
	}
	if TierAllows(context.Background(), "hanzo", account.Account{}) {
		t.Fatal("TierAllows must still refuse zero payer in local dev")
	}

	// Production / mainnet must unconditionally ignore IAM_DEV_BOOTSTRAP.
	t.Setenv("CLOUD_ENV", "mainnet")
	if TierAllows(context.Background(), "hanzo", payer) {
		t.Fatal("TierAllows must NOT bypass billing on CLOUD_ENV=mainnet")
	}
}

func TestDevFallbackAIKey(t *testing.T) {
	t.Setenv("CLOUD_AI_API_KEY", "")
	t.Setenv("HANZO_API_KEY", "hk-local-dev")

	t.Setenv("IAM_DEV_BOOTSTRAP", "1")
	t.Setenv("CLOUD_ENV", "local")
	if got := devFallbackAIKey(); got != "hk-local-dev" {
		t.Fatalf("devFallbackAIKey() in local dev = %q, want hk-local-dev", got)
	}

	t.Setenv("CLOUD_ENV", "mainnet")
	if got := devFallbackAIKey(); got != "" {
		t.Fatalf("devFallbackAIKey() on mainnet = %q, want empty", got)
	}

	t.Setenv("CLOUD_ENV", "local")
	t.Setenv("IAM_DEV_BOOTSTRAP", "")
	if got := devFallbackAIKey(); got != "" {
		t.Fatalf("devFallbackAIKey() without bootstrap = %q, want empty", got)
	}
}
