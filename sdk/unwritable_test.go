package cloud

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/hanzoai/pgx/v5/pgconn"
	_ "github.com/hanzoai/pgx/v5/stdlib"
	"zap-proto.io/zip"

	"hanzo.ai/cloud/internal/sqltest"
)

// refusedWrite is what the store's own driver returns for a write the database
// takes none of. CLOUD_TEST_SQL_DSN names the server.
func refusedWrite(t *testing.T) error {
	db, err := sql.Open("pgx", sqltest.Server(t))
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
	return err
}

func TestAWriteTheDatabaseRefusesIs503WithRetryAfter(t *testing.T) {
	refused := refusedWrite(t)
	var reply *pgconn.PgError
	if !errors.As(refused, &reply) {
		t.Fatalf("%T is not a reply from the store's driver", refused)
	}
	// The code is read off the error itself, not only off its text.
	if codes := SQLStates(errors.Join(errors.New("first address"), fmt.Errorf("save: %w", refused))); !slices.Equal(codes, []string{"25006"}) {
		t.Fatalf("SQLStates = %v", codes)
	}
	app := zip.New(zip.Config{ErrorHandler: ErrorHandler})
	app.Use(RetryUnavailable())
	for path, err := range map[string]error{
		"/typed":   fmt.Errorf("save: %w", refused),
		"/text":    zip.Errorf(http.StatusInternalServerError, "save: %v", refused),
		"/other":   errors.New("save: disk on fire"),
		"/refusal": zip.Errorf(http.StatusBadRequest, "name %q is taken", "SQLSTATE 25006"),
	} {
		app.Raw(http.MethodGet, path, func(*zip.Ctx) error { return err })
	}
	app.Raw(http.MethodGet, "/own", func(c *zip.Ctx) error {
		return c.JSON(http.StatusServiceUnavailable, map[string]string{"error": "x"})
	})

	for path, want := range map[string]struct {
		status int
		retry  string
	}{
		"/typed":   {503, "5"},
		"/text":    {503, "5"},
		"/other":   {500, ""},
		"/refusal": {400, ""},
		"/own":     {503, "5"},
	} {
		res, err := app.Test(httptest.NewRequest(http.MethodGet, path, nil))
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != want.status || res.Header.Get("Retry-After") != want.retry {
			t.Errorf("%s = %d retry=%q, want %d retry=%q", path, res.StatusCode, res.Header.Get("Retry-After"), want.status, want.retry)
		}
	}
}
