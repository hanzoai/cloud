package iam

import (
	"context"
	"fmt"
	"strings"

	"zap-proto.io/zip"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	iamstore "hanzo.ai/iam/pkg/store"
)

// exposeStanding publishes what a subject is in the caller's org. Mount calls it.
func exposeStanding() {
	cloud.Plane().Post("/iam/standing", standing,
		zip.WithOperationID(client.IAMStanding),
		zip.WithSummary("Whether a subject is still a member of the caller's org, and with what role"))
}

// standing answers for the caller's org alone, from the same memberships a token
// is minted with. Nobody held, deleted, barred from sign-in or outside the org is
// a member.
func standing(ctx context.Context, in *client.SubjectIn) (*client.MemberStanding, error) {
	org := cloud.Who(ctx).Org
	if org == "" {
		return nil, zip.ErrForbidden("standing: org required")
	}
	db := DB()
	if db == nil {
		return nil, fmt.Errorf("standing: identity store not open in the process that owns it")
	}
	u, err := iamstore.GetUserBySubject(ctx, db, strings.TrimSpace(in.Subject))
	if err != nil {
		return nil, fmt.Errorf("standing: %w", err)
	}
	if u == nil || u.IsDeleted || u.IsForbidden {
		return &client.MemberStanding{}, nil
	}
	refs, err := iamstore.MemberOrgRefs(ctx, db, u)
	if err != nil {
		return nil, fmt.Errorf("standing: %w", err)
	}
	for _, ref := range refs {
		if ref.Org != org {
			continue
		}
		role := strings.ToLower(strings.TrimSpace(string(ref.Role)))
		if role == "" {
			role = "member"
		}
		return &client.MemberStanding{Member: true, Role: role, Email: u.Email, Name: u.Name}, nil
	}
	return &client.MemberStanding{}, nil
}
