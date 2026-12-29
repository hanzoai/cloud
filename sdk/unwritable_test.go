package cloud

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"zap-proto.io/zip"

	"hanzo.ai/cloud/harness/sqltest"
)

func TestAWriteTheDatabaseRefusesIs503WithRetryAfter(t *testing.T) {
	assertWriteRefusal(t, sqltest.RefusedWrite(t))
}

// Exercise both the SQLState interface and the text-only path without a server.
func TestReadOnlyReplyIsRetryable(t *testing.T) {
	assertWriteRefusal(t, fmt.Errorf("SQLSTATE 25006: %w", stated("25006")))
}

func assertWriteRefusal(t *testing.T, refused error) {
	t.Helper()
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
