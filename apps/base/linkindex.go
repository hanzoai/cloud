// Copyright (C) 2020-2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package base

// linkindex.go — what a signed-out request is checked against before anything
// of an org is touched: the hash of each grant's token, when it expires and
// whether it was revoked. One small store in the system namespace, read by every
// pod (apps/dataroom keeps its share links the same way).

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/namespace"
)

// linkIndexSubsystem names the store; manifest.SQLStores lists it.
const linkIndexSubsystem = "base_link_index"

// indexWithin bounds one statement: a database that does not answer is a
// refusal, not a wait.
const indexWithin = 10 * time.Second

type linkIndex struct{ db *sql.DB }

func openLinkIndex(dataDir string) (*linkIndex, error) {
	return locus.Use(context.Background(), nil, namespace.System(), linkIndexSubsystem, dataDir, func(db *sql.DB) (*linkIndex, error) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := dialect.Of(db).Migrate(ctx, db, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS base_links (
  org     TEXT NOT NULL,
  id      TEXT NOT NULL,
  hash    TEXT NOT NULL,
  expires BIGINT NOT NULL,
  revoked BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (org, id)
);`)
			return err
		}); err != nil {
			return nil, fmt.Errorf("base: init link index: %w", err)
		}
		return &linkIndex{db: db}, nil
	})
}

func (x *linkIndex) put(ctx context.Context, org, id, hash string, expires time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, indexWithin)
	defer cancel()
	_, err := x.db.ExecContext(ctx, `INSERT INTO base_links (org, id, hash, expires) VALUES ($1, $2, $3, $4)`,
		org, id, hash, expires.Unix())
	return err
}

func (x *linkIndex) revoke(ctx context.Context, org, id string) error {
	ctx, cancel := context.WithTimeout(ctx, indexWithin)
	defer cancel()
	_, err := x.db.ExecContext(ctx, `UPDATE base_links SET revoked = 1 WHERE org = $1 AND id = $2`, org, id)
	return err
}

// held is a grant as the index knows it. No grant is the zero value, which
// matches no token and is long expired.
type held struct {
	hash    string
	expires int64
	revoked bool
}

func (x *linkIndex) get(ctx context.Context, org, id string) (held, error) {
	ctx, cancel := context.WithTimeout(ctx, indexWithin)
	defer cancel()
	var h held
	var revoked int64
	err := x.db.QueryRowContext(ctx, `SELECT hash, expires, revoked FROM base_links WHERE org = $1 AND id = $2`, org, id).
		Scan(&h.hash, &h.expires, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return held{}, nil
	}
	h.revoked = revoked != 0
	return h, err
}

func (x *linkIndex) Close() error { return x.db.Close() }
