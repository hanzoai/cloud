package tel

// once.go — a request that may arrive twice is acted on once.
//
// A browser that loses the answer to "place this call" (a timeout, a 502, a dropped
// connection) cannot know whether the carrier was dialled. Retrying blind dials a
// person twice; not retrying may dial nobody. Two things let it find out, and both
// are the caller's own to name:
//
//   - Idempotency-Key (header), the key the rest of the platform already reads
//     (studio runs, coding runs, notify sends). The first request under a key claims
//     it BEFORE the carrier is asked; a repeat with the same request is answered with
//     the call or message the first made and dials nothing; the same key with another
//     request is 409. The rule is sdk/once's, kept in tel_keys (store.go).
//   - clientRef (body), a short opaque reference kept on the record and listed by
//     (?clientRef= on the list), so "was it made" is a read, not a guess.
//
// A claim is released when nothing was made under it (the carrier refused, or the
// act was not paid for), so the same key can be tried again. One that made a call
// is never released: the call is real whatever happens to our record of it.

import (
	"context"
	"net/http"

	"github.com/hanzoai/cloud/sdk/once"
	"github.com/zap-proto/zip"
)

// keyed runs act at most once per (org, kind, key). With no key it only acts.
//
// find reads back what a key made. act does the work and answers what it made and
// that thing's id; an id with an error means the carrier took it and our record
// failed, which keeps the claim (a retry must not dial again) and says so.
func keyed[T any](ctx context.Context, o ops, org, kind, key, facts string,
	find func(id string) (T, bool, error), act func() (*T, string, error)) (*T, error) {
	return once.Do(ctx, o.s.State.store.keys, once.Act{Kind: kind, Done: "placed"}, org, key, facts,
		func(id string) (*T, error) {
			prev, ok, err := find(id)
			if err != nil {
				return nil, zip.Errorf(http.StatusInternalServerError, "read: %v", err)
			}
			if !ok {
				return nil, zip.Errorf(http.StatusConflict, "this %s was placed but its record is missing: look it up by its clientRef before sending it again", kind)
			}
			return &prev, nil
		}, act)
}
