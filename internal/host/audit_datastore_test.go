// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// Licensed under the Apache License, Version 2.0.

package host

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/audit"
	luxlog "lux.network/log"
)

type stubAuditOwner struct {
	appended []audit.Record
}

func (s *stubAuditOwner) Append(_ context.Context, rec audit.Record) (audit.Record, error) {
	sealed, err := audit.Seal(rec, uint64(len(s.appended)), "")
	if err != nil {
		return audit.Record{}, err
	}
	s.appended = append(s.appended, sealed)
	return sealed, nil
}

func (s *stubAuditOwner) Query(_ context.Context, _ audit.Filter) ([]audit.Record, int, error) {
	return append([]audit.Record(nil), s.appended...), len(s.appended), nil
}

func TestRecorderDatastoreBackendSkipsLocalShard(t *testing.T) {
	t.Setenv("AUDIT_BACKEND", "datastore")
	t.Setenv("CLOUD_AUDIT_BACKEND", "")
	t.Setenv("CLOUD_AUDIT_DISABLED", "")
	t.Setenv("CLOUD_SQL_DSN", "")
	t.Setenv("CLOUD_STATELESS", "true")

	stub := &stubAuditOwner{}
	prev := newDirectAuditOwner
	newDirectAuditOwner = func(luxlog.Logger) (audit.Owner, error) { return stub, nil }
	t.Cleanup(func() { newDirectAuditOwner = prev })

	roDir := t.TempDir()
	if err := os.Chmod(roDir, 0o500); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(roDir, 0o700) })

	rec, err := Recorder(&cloud.Config{DataDir: filepath.Join(roDir, "unused")}, nil, "cloud", true)
	if err != nil {
		t.Fatalf("Recorder(AUDIT_BACKEND=datastore): %v", err)
	}
	if rec == nil {
		t.Fatal("Recorder returned nil")
	}
	if _, err := rec.Append(context.Background(), audit.Record{Action: "secret.read"}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if len(stub.appended) != 1 || stub.appended[0].Hash == "" {
		t.Fatalf("expected 1 sealed record on datastore owner, got %#v", stub.appended)
	}
}
