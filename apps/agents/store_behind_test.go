package agents

import (
	"database/sql"
	"testing"

	"hanzo.ai/cloud/harness/sqltest"
	"hanzo.ai/cloud/sdk/dialect"
)

// A store made by an earlier release gets the columns added since on its first open.
func TestAStoreFromAnEarlierReleaseGetsItsNewColumns(t *testing.T) {
	sqltest.Earlier(t, "agents", func(db *sql.DB) error {
		_, _ = db.Exec(`DELETE FROM agents_schema_meta`) // the stamp of another release
		_, err := openStore(db)
		return err
	}, dialect.Column{Table: "agent_targets", Name: "device_id"})
}
