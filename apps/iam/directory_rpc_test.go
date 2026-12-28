// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package iam

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"hanzo.ai/authz"
	"hanzo.ai/cloud/client"
	sdkiam "hanzo.ai/cloud/sdk/iam"
	iamschema "hanzo.ai/iam/pkg/schema"
	"hanzo.ai/orm"
	"zap-proto.io/zip"
)

// The directory is every tenant at once, so only the platform reads it; any org,
// including one whose admin asks, is refused.
func TestTheDirectoryIsThePlatformsAlone(t *testing.T) {
	rolesStore(t)
	for _, org := range []string{"hanzo", "agency", ""} {
		if _, err := directory(zip.WithCaller(context.Background(), zip.Caller{User: zSub, Org: org}), nil); err == nil {
			t.Errorf("a caller in %q read the directory", org)
		}
	}
}

// Every live person and every org comes back, projected to directory rows: a
// deleted person is absent, whether a person proved their address travels, and
// no credential column reaches the wire.
func TestTheDirectoryListsEveryLiveRowWithoutCredentials(t *testing.T) {
	db := rolesStore(t)
	for _, name := range []string{"hanzo", "agency"} {
		o := orm.New[iamschema.Organization](db)
		o.Owner, o.Name, o.DisplayName, o.CreatedTime = authz.AdminOrg, name, strings.ToUpper(name), "2026-01-02T00:00:00Z"
		o.SetId(authz.AdminOrg + "/" + name)
		if err := o.CreateCtx(context.Background()); err != nil {
			t.Fatalf("seed org %s: %v", name, err)
		}
	}
	gone := orm.New[iamschema.User](db)
	gone.Owner, gone.Name, gone.IsDeleted = "agency", "gone", true
	gone.SetId("agency/gone")
	if err := gone.CreateCtx(context.Background()); err != nil {
		t.Fatalf("seed deleted user: %v", err)
	}
	bot := orm.New[iamschema.User](db)
	bot.Owner, bot.Name, bot.Type, bot.Tag = "agency", "deploy", iamschema.ServiceAccount, "ci"
	bot.SetId("agency/deploy")
	if err := bot.CreateCtx(context.Background()); err != nil {
		t.Fatalf("seed service account: %v", err)
	}
	proved := orm.New[iamschema.User](db)
	proved.Owner, proved.Name, proved.Email, proved.EmailVerified = "agency", "ada", "ada@agency.com", true
	proved.SetId("agency/ada")
	if err := proved.CreateCtx(context.Background()); err != nil {
		t.Fatalf("seed verified person: %v", err)
	}

	got, err := directory(zip.WithCaller(context.Background(), zip.Caller{Org: authz.AdminOrg}), nil)
	if err != nil {
		t.Fatalf("platform read: %v", err)
	}
	if len(got.Orgs) != 2 {
		t.Fatalf("orgs = %d, want 2", len(got.Orgs))
	}
	seen := map[string]bool{}
	for _, u := range got.Users {
		seen[u.Owner+"/"+u.Name] = true
		// The type and tag travel, so the console can tell a person from a machine.
		if u.Name == "deploy" && (u.Type != iamschema.ServiceAccount || u.Tag != "ci") {
			t.Errorf("agency/deploy = type %q tag %q, want %q and ci", u.Type, u.Tag, iamschema.ServiceAccount)
		}
		if u.Verified != (u.Name == "ada") {
			t.Errorf("%s/%s verified = %v; only agency/ada proved an address", u.Owner, u.Name, u.Verified)
		}
	}
	// rolesStore seats five people, beside them a service account and a person
	// who proved her address; the deleted row is not a directory row.
	if len(got.Users) != 7 || seen["agency/gone"] || !seen["hanzo/z"] || !seen["agency/deploy"] || !seen["agency/ada"] {
		t.Fatalf("users = %v, want the seven live ones", seen)
	}
	wire, _ := json.Marshal(got)
	for _, col := range []string{"password", "accessKey", "accessSecret", "totpSecret", "hash"} {
		if strings.Contains(strings.ToLower(string(wire)), strings.ToLower(col)) {
			t.Errorf("the directory wire carries %q", col)
		}
	}
}

