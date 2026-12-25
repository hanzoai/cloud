package kms

import (
	"context"
	"testing"

	"hanzo.ai/cloud/sdk"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// A secret written before Shutdown is read by the next process on the same data.
func TestShutdownKeepsWrittenSecrets(t *testing.T) {
	cfg := Config{DataDir: t.TempDir(), MasterKeyB64: testMasterKey}
	first, err := New(cfg, luxlog.New("test"))
	if err != nil {
		t.Fatal(err)
	}
	app := zip.New(zip.Config{Logger: luxlog.New("test"), DisableStartupMessage: true})
	if err := Use(app, cloud.Deps{KMS: first}); err != nil {
		t.Fatal(err)
	}
	if err := first.Put("/orgs/acme", "TOKEN", "prod", []byte("kept")); err != nil {
		t.Fatal(err)
	}
	if err := Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	next, err := New(cfg, luxlog.New("test"))
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	got, err := next.Get("/orgs/acme", "TOKEN", "prod")
	if err != nil || string(got) != "kept" {
		t.Fatalf("after shutdown: %q, %v", got, err)
	}
}
