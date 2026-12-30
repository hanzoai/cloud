// Copyright © 2026 Hanzo AI. MIT License.

// client.go is the in-process inter-subsystem commerce client — the REAL
// implementation of client.CommerceClient, absorbed here from the retired
// in-process stub that used to fail closed on entitlement. It answers cloud's licensing/entitlements tier
// with DIRECT Go calls into the embedded commerce datastore — the org's
// subscriptions, and the plan authority row each one names — no HTTP hop, no network.
//
// MONEY-SAFETY. CheckEntitlement NEVER fabricates a grant. It returns Active:true
// ONLY when a real active, unexpired subscription in the org's own datastore
// namespace holds a plan tier whose OWN authority row licenses the product. Any
// machinery it cannot resolve (commerce not co-resident, org not
// resolvable, subscription query error, plan authority unreadable) returns an
// ERROR — the entitlements gate treats an erroring client as "cannot verify ⇒ 503",
// the specified secure default, so an unverifiable product is never enabled. A
// clean "resolved, but no plan licenses this product" is a real Active:false answer
// (the gate turns it into a 402 upgrade prompt), never an error and never a grant.

package commerce

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/plan"
	commercemod "hanzo.ai/commerce"
	commercebilling "hanzo.ai/commerce/api/billing"
	commerceengine "hanzo.ai/commerce/billing/engine"
	"hanzo.ai/commerce/datastore"
	"hanzo.ai/commerce/models/billinginvoice"
	commerceplan "hanzo.ai/commerce/models/plan"
	"hanzo.ai/commerce/models/subscription"
	commerceorg "hanzo.ai/commerce/pkg/org"
	commercetypes "hanzo.ai/commerce/types"
)

// inProcessClient answers the client with direct Go calls. resolve returns the live
// *commercemod.Embedded — nil when commerce is not co-resident, which makes
// CheckEntitlement fail closed.
type inProcessClient struct {
	resolve func() *commercemod.Embedded
}

// published is the process-global Embedded the lazy InProcessClient resolves. Mount
// sets it once (mirrors transport.SetHandler for the http client) so the client
// cloud builds in BuildDeps — BEFORE UseAll — still routes to the live datastore.
var published atomic.Pointer[commercemod.Embedded]

// PublishEmbedded records the mounted Embedded as the in-process entitlement source.
// Mount calls it once; nil un-publishes (tests).
func PublishEmbedded(e *commercemod.Embedded) { published.Store(e) }

func currentEmbedded() *commercemod.Embedded { return published.Load() }

// InProcessClient returns the process-wide, lazily-resolved client cloud's
// pickCommerceClient wires as deps.Commerce. BuildDeps runs before UseAll, so it
// resolves the published Embedded per call rather than capturing one.
func InProcessClient() cloud.CommerceClient {
	return &inProcessClient{resolve: currentEmbedded}
}