func TestDirectoryChangesIsPlatformOnly(t *testing.T) {
	rolesStore(t)
	for _, org := range []string{"hanzo", "agency", ""} {
		if _, err := directoryChanges(zip.WithCaller(context.Background(), zip.Caller{User: zSub, Org: org}), &client.DirectoryChangesIn{}); err == nil {
			t.Errorf("a caller in %q read directory changes", org)
		}
	}
}

func TestDirectoryChangesIncrementalSnapshotDeltaDeleteAndReset(t *testing.T) {
	rawDB := rolesStore(t)
	db := WrapDirectoryTracker(rawDB)
	setEmbeddedDB(db)
	t.Cleanup(func() { setEmbeddedDB(rawDB) })

	ctx := context.Background()
	platform := zip.WithCaller(ctx, zip.Caller{Org: authz.AdminOrg})

	// Seed an initial org.
	o := orm.New[iamschema.Organization](db)
	o.Owner, o.Name, o.DisplayName, o.CreatedTime = authz.AdminOrg, "acme", "Acme", "2026-01-02T00:00:00Z"
	o.SetId(authz.AdminOrg + "/acme")
	if err := o.CreateCtx(ctx); err != nil {
		t.Fatalf("seed org: %v", err)
	}

	// 1. Initial call with empty cursor returns full snapshot + cursor.
	snap, err := directoryChanges(platform, &client.DirectoryChangesIn{})
	if err != nil {
		t.Fatalf("initial snapshot: %v", err)
	}
	if !snap.Snapshot || snap.Reset || snap.Cursor == "" {
		t.Fatalf("initial snapshot flags: snapshot=%v reset=%v cursor=%q", snap.Snapshot, snap.Reset, snap.Cursor)
	}
	if len(snap.Orgs) != 1 || snap.Orgs[0].Name != "acme" {
		t.Fatalf("snapshot orgs = %+v, want [acme]", snap.Orgs)
	}

	// 2. Idle poll with the cursor returns 0 changes and preserves cursor.
	idle, err := directoryChanges(platform, &client.DirectoryChangesIn{Since: snap.Cursor})
	if err != nil {
		t.Fatalf("idle poll: %v", err)
	}
	if idle.Snapshot || len(idle.Changes) != 0 || idle.Cursor != snap.Cursor {
		t.Fatalf("idle poll = %+v, want 0 changes at %q", idle, snap.Cursor)
	}

	// 3. Mutations wake subscribers and appear incrementally (upsert, soft-delete, hard-delete).
	wake, unsub := sdkiam.SubscribeDirectoryChanges()
	defer unsub()

	u := orm.New[iamschema.User](db)
	u.Owner, u.Name, u.Email, u.DisplayName, u.PasswordHash, u.TotpSecret = "acme", "ada", "ada@acme.io", "Ada", "secret-hash-must-never-leak", "totp-secret-never-leak"
	u.SetId("acme/ada")
	if err := u.CreateCtx(ctx); err != nil {
		t.Fatalf("create user: %v", err)
	}

	select {
	case <-wake:
	case <-time.After(time.Second):
		t.Fatal("expected in-process wakeup on user create")
	}

	// Soft-delete the user via Put with IsDeleted=true.
	u.IsDeleted = true
	if err := u.UpdateCtx(ctx); err != nil {
		t.Fatalf("soft-delete user: %v", err)
	}

	// Hard-delete the org.
	if err := db.Delete(ctx, db.NewKey(orgKindName, authz.AdminOrg+"/acme", 0, nil)); err != nil {
		t.Fatalf("delete org: %v", err)
	}

	// Rolled-back transaction must NOT emit a durable change event.
	_ = db.RunInTransaction(ctx, func(tx orm.DB) error {
		ghost := orm.New[iamschema.User](tx)
		ghost.Owner, ghost.Name = "acme", "ghost"
		ghost.SetId("acme/ghost")
		if err := ghost.CreateCtx(ctx); err != nil {
			return err
		}
		return fmt.Errorf("force rollback")
	})

	delta, err := directoryChanges(platform, &client.DirectoryChangesIn{Since: snap.Cursor})
	if err != nil {
		t.Fatalf("delta poll: %v", err)
	}
	if delta.Snapshot || delta.Reset {
		t.Fatalf("expected incremental delta, got snapshot=%v reset=%v", delta.Snapshot, delta.Reset)
	}
	if len(delta.Changes) != 3 {
		t.Fatalf("delta changes = %d (%+v), want 3 (create user, soft-delete user, delete org)", len(delta.Changes), delta.Changes)
	}
	if delta.Changes[0].Kind != "user" || delta.Changes[0].Op != "upsert" || delta.Changes[0].Key != "acme/ada" {
		t.Fatalf("change[0] = %+v", delta.Changes[0])
	}
	if delta.Changes[1].Kind != "user" || delta.Changes[1].Op != "delete" || delta.Changes[1].Key != "acme/ada" {
		t.Fatalf("change[1] = %+v", delta.Changes[1])
	}
	if delta.Changes[2].Kind != "org" || delta.Changes[2].Op != "delete" || delta.Changes[2].Key != "acme" {
		t.Fatalf("change[2] = %+v", delta.Changes[2])
	}

	// Verify zero credentials ever enter change payloads.
	wire, _ := json.Marshal(delta)
	for _, secret := range []string{"password", "secret-hash", "accessKey", "accessSecret", "totpSecret"} {
		if strings.Contains(strings.ToLower(string(wire)), strings.ToLower(secret)) {
			t.Fatalf("delta wire leaked %q", secret)
		}
	}

	// 4. Cursor gap detection: simulate retention compaction past old cursor -> Reset=true.
	if _, err := db.Put(ctx, db.NewKey(dirMetaKind, dirRetentionKey, 0, nil), &dirRetentionDoc{
		MinCursor: delta.Cursor,
		UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}); err != nil {
		t.Fatalf("seed retention floor: %v", err)
	}
	gap, err := directoryChanges(platform, &client.DirectoryChangesIn{Since: snap.Cursor})
	if err != nil {
		t.Fatalf("gap poll: %v", err)
	}
	if !gap.Snapshot || !gap.Reset {
		t.Fatalf("expected gap reset snapshot, got snapshot=%v reset=%v", gap.Snapshot, gap.Reset)
	}
}

