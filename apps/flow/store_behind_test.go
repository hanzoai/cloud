package flow

import (
	"database/sql"
	"testing"

	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/namespace"
)

// A store made by an earlier release gets the columns added since when a replica
// that leaves populated schemas alone opens it, and keeps what it holds.
func TestAStoreFromAnEarlierReleaseGetsItsNewColumns(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, open sqltest.Open) {
		db := open(namespace.MustOrg("earlier"), "flow")
		if err := dialect.Of(db).Migrate(t.Context(), db, func(tx *sql.Tx) error {
			_, err := tx.Exec(`CREATE TABLE flow_workflows (
  id TEXT PRIMARY KEY, org TEXT NOT NULL, name TEXT NOT NULL, description TEXT NOT NULL DEFAULT '',
  data TEXT NOT NULL, locked INTEGER NOT NULL DEFAULT 0, enabled INTEGER NOT NULL DEFAULT 0,
  schedule TEXT NOT NULL DEFAULT '', created_at BIGINT NOT NULL, updated_at BIGINT NOT NULL)`)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO flow_workflows (id,org,name,data,enabled,schedule,created_at,updated_at) VALUES ('w','earlier','n','{}',1,'* * * * *',1,1)`); err != nil {
			t.Fatal(err)
		}

		t.Setenv(locus.SkipBootMigrateEnv, "1")
		for range 2 {
			s, err := openFlowStore(db)
			if err != nil {
				t.Fatal(err)
			}
			got, err := s.ListEnabledFlows(t.Context())
			if err != nil {
				t.Fatalf("list: %v", err)
			}
			if len(got) != 1 || got[0].Flow.ID != "w" || got[0].Flow.RunAs != "" {
				t.Fatalf("the store holds %+v", got)
			}
		}
	})
}
