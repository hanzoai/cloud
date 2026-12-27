package books

import (
	"database/sql"
	"testing"

	"hanzo.ai/cloud/harness/sqltest"
	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/namespace"
)

// A store made by an earlier release gets the columns added since on its first open.
func TestAStoreFromAnEarlierReleaseGetsItsNewColumns(t *testing.T) {
	sqltest.Earlier(t, "books", func(db *sql.DB) error {
		_, err := openStore(make([]byte, 32), "books")(namespace.MustOrg("earlier"), db)
		return err
	}, dialect.Column{Table: "voucher_ref", Name: "owner"}, dialect.Column{Table: "gl_entry", Name: "party"})
}
