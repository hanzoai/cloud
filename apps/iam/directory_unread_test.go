// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package iam

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"hanzo.ai/authz"
	"hanzo.ai/cloud/client"
	"hanzo.ai/orm"
	"zap-proto.io/zip"
)

var errBroken = errors.New("the store is broken")

// brokenDB is a store that cannot read one kind.
type brokenDB struct {
	orm.DB
	kind string
}

func (b brokenDB) Query(kind string) orm.Query {
	if kind == b.kind {
		return unavailableQuery{}
	}
	return b.DB.Query(kind)
}

func (b brokenDB) Get(ctx context.Context, key orm.Key, dst any) error {
	if key.Kind() == b.kind {
		return errBroken
	}
	return b.DB.Get(ctx, key, dst)
}

// A store that cannot be read is answered 503: never a snapshot, which a caller
// would take for the whole directory, and never a cursor to move on to.
func TestAnUnreadDirectoryIsAnErrorNotASnapshot(t *testing.T) {
	raw := rolesStore(t)
	platform := zip.WithCaller(context.Background(), zip.Caller{Org: authz.AdminOrg})
	since := nextDirectoryCursor()
	t.Cleanup(func() { setEmbeddedDB(raw) })
	for name, c := range map[string]struct{ kind, since string }{
		"the change log, for a first read": {dirChangeKind, ""},
		"the change log, for a delta":      {dirChangeKind, since},
		"the retention floor":              {dirMetaKind, since},
		"the accounts, for a first read":   {userKindName, ""},
	} {
		t.Run(name, func(t *testing.T) {
			setEmbeddedDB(brokenDB{DB: raw, kind: c.kind})
			out, err := directoryChanges(platform, &client.DirectoryChangesIn{Since: c.since})
			var refused *zip.HTTPError
			if out != nil || !errors.As(err, &refused) || refused.Status != http.StatusServiceUnavailable {
				t.Fatalf("answered %+v, %v; want 503 and nothing", out, err)
			}
		})
	}
}
