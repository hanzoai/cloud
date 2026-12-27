package captable

import (
	"database/sql"
	"strings"
	"testing"

	"hanzo.ai/cloud/harness/sqltest"
	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/namespace"
)

// A company's store made before the ledger gets the ledger's two tables on its first
// open.
func TestAStoreFromAnEarlierReleaseGetsTheLedger(t *testing.T) {
	before, _, _ := strings.Cut(schema, "CREATE TABLE IF NOT EXISTS transfer")
	sqltest.Engines(t, func(t *testing.T, open sqltest.Open) {
		db := open(namespace.MustOrg("earlier"), "captable")
		if err := dialect.Of(db).Migrate(t.Context(), db, func(tx *sql.Tx) error {
			_, err := tx.Exec(before)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		t.Setenv(locus.SkipBootMigrateEnv, "1")
		e, err := newEngine(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = e.Close() })
		if err := e.base.Tx(t.Context(), "earlier", func(tx *sql.Tx) error {
			_, err := tx.Exec(`SELECT t.quantity, c.quantity FROM transfer t, cancellation c`)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	})
}
