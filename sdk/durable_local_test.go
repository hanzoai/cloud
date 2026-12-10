package cloud

import "testing"

func TestDurableConfigEnablesRetentionInLocalDev(t *testing.T) {
	t.Setenv("IAM_DEV_BOOTSTRAP", "")
	t.Setenv("CLOUD_ENV", "")
	if cfg := durableConfig("/tmp/t.sock", t.TempDir(), nil, "n1", nil); !cfg.KeepFinished {
		t.Fatal("default/production durableConfig must keep KeepFinished=true")
	}

	t.Setenv("IAM_DEV_BOOTSTRAP", "1")
	t.Setenv("CLOUD_ENV", "mainnet")
	if cfg := durableConfig("/tmp/t.sock", t.TempDir(), nil, "n1", nil); !cfg.KeepFinished {
		t.Fatal("mainnet durableConfig must keep KeepFinished=true even if IAM_DEV_BOOTSTRAP=1")
	}

	t.Setenv("IAM_DEV_BOOTSTRAP", "1")
	t.Setenv("CLOUD_ENV", "local")
	if cfg := durableConfig("/tmp/t.sock", t.TempDir(), nil, "n1", nil); cfg.KeepFinished {
		t.Fatal("local dev durableConfig must set KeepFinished=false so cron runs are purged")
	}
}
