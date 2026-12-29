package sqltest

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/hanzoai/pgx/v5/pgconn"
)

// RefusedWrite returns a genuine driver error from a read-only transaction in
// the throwaway PostgreSQL database. Keep the concrete driver assertion here
// so callers can exercise their public error handling without linking pgx directly.
func RefusedWrite(t testing.TB) error {
	t.Helper()
	db, err := sql.Open("pgx", Server(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	tx, err := db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.Exec("CREATE TABLE refused (id int)")
	if err == nil {
		t.Fatal("a read-only transaction took a write")
	}
	var reply *pgconn.PgError
	if !errors.As(err, &reply) {
		t.Fatalf("%T is not a reply from the store's driver", err)
	}
	return err
}
