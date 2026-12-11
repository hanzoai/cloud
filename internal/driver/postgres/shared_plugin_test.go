package postgres

import "testing"

func TestPluginSubprocessIdleCap(t *testing.T) {
	t.Setenv("ZIP_ADDR", "")
	t.Setenv(MaxIdleEnv, "")
	if isPluginSubprocess() {
		t.Fatal("expected non-plugin process when ZIP_ADDR is empty")
	}
	if got := sharedMaxIdle(); got != defaultSharedMaxIdle {
		t.Fatalf("sharedMaxIdle() = %d, want %d", got, defaultSharedMaxIdle)
	}
	if got := sharedIdleTime(); got != sharedIdleFor {
		t.Fatalf("sharedIdleTime() = %v, want %v", got, sharedIdleFor)
	}

	t.Setenv(MaxIdleEnv, "6")
	t.Setenv("ZIP_ADDR", "/var/lib/cloud/run/plugin.sock")
	if !isPluginSubprocess() {
		t.Fatal("expected plugin subprocess when ZIP_ADDR is set")
	}
	if got := sharedMaxIdle(); got != pluginSharedMaxIdle {
		t.Fatalf("plugin sharedMaxIdle() = %d, want %d (must override inherited CLOUD_SQL_MAX_IDLE)", got, pluginSharedMaxIdle)
	}
	if got := sharedIdleTime(); got != pluginSharedIdleFor {
		t.Fatalf("plugin sharedIdleTime() = %v, want %v", got, pluginSharedIdleFor)
	}
}
