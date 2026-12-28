package device

import (
	"database/sql"
	"testing"

	"hanzo.ai/cloud/harness/sqltest"
	"hanzo.ai/cloud/sdk/dialect"
)

// A store made by an earlier release gets the columns added since on its first open.
func TestAStoreFromAnEarlierReleaseGetsItsNewColumns(t *testing.T) {
	sqltest.Earlier(t, "device", func(db *sql.DB) error {
		_, err := openStore(db)
		return err
	}, dialect.Column{Table: "sources", Name: "gpus_json"}, dialect.Column{Table: "sources", Name: "run_jobs"}, dialect.Column{Table: "sources", Name: "workload_classes_json"}, dialect.Column{Table: "source_providers", Name: "share_scope"}, dialect.Column{Table: "provider_accounts", Name: "share_scope"})
}
