package tel

// once.go — a request that may arrive twice is acted on once.
//
// A browser that loses the answer to "place this call" (a timeout, a 502, a dropped
// connection) cannot know whether the carrier was dialled. Retrying blind dials a
// person twice; not retrying may dial nobody. Two things let it find out, and both
// are the caller's own to name:
//
//   - Idempotency-Key (header), the key the rest of the platform already reads
//     (studio runs, coding runs). The first request under a key claims it BEFORE the
//     carrier is asked; a repeat with the same request is answered with the call or
//     message the first made and dials nothing; the same key with another request
//     is 409. A key is one org's: the claim is keyed by the org the validated
//     principal acts in, so another org sending the same key meets its own claim.
//   - clientRef (body), a short opaque reference kept on the record and listed by
//     (?clientRef= on the list), so "was it made" is a read, not a guess.
//
// A claim is released when nothing was made under it (the carrier refused, or the
// act was not paid for), so the same key can be tried again. One that made a call
// is never released: the call is real whatever happens to our record of it.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/zap-proto/zip"
)

// refMax bounds a clientRef and a key: a handle the caller makes up, not a document.
const refMax = 128

// cleanRef trims a caller's reference and refuses one that is too long or holds a
// control character, so what is stored and listed by is what was meant.
func cleanRef(what, v string) (string, error) {
	v = strings.TrimSpace(v)
	if utf8.RuneCountInString(v) > refMax {
		return "", zip.Errorf(http.StatusBadRequest, "%s is at most %d characters", what, refMax)
	}
	for _, r := range v {
		if unicode.IsControl(r) {
			return "", zip.Errorf(http.StatusBadRequest, "%s must not contain control characters", what)
		}
	}
	return v, nil
}

// factsOf digests the request a key was first used for. Fields are length-framed
// (%q) so no two requests share a digest by shifting text between fields.
func factsOf(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		fmt.Fprintf(h, "%q\n", p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// once runs act at most once per (org, kind, key). With no key it only acts.
//
// find reads back what a key made. act does the work and answers what it made and
// that thing's id; an id with an error means the carrier took it and our record
// failed, which keeps the claim (a retry must not dial again) and says so.
func once[T any](ctx context.Context, o ops, org, kind, key, facts string,
	find func(id string) (T, bool, error), act func() (*T, string, error)) (*T, error) {
	if key == "" {
		out, _, err := act()
		return out, err
	}
	st := o.s.State.store
	c, err := st.Claim(ctx, org, kind, key, facts)
	if err != nil {
		o.s.Log.Error("tel: claim not read", "org", org, "kind", kind, "err", err)
		return nil, zip.Errorf(http.StatusServiceUnavailable, "no %s was placed: the request could not be checked, try again", kind)
	}
	switch {
	case !c.Same:
		return nil, zip.Errorf(http.StatusConflict, "this Idempotency-Key was used for another %s: send a new key for a new one", kind)
	case !c.Fresh && c.ID != "":
		prev, ok, err := find(c.ID)
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "read: %v", err)
		}
		if !ok {
			return nil, zip.Errorf(http.StatusConflict, "this %s was placed but its record is missing: look it up by its clientRef before sending it again", kind)
		}
		return &prev, nil
	case !c.Fresh:
		return nil, zip.Errorf(http.StatusConflict, "this %s is already being placed: ask again in a moment", kind)
	}
	out, id, err := act()
	if id == "" {
		if rerr := st.Release(ctx, org, kind, key); rerr != nil {
			o.s.Log.Error("tel: claim not released", "org", org, "kind", kind, "err", rerr)
		}
		return out, err
	}
	if serr := st.Settle(ctx, org, kind, key, id); serr != nil {
		o.s.Log.Error("tel: claim not settled", "org", org, "kind", kind, "id", id, "err", serr)
	}
	return out, err
}
