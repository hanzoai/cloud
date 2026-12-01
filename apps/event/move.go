// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package event

// move.go — one product's facts, copied from one org's partition into another's.
//
// A project key stamps the project's slug into the product column of every fact it
// admits, so (org, product) selects exactly one project's history. When the
// projects app re-homes a project it asks here, over the plane, to bring that
// history along. The copy ONLY ADDS: the source rows stay, and a fact the
// destination already holds is skipped, so the same call twice inserts nothing and
// the materialized views over event.fact count each fact once.

import (
	"context"
	"strings"

	planeops "github.com/hanzoai/cloud/client"
	"github.com/hanzoai/cloud/sdk"
	"github.com/zap-proto/zip"
)

// exposeMove publishes the op. build calls it.
func exposeMove() {
	cloud.Plane().Post("/event/move", planeMove,
		zip.WithOperationID(planeops.EventMove),
		zip.WithSummary("Copy one product's facts from one org's event plane into the calling org's"))
}

// missing is the predicate both statements share: the source's facts under the
// product that the destination does not hold yet. A fact is the same fact when its
// signal and id match, which is what the warehouse keeps one row per (the id is
// the emitter's own, and the fact keeps it across the copy).
const missing = ` WHERE org = ? AND product = ? AND (signal, id) NOT IN (` +
	`SELECT signal, id FROM ` + factTable + ` WHERE org = ? AND product = ?)`

// copyStatement renders the copy: every column of the fact, read from the source's
// row, with org replaced by a placeholder for the destination. ingested_at travels
// with the row so the copy expires when the original would, instead of living a
// fresh retention period from the day of the move.
func copyStatement() string {
	into := make([]string, 0, len(factColumns)+1)
	from := make([]string, 0, len(factColumns)+1)
	for _, c := range factColumns {
		into = append(into, c)
		if c == "org" {
			c = "?"
		}
		from = append(from, c)
	}
	into, from = append(into, "ingested_at"), append(from, "ingested_at")
	return "INSERT INTO " + factTable + " (" + strings.Join(into, ", ") + ")" +
		" SELECT " + strings.Join(from, ", ") + " FROM " + factTable + missing
}

// countStatement counts what copyStatement is about to add.
const countStatement = "SELECT count() AS n FROM " + factTable + missing

// Copies one product's facts from the source org's partition into the org the call
// acts for, and answers how many it added.
//
// The org the call acts for IS the destination: a call that names any other is
// refused, so a peer can only write into the partition it is acting in, which is
// the plane's rule for every write. The source is named in the body because it is
// what the caller read, never what the caller may choose to write. A repeat call
// copies what has arrived at the source since, and nothing else.
//
// A named handler, not a closure, so zipdoc can lift this prose into the registry.
func planeMove(ctx context.Context, in *planeops.EventMoveIn) (*planeops.EventMoved, error) {
	from, to, product := strings.TrimSpace(in.From), strings.TrimSpace(in.To), strings.TrimSpace(in.Product)
	switch {
	case from == "" || to == "" || product == "":
		return nil, zip.ErrBadRequest("move: from, to and product are all required")
	case from == to:
		return nil, zip.ErrBadRequest("move: the source and the destination are the same org")
	case strings.TrimSpace(cloud.Who(ctx).Org) != to:
		return nil, zip.ErrForbidden("move: the call must act for the destination org")
	}
	if err := requireDatastore(ctx); err != nil {
		return nil, err
	}
	args := []any{from, product, to, product}
	rows, err := warehouseQuery(ctx, countStatement, args...)
	if err != nil {
		return nil, warehouseErr("move", err)
	}
	var n int64
	if len(rows) > 0 {
		n = aInt64(rows[0]["n"])
	}
	if n == 0 {
		return &planeops.EventMoved{}, nil
	}
	if err := warehouseExec(ctx, copyStatement(), append([]any{to}, args...)...); err != nil {
		return nil, warehouseErr("move", err)
	}
	return &planeops.EventMoved{Copied: int(n)}, nil
}
