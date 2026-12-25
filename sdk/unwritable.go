package cloud

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"zap-proto.io/zip"
)

// A database that is not accepting writes — it is read-only, or there is no
// writer and the request reached a standby — is not a fault in the request and
// does not last. A write it refuses answers 503 and says when to try again.

// retryAfter is how many seconds a 503 that names no time of its own asks for.
const retryAfter = 5

// readOnlyState is PostgreSQL's read_only_sql_transaction.
const readOnlyState = "25006"

// SQLStates is the SQLSTATE of every server reply in err's tree. It asks each
// error for its code rather than naming a driver's type, so a reply reads the same
// whichever pgx made it; a joined error carries one for each address tried.
func SQLStates(err error) (codes []string) {
	switch e := err.(type) {
	case nil:
		return nil
	case interface{ SQLState() string }:
		return []string{e.SQLState()}
	case interface{ Unwrap() []error }:
		for _, each := range e.Unwrap() {
			codes = append(codes, SQLStates(each)...)
		}
		return codes
	}
	return SQLStates(errors.Unwrap(err))
}

// unwritable classifies a write the database refused because it takes none.
// The SQLSTATE is read off the error, and off its text where a layer in between
// kept only that.
func unwritable(err error) (*zip.HTTPError, bool) {
	if !slices.Contains(SQLStates(err), readOnlyState) && !strings.Contains(err.Error(), "SQLSTATE "+readOnlyState) {
		return nil, false
	}
	return &zip.HTTPError{
		Status: http.StatusServiceUnavailable, Code: "database_read_only",
		Msg: "The database is not accepting writes right now. Retry shortly.",
	}, true
}

// RetryUnavailable gives every 503 a Retry-After, so a caller backs off rather
// than giving up or hammering. One that set its own keeps it.
func RetryUnavailable() zip.Handler {
	return func(c *zip.Ctx) error {
		err := c.Continue()
		if res := c.Fiber().Response(); res.StatusCode() == http.StatusServiceUnavailable && len(res.Header.Peek("Retry-After")) == 0 {
			res.Header.Set("Retry-After", strconv.Itoa(retryAfter))
		}
		return err
	}
}
