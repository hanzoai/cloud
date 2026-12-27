package dataroom

import (
	"database/sql"
	"testing"

	"hanzo.ai/cloud/harness/sqltest"
	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/namespace"
)

// A store made by an earlier release gets what was added since on its first open.
func TestAStoreFromAnEarlierReleaseGetsWhatWasAddedSince(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, open sqltest.Open) {
		db := open(namespace.MustOrg("earlier"), "dataroom")
		if err := dialect.Of(db).Migrate(t.Context(), db, func(tx *sql.Tx) error {
			_, err := tx.Exec(schema + `DROP TABLE audit`)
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
		if err := e.Tx(t.Context(), "earlier", func(tx *sql.Tx) error {
			_, err := tx.Exec(`SELECT d.drive_file_id, r.last_synced_at, m.folder_path, l.enable_watermark
				FROM document d, dataroom r, dataroom_document m, link l, audit a`)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	})
}
