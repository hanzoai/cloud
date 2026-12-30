// Copyright © 2026 Hanzo AI. MIT License.

// activeplan.go answers the subscription paywall's ONE question: does org X hold a
// LIVE PAID plan? It is the commerce "active-subscription check" — the tier sibling of
// CheckEntitlement (per-product license). CheckEntitlement deliberately cannot answer
// this: it filters Status=Active ONLY (a TRIALING subscriber would be mis-read as
// unentitled) and it is scoped to a single product id, whereas the paywall gates on the
// PLAN TIER regardless of product. So ActivePaidPlan is a distinct read over the SAME
// org resolver + subscription store, counting ACTIVE *and* TRIALING subscriptions and
// classifying each on the plan row the subscription itself recorded (plan.Paid) — the
// record of what the customer bought, which outlives the catalog's for-sale list.
//
// It is an OPTIONAL capability on the in-process client (not on the narrow
// client.CommerceClient interface): the paywall (routers.PlanChecker) resolves it by
// type-assertion, mirroring types.ModelLister. A commerce build that cannot answer
// (split-deploy ZAP client, disabled stub) simply does not implement it, and the
// paywall reads the subscription leg as unresolved.

package commerce

import (
	"context"
	"fmt"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/plan"
	commerceengine "hanzo.ai/commerce/billing/engine"
	"hanzo.ai/commerce/datastore"
	"hanzo.ai/commerce/models/subscription"
)

// ActivePaidPlan reports whether org `orgID` holds a LIVE PAID Hanzo plan — the paywall's
// admit signal — and the resolved tier slug. "Live paid" = an ACTIVE or TRIALING,
// unexpired subscription on a cloud account tier that costs money. A tier RETIRED from
// the catalog still counts: the customer is still being charged for it. Money-safety
// mirrors CheckEntitlement: it NEVER fabricates a grant, and any machinery it cannot
// resolve returns an ERROR, which the paywall reads as unresolved rather than as "no
// plan".
//
//   - (tier, true,  nil) — a live paid subscription exists (tier is its plan slug).
//   - ("",   false, nil) — resolution succeeded, but NO live paid subscription: the
//     definitive "no plan" answer the paywall turns into a 402.
//   - (_,    _,     err) — commerce not co-resident, org unresolvable, subscription query
//     error, or a plan row that cannot classify itself: unresolved at the paywall.
func (c *inProcessClient) ActivePaidPlan(ctx context.Context, orgID string) (string, bool, error) {
	slug, paid, err := c.OwnPaidPlan(ctx, orgID)
	if err != nil || paid {
		return slug, paid, err
	}

	// The org holds no plan of its own. A plan link lends it the plan of another account
	// (planlink.go); a lapsed source, or no link, is the same definitive "no plan".
	lent, ok, err := borrowed(ctx, strings.TrimSpace(orgID))
	if err != nil {
		return "", false, fmt.Errorf("commerce.ActivePaidPlan: plan link for org %q: %w", orgID, err)
	}
	if ok {
		return lent.Plan, true, nil
	}
	return "", false, nil
}

// OwnPaidPlan is the live paid plan org's OWN subscriptions hold, never one it borrows
// through a plan link; its three answers are ActivePaidPlan's. ActivePaidPlan is what
// the org is SERVED as, and every gate reads it; this is what the org PAYS for, and a
// surface that records a claim of money against an org's plan reads it (marketing's
// promotions): a borrowed plan is paid for by the account that lends it.
func (c *inProcessClient) OwnPaidPlan(ctx context.Context, orgID string) (string, bool, error) {
	orgID = strings.TrimSpace(orgID)
	if orgID == "" {
		return "", false, fmt.Errorf("commerce.OwnPaidPlan: empty orgID")
	}
	e := c.resolve()
	if e == nil || e.App() == nil {
		// Commerce not co-resident / not booted — the subscription store is unreadable,
		// so the plan cannot be verified. Never fabricate.
		return "", false, fmt.Errorf("commerce.OwnPaidPlan: commerce not co-resident; cannot verify plan (org=%s)", orgID)
	}
	return ownPaidPlan(ctx, orgID)
}

