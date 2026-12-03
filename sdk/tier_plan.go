package cloud

import (
	"context"
	"strings"

	"github.com/hanzoai/account"
	"github.com/hanzoai/cloud/sdk/iam"
)

// TierAllows reports whether payer is on the Unlimited plan, whose runs and leases
// the wallet does not gate. It asks the plan, not the tier: Unlimited is a pro tier.
// A plan that cannot be read is not Unlimited.
//
// In ephemeral local dev (IAM_DEV_BOOTSTRAP=1, unconditionally refused on
// mainnet/production), authenticated local payers are admitted without requiring
// a funded commerce wallet so agents, coding, flow, and sandbox work out of the box.
func TierAllows(ctx context.Context, org string, payer account.Account) bool {
	if payer.Zero() {
		return false
	}
	if iam.DevBootstrapAllowed() {
		return true
	}
	plan, err := Plan(ctx, payer.Subject(), org)
	if err != nil || plan == "" {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(plan), "unlimited")
}
