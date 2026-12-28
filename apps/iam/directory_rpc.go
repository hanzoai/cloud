// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package iam

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"hanzo.ai/authz"
	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/iam/pkg/model"
	iamschema "hanzo.ai/iam/pkg/schema"
	"hanzo.ai/orm"
	"zap-proto.io/zip"
)

// exposeDirectory publishes the directory read and incremental change feed. Mount calls it.
func exposeDirectory() {
	cloud.Plane().Post("/iam/directory",
		directory,
		zip.WithOperationID(client.IAMDirectory),
		zip.WithSummary("Every org and person, as the operator console lists them"))
	cloud.Plane().Post("/iam/directory/changes",
		directoryChanges,
		zip.WithOperationID(client.IAMDirectoryChanges),
		zip.WithSummary("Incremental versioned directory changes after a cursor, or an initial snapshot"))
}

// directory answers with every organization and every live account in the
// identity store, each projected to what a directory row shows. An account
// carries its type and tag, so the console keeps the people and drops the rest.
//
// It is the source the operator console's read model is built from. The console
// used to ask IAM one question per org on every page it drew, which cost a round
// trip per row and a scan of the store per round trip; this is one read of each
// kind, made in the process that owns the store, a few times a minute.
//
// The platform alone may ask. It is every tenant at once, so an org-scoped
// caller, whose tenancy the whole identity store is keyed on, is refused.
//
// The projection carries no credential column: a password hash, a key or an MFA
// secret has no place on a wire whose purpose is a list.
func directory(ctx context.Context, _ *cloud.Unit) (*client.Directory, error) {
	if cloud.Who(ctx).Org != authz.AdminOrg {
		return nil, zip.ErrForbidden("directory: the platform reads it")
	}
	db := DB()
	if db == nil {
		return nil, unread("open", errIAMStoreUnavailable)
	}
	orgs, err := orm.TypedQuery[model.Organization](db).Filter("Owner=", authz.AdminOrg).GetAll(ctx)
	if err != nil {
		return nil, unread("orgs", err)
	}
	users, err := orm.TypedQuery[model.User](db).GetAll(ctx)
	if err != nil {
		return nil, unread("users", err)
	}
	grants, err := orm.TypedQuery[iamschema.Membership](db).GetAll(ctx)
	if err != nil {
		return nil, unread("members", err)
	}
	out := &client.Directory{
		Orgs:    make([]client.DirectoryOrg, 0, len(orgs)),
		Users:   make([]client.DirectoryUser, 0, len(users)),
		Members: make([]client.DirectoryMember, 0, len(grants)),
	}
	for _, o := range orgs {
		if o == nil || o.Name == "" {
			continue
		}
		out.Orgs = append(out.Orgs, client.DirectoryOrg{Name: o.Name, Display: o.DisplayName, Created: o.CreatedTime})
	}
	for _, u := range users {
		if u == nil || u.IsDeleted || u.Name == "" {
			continue
		}
		out.Users = append(out.Users, client.DirectoryUser{
			ID: u.Id, Owner: u.Owner, Name: u.Name, Email: u.Email, Verified: u.EmailVerified, Display: u.DisplayName, Type: u.Type, Tag: u.Tag,
			Created: u.CreatedTime, LastSignin: u.LastSigninTime, Admin: u.IsAdmin, Forbidden: u.IsForbidden,
		})
	}
	// A person's grant anywhere in an org makes them its member; a team's grant names
	// no person here.
	seen := map[client.DirectoryMember]bool{}
	for _, g := range grants {
		if g == nil || g.User == "" || g.Org == "" {
			continue
		}
		m := client.DirectoryMember{User: g.User, Org: g.Org, Role: g.Role}
		if !seen[m] {
			seen[m] = true
			out.Members = append(out.Members, m)
		}
	}
	return out, nil
}

