// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.

package projects

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// keyOverlap is how long a rotated key still records: the time to ship a site
// that carries the new one.
const keyOverlap = 24 * time.Hour

// projectsKey is a project's ingest key after it was replaced.
type projectsKey struct {
	// Key is the new publishable ingest key.
	Key string `json:"key"`
	// PreviousUntil is when the replaced key stops working, in unix seconds.
	// Absent when it already has.
	PreviousUntil int64 `json:"previousUntil,omitempty"`
}

// Rotates a project's publishable ingest key. The new key works at once and the
// old one for 24 more hours, so redeploy the site within that time. An owner or
// admin of the organization only.
func (o ops) rotateKey(ctx context.Context, in *projectsRef) (*projectsKey, error) {
	return o.replaceKey(ctx, in.Slug, time.Now().Add(keyOverlap).Unix())
}

// Revokes a project's publishable ingest key, and one still in its rotation
// overlap. Both are refused at once and for good; a new key is issued. An owner
// or admin of the organization only.
func (o ops) revokeKey(ctx context.Context, in *projectsRef) (*projectsKey, error) {
	return o.replaceKey(ctx, in.Slug, 0)
}

func (o ops) replaceKey(ctx context.Context, slug string, until int64) (*projectsKey, error) {
	_, org, err := o.callerOf(ctx)
	if err != nil {
		return nil, err
	}
	if !cloud.Admin.Admits(cloud.AuthorityIn(ctx)) {
		return nil, zip.ErrForbidden("only an owner or admin of the organization may replace a project's key")
	}
	key, err := mintKey()
	if err != nil {
		return nil, zip.ErrInternal("could not mint a key")
	}
	err = o.s.State.store.RotateKey(ctx, org, slugOf(slug), key, until)
	if errors.Is(err, errNotFound) {
		return nil, zip.ErrNotFound("project not found")
	}
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "%v", err)
	}
	return &projectsKey{Key: key, PreviousUntil: until}, nil
}

// RotateKey gives (org,slug) a new ingest key. The one it replaces still
// resolves until the given time (unix seconds); zero ends it at once, and any
// older one with it. A replaced key is never issued again.
func (s *Store) RotateKey(ctx context.Context, org, slug, fresh string, until int64) error {
	stmt := `UPDATE projects SET prior_key=key, prior_until=$1, key=$2 WHERE org=$3 AND slug=$4`
	if until == 0 {
		stmt = `UPDATE projects SET prior_key='', prior_until=$1, key=$2 WHERE org=$3 AND slug=$4`
	}
	res, err := s.db.ExecContext(ctx, stmt, until, fresh, org, slug)
	if err != nil {
		return fmt.Errorf("rotate key: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errNotFound
	}
	return nil
}
