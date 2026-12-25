package o11y

import (
	"context"
	"testing"
)

// The embedded runtime starts no profile listener of its own, and one an
// operator turns on stays on loopback.
func TestTheEmbeddedProfileListenerStaysOnLoopback(t *testing.T) {
	t.Setenv("O11Y_PPROF_ENABLED", "")
	applyEmbedEnvDefaults(t.TempDir())
	cfg, err := embeddedConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PProf.Enabled || cfg.PProf.Address != "127.0.0.1:6060" {
		t.Fatalf("by default: enabled=%v at %s", cfg.PProf.Enabled, cfg.PProf.Address)
	}
	for given, want := range map[string]string{
		"0.0.0.0:7070": "127.0.0.1:7070",
		":7070":        "127.0.0.1:7070",
		"[::]:7070":    "127.0.0.1:7070",
		"[::1]:7070":   "[::1]:7070",
		"nonsense":     "127.0.0.1:6060",
	} {
		t.Setenv("O11Y_PPROF_ENABLED", "true")
		t.Setenv("O11Y_PPROF_ADDRESS", given)
		cfg, err := embeddedConfig(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !cfg.PProf.Enabled || cfg.PProf.Address != want {
			t.Errorf("%s: enabled=%v at %s, want %s", given, cfg.PProf.Enabled, cfg.PProf.Address, want)
		}
	}
}
