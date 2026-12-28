// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package iam

import (
	"context"
	"fmt"
	"math"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/iam"
	iamstore "hanzo.ai/iam/pkg/store"
	"zap-proto.io/zip"
)

// exposeVoided publishes the read the identity boundary makes of a token's
// account. Mount calls it.
func exposeVoided() {
	cloud.Plane().Post("/iam/voided",
		voided,
		zip.WithOperationID(iam.IAMVoided),
		zip.WithSummary("The time at or before which a subject's tokens are void"))
}

// voided answers for the subject it is given: the boundary asks about a token
// before anybody is a caller.
func voided(ctx context.Context, in *iam.VoidedIn) (*iam.VoidedOut, error) {
	db := DB()
	if db == nil {
		return nil, fmt.Errorf("voided: identity store not open in the process that owns it")
	}
	u, err := iamstore.GetUserBySubject(ctx, db, in.Subject)
	if err != nil {
		return nil, fmt.Errorf("voided: %w", err)
	}
	switch {
	case u == nil:
		return &iam.VoidedOut{}, nil
	case u.IsForbidden || u.IsDeleted:
		return &iam.VoidedOut{Found: true, Before: math.MaxInt64}, nil
	}
	return &iam.VoidedOut{Found: true, Before: u.Epoch}, nil
}
