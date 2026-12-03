// Package once lets a request that may arrive twice act once.
//
// A caller that loses the answer to "do this" (a timeout, a 502, a dropped
// connection) cannot know whether it was done. Retrying blind does it twice; not
// retrying may do nothing. The Idempotency-Key header lets it retry safely, and
// this package is the one rule every surface that honours the header keeps:
//
//   - The first request under a key claims it BEFORE anything is done.
//   - A repeat with the same request is answered from what the first one made and
//     does nothing.
//   - The same key with another request is 409.
//   - A key is one org's: the claim is keyed by the org the validated principal
//     acts in, so another org sending the same key meets its own claim.
//
// A claim is released when nothing was made under it, so the same key can be tried
// again. One under which anything was made is kept: the thing is real whatever
// happens next. One whose request stopped before it recorded either (a crash, a
// restart) is never released by time, which could act twice: once it is older than
// Stale a repeat is 409 with code Stuck, telling the caller to find out whether it
// was done before sending it again under a new key.
//
// The claims live in their owner's own store, one table per owner (Schema), keyed
// by (org, kind, key). A claim keeps the BLIND INDEX of what was asked (Facts),
// never the request: what a caller sends is often personal data, and a plain hash
// of a phone number is a lookup table. What a key made is kept as its owner says:
// an id in the clear, or an answer sealed to its claim's row (New).
package once
