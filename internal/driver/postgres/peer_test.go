package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/hanzoai/pgx/v5"

	"hanzo.ai/cloud/internal/driver/postgres"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/namespace"
)

// The dead-peer limits end a silent connection to a server that is gone, and not a
// long statement or an idle listener on a server that is there. Run over TCP, where
// they apply, and past every one of them.
func TestLiveServersKeepLongStatementsAndListeners(t *testing.T) {
	proxy := sqltest.Silent(t, sqltest.Server(t))
	t.Setenv("CLOUD_SQL_DSN", proxy.DSN)
	t.Setenv("CLOUD_SQL_DIAL_TIMEOUT", "")
	db, err := postgres.Described(namespace.System(), "peer")
	if err != nil {
		t.Fatal(err)
	}
	const past = 12 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	listener, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	if _, err := listener.ExecContext(ctx, `LISTEN peer`); err != nil {
		t.Fatal(err)
	}

	if _, err := db.ExecContext(ctx, `SELECT pg_sleep($1)`, past.Seconds()); err != nil {
		t.Fatalf("a statement of %v: %v", past, err)
	}

	if _, err := db.ExecContext(ctx, `NOTIFY peer, 'here'`); err != nil {
		t.Fatal(err)
	}
	err = listener.Raw(func(c any) error {
		n, err := c.(interface{ PgxConn() *pgx.Conn }).PgxConn().WaitForNotification(ctx)
		if err == nil && n.Payload != "here" {
			t.Errorf("notification %q", n.Payload)
		}
		return err
	})
	if err != nil {
		t.Fatalf("a listener idle for %v: %v", past, err)
	}
}
