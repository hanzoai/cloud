package audit

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

type stubSQLStateErr struct {
	state string
	msg   string
}

func (e stubSQLStateErr) Error() string    { return e.msg }
func (e stubSQLStateErr) SQLState() string { return e.state }

func TestAppendWithdrawsOnContextCancelBeforeClaim(t *testing.T) {
	r, err := Open(t.TempDir(), "audit-cancel", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })

	// Hold r.mu to simulate a stalled SQL commit transaction.
	r.mu.Lock()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err = r.Append(ctx, Record{
		Action:  "POST /v1/iam/oauth/token",
		Outcome: Outcome{Result: "begun"},
	})
	elapsed := time.Since(start)
	r.mu.Unlock()

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Append err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > time.Second {
		t.Fatalf("Append took %s waiting on r.mu instead of withdrawing on ctx.Done()", elapsed)
	}
}

func TestWriteErrorBacksOffOnSQLCorruptionXX002(t *testing.T) {
	r, err := Open(t.TempDir(), "audit-corrupt", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })

	if err := r.WriteError(); err != nil {
		t.Fatalf("initial WriteError = %v, want nil", err)
	}
	r.noteFailure(stubSQLStateErr{
		state: "XX002",
		msg:   `ERROR: right sibling's left-link doesn't match in index "ix_audit_action_seq"`,
	})
	if err := r.WriteError(); err == nil || !strings.Contains(err.Error(), "corruption") {
		t.Fatalf("WriteError after XX002 = %v, want corruption backoff error", err)
	}
	_, err = r.Append(context.Background(), Record{
		Action:  "POST /v1/iam/oauth/token",
		Outcome: Outcome{Result: "begun"},
	})
	if err == nil || !strings.Contains(err.Error(), "corruption") {
		t.Fatalf("Append during XX002 backoff = %v, want immediate corruption error", err)
	}
}
