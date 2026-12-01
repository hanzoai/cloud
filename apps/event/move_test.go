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

// move_test.go — the copy that carries a project's history to another org, held to
// the three properties that make it safe to run twice and safe to ask for.
//
//	IT BINDS WHAT IT IS GIVEN. The source, the destination and the product reach
//	the warehouse as placeholders, in the order the statement reads them.
//	IT ONLY ADDS. The statement is an INSERT … SELECT guarded by an anti-join, and
//	a call that finds nothing missing sends no statement at all.
//	IT WRITES WHERE IT ACTS. A call that acts for any org but the destination, or
//	that names the same org twice, or leaves a field out, writes nothing.

import (
	"context"
	"reflect"
	"strings"
	"testing"

	planeops "github.com/hanzoai/cloud/client"
	"github.com/zap-proto/zip"
)

// fakeMove substitutes the warehouse for one test: the count the store would answer
// and every statement the copy sent.
type fakeMove struct {
	missing  any
	counted  [][]any
	executed []string
	args     [][]any
}

func moveWarehouse(t *testing.T, missing any) *fakeMove {
	t.Helper()
	f := &fakeMove{missing: missing}
	stopSink()
	origReady, origQuery, origExec := warehouseReady, warehouseQuery, warehouseExec
	warehouseReady = func() bool { return true }
	warehouseQuery = func(_ context.Context, _ string, args ...any) ([]map[string]any, error) {
		f.counted = append(f.counted, args)
		return []map[string]any{{"n": f.missing}}, nil
	}
	warehouseExec = func(_ context.Context, stmt string, args ...any) error {
		f.executed = append(f.executed, stmt)
		f.args = append(f.args, args)
		return nil
	}
	t.Cleanup(func() { warehouseReady, warehouseQuery, warehouseExec = origReady, origQuery, origExec })
	return f
}

func TestMoveStatementBindsFromToAndProduct(t *testing.T) {
	f := moveWarehouse(t, uint64(7))

	out, err := planeMove(asPeer("dest"), &planeops.EventMoveIn{From: "src", To: "dest", Product: "carbondistrict-ie"})
	if err != nil {
		t.Fatalf("planeMove: %v", err)
	}
	if out.Copied != 7 {
		t.Fatalf("copied %d, want the 7 the warehouse counted missing", out.Copied)
	}
	if len(f.executed) != 1 {
		t.Fatalf("%d statements sent, want exactly one copy", len(f.executed))
	}
	stmt := f.executed[0]
	for _, want := range []string{
		"INSERT INTO " + factTable + " (",
		"ingested_at) SELECT ?, signal,",
		"FROM " + factTable + " WHERE org = ? AND product = ?",
		"(signal, id) NOT IN (SELECT signal, id FROM " + factTable + " WHERE org = ? AND product = ?)",
	} {
		if !strings.Contains(stmt, want) {
			t.Errorf("statement lacks %q:\n%s", want, stmt)
		}
	}
	if got, want := f.args[0], []any{"dest", "src", "carbondistrict-ie", "dest", "carbondistrict-ie"}; !reflect.DeepEqual(got, want) {
		t.Errorf("copy bound %v, want %v (destination, source, product, then the anti-join's pair)", got, want)
	}
	if got, want := f.counted[0], []any{"src", "carbondistrict-ie", "dest", "carbondistrict-ie"}; !reflect.DeepEqual(got, want) {
		t.Errorf("count bound %v, want %v", got, want)
	}
	if strings.Count(stmt, "?") != 5 {
		t.Errorf("statement has %d placeholders, want 5", strings.Count(stmt, "?"))
	}
}

func TestMoveAgainCopiesNothing(t *testing.T) {
	f := moveWarehouse(t, uint64(0))

	out, err := planeMove(asPeer("dest"), &planeops.EventMoveIn{From: "src", To: "dest", Product: "p"})
	if err != nil {
		t.Fatalf("planeMove: %v", err)
	}
	if out.Copied != 0 || len(f.executed) != 0 {
		t.Fatalf("copied %d with %d statements, want nothing when nothing is missing", out.Copied, len(f.executed))
	}
}

func TestMoveRefusesWhatItCannotPlaceSafely(t *testing.T) {
	cases := []struct {
		name   string
		ctx    context.Context
		in     planeops.EventMoveIn
		status int
	}{
		{"no source", asPeer("dest"), planeops.EventMoveIn{To: "dest", Product: "p"}, 400},
		{"no destination", asPeer("dest"), planeops.EventMoveIn{From: "src", Product: "p"}, 400},
		{"no product", asPeer("dest"), planeops.EventMoveIn{From: "src", To: "dest"}, 400},
		{"same org", asPeer("dest"), planeops.EventMoveIn{From: "dest", To: "dest", Product: "p"}, 400},
		{"acting for the source", asPeer("src"), planeops.EventMoveIn{From: "src", To: "dest", Product: "p"}, 403},
		{"acting for a third org", asPeer("other"), planeops.EventMoveIn{From: "src", To: "dest", Product: "p"}, 403},
		{"acting for no org", context.Background(), planeops.EventMoveIn{From: "src", To: "dest", Product: "p"}, 403},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := moveWarehouse(t, uint64(3))
			_, err := planeMove(c.ctx, &c.in)
			he, ok := err.(*zip.HTTPError)
			if !ok || he.Status != c.status {
				t.Fatalf("err %v, want a %d", err, c.status)
			}
			if len(f.counted)+len(f.executed) != 0 {
				t.Fatalf("a refused move still reached the warehouse")
			}
		})
	}
}
