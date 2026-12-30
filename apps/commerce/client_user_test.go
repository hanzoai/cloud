// Copyright © 2026 Hanzo AI. MIT License.

package commerce_test

import (
	"context"
	"testing"
	"time"

	"hanzo.ai/cloud/apps/commerce"
	"hanzo.ai/commerce/datastore"
	"hanzo.ai/commerce/models/billinginvoice"
	"hanzo.ai/commerce/models/subscription"
	commerceorg "hanzo.ai/commerce/pkg/org"
)

func namedSubscription(t *testing.T, ctx context.Context, org, user, slug string, start, end time.Time) (*subscription.Subscription, *datastore.Datastore) {
	t.Helper()
	o, err := commerceorg.Resolve(ctx, org)
	if err != nil {
		t.Fatalf("resolve org %q: %v", org, err)
	}
	ds := datastore.New(o.Namespaced(ctx))
	sub := subscription.New(ds)
	sub.UserId = user
	sub.PlanId = "plan_" + slug
	sub.Plan.Slug = slug
	sub.Type = subscription.Charge
	sub.Status = subscription.Active
	sub.Start = start
	sub.PeriodStart = start
	sub.PeriodEnd = end
	if err := sub.Create(); err != nil {
		t.Fatalf("create subscription for %q: %v", user, err)
	}
	return sub, ds
}

func namedInvoice(t *testing.T, ds *datastore.Datastore, sub *subscription.Subscription, user string, edit func(*billinginvoice.BillingInvoice)) {
	t.Helper()
	inv := billinginvoice.New(ds)
	inv.UserId = user
	inv.SubscriptionId = sub.Id()
	inv.Status = billinginvoice.Paid
	inv.AmountDue = 10000
	inv.AmountPaid = 10000
	inv.PeriodStart = sub.PeriodStart
	inv.PeriodEnd = sub.PeriodEnd
	inv.PaidAt = sub.PeriodStart
	inv.LineItems = []billinginvoice.LineItem{{
		Type:   billinginvoice.LineSubscription,
		PlanId: sub.PlanId,
		Amount: 10000,
	}}
	if edit != nil {
		edit(inv)
	}
	if err := inv.Create(); err != nil {
		t.Fatalf("create invoice for %q: %v", user, err)
	}
}

