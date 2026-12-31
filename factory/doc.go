// Package factory is the client for the deployment's Hanzo Factory — the Hanzo
// Factory instance (factory.hanzo.ai beside api.hanzo.ai) that holds the
// estate's issues and milestones.
//
// It exists because those work items have ONE home. Hanzo Factory is where an issue
// is filed, labelled, assigned and closed; a second copy in another store would
// be a second answer to "what is the state of this work", and the two would
// drift. So nothing here mirrors or writes through to a local table: every read
// is a read OF Hanzo Factory, and every write is a write TO it.
//
// The one thing held between a read and the next is a bounded STALENESS WINDOW
// on the two list endpoints that cost seconds rather than milliseconds — see
// cache.go, which states why that is not the drifting copy this paragraph
// refuses, and why its key must carry the actor. No write is cached, and a
// cached answer is only ever replaced by Hanzo Factory's own.
//
// # The wire
//
// Hanzo Factory answers its REST API at /v1 — NOT /api/v1, which 404s. That is the
// one fact most likely to be mis-remembered from upstream documentation, so it
// is stated once, here, as [API], and never spelled again.
//
// # The two credentials, and why there is only one
//
// A caller of this package is a REQUEST from a user, but the credential is the
// DEPLOYMENT's: its own Hanzo IAM identity, the pod's projected assertion
// exchanged at IAM for a short-lived JWT carrying [Scope] (source.go). No Factory
// token is stored, in KMS, an env file or a browser, and no per-user grant is held
// in custody. What the JWT may do is Hanzo Factory's to enforce: the token's scope,
// narrowed to the account its subject names.
//
// One token would ordinarily mean one identity, and therefore one permission
// set — the machine's — applied to every user's request. That is the trap, and
// [Client.As] is the way out: Hanzo Factory's Sudo lets an authorized token ACT AS a
// named user, and it DROPS PRIVILEGE to that user rather than merely relabelling
// the actor. Measured against this deployment's Factory:
//
//	token alone,          GET /v1/repos/hanzo-private/patents  → 200
//	token + Sudo: deploy, GET /v1/repos/hanzo-private/patents  → 404
//	anonymous,            GET /v1/repos/hanzo-private/patents  → 404
//
// The sudoed request is byte-identical to the anonymous one: Hanzo Factory's own
// ACL, not this client's good intentions, decided what came back. That is what
// makes one credential safe to hold. It also makes a write ATTRIBUTABLE — the
// issue's actor is the human, not a shared bot — which is the audit property a
// shared machine identity otherwise destroys.
//
// # Fail closed
//
// Sudo is not optional on a user-facing call and there is no "unsudoed
// fallback": [Client.As] with an empty login returns a client whose every call
// refuses ([ErrNoActor]), because falling back to the raw machine token on a
// missing actor is exactly the escalation this design exists to prevent. A
// login Hanzo Factory does not know 404s, which surfaces as [ErrUnknownActor]
// rather than an empty result — an empty board and "you have no Factory account"
// are different answers and must not be spelled the same way.
package factory
