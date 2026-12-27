package sqlstore

import (
	"database/sql"
	"testing"

	"hanzo.ai/cloud/harness/sqltest"
	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/namespace"
)

// A store made by an earlier release gets the columns added since on its first open.
func TestAStoreFromAnEarlierReleaseGetsItsNewColumns(t *testing.T) {
	sqltest.Earlier(t, "treasury", func(db *sql.DB) error {
		_, err := Opener(make([]byte, 32), "treasury", "usage")(namespace.MustOrg("earlier"), db)
		return err
	}, dialect.Column{Table: "treasury_usage", Name: "request_id"})
}
