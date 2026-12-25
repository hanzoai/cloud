package postgres

import (
	"testing"

	"hanzo.ai/cloud/manifest"
)

func TestInSessionRequiresSessionMarker(t *testing.T) {
	dir := t.TempDir()

	// Real DSN inherited by a direct-SQL child must NOT trigger session mode,
	// even when ZIP_ADDR and ZIP_RUNTIME_DIR are set.
	t.Setenv("ZIP_ADDR", "/tmp/sandbox.sock")
	t.Setenv("ZIP_RUNTIME_DIR", dir)
	t.Setenv(Env, "postgres://cloud:secret@sql.example.com:5432/cloud?sslmode=require")
	if inSession() {
		t.Fatal("inSession() = true for real CLOUD_SQL_DSN; direct child must connect to real DSN")
	}

	// Marker DSN with ZIP_ADDR + ZIP_RUNTIME_DIR activates session brokering.
	t.Setenv(Env, manifest.SQLSessionMarker)
	if !inSession() {
		t.Fatal("inSession() = false for session marker with ZIP_ADDR and ZIP_RUNTIME_DIR")
	}

	// Missing ZIP_RUNTIME_DIR disables session mode even with marker.
	t.Setenv("ZIP_RUNTIME_DIR", "")
	if inSession() {
		t.Fatal("inSession() = true without ZIP_RUNTIME_DIR")
	}

	// Non-subprocess (no ZIP_ADDR) disables session mode.
	t.Setenv("ZIP_RUNTIME_DIR", dir)
	t.Setenv("ZIP_ADDR", "")
	if inSession() {
		t.Fatal("inSession() = true without ZIP_ADDR")
	}
}

// A child that reaches the server through its host has no address to wait for: the
// host in its DSN is a marker, and dialling it only holds up the first request.
func TestASessionHasNoAddress(t *testing.T) {
	t.Setenv("ZIP_ADDR", "/tmp/sandbox.sock")
	t.Setenv("ZIP_RUNTIME_DIR", t.TempDir())

	t.Setenv(Env, manifest.SQLSessionMarker)
	if network, address, ok := (engine{}).Address(); ok {
		t.Fatalf("a session named %s %s", network, address)
	}

	t.Setenv(Env, "postgres://cloud@sql.example.com:5432/cloud?sslmode=require")
	if _, address, ok := (engine{}).Address(); !ok || address != "sql.example.com:5432" {
		t.Fatalf("a direct child's address = %q, %v", address, ok)
	}
}
