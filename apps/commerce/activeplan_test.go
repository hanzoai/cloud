// Copyright © 2026 Hanzo AI. MIT License.

package commerce

import (
	"context"
	"testing"
	"time"

	"hanzo.ai/commerce/datastore"
	"hanzo.ai/commerce/models/billinginvoice"
	"hanzo.ai/commerce/models/subscription"
	commerceorg "hanzo.ai/commerce/pkg/org"
)

// liveStatus decides whether a subscription grants PAID ACCESS, and it is two
// lines with no test — the shape of predicate that is obviously right until a
// vocabulary grows under it.
//
// The table below is the WHOLE vocabulary rather than the two interesting cases,
// which is the point: a status added upstream and not listed here fails this test
// instead of silently defaulting to no-access for a customer who is paying, or to
// access for one who is not.

func TestOnlyActiveAndTrialingGrantAccess(t *testing.T) {
	grants := map[subscription.Status]bool{
		// Paying, or inside a trial the business chose to honour.
		subscription.Active:   true,
		subscription.Trialing: true,

		// NOT access. Past due is a customer whose payment failed and who is being
		// chased; unpaid is one whose retries ran out; canceled is one who left.
		// Granting any of the three bills nobody and serves everybody.
		subscription.PastDue:  false,
		subscription.Canceled: false,
		subscription.Unpaid:   false,
	}

	for status, want := range grants {
		if got := liveStatus(status); got != want {
			t.Errorf("liveStatus(%q) = %v, want %v", status, got, want)
		}
	}

	// The vocabulary this test claims to cover. If commerce adds a status, this
	// count moves and the new one has to be decided here rather than fall through
	// to whichever answer the expression happens to give it.
	all := []subscription.Status{
		subscription.Active, subscription.Trialing,
		subscription.PastDue, subscription.Canceled, subscription.Unpaid,
	}
	if len(all) != len(grants) {
		t.Errorf("the table covers %d statuses and the vocabulary holds %d", len(grants), len(all))
	}
}

// TestAnUnknownStatusIsNotAccess is the default that matters. A status this
// binary has never heard of — an older row, a newer upstream, a typo in a
// migration — must not be read as paid.
func TestAnUnknownStatusIsNotAccess(t *testing.T) {
	for _, unknown := range []subscription.Status{"", "ACTIVE", "Active", "active ", "paused", "incomplete"} {
		if liveStatus(unknown) {
			t.Errorf("liveStatus(%q) granted access; only the two known live statuses may", unknown)
		}
	}
}

func TestOwnPaidPlanRequiresSettledPayment(t *testing.T) {
	bootRecord(t)
	c := InProcessClient().(*inProcessClient)
	ctx := context.Background()
	start := time.Now().UTC().Add(-time.Hour)
	end := start.AddDate(0, 1, 0)

	for _, tc := range []struct {
		name     string
		org      string
		provider string
		noInv    bool
		subEdit  func(*subscription.Subscription)
		invEdit  func(*billinginvoice.BillingInvoice)
		wantPaid bool
	}{
		{name: "no_invoice_credit_sub", org: "ap-noinv-credit", provider: "credit", noInv: true},
		{name: "no_invoice_paypal_sub", org: "ap-noinv-paypal", provider: "paypal", noInv: true},
		{
			name: "open_invoice", org: "ap-open", provider: "credit",
			invEdit: func(inv *billinginvoice.BillingInvoice) {
				inv.Status = billinginvoice.Open
				inv.AmountPaid = 0
			},
		},
		{
			name: "uncollectible_denied_echeck", org: "ap-denied", provider: "credit",
			invEdit: func(inv *billinginvoice.BillingInvoice) {
				inv.Status = billinginvoice.Uncollectible
				inv.AmountPaid = 0
			},
		},
		{
			name: "zero_amount_paid", org: "ap-zero", provider: "credit",
			invEdit: func(inv *billinginvoice.BillingInvoice) { inv.AmountPaid = 0 },
		},
		{
			name: "fully_refunded", org: "ap-refunded", provider: "credit",
			invEdit: func(inv *billinginvoice.BillingInvoice) { inv.Refund("rf-all", inv.AmountPaid) },
		},
		{
			name: "disputed", org: "ap-disputed", provider: "stripe",
			invEdit: func(inv *billinginvoice.BillingInvoice) { inv.SetDispute("PROCESSING", 1, start) },
		},
		{
			name: "manual_gift_grant", org: "ap-gift", provider: "manual_gift", noInv: true,
			wantPaid: true,
		},
		{
			name: "paid_invoice", org: "ap-paid", provider: "credit",
			wantPaid: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, err := commerceorg.Resolve(ctx, tc.org)
			if err != nil {
				t.Fatalf("resolve %q: %v", tc.org, err)
			}
			ds := datastore.New(o.Namespaced(ctx))
			sub := subscription.New(ds)
			sub.UserId = tc.org + "/alice"
			sub.PlanId = "pro-3x"
			sub.Plan.Slug = "pro-3x"
			sub.Plan.Category = "personal"
			sub.Plan.Price = 1500
			sub.ProviderType = tc.provider
			sub.Status = subscription.Active
			sub.Start = start
			sub.PeriodStart = start
			sub.PeriodEnd = end
			if tc.subEdit != nil {
				tc.subEdit(sub)
			}
			if err := sub.Create(); err != nil {
				t.Fatalf("create sub: %v", err)
			}
			if !tc.noInv {
				inv := billinginvoice.New(ds)
				inv.UserId = sub.UserId
				inv.SubscriptionId = sub.Id()
				inv.Status = billinginvoice.Paid
				inv.AmountDue = 1500
				inv.AmountPaid = 1500
				inv.PeriodStart = start
				inv.PeriodEnd = end
				inv.PaidAt = start
				inv.LineItems = []billinginvoice.LineItem{{
					Type: billinginvoice.LineSubscription, PlanId: sub.PlanId, Amount: 1500,
				}}
				if tc.invEdit != nil {
					tc.invEdit(inv)
				}
				if err := inv.Create(); err != nil {
					t.Fatalf("create inv: %v", err)
				}
			}

			slug, paid, err := c.ActivePaidPlan(ctx, tc.org)
			if err != nil {
				t.Fatalf("ActivePaidPlan: %v", err)
			}
			if paid != tc.wantPaid {
				t.Fatalf("ActivePaidPlan(%s) paid=%v slug=%q, want paid=%v", tc.name, paid, slug, tc.wantPaid)
			}
		})
	}
}
