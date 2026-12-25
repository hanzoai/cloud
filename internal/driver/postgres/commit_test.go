package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzoai/pgx/v5"
	"github.com/hanzoai/pgx/v5/pgconn"
	"github.com/hanzoai/pgx/v5/stdlib"
)

// deafToCommit opens a store whose connection passes everything on until a
// COMMIT has been sent, and then nothing that comes back: the server does the
// work and the answer never arrives.
func deafToCommit(t *testing.T) (deaf, direct *sql.DB) {
	t.Helper()
	cfg, err := pgx.ParseConfig(needServer(t))
	if err != nil {
		t.Fatal(err)
	}
	direct = stdlib.OpenDB(*cfg.Copy())
	through := cfg.Copy()
	through.TLSConfig, through.Fallbacks = nil, nil // the proxy reads the statements
	dial := through.DialFunc
	through.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &swallow{Conn: c}, nil
	}
	deaf = sql.OpenDB(connector{inner: stdlib.GetConnector(*through), lim: newLimiter(2)})
	t.Cleanup(func() { _ = deaf.Close(); _ = direct.Close() })
	return deaf, direct
}

type swallow struct {
	net.Conn
	sent atomic.Bool
}

func (s *swallow) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("commit\x00")) {
		s.sent.Store(true)
	}
	return s.Conn.Write(p)
}

// Read drops what arrives after the commit, so it returns only when the
// connection is given up.
func (s *swallow) Read(p []byte) (int, error) {
	for {
		n, err := s.Conn.Read(p)
		if err != nil || !s.sent.Load() {
			return n, err
		}
	}
}

// A commit that is not answered ends at the bound and says its outcome is not
// known. Here it did happen, which is why it may not be called failed.
func TestACommitWithoutAnAnswerIsUnknown(t *testing.T) {
	defer func(w time.Duration) { commitWithin = w }(commitWithin)
	commitWithin = 500 * time.Millisecond
	deaf, direct := deafToCommit(t)
	ctx := context.Background()
	tx, err := deaf.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var id string
	if err := tx.QueryRowContext(ctx, "SELECT pg_current_xact_id()::text").Scan(&id); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	err = tx.Commit()
	if took := time.Since(began); took < commitWithin || took > 5*time.Second {
		t.Fatalf("commit returned after %v: %v", took, err)
	}
	var state interface{ SQLState() string }
	if !errors.As(err, &state) || state.SQLState() != "08007" {
		t.Fatalf("commit answered %v, want an unknown outcome", err)
	}
	if errors.Is(err, context.Canceled) {
		t.Fatalf("%v reads as a cancelled request", err)
	}
	for until := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		var status string
		if err := direct.QueryRowContext(ctx, "SELECT pg_xact_status($1::xid8)", id).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status == "committed" {
			return
		}
		if time.Now().After(until) {
			t.Fatalf("the transaction is %s, want the commit the server made", status)
		}
	}
}

// A commit the server refuses is still the server's refusal.
func TestARefusedCommitKeepsItsReason(t *testing.T) {
	db := sql.OpenDB(connector{inner: stdlib.GetConnector(*config(t)), lim: newLimiter(2)})
	defer db.Close()
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"CREATE TEMP TABLE once (n int UNIQUE DEFERRABLE INITIALLY DEFERRED) ON COMMIT DROP",
		"INSERT INTO once VALUES (1), (1)",
	} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	var reply *pgconn.PgError
	if err := tx.Commit(); !errors.As(err, &reply) || reply.Code != "23505" {
		t.Fatalf("commit answered %v, want the unique violation", err)
	}
}

func config(t *testing.T) *pgx.ConnConfig {
	t.Helper()
	cfg, err := pgx.ParseConfig(needServer(t))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// A transaction the server marked failed commits as a rollback, and says so.
func TestOnlyAnUnansweredCommitIsUnknown(t *testing.T) {
	for name, c := range map[string]struct {
		err     error
		unknown bool
	}{
		"refused":     {&pgconn.PgError{SeverityUnlocalized: "ERROR", Code: "40001"}, false},
		"rolled back": {pgx.ErrTxCommitRollback, false},
		"going away":  {&pgconn.PgError{SeverityUnlocalized: "FATAL", Code: "57P01"}, true},
		"cut off":     {net.ErrClosed, true},
		"given up":    {context.Canceled, true},
	} {
		_, unknown := outcome(c.err).(unconfirmed)
		if unknown != c.unknown {
			t.Errorf("%s: unknown is %v", name, unknown)
		}
	}
}
