// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package iam

import (
	"context"

	"hanzo.ai/cloud/sdk/plane"
)

// IAMVoided answers, for a token's subject, the time at or before which its
// tokens are void: the account's epoch (schema.User.Epoch), and every time for
// an account that is forbidden or marked deleted.
const IAMVoided = "iam_voided"

// VoidedIn names a token's subject, its `sub`.
type VoidedIn struct {
	Subject string `json:"subject"`
}

// VoidedOut is what IAM holds for a subject. Found is false where no account
// answers to it, as for an application's own token. Before is Unix seconds; a
// token issued at or before it is void, and 0 voids nothing.
type VoidedOut struct {
	Found  bool  `json:"found"`
	Before int64 `json:"before"`
}

// Voided asks IAM about subject.
func Voided(ctx context.Context, subject string) (*VoidedOut, error) {
	return plane.Call[VoidedIn, VoidedOut](ctx, "iam", IAMVoided, &VoidedIn{Subject: subject})
}
