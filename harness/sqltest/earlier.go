package sqltest

import (
	"database/sql"
	"testing"

	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/namespace"
)

// Earlier proves that a store made by an earlier release gets each of columns from a
// replica that leaves populated stores alone. It makes subsystem's store with open,
// then for one column at a time takes the column away, forgets what this process has
// migrated, and opens the store again. It runs on PostgreSQL, the engine such a
// replica serves from; open leaves the handle open.
func Earlier(t *testing.T, subsystem string, open func(*sql.DB) error, columns ...dialect.Column) {
	t.Helper()
	Server(t)
	db := opener(t)(namespace.System(), subsystem)
	if err := open(db); err != nil {
		t.Fatalf("make the store: %v", err)
	}
	t.Setenv(locus.SkipBootMigrateEnv, "1")
	d := dialect.Of(db)
	for _, c := range columns {
		if _, err := db.Exec(`ALTER TABLE ` + c.Table + ` DROP COLUMN ` + c.Name); err != nil {
			t.Fatalf("take away %s.%s: %v", c.Table, c.Name, err)
		}
		dialect.RegisterMigrationScope(db, new(int), subsystem) // a pool this process has migrated nothing on
		if err := open(db); err != nil {
			t.Errorf("open without %s.%s: %v", c.Table, c.Name, err)
		}
		has, err := d.HasColumn(t.Context(), db, c.Table, c.Name)
		if err != nil {
			t.Fatal(err)
		}
		if !has {
			t.Errorf("the store opened without %s.%s", c.Table, c.Name)
		}
	}
}