// ownPaidPlan is the org's own live paid plan, from its own subscriptions alone: what
// ActivePaidPlan answers before it consults a link. Its three answers are that method's.
func ownPaidPlan(ctx context.Context, orgID string) (string, bool, error) {
	// Resolve org → its datastore namespace via commerce's OWN canonical resolver — the
	// SAME binding CheckEntitlement + the money path use, so the read is derived from a
	// real commerce Organization record and can never cross orgs.
	o, err := resolveOrg(ctx, orgID)
	if err != nil {
		return "", false, fmt.Errorf("commerce.ActivePaidPlan: resolve org %q: %w", orgID, err)
	}

	// Load every subscription in the org's namespace (the namespace IS the org boundary).
	// Unlike CheckEntitlement's Status=Active filter, we scan them all and keep ACTIVE OR
	// TRIALING here — the owner's cut counts a trial as a live plan.
	ds := datastore.New(o.Namespaced(ctx))
	var subs []*subscription.Subscription
	if _, err := subscription.Query(ds).GetAll(&subs); err != nil {
		return "", false, fmt.Errorf("commerce.ActivePaidPlan: query subscriptions for org %q: %w", orgID, err)
	}

	now := time.Now()
	unclassified := ""
	for _, s := range subs {
		if s == nil {
			continue
		}
		if !liveStatus(s.Status) || commerceengine.Over(s, now) {
			continue // only ACTIVE or TRIALING grants; ended/PAST_DUE/CANCELED/UNPAID do not.
		}
		if strings.EqualFold(strings.TrimSpace(s.ProviderType), "bundle") {
			continue
		}
		if s.Status == subscription.Trialing {
			if s.TrialStart.IsZero() || s.TrialEnd.IsZero() || !s.TrialEnd.After(now) || s.TrialEnd.Sub(s.TrialStart) > trialMostWindow {
				continue
			}
		} else if !s.PeriodEnd.IsZero() && !s.PeriodEnd.After(now) {
			continue // period elapsed despite the status — never grant on it.
		}
		slug := strings.TrimSpace(s.Plan.Slug)
		if slug == "" {
			continue // no resolvable plan tier on this sub — cannot classify it.
		}
		// Classify on the plan row THIS SUBSCRIPTION recorded — the snapshot commerce
		// froze at subscribe time (billing/engine.StartSubscription: sub.Plan = *p) and
		// deliberately keeps resolvable after a tier is retired. Asking the for-sale
		// catalog instead denies every subscriber whose tier has since been retired:
		// they still pay, the catalog just no longer sells what they bought.
		if strings.TrimSpace(s.Plan.Category) == "" {
			// The row cannot classify itself — broken machinery, not a "no". Remember
			// it and keep looking; if nothing else grants, this becomes an unresolved
			// error rather than a silent denial.
			unclassified = slug
			continue
		}
		if !plan.Paid(plan.Tier{
			Category:     s.Plan.Category,
			Price:        int64(s.Plan.Price),
			ContactSales: s.Plan.ContactSales,
		}) {
			continue
		}
		if s.Status == subscription.Active {
			paid, err := subscriptionPaidForAccess(ds, s, "")
			if err != nil {
				return "", false, fmt.Errorf("commerce.ActivePaidPlan: verify payment for subscription %q: %w", s.Id(), err)
			}
			if !paid {
				continue
			}
		}
		return slug, true, nil
	}
	if unclassified != "" {
		return "", false, fmt.Errorf("commerce.ActivePaidPlan: subscription on plan %q carries no category; cannot classify (org=%s)", unclassified, orgID)
	}

	// Resolution succeeded; the org has no ACTIVE/TRIALING PAID subscription — a real
	// "no plan" answer (not a machinery failure). The paywall turns this into the 402.
	return "", false, nil
}

// liveStatus reports whether a subscription status grants access: ACTIVE or TRIALING.
// PAST_DUE, CANCELED, and UNPAID do NOT (the owner's cut: "active/trialing … not
// canceled/past_due"). Read from commerce's own subscription.Status vocabulary
// (github.com/hanzoai/commerce/models/subscription) so it never drifts from the source.
func liveStatus(s subscription.Status) bool {
	return s == subscription.Active || s == subscription.Trialing
}
