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
	if got := sharedMaxIdle(); got != 0 {
		t.Fatalf("plugin sharedMaxIdle() = %d, want 0 (0 idle backends in plugin subprocesses)", got)
	}
	if got := sharedIdleTime(); got != pluginSharedIdleFor {
		t.Fatalf("plugin sharedIdleTime() = %v, want %v", got, pluginSharedIdleFor)
	}
}

func TestSchemaConnIsValidAlwaysFalse(t *testing.T) {
	sc := &schemaConn{}
	if sc.IsValid() {
		t.Fatal("schemaConn.IsValid() must always return false so database/sql returns physical connections to server.shared immediately even if callers set MaxIdleConns > 0")
	}
}
