package cloud

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"zap-proto.io/zip"
)

func TestAWriteTheDatabaseRefusesIs503WithRetryAfter(t *testing.T) {
	refused := &pgconn.PgError{Code: "25006", Message: "cannot execute INSERT in a read-only transaction"}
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
