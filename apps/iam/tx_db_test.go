package iam

import (
	"context"
	"fmt"
	"testing"

	iamstore "hanzo.ai/iam/pkg/store"

	"hanzo.ai/iam/pkg/schema"
	"hanzo.ai/orm"
)

// The file store reads a list of more than one page whole, in key order, on its
// own and inside a transaction, and with the directory's changes tracked.
func TestTheFileStoreReadsAListOfSeveralPages(t *testing.T) {
	dir := dataDirWithStore(t)
	db, conn, err := openFile(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ctx := context.Background()
	const rows = 1203
	if err := db.RunInTransaction(ctx, func(tx orm.DB) error {
		for i := range rows {
			m := orm.New[schema.Membership](tx)
			m.Owner, m.Name, m.Role = "admin", fmt.Sprintf("pages/u%04d|pages", i), "member"
			m.User, m.Org = fmt.Sprintf("pages/u%04d", i), "pages"
			m.SetId("admin/" + m.Name)
			if err := m.CreateCtx(ctx); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	walk := func(db orm.DB) (n int, sorted bool) {
		last := ""
		sorted = true
		if err := iamstore.Each(ctx, db, func(tx orm.DB) orm.Query {
			return tx.Query("memberships").Filter("org=", "pages")
		}, func(_ orm.DB, page []iamstore.Row[schema.Membership]) error {
			for _, r := range page {
				id := r.Key.Encode()
				sorted = sorted && id > last
				last = id
				n++
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return n, sorted
	}
	for name, d := range map[string]orm.DB{"file": db, "tracked": WrapDirectoryTracker(db)} {
		if n, sorted := walk(d); n != rows || !sorted {
			t.Errorf("%s: %d rows, in order %v; want %d in order", name, n, sorted, rows)
		}
		if err := d.RunInTransaction(ctx, func(tx orm.DB) error {
			if n, sorted := walk(tx); n != rows || !sorted {
				t.Errorf("%s, in a transaction: %d rows, in order %v; want %d in order", name, n, sorted, rows)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}
