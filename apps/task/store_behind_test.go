package task

import (
	"database/sql"
	"testing"

	"hanzo.ai/cloud/harness/sqltest"
	"hanzo.ai/cloud/sdk/dialect"
)

// A store made by an earlier release gets the columns added since on its first open.
func TestAStoreFromAnEarlierReleaseGetsItsNewColumns(t *testing.T) {
	sqltest.Earlier(t, "task", func(db *sql.DB) error {
		_, err := openStore(db)
		return err
	}, dialect.Column{Table: "issues", Name: "request"})
}