// CheckEntitlement resolves "does org `orgID` hold an active entitlement for product
// `productID`, and what does its plan grant" from commerce's OWN subscription models
// + the @hanzo/plans vocabulary. Empty userID scans the org; a named user reads only
// that user's subscriptions and requires a paid, not-fully-refunded current-period
// invoice. See the file header for the money-safety contract.
func (c *inProcessClient) CheckEntitlement(ctx context.Context, orgID, productID, userID string) (*cloud.LicenseEntitlement, error) {
	orgID = strings.TrimSpace(orgID)
	productID = strings.TrimSpace(productID)
	if orgID == "" || productID == "" {
		return nil, fmt.Errorf("commerce.CheckEntitlement: empty orgID or productID")
	}
	if userID != "" && strings.TrimSpace(userID) == "" {
		return nil, fmt.Errorf("commerce.CheckEntitlement: empty userID")
	}

	e := c.resolve()
	if e == nil || e.App() == nil {
		// Commerce is not co-resident / not booted — the ledger is unreadable, so the
		// plan cannot be verified. Fail closed; never fabricate a grant or a deny.
		return nil, fmt.Errorf("commerce.CheckEntitlement: commerce not co-resident; cannot verify entitlement (org=%s product=%s)", orgID, productID)
	}

	// 1. Resolve the org → its datastore namespace via commerce's OWN canonical,
	//    KV-cached, secret-name-guarded resolver — the SAME binding the money path
	//    (iammiddleware) uses to map a gateway X-Org-Id to an Organization. The
	//    namespace is therefore derived from a real commerce Organization record,
	//    never blindly from the caller's string, so a read can never cross orgs.
	o, err := commerceorg.Resolve(ctx, orgID)
	if err != nil {
		return nil, fmt.Errorf("commerce.CheckEntitlement: resolve org %q: %w", orgID, err)
	}

	// 2. Load every ACTIVE subscription in that org's namespace. The namespace IS the
	//    org boundary, so any active subscription here belongs to this org. Empty
	//    userID keeps the org-wide scan (org-pooled or personal); a named-user read
	//    adds an exact UserId filter. A plain (non-ancestor) Status filter is deliberate:
	//    it matches commerce's own subscription-read idiom so a sub is found regardless
	//    of how it was created, never missed by an ancestor-key mismatch.
	ds := datastore.New(o.Namespaced(ctx))
	q := subscription.Query(ds).Filter("Status=", string(subscription.Active))
	if userID != "" {
		q = q.Filter("UserId=", userID)
	}
	var subs []*subscription.Subscription
	if _, err := q.GetAll(&subs); err != nil {
		return nil, fmt.Errorf("commerce.CheckEntitlement: query subscriptions for org %q: %w", orgID, err)
	}

	// 3. For each active, unexpired subscription resolve what its plan tier LICENSES
	//    from the tier's OWN authority row, and check whether that names productID.
	//    Product scoping is the presence of the "licensing.product:<id>" token, so
	//    only a plan that actually names the product grants it.
	//
	//    The row, not the catalog. The catalog lists what is ON SALE TODAY: ask it
	//    about a tier that has since been retired and it answers "licenses nothing",
	//    definitively, so the answer reads as a refusal rather than as the missing
	//    record it is — and the subscriber, who is still being charged, loses every
	//    product they bought. Commerce keeps the row resolvable precisely so that
	//    cannot happen ("retiring a tier stops new sales; it never strands a
	//    subscriber"), and the row now carries its licensing block for the same
	//    reason it carries Category and Price. This is the licensing half of the cut
	//    Paid already makes for the paywall: classify on what you bought, not on
	//    what is for sale.
	//
	//    Every subscription is read before answering, because early access is the
	//    org's: it holds if ANY live plan of the org carries it, whichever product
	//    was asked about and whichever subscription licenses it.
	now := time.Now()
	want := "licensing.product:" + productID
	var bestPlan string
	var hit *cloud.LicenseEntitlement
	early := false
	for _, s := range subs {
		if s == nil {
			continue
		}
		if !s.PeriodEnd.IsZero() && !s.PeriodEnd.After(now) {
			continue // expired despite an active status — never grant on it
		}
		slug := strings.TrimSpace(s.Plan.Slug)
		if slug == "" {
			continue // no resolvable plan tier on this sub — cannot grant from it
		}
		row, found, rerr := tier(ctx, slug)
		if rerr != nil {
			// MACHINERY failure (the plan authority is unreadable): cannot resolve the
			// tier ⇒ cannot verify ⇒ fail closed. Never deny-by-guess on an outage.
			return nil, fmt.Errorf("commerce.CheckEntitlement: resolve plan %q: %w", slug, rerr)
		}
		if !found {
			// No authority row for this tier at all — nothing to read a licence from.
			// Skip (conservative: never grants) and keep scanning the org's other subs.
			continue
		}
		if commerceengine.Over(s, now) || strings.EqualFold(strings.TrimSpace(s.ProviderType), "bundle") {
			continue
		}
		paid, err := subscriptionPaidForAccess(ds, s, userID)
		if err != nil {
			return nil, fmt.Errorf("commerce.CheckEntitlement: read invoices for subscription %q: %w", s.Id(), err)
		}
		if !paid {
			continue
		}
		if bestPlan == "" {
			bestPlan = slug
		}
		if row.Licensing == nil {
			continue // a tier that licenses nothing licenses nothing.
		}
		early = early || row.Licensing.EarlyAccess
		if hit != nil {
			continue
		}
		features := plan.Tokens(plan.Licence{
			Products: row.Licensing.Products,
			Apps:     row.Licensing.Apps,
			Features: row.Licensing.Features,
		})
		if slices.Contains(features, want) {
			hit = &cloud.LicenseEntitlement{
				ProductID:   productID,
				Active:      true,
				Plan:        slug,
				Features:    features,
				ExpiresUnix: unixOrZero(s.PeriodEnd),
			}
		}
	}
	if hit != nil {
		hit.EarlyAccess = early
		return hit, nil
	}

	// Resolution SUCCEEDED, but no active subscription's plan licenses productID — a
	// real "not entitled" answer (Active:false), NOT a machinery failure. The
	// entitlements gate turns it into a 402 upgrade prompt, never a grant.
	return &cloud.LicenseEntitlement{ProductID: productID, Active: false, Plan: bestPlan, EarlyAccess: early}, nil
}