// BenchmarkDirectoryChangesIdleVsFullScan compares O(1) idle incremental polls
// against O(N) full directory scans across 10K directory entities.
func BenchmarkDirectoryChangesIdlePoll(b *testing.B) {
	ctx := context.Background()
	rawDB := rolesStore(&testing.T{})
	db := WrapDirectoryTracker(rawDB)
	setEmbeddedDB(db)
	defer func() { setEmbeddedDB(rawDB) }()

	for i := 0; i < 1000; i++ {
		u := orm.New[iamschema.User](db)
		u.Owner, u.Name, u.Email = fmt.Sprintf("org%03d", i%50), fmt.Sprintf("user%05d", i), fmt.Sprintf("u%05d@x.test", i)
		u.SetId(u.Owner + "/" + u.Name)
		if err := u.CreateCtx(ctx); err != nil {
			b.Fatalf("seed user %d: %v", i, err)
		}
	}
	platform := zip.WithCaller(ctx, zip.Caller{Org: authz.AdminOrg})
	snap, err := directoryChanges(platform, &client.DirectoryChangesIn{})
	if err != nil {
		b.Fatalf("snapshot: %v", err)
	}

	b.Run("IncrementalIdle_O1", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			resp, err := directoryChanges(platform, &client.DirectoryChangesIn{Since: snap.Cursor})
			if err != nil || len(resp.Changes) != 0 {
				b.Fatalf("idle poll: %v changes=%d", err, len(resp.Changes))
			}
		}
	})

	b.Run("LegacyFullScan_ON", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			resp, err := directory(platform, nil)
			if err != nil || len(resp.Users) < 1000 {
				b.Fatalf("full scan: %v", err)
			}
		}
	})
}
