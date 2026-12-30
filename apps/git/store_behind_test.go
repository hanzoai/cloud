package git

import (
	"database/sql"
	"testing"

	"hanzo.ai/cloud/harness/sqltest"
	"hanzo.ai/cloud/sdk/dialect"
)

// A store made by an earlier release gets the columns added since on its first open.
func TestAStoreFromAnEarlierReleaseGetsItsNewColumns(t *testing.T) {
	sqltest.Earlier(t, "git", func(db *sql.DB) error {
		_, err := openStore(db)
		return err
	}, dialect.Column{Table: "journal", Name: "retry_at"},
		dialect.Column{Table: "pull_comments"},
		dialect.Column{Table: "pull_reviews"},
		dialect.Column{Table: "issues"},
		dialect.Column{Table: "issue_comments"})
}