// receiptPaid reports whether the subscription's current period has a paid invoice
// whose payment still stands. A prior period's receipt cannot activate a renewal, and
// a one-time row with no PeriodStart is activated by its receipt itself.
const trialMostWindow = 31 * 24 * time.Hour

// subscriptionPaidForAccess reports whether an active subscription is backed by real
// payment or an approved non-invoiced grant (staff manual_gift, SuperAdmin-recorded
// external periods, or open approved NetTerms order invoice). Both CheckEntitlement
// (org-wide and user-scoped) and ActivePaidPlan/OwnPaidPlan enforce this single rule.
func subscriptionPaidForAccess(ds *datastore.Datastore, s *subscription.Subscription, userID string) (bool, error) {
	if s == nil || s.Id() == "" || strings.EqualFold(strings.TrimSpace(s.ProviderType), "bundle") {
		return false, nil
	}
	if strings.EqualFold(strings.TrimSpace(s.ProviderType), "manual_gift") {
		return true, nil
	}
	if s.Type == subscription.External {
		if col, _ := s.Metadata["collection"].(string); col == "external" {
			return externalPeriodRecorded(s), nil
		}
		if src, _ := s.Metadata["source"].(string); src == "subscribe/invoice" && strings.TrimSpace(s.CurrentInvoiceId) != "" {
			inv := billinginvoice.New(ds)
			if err := inv.GetById(s.CurrentInvoiceId); err != nil {
				return false, nil
			}
			if inv.Status == billinginvoice.Void || inv.Status == billinginvoice.Uncollectible || inv.Disputed() {
				return false, nil
			}
			if inv.Status == billinginvoice.Open {
				return true, nil
			}
			if inv.Status == billinginvoice.Paid && inv.AmountPaid > 0 && inv.Refunded() < inv.AmountPaid {
				return true, nil
			}
			return false, nil
		}
		return false, nil
	}
	return receiptPaid(ds, s, userID)
}

func externalPeriodRecorded(s *subscription.Subscription) bool {
	if s == nil || s.PeriodStart.IsZero() {
		return false
	}
	periods, _ := s.Metadata["periods"].([]interface{})
	want := s.PeriodStart.UTC().Format(time.RFC3339)
	for _, p := range periods {
		m, _ := p.(map[string]interface{})
		if start, _ := m["start"].(string); start == want {
			return true
		}
	}
	return false
}

// receiptPaid reports whether the subscription's current period has a paid invoice
// that has not been disputed or refunded in full. When userID is non-empty, the invoice
// must belong to that exact user.
func receiptPaid(ds *datastore.Datastore, s *subscription.Subscription, userID string) (bool, error) {
	if s == nil || s.Id() == "" {
		return false, nil
	}
	if s.Plan.Interval == commercetypes.OneTime {
		if userID != "" && s.UserId != "" && s.UserId != userID {
			return false, nil
		}
		return commercebilling.OneTimeInvoicePaid(ds, s), nil
	}
	q := billinginvoice.Query(ds).
		Filter("SubscriptionId=", s.Id()).
		Filter("Status=", billinginvoice.Paid)
	if userID != "" {
		q = q.Filter("UserId=", userID)
	}
	var invoices []*billinginvoice.BillingInvoice
	if _, err := q.GetAll(&invoices); err != nil {
		return false, err
	}
	for _, inv := range invoices {
		if inv == nil || inv.Disputed() {
			continue
		}
		if inv.AmountPaid <= 0 && (inv.AmountDue > 0 || inv.CreditApplied <= 0) {
			continue
		}
		if inv.AmountPaid > 0 && inv.Refunded() >= inv.AmountPaid {
			continue
		}
		if !s.PeriodStart.IsZero() && inv.PeriodStart.Unix() != s.PeriodStart.Unix() &&
			(inv.PaidAt.IsZero() || inv.PaidAt.Unix() != s.PeriodStart.Unix()) {
			continue
		}
		return true, nil
	}
	return false, nil
}

// tier resolves the plan authority row for slug. The authority is platform-global
// (commerce models/plan, the "system" namespace) — the SAME rows the boot seed
// reconciles, admin.hanzo.ai edits and the charge path prices from — so there is one
// answer to "what is this tier", and it keeps answering after the tier is retired.
func tier(ctx context.Context, slug string) (*commerceplan.Plan, bool, error) {
	p := commerceplan.New(commerceplan.AuthorityDB(ctx))
	ok, err := p.Query().Filter("Slug=", slug).Get()
	if err != nil {
		return nil, false, err
	}
	return p, ok, nil
}

func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}