// directoryChanges serves O(changed) incremental updates after in.Since, or an
// authoritative snapshot when in.Since is empty, invalid, or older than the
// retained change-log floor (gap detection -> Reset=true).
//
// Platform-only: org-scoped callers are refused identically to directory().
func directoryChanges(ctx context.Context, in *client.DirectoryChangesIn) (*client.DirectoryChanges, error) {
	if cloud.Who(ctx).Org != authz.AdminOrg {
		return nil, zip.ErrForbidden("directory: the platform reads it")
	}
	db := DB()
	if db == nil {
		return nil, unread("open", errIAMStoreUnavailable)
	}
	var since string
	limit := dirDefaultLimit
	if in != nil {
		since = in.Since
		if in.Limit > 0 {
			limit = in.Limit
		}
	}
	if limit > dirMaxLimit {
		limit = dirMaxLimit
	}

	// Empty cursor -> initial authoritative snapshot.
	// Invalid cursor or cursor behind retention floor -> gap reset snapshot.
	needSnapshot := since == ""
	reset := false
	if !needSnapshot {
		if !isValidDirectoryCursor(since) {
			needSnapshot = true
			reset = true
		} else {
			minCur, err := readRetentionMin(ctx, db)
			if err != nil {
				return nil, unread("retention floor", err)
			}
			if minCur != "" && since <= minCur {
				needSnapshot = true
				reset = true
			}
		}
	}

	if needSnapshot {
		// Capture any already-committed change cursor BEFORE scanning the snapshot
		// so writes occurring concurrently with or after the scan sort strictly after it.
		floor := snapshotCursorFloor(time.Now().UTC().Add(-dirClockLookback))
		cursor := snapshotCursorFloor(time.Now().UTC())
		q, err := walk(db.Query(dirChangeKind), floor)
		if err != nil {
			return nil, unread("change log", err)
		}
		var docs []*dirChangeDoc
		keys, err := q.Limit(dirMaxLimit).GetAll(ctx, &docs)
		if err != nil && !orm.IsNotFound(err) {
			return nil, unread("change log", err)
		}
		if len(keys) > 0 {
			if last := keys[len(keys)-1].StringID(); last > cursor {
				cursor = last
			}
		}
		snap, err := directory(ctx, nil)
		if err != nil {
			return nil, err
		}
		return &client.DirectoryChanges{
			Cursor:   cursor,
			Snapshot: true,
			Reset:    reset,
			Orgs:     snap.Orgs,
			Users:    snap.Users,
			Members:  snap.Members,
		}, nil
	}

	// Incremental path: indexed primary-key range scan on iam_dir_change (O(changed)).
	// When idle (0 changes), this returns 0 rows without touching users/orgs/memberships.
	q, err := walk(db.Query(dirChangeKind), since)
	if err != nil {
		return nil, unread("change log", err)
	}
	var docs []*dirChangeDoc
	keys, err := q.Limit(limit+1).GetAll(ctx, &docs)
	if err != nil && !orm.IsNotFound(err) {
		return nil, unread("change log", err)
	}
	hasMore := len(docs) > limit
	if hasMore {
		docs = docs[:limit]
		keys = keys[:limit]
	}
	out := &client.DirectoryChanges{
		Cursor:  since,
		HasMore: hasMore,
		Changes: make([]client.DirectoryChange, 0, len(docs)),
	}
	for i, d := range docs {
		if d == nil {
			continue
		}
		cur := d.Cursor
		if cur == "" && i < len(keys) && keys[i] != nil {
			cur = keys[i].StringID()
		}
		if cur > out.Cursor {
			out.Cursor = cur
		}
		out.Changes = append(out.Changes, client.DirectoryChange{
			Cursor: cur,
			Kind:   d.Kind,
			Op:     d.Op,
			Key:    d.Key,
			Org:    d.Org,
			User:   d.User,
			Member: d.Member,
		})
	}
	return out, nil
}

// walk is q in key order from the key after id. A query that walks itself does,
// and any other is walked by orm.
func walk(q orm.Query, id string) (orm.Query, error) {
	if w, ok := q.(interface {
		After(string) (orm.Query, error)
	}); ok {
		return w.After(id)
	}
	return orm.After(q, id)
}

var (
	unreadMu   sync.Mutex
	unreadLast time.Time
)

// unread answers a directory read the store did not serve with 503, so the
// caller keeps its cursor and asks again. It is logged once a minute.
func unread(what string, err error) error {
	unreadMu.Lock()
	log := time.Since(unreadLast) >= time.Minute
	if log {
		unreadLast = time.Now()
	}
	unreadMu.Unlock()
	if log {
		slog.Error("iam: the directory could not be read", "reading", what, "err", err)
	}
	return zip.Errorf(http.StatusServiceUnavailable, "directory: the identity store could not be read")
}
