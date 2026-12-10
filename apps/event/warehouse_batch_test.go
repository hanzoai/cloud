// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0

package event

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestTableStatementN(t *testing.T) {
	s1 := occurrence.statementN(1)
	if s1 != occurrence.statement() {
		t.Fatalf("statementN(1) = %q, want %q", s1, occurrence.statement())
	}
	s3 := occurrence.statementN(3)
	if !strings.Contains(s3, insertSettings+" VALUES (") {
		t.Fatalf("statementN(3) missing settings/values clause: %s", s3)
	}
	if got := strings.Count(s3, elPlaceholder); got != 3 {
		t.Fatalf("statementN(3) el tuple count = %d, want 3", got)
	}
}

func TestWriterWriteBatch(t *testing.T) {
	origExec := warehouseExec
	t.Cleanup(func() { warehouseExec = origExec })

	var gotStmt string
	var gotArgs []any
	warehouseExec = func(_ context.Context, stmt string, args ...any) error {
		gotStmt = stmt
		gotArgs = args
		return nil
	}

	w := writer{signal: signalAct, table: occurrence}
	msgs := []message{
		{Org: "org-a", Signal: "act", Time: time.Unix(1700000000, 0).UTC(), ID: "id-1"},
		{Org: "org-b", Signal: "act", Time: time.Unix(1700000001, 0).UTC(), ID: "id-2"},
	}
	if err := w.writeBatch(context.Background(), msgs); err != nil {
		t.Fatalf("writeBatch success: %v", err)
	}
	if want := occurrence.statementN(2); gotStmt != want {
		t.Fatalf("stmt = %q, want %q", gotStmt, want)
	}
	if wantArgs := 2 * len(occurrence.args(msgs[0])); len(gotArgs) != wantArgs {
		t.Fatalf("len(args) = %d, want %d", len(gotArgs), wantArgs)
	}

	// Unattributed org fails closed without calling warehouseExec.
	called := false
	warehouseExec = func(context.Context, string, ...any) error {
		called = true
		return nil
	}
	if err := w.writeBatch(context.Background(), []message{msgs[0], {Org: " ", ID: "bad"}}); err == nil {
		t.Fatal("writeBatch expected error for unattributed org")
	}
	if called {
		t.Fatal("warehouseExec must not be called when batch contains unattributed org")
	}

	// Propagates store error.
	wantErr := errors.New("clickhouse busy")
	warehouseExec = func(context.Context, string, ...any) error { return wantErr }
	if err := w.writeBatch(context.Background(), msgs); !errors.Is(err, wantErr) {
		t.Fatalf("writeBatch err = %v, want %v", err, wantErr)
	}
}