func TestNamedUserEntitlement(t *testing.T) {
	bootCommerce(t)
	client := commerce.InProcessClient()
	ctx := context.Background()
	start := time.Now().UTC().Add(-time.Hour)
	end := start.AddDate(0, 1, 0)

	t.Run("org_wide_answer_does_not_grant_another_named_user", func(t *testing.T) {
		const org, user, other = "named-org-wide", "named-org-wide/alice", "named-org-wide/bob"
		sub, ds := namedSubscription(t, ctx, org, user, "max-5x", start, end)
		namedInvoice(t, ds, sub, user, nil)

		orgWide, err := client.CheckEntitlement(ctx, org, "engine", "")
		if err != nil || orgWide == nil || !orgWide.Active {
			t.Fatalf("org-wide entitlement = %+v, %v; want active", orgWide, err)
		}
		otherUser, err := client.CheckEntitlement(ctx, org, "engine", other)
		if err != nil || otherUser == nil || otherUser.Active {
			t.Fatalf("another user's entitlement = %+v, %v; want inactive", otherUser, err)
		}
	})

	t.Run("exact_user_match", func(t *testing.T) {
		const org, user = "named-exact", "named-exact/alice"
		sub, ds := namedSubscription(t, ctx, org, user, "max-5x", start, end)
		namedInvoice(t, ds, sub, user, nil)

		for _, tc := range []struct {
			user   string
			active bool
		}{
			{user, true},
			{"named-exact/alice-extra", false},
			{"named-exact/Alice", false},
		} {
			ent, err := client.CheckEntitlement(ctx, org, "engine", tc.user)
			if err != nil || ent == nil || ent.Active != tc.active {
				t.Errorf("user %q: entitlement = %+v, %v; want active=%v", tc.user, ent, err, tc.active)
			}
		}
	})

	for _, tc := range []struct {
		name   string
		org    string
		edit   func(*billinginvoice.BillingInvoice)
		active bool
	}{
		{name: "paid_invoice", org: "named-paid", active: true},
		{
			name: "unpaid_invoice", org: "named-unpaid",
			edit: func(inv *billinginvoice.BillingInvoice) { inv.Status = billinginvoice.Open },
		},
		{
			name: "zero_amount_paid", org: "named-zero",
			edit: func(inv *billinginvoice.BillingInvoice) { inv.AmountPaid = 0 },
		},
		{
			name: "full_refund", org: "named-full-refund",
			edit: func(inv *billinginvoice.BillingInvoice) { inv.Refund("refund-full", inv.AmountPaid) },
		},
		{
			name: "partial_refund", org: "named-partial-refund", active: true,
			edit: func(inv *billinginvoice.BillingInvoice) { inv.Refund("refund-part", 4000) },
		},
		{
			name: "disputed", org: "named-disputed",
			edit: func(inv *billinginvoice.BillingInvoice) { inv.SetDispute("PROCESSING", 0, time.Time{}) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user := tc.org + "/alice"
			sub, ds := namedSubscription(t, ctx, tc.org, user, "max-5x", start, end)
			namedInvoice(t, ds, sub, user, tc.edit)
			ent, err := client.CheckEntitlement(ctx, tc.org, "engine", user)
			if err != nil || ent == nil || ent.Active != tc.active {
				t.Fatalf("entitlement = %+v, %v; want active=%v", ent, err, tc.active)
			}
		})
	}

	t.Run("plan_must_license_the_requested_product", func(t *testing.T) {
		const org, user = "named-product", "named-product/alice"
		sub, ds := namedSubscription(t, ctx, org, user, "max-5x", start, end)
		namedInvoice(t, ds, sub, user, nil)
		ent, err := client.CheckEntitlement(ctx, org, "some-unlicensed-product", user)
		if err != nil || ent == nil || ent.Active {
			t.Fatalf("a paid plan licensed a product it does not name: %+v, %v", ent, err)
		}
	})

	t.Run("invoice_user_must_match", func(t *testing.T) {
		const org, user = "named-invoice-user", "named-invoice-user/alice"
		sub, ds := namedSubscription(t, ctx, org, user, "max-5x", start, end)
		namedInvoice(t, ds, sub, "named-invoice-user/bob", nil)
		ent, err := client.CheckEntitlement(ctx, org, "engine", user)
		if err != nil || ent == nil || ent.Active {
			t.Fatalf("another user's receipt activated the subscription: %+v, %v", ent, err)
		}
	})

	t.Run("refund_before_current_activation_does_not_pay_renewal", func(t *testing.T) {
		const org, user = "named-refund-before", "named-refund-before/alice"
		sub, ds := namedSubscription(t, ctx, org, user, "max-5x", start, end)
		namedInvoice(t, ds, sub, user, func(inv *billinginvoice.BillingInvoice) {
			inv.PeriodStart = start.AddDate(0, -1, 0)
			inv.PeriodEnd = start
			inv.PaidAt = inv.PeriodStart
			inv.Refund("refund-old-period", inv.AmountPaid)
		})
		ent, err := client.CheckEntitlement(ctx, org, "engine", user)
		if err != nil || ent == nil || ent.Active {
			t.Fatalf("a refunded prior receipt paid the current period: %+v, %v", ent, err)
		}
	})

	t.Run("one_time_zero_period_end_is_unbounded", func(t *testing.T) {
		const org, user = "named-one-time", "named-one-time/alice"
		sub, ds := namedSubscription(t, ctx, org, user, "max-5x", start, time.Time{})
		namedInvoice(t, ds, sub, user, nil)
		ent, err := client.CheckEntitlement(ctx, org, "engine", user)
		if err != nil || ent == nil || !ent.Active {
			t.Fatalf("one-time entitlement = %+v, %v; want active", ent, err)
		}
		if ent.ExpiresUnix != 0 {
			t.Fatalf("one-time expiry = %d, want unbounded", ent.ExpiresUnix)
		}
	})

	t.Run("recurring_paid_period_keeps_its_expiry", func(t *testing.T) {
		const org, user = "named-recurring", "named-recurring/alice"
		sub, ds := namedSubscription(t, ctx, org, user, "max-5x", start, end)
		namedInvoice(t, ds, sub, user, nil)
		ent, err := client.CheckEntitlement(ctx, org, "engine", user)
		if err != nil || ent == nil || !ent.Active {
			t.Fatalf("recurring entitlement = %+v, %v; want active", ent, err)
		}
		if ent.ExpiresUnix != end.Unix() {
			t.Fatalf("recurring expiry = %d, want %d", ent.ExpiresUnix, end.Unix())
		}
	})

	t.Run("org_wide_entitlement_rejects_unpaid_denied_refunded_and_disputed_invoices", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			org    string
			noInv  bool
			edit   func(*billinginvoice.BillingInvoice)
			active bool
		}{
			{name: "no_invoice", org: "orgwide-noinv", noInv: true},
			{
				name: "open_invoice", org: "orgwide-open",
				edit: func(inv *billinginvoice.BillingInvoice) { inv.Status = billinginvoice.Open },
			},
			{
				name: "uncollectible_denied_capture", org: "orgwide-denied",
				edit: func(inv *billinginvoice.BillingInvoice) {
					inv.Status = billinginvoice.Uncollectible
					inv.AmountPaid = 0
				},
			},
			{
				name: "zero_amount_paid", org: "orgwide-zero",
				edit: func(inv *billinginvoice.BillingInvoice) { inv.AmountPaid = 0 },
			},
			{
				name: "full_refund", org: "orgwide-refund",
				edit: func(inv *billinginvoice.BillingInvoice) { inv.Refund("rf-full", inv.AmountPaid) },
			},
			{
				name: "disputed", org: "orgwide-dispute",
				edit: func(inv *billinginvoice.BillingInvoice) { inv.SetDispute("PROCESSING", 1, time.Time{}) },
			},
			{name: "paid", org: "orgwide-paid", active: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				user := tc.org + "/alice"
				sub, ds := namedSubscription(t, ctx, tc.org, user, "max-5x", start, end)
				if !tc.noInv {
					namedInvoice(t, ds, sub, user, tc.edit)
				}
				ent, err := client.CheckEntitlement(ctx, tc.org, "engine", "")
				if err != nil || ent == nil || ent.Active != tc.active {
					t.Fatalf("%s: org-wide entitlement = %+v, %v; want active=%v", tc.name, ent, err, tc.active)
				}
			})
		}
	})
}
