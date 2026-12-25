package cloud_test

import (
	"database/sql"
	"testing"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/namespace"
)

type handle struct{ *sql.DB }

// A row written to a store whose app registers no shutdown hook is in the file
// once the host has closed what was left open.
func TestCloseStoresWritesWhatNoHookClosed(t *testing.T) {
	base := cloud.Base{DataDir: t.TempDir()}
	open := func(db *sql.DB) (handle, error) {
		_, err := db.Exec("CREATE TABLE IF NOT EXISTS t (v TEXT)")
		return handle{db}, err
	}
	org, err := namespace.Org("acme")
	if err != nil {
		t.Fatal(err)
	}
	first, err := cloud.NewOrgStore(base, "proof", open).For(org)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.Exec("INSERT INTO t VALUES ('kept')"); err != nil {
		t.Fatal(err)
	}
	if err := cloud.CloseStores(); err != nil {
		t.Fatal(err)
	}

	again := cloud.NewOrgStore(base, "proof", open)
	defer again.CloseAll()
	next, err := again.For(org)
	if err != nil {
		t.Fatal(err)
	}
	var v string
	if err := next.QueryRow("SELECT v FROM t").Scan(&v); err != nil || v != "kept" {
		t.Fatalf("after CloseStores: %q, %v", v, err)
	}
}
