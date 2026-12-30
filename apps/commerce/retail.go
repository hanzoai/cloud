// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package commerce

// retail.go — THE RETAIL ORDER CORE, exposed as typed HTTP ops and as the shared
// basket desk behind retail-mode UCP and ACP.
//
// Physical goods move differently from plans and credits: every line is priced from
// the seller org's catalog in the destination market's currency (never defaulted to
// USD), stock is held before authorization, capture reconciles before retrying, and
// shipments and refunds advance by swap on the order's retail ledger. All of that
// logic lives in github.com/hanzoai/commerce/checkout/retail; this file binds its
// six operations to /v1/commerce/retail/* under cloud's validated principal and
// shares the same processor-resolved Service with ucp.Retail and acp.Retail.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/cloud/apps/crm"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/commerce/agentic/basket"
	"hanzo.ai/commerce/agentic/seller"
	"hanzo.ai/commerce/checkout"
	"hanzo.ai/commerce/checkout/retail"
	commercedatastore "hanzo.ai/commerce/datastore"
	"hanzo.ai/commerce/models/organization"
	commercepayment "hanzo.ai/commerce/payment"
	"hanzo.ai/commerce/payment/processor"
	ct "hanzo.ai/commerce/types"
	"zap-proto.io/zip"
)

// defaultRetailProcessors hydrates the seller org's own KMS Stripe and Square
// credentials and builds its processor registry without falling back to the
// deployment's own Stripe/Square accounts for non-default-brand merchants.
func defaultRetailProcessors(ctx context.Context, org *organization.Organization) *processor.Registry {
	if org == nil {
		return nil
	}
	hctx := ctx
	if zip.CallerOf(hctx).Org == "" && strings.TrimSpace(org.Name) != "" {
		hctx = cloud.For(hctx, org.Name)
	}
	commercepayment.Hydrate(hctx, org, "stripe", "square")
	reg := commercepayment.ProcessorsForOrg(org)
	if reg == nil {
		return nil
	}
	if org.Name != checkout.DefaultBrandSlug() {
		if commercepayment.OwnStripeSecret(org) == "" {
			reg.Unregister(processor.Stripe)
		}
		sq := org.SquareConfig(org.TestMode())
		if strings.TrimSpace(sq.AccessToken) == "" || strings.TrimSpace(sq.LocationId) == "" {
			reg.Unregister(processor.Square)
		}
	}
	return reg
}

// retailProcessors resolves an organization's configured payment processors. Tests
// replace it with t.Cleanup so no real processor is contacted.
var retailProcessors = defaultRetailProcessors

// retailProcessorForOrg returns the first configured processor of org that satisfies
// retail.Offered (idempotent authorization + capture reader), preferring Stripe for
// multi-currency European/UK markets and falling back to Square or any offered rail.
func retailProcessorForOrg(ctx context.Context, org *organization.Organization) processor.PaymentProcessor {
	if org == nil {
		return nil
	}
	reg := retailProcessors(ctx, org)
	if reg == nil {
		return nil
	}
	for _, t := range []processor.ProcessorType{processor.Stripe, processor.Square} {
		if p, err := reg.Existing(ctx, t); err == nil && p != nil && retail.Offered(p) {
			return p
		}
	}
	for _, p := range reg.Available(ctx) {
		if p != nil && retail.Offered(p) {
			return p
		}
	}
	return nil
}

// retailServiceForOrg builds a request-free retail.Service bound to org's offered
// payment processor (nil when none is configured; Quote, ShippingOptions, Get and
// Fulfil need no processor, while PlaceOrder and Refund refuse cleanly).
func retailServiceForOrg(ctx context.Context, org *organization.Organization) (*retail.Service, error) {
	if org == nil || strings.TrimSpace(org.Name) == "" {
		return nil, fmt.Errorf("%w: seller organization is required", retail.ErrInvalid)
	}
	return &retail.Service{Processor: retailProcessorForOrg(ctx, org)}, nil
}

// retailDesk returns the protocol-neutral basket desk shared by UCP and ACP when an
// operator configures mode "retail".
func retailDesk() *basket.Desk {
	return &basket.Desk{Retail: retailServiceForOrg}
}

// parseSellerHosts validates an operator's canonical-host -> org-slug map from
// CLOUD_UCP_CONFIG or CLOUD_ACP_CONFIG and returns a seller.Resolver over that
// closed, operator-attested table. Tenant admins cannot write this file, and an
// unknown host always answers seller.ErrUnknownHost (404) with zero fallback.
func parseSellerHosts(raw map[string]string) (seller.Resolver, error) {
	if len(raw) == 0 {
		return nil, errors.New("sellers must map at least one canonical storefront host to its org slug in retail mode")
	}
	table := make(map[string]string, len(raw))
	hosts := make([]string, 0, len(raw))
	for h := range raw {
		hosts = append(hosts, h)
	}
	slices.Sort(hosts)
	for _, h := range hosts {
		canon := seller.Canonical(h)
		if canon == "" || canon != h {
			return nil, fmt.Errorf("sellers[%q] must be a canonical lowercase host without scheme or port", h)
		}
		orgSlug := strings.TrimSpace(raw[h])
		if orgSlug == "" || strings.ContainsAny(orgSlug, " /\t\r\n") {
			return nil, fmt.Errorf("sellers[%q] must name a valid non-empty org slug", h)
		}
		if _, dup := table[canon]; dup {
			return nil, fmt.Errorf("sellers names canonical host %q more than once", canon)
		}
		table[canon] = orgSlug
	}
	return func(ctx context.Context, host string) (*organization.Organization, error) {
		canon := seller.Canonical(host)
		slug, ok := table[canon]
		if !ok || slug == "" {
			return nil, seller.ErrUnknownHost
		}
		if e := currentEmbedded(); e == nil || e.App() == nil {
			return nil, errors.New("commerce is not co-resident in this process")
		}
		org, err := lookupExistingOrg(ctx, slug)
		if err != nil {
			return nil, err
		}
		if org == nil {
			return nil, seller.ErrUnknownHost
		}
		return org, nil
	}, nil
}

// lookupExistingOrg loads an existing commerce organization by slug without creating
// one on an unverified probe.
func lookupExistingOrg(ctx context.Context, slug string) (*organization.Organization, error) {
	return resolveExistingSeller(ctx, slug)
}

// resolveExistingSeller is separated as a variable so unit tests can exercise
// parseSellerHosts without booting SQLite.
var resolveExistingSeller = func(ctx context.Context, slug string) (*organization.Organization, error) {
	existing := organization.New(commercedatastore.New(ctx))
	ok, err := existing.Query().Filter("Name=", slug).Get()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, seller.ErrUnknownHost
	}
	return resolveOrg(ctx, slug)
}

// parseMarkets validates the lowercase ISO 4217 currency list required by ACP in
// retail mode.
func parseMarkets(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, errors.New("markets must list at least one lowercase ISO 4217 currency code in retail mode")
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]bool, len(raw))
	for i, m := range raw {
		c := strings.ToLower(strings.TrimSpace(m))
		if len(c) != 3 || c != m {
			return nil, fmt.Errorf("markets[%d] (%q) must be a 3-letter lowercase ISO 4217 code", i, m)
		}
		for j := 0; j < len(c); j++ {
			if c[j] < 'a' || c[j] > 'z' {
				return nil, fmt.Errorf("markets[%d] (%q) must contain only ASCII letters", i, m)
			}
		}
		if seen[c] {
			return nil, fmt.Errorf("markets lists %q more than once", c)
		}
		seen[c] = true
		out = append(out, c)
	}
	return out, nil
}

// RetailAddress is a postal destination or billing address on a retail quote or order.
type RetailAddress struct {
	// Name is the recipient's or cardholder's full name; empty when quoting by country alone.
	Name string `json:"name,omitempty" url:"-"`
	// Line1 is the street line; required when placing an order, optional when quoting.
	Line1 string `json:"line1,omitempty" url:"-"`
	// Line2 is the apartment, unit or suite line; empty when unused.
	Line2 string `json:"line2,omitempty" url:"-"`
	// City is the locality or town; required when placing an order.
	City string `json:"city,omitempty" url:"-"`
	// State is the province, county or region code tax and shipping zones match on; empty when none applies.
	State string `json:"state,omitempty" url:"-"`
	// PostalCode is the postcode or Eircode; required when placing an order in postcoded markets.
	PostalCode string `json:"postalCode,omitempty" url:"-"`
	// Country is the two-letter ISO 3166-1 alpha-2 country code that selects the selling region and currency.
	Country string `json:"country,omitempty" url:"-"`
}

// RetailLineIn names one catalog variant and the whole-unit quantity requested.
type RetailLineIn struct {
	// VariantID is the sellable variant's id in the org's catalog.
	VariantID string `json:"variantId" url:"-"`
	// Quantity is the positive whole-unit count requested; the server always reads the price from the catalog.
	Quantity int `json:"quantity" url:"-"`
}

// RetailShippingQuery asks which shipping options serve a destination and what each costs.
type RetailShippingQuery struct {
	// Country is the destination's two-letter ISO 3166-1 alpha-2 code that selects the market.
	Country string `json:"country" url:"-"`
	// Province is the state or county code within Country; empty when the destination has none.
	Province string `json:"province,omitempty" url:"-"`
	// RegionID narrows the lookup to one explicit region; empty picks the single region serving Country.
	RegionID string `json:"regionId,omitempty" url:"-"`
}

// RetailShipping is one priced shipping option in the market's minor currency units.
type RetailShipping struct {
	// OptionID is the shipping option's id, passed back as shippingOptionId on quote and place.
	OptionID string `json:"optionId"`
	// Name is the customer-facing shipping service title.
	Name string `json:"name"`
	// PriceCents is the option's list charge before promotions, in integer minor units of the quote currency.
	PriceCents int64 `json:"priceCents"`
	// DiscountCents is the amount promotions took off shipping, in integer minor units (zero or positive).
	DiscountCents int64 `json:"discountCents"`
	// TaxCents is the tax component attributable to shipping, in integer minor units.
	TaxCents int64 `json:"taxCents"`
}

// RetailShippingOptions lists the priced shipping options that serve a destination, cheapest first.
type RetailShippingOptions struct {
	// Options are the available shipping options in ascending price order; empty when no option serves the destination.
	Options []RetailShipping `json:"options"`
}

// RetailQuoteIn describes a basket to price on the server without holding stock or charging.
type RetailQuoteIn struct {
	// Lines are the variants and positive quantities to price; duplicate variant ids are merged.
	Lines []RetailLineIn `json:"lines" url:"-"`
	// ShippingAddress supplies the destination country and optional state/province for market and tax resolution.
	ShippingAddress RetailAddress `json:"shippingAddress" url:"-"`
	// RegionID names the selling region explicitly; empty resolves the unique region covering shippingAddress.country.
	RegionID string `json:"regionId,omitempty" url:"-"`
	// ShippingOptionID is the chosen shipping option id that serves the destination.
	ShippingOptionID string `json:"shippingOptionId" url:"-"`
	// PromoCodes are optional promotion codes to evaluate against the basket; unknown or inapplicable codes refuse the quote.
	PromoCodes []string `json:"promoCodes,omitempty" url:"-"`
}

// RetailQuoteLine is one priced line on a retail quote, denominated in minor units of the quote currency.
type RetailQuoteLine struct {
	// LineID is the line's stable identifier within the quote or order ("l1", "l2", and so on).
	LineID string `json:"lineId"`
	// VariantID is the catalog variant id priced on this line.
	VariantID string `json:"variantId"`
	// ProductID is the parent product id of the variant, when recorded.
	ProductID string `json:"productId,omitempty"`
	// SKU is the variant's stock-keeping unit code, when set.
	SKU string `json:"sku,omitempty"`
	// Title is the customer-facing line title snapshotted from the catalog.
	Title string `json:"title"`
	// Quantity is the positive unit count priced on this line.
	Quantity int `json:"quantity"`
	// UnitCents is one unit's catalog price in minor units of currency (tax-inclusive when taxInclusive is true).
	UnitCents int64 `json:"unitCents"`
	// ListCents is unitCents multiplied by quantity before promotions, in minor units.
	ListCents int64 `json:"listCents"`
	// DiscountCents is the promotion amount deducted from this line, in minor units (zero or positive).
	DiscountCents int64 `json:"discountCents"`
	// TaxRate is the fractional tax rate applied to this line (for example 0.23 for 23% Irish VAT).
	TaxRate float64 `json:"taxRate"`
	// TaxCents is the tax on this line in minor units: included inside totalCents when taxInclusive is true, added otherwise.
	TaxCents int64 `json:"taxCents"`
	// TotalCents is what the buyer pays for this line after discounts (and plus tax when tax-exclusive), in minor units.
	TotalCents int64 `json:"totalCents"`
	// InventoryItemIDs lists the inventory item ids one unit of this variant draws down.
	InventoryItemIDs []string `json:"inventoryItemIds"`
}

// RetailPromotion records a promotion code that reduced the quote or order total.
type RetailPromotion struct {
	// Code is the promotion code applied.
	Code string `json:"code"`
	// PromotionID is the discount or promotion record's id.
	PromotionID string `json:"promotionId"`
	// DiscountCents is the total minor-unit reduction this promotion contributed across lines and shipping.
	DiscountCents int64 `json:"discountCents"`
}

// RetailQuote is the server-computed price breakdown of a retail basket.
type RetailQuote struct {
	// Currency is the uppercase three-letter ISO 4217 currency code of the resolved market (for example "EUR").
	Currency string `json:"currency"`
	// RegionID is the id of the commerce region that priced this basket.
	RegionID string `json:"regionId"`
	// Country is the uppercase ISO 3166-1 alpha-2 destination country code.
	Country string `json:"country"`
	// TaxInclusive is true when catalog and shipping prices already include tax (VAT), so taxCents is informational and not added twice.
	TaxInclusive bool `json:"taxInclusive"`
	// Lines are the priced basket lines in stable order.
	Lines []RetailQuoteLine `json:"lines"`
	// Shipping is the priced shipping option selected for the destination.
	Shipping RetailShipping `json:"shipping"`
	// Promotions lists each promotion code that took an amount off; omitted when none applied.
	Promotions []RetailPromotion `json:"promotions,omitempty"`
	// SubtotalCents is the sum of line list prices before discounts, in minor units.
	SubtotalCents int64 `json:"subtotalCents"`
	// DiscountCents is the total promotion discount across lines and shipping, in minor units.
	DiscountCents int64 `json:"discountCents"`
	// ShippingCents is the shipping option's list charge before shipping discounts, in minor units.
	ShippingCents int64 `json:"shippingCents"`
	// TaxCents is total tax across lines and shipping in minor units; included in totalCents when taxInclusive is true.
	TaxCents int64 `json:"taxCents"`
	// TotalCents is the exact minor-unit amount payable by the shopper.
	TotalCents int64 `json:"totalCents"`
}

// RetailCustomerIn identifies the shopper placing a retail order.
type RetailCustomerIn struct {
	// UserID is the authenticated customer id when signed in; empty for a guest checkout.
	UserID string `json:"userId,omitempty" url:"-"`
	// Email is the shopper's email address for order confirmation and guest customer lookup.
	Email string `json:"email" url:"-"`
}

// RetailPaymentIn carries the processor payment token for a retail order; raw card numbers never touch this surface.
type RetailPaymentIn struct {
	// Token is the processor's single-use nonce, payment method id or shared payment token (spt_...).
	Token string `json:"token" url:"-"`
	// CustomerID is the buyer's customer id at the payment processor, when one exists.
	CustomerID string `json:"customerId,omitempty" url:"-"`
}

// RetailPlaceIn places an idempotent retail order: reserves inventory, authorizes payment and captures it.
type RetailPlaceIn struct {
	// Lines are the variants and positive quantities to purchase.
	Lines []RetailLineIn `json:"lines" url:"-"`
	// ShippingAddress is the full postal destination where the parcel will ship.
	ShippingAddress RetailAddress `json:"shippingAddress" url:"-"`
	// RegionID optionally names the market region; empty resolves from shippingAddress.country.
	RegionID string `json:"regionId,omitempty" url:"-"`
	// ShippingOptionID is the chosen shipping option id serving shippingAddress.
	ShippingOptionID string `json:"shippingOptionId" url:"-"`
	// PromoCodes are optional promotion codes applied to the order.
	PromoCodes []string `json:"promoCodes,omitempty" url:"-"`
	// Customer identifies the buyer's email and optional signed-in user id.
	Customer RetailCustomerIn `json:"customer" url:"-"`
	// BillingAddress is the billing postal address; empty defaults to shippingAddress.
	BillingAddress RetailAddress `json:"billingAddress,omitempty" url:"-"`
	// Payment supplies the tokenized payment instrument to authorize and capture.
	Payment RetailPaymentIn `json:"payment" url:"-"`
	// IdempotencyKey uniquely identifies this placement attempt; repeating the same key and payload returns the same order without double-charging.
	IdempotencyKey string `json:"idempotencyKey" url:"-"`
	// ExpectedTotalCents, when present (including 0), refuses placement with 409 if the server-computed totalCents differs from what the shopper saw.
	ExpectedTotalCents *int64 `json:"expectedTotalCents,omitempty" url:"-"`
}

// RetailOrderRef addresses a single retail order by its path id.
type RetailOrderRef struct {
	// ID is the order id from the URL path.
	ID string `json:"id"`
}

// RetailOrderLine is one line of a placed retail order, including how many units have shipped.
type RetailOrderLine struct {
	// LineID is the line's identifier within the order ("l1", "l2", and so on), used by fulfilment calls.
	LineID string `json:"lineId"`
	// VariantID is the catalog variant id sold on this line.
	VariantID string `json:"variantId"`
	// ProductID is the parent product id, when present.
	ProductID string `json:"productId,omitempty"`
	// SKU is the variant's stock-keeping unit code, when present.
	SKU string `json:"sku,omitempty"`
	// Title is the snapshotted line title at order placement.
	Title string `json:"title"`
	// Quantity is the total units ordered on this line.
	Quantity int `json:"quantity"`
	// Fulfilled is how many units of quantity have shipped so far (0 up to quantity).
	Fulfilled int `json:"fulfilled"`
	// UnitCents is the unit price in minor units of the order currency.
	UnitCents int64 `json:"unitCents"`
	// ListCents is unitCents times quantity before discounts, in minor units.
	ListCents int64 `json:"listCents"`
	// DiscountCents is the promotion amount deducted from this line, in minor units.
	DiscountCents int64 `json:"discountCents"`
	// TaxRate is the fractional tax rate applied to this line.
	TaxRate float64 `json:"taxRate"`
	// TaxCents is the tax component of this line, in minor units.
	TaxCents int64 `json:"taxCents"`
	// TotalCents is the payable line total, in minor units.
	TotalCents int64 `json:"totalCents"`
	// InventoryItemIDs lists the inventory item ids held for this line.
	InventoryItemIDs []string `json:"inventoryItemIds"`
}

// RetailFulfilItem names how many units of one order line ship in a parcel.
type RetailFulfilItem struct {
	// LineID is the order line id ("l1", "l2", ...) being shipped.
	LineID string `json:"lineId" url:"-"`
	// Quantity is the positive unit count of lineId included in this shipment.
	Quantity int `json:"quantity" url:"-"`
}

// RetailFulfilment is one recorded shipment parcel against a retail order.
type RetailFulfilment struct {
	// ID is the fulfilment record id in models/fulfillmentmodel, once written.
	ID string `json:"id,omitempty"`
	// Key is the caller's idempotency key for this shipment.
	Key string `json:"key"`
	// Items lists the order lines and quantities shipped in this parcel.
	Items []RetailFulfilItem `json:"items"`
	// TrackingNumber is the carrier tracking number, when provided.
	TrackingNumber string `json:"trackingNumber,omitempty"`
	// Carrier is the shipping carrier name, when provided.
	Carrier string `json:"carrier,omitempty"`
	// CreatedAt is when the shipment was recorded, RFC 3339 UTC.
	CreatedAt string `json:"createdAt"`
}

// RetailRefundRecord is one recorded refund attempt against a retail order.
type RetailRefundRecord struct {
	// ID is the refund record identifier.
	ID string `json:"id"`
	// Key is the caller's idempotency key for this refund.
	Key string `json:"key"`
	// Cents is the refunded amount in minor units of the order currency.
	Cents int64 `json:"cents"`
	// Status is "pending", "succeeded" or "failed".
	Status string `json:"status"`
	// Reason is the optional operator-supplied refund note; omitted when empty.
	Reason string `json:"reason,omitempty"`
	// ProviderRef is the payment processor's refund transaction id, when settled.
	ProviderRef string `json:"providerRef,omitempty"`
	// CreatedAt is when the refund was recorded, RFC 3339 UTC.
	CreatedAt string `json:"createdAt"`
}

// RetailOrder is a placed physical-goods order with its payment, stock-fulfilment and refund ledger.
type RetailOrder struct {
	// ID is the order's unique id in the seller org's store.
	ID string `json:"id"`
	// Number is the human-readable sequential order number in the seller org's store.
	Number int `json:"number"`
	// Currency is the uppercase ISO 4217 currency code every monetary field is denominated in.
	Currency string `json:"currency"`
	// Email is the buyer's email address.
	Email string `json:"email"`
	// UserID is the signed-in buyer's customer id; omitted for a guest order.
	UserID string `json:"userId,omitempty"`
	// Status is the order lifecycle state: "open", "completed" (all units shipped) or "cancelled".
	Status string `json:"status"`
	// PaymentStatus is "unpaid", "authorized", "paid", "partially_refunded", "refunded" or "failed".
	PaymentStatus string `json:"paymentStatus"`
	// FulfilmentStatus is "unfulfilled", "partially_fulfilled" or "fulfilled".
	FulfilmentStatus string `json:"fulfilmentStatus"`
	// Failure names the refusal code when a cancelled order ended unpaid; omitted otherwise.
	Failure string `json:"failure,omitempty"`
	// RegionID is the market region id that priced the order.
	RegionID string `json:"regionId"`
	// Country is the uppercase ISO 3166-1 alpha-2 shipping destination country.
	Country string `json:"country"`
	// TaxInclusive is true when prices include tax (VAT) rather than adding tax on top.
	TaxInclusive bool `json:"taxInclusive"`
	// Lines are the ordered items with per-line pricing and fulfilled counts.
	Lines []RetailOrderLine `json:"lines"`
	// Shipping is the shipping option and charge snapshotted on the order.
	Shipping RetailShipping `json:"shipping"`
	// Promotions lists promotions applied at placement; omitted when none applied.
	Promotions []RetailPromotion `json:"promotions,omitempty"`
	// SubtotalCents is the sum of line list prices before discounts, in minor units.
	SubtotalCents int64 `json:"subtotalCents"`
	// DiscountCents is the total discount across lines and shipping, in minor units.
	DiscountCents int64 `json:"discountCents"`
	// ShippingCents is the shipping list price before shipping discounts, in minor units.
	ShippingCents int64 `json:"shippingCents"`
	// TaxCents is the total tax across lines and shipping, in minor units.
	TaxCents int64 `json:"taxCents"`
	// TotalCents is the total order amount payable, in minor units.
	TotalCents int64 `json:"totalCents"`
	// CapturedCents is the minor-unit amount captured at the payment processor.
	CapturedCents int64 `json:"capturedCents"`
	// RefundedCents is the minor-unit amount whose refunds have succeeded.
	RefundedCents int64 `json:"refundedCents"`
	// RefundableCents is the minor-unit amount still available to refund (captured less succeeded and pending refunds).
	RefundableCents int64 `json:"refundableCents"`
	// PaymentRef is the payment processor's authorization or capture reference, when present.
	PaymentRef string `json:"paymentRef,omitempty"`
	// PaymentAttemptedAt is RFC 3339 UTC when the processor was first asked to authorize; omitted if never contacted.
	PaymentAttemptedAt string `json:"paymentAttemptedAt,omitempty"`
	// Fulfilments lists recorded parcels shipped against this order; omitted before any shipment.
	Fulfilments []RetailFulfilment `json:"fulfilments,omitempty"`
	// Refunds lists refund records against this order; omitted when none exist.
	Refunds []RetailRefundRecord `json:"refunds,omitempty"`
	// ShippingAddress is the parcel destination address.
	ShippingAddress RetailAddress `json:"shippingAddress"`
	// BillingAddress is the billing address recorded on the order.
	BillingAddress RetailAddress `json:"billingAddress"`
	// CreatedAt is when the order was created, RFC 3339 UTC.
	CreatedAt string `json:"createdAt"`
}

// RetailFulfilIn records one idempotent shipment parcel and deducts its held stock.
type RetailFulfilIn struct {
	// ID is the target order id from the URL path.
	ID string `json:"id"`
	// Key is the caller's idempotency key for this shipment; repeating the same key and items is a safe no-op.
	Key string `json:"key" url:"-"`
	// Items lists the order line ids and positive unit counts shipped in this parcel.
	Items []RetailFulfilItem `json:"items" url:"-"`
	// TrackingNumber is the optional carrier tracking number attached to the parcel.
	TrackingNumber string `json:"trackingNumber,omitempty" url:"-"`
	// Carrier is the optional shipping carrier name attached to the parcel.
	Carrier string `json:"carrier,omitempty" url:"-"`
}

// RetailRefundIn issues an idempotent full or partial processor refund against a paid retail order.
type RetailRefundIn struct {
	// ID is the target order id from the URL path.
	ID string `json:"id"`
	// Key is the caller's idempotency key for this refund; repeating the same key and amount settles or echoes the same refund.
	Key string `json:"key" url:"-"`
	// AmountCents is the positive minor-unit amount to refund, bounded by refundableCents.
	AmountCents int64 `json:"amountCents" url:"-"`
	// Reason is an optional note explaining why the refund was issued.
	Reason string `json:"reason,omitempty" url:"-"`
}

// retailOps binds the retail checkout operations as named methods so cmd/zipdoc
// lifts their doc comments into the typed operation registry.
type retailOps struct{}

// exposeRetail registers the six typed retail order operations under /v1/commerce/retail.
func exposeRetail(app *zip.App) {
	o := retailOps{}
	g := app.Group("/v1/commerce/retail")
	g.Post("/shipping-options", o.options,
		zip.WithOperationID("listRetailShippingOptions"),
		zip.WithSummary("List priced shipping options serving a retail destination"),
		zip.WithTags("commerce"))
	g.Post("/quote", o.quote,
		zip.WithOperationID("quoteRetailOrder"),
		zip.WithSummary("Price a retail basket on the server with tax, shipping and stock checks"),
		zip.WithTags("commerce"))
	g.Post("/orders", o.place,
		zip.WithOperationID("placeRetailOrder"),
		zip.WithSummary("Place an idempotent retail order, holding stock and capturing payment"),
		zip.WithTags("commerce"),
		zip.WithStatus(http.StatusCreated))
	g.Get("/orders/:id", o.read,
		zip.WithOperationID("getRetailOrder"),
		zip.WithSummary("Read one retail order with its lines, shipments and refunds"),
		zip.WithTags("commerce"))
	g.Post("/orders/:id/fulfil", o.fulfil,
		zip.WithOperationID("fulfilRetailOrder"),
		zip.WithSummary("Record a shipment parcel on a paid retail order and deduct held stock"),
		zip.WithTags("commerce"))
	g.Post("/orders/:id/refund", o.refund,
		zip.WithOperationID("refundRetailOrder"),
		zip.WithSummary("Refund part or all of a captured retail order"),
		zip.WithTags("commerce"))
}

// Lists the shipping options that serve a destination in the caller org's store,
// priced in the destination market's currency and ordered cheapest first.
//
// Options that do not cover the destination or carry no price in the market's
// currency are omitted rather than guessed at. An empty list means the market
// exists and nothing currently ships to that destination.
//
// A named handler, not a closure, so zipdoc can lift this prose into the registry.
func (retailOps) options(ctx context.Context, in *RetailShippingQuery) (*RetailShippingOptions, error) {
	org, found, err := existingOrgOf(ctx, "list retail shipping options")
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, zip.ErrNotFound("no market sells to this destination")
	}
	svc, err := retailServiceForOrg(ctx, org)
	if err != nil {
		return nil, mapRetailErr("list retail shipping options", err)
	}
	opts, err := svc.ShippingOptions(ctx, org, in.Country, in.Province, in.RegionID)
	if err != nil {
		return nil, mapRetailErr("list retail shipping options", err)
	}
	out := &RetailShippingOptions{Options: make([]RetailShipping, 0, len(opts))}
	for _, q := range opts {
		out.Options = append(out.Options, fromRetailShipping(q))
	}
	return out, nil
}

// Prices a retail basket entirely from the caller org's catalog in the destination
// market's currency, evaluating promotions, tax and shipping and verifying stock on
// hand without holding inventory or charging a card.
//
// Client-supplied prices do not exist on the input: every unit amount comes from
// the catalog for the market serving shippingAddress.country, and a missing price,
// tax region or stock item refuses the quote rather than defaulting.
//
// A named handler, not a closure, so zipdoc can lift this prose into the registry.
func (retailOps) quote(ctx context.Context, in *RetailQuoteIn) (*RetailQuote, error) {
	org, found, err := existingOrgOf(ctx, "quote retail order")
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, zip.ErrNotFound("no market sells to this destination")
	}
	svc, err := retailServiceForOrg(ctx, org)
	if err != nil {
		return nil, mapRetailErr("quote retail order", err)
	}
	q, err := svc.Quote(ctx, org, toRetailQuoteIn(in))
	if err != nil {
		return nil, mapRetailErr("quote retail order", err)
	}
	return fromRetailQuote(q), nil
}

// Places a retail order in the caller org's store: prices the basket on the server,
// checks expectedTotalCents when given, reserves stock, authorizes the payment token
// and captures it.
//
// Placement is idempotent on idempotencyKey: repeating the same key and request
// returns the same order without reserving stock or charging twice, while reusing a
// key with different lines or another payment token answers 409. If the processor
// outcome was unknown, repeating the identical request reconciles capture before
// retrying.
//
// Only an admin of the seller org, or SuperAdmin, may place an order here: it
// charges a payment token, and being signed in to the org is not leave to.
//
// A named handler, not a closure, so zipdoc can lift this prose into the registry.
func (retailOps) place(ctx context.Context, in *RetailPlaceIn) (*RetailOrder, error) {
	if !cloud.Admin.Admits(cloud.AuthorityIn(ctx)) {
		return nil, cloud.Admin.Refusal()
	}
	org, err := orgOf(ctx, "place retail order")
	if err != nil {
		return nil, err
	}
	svc, err := retailServiceForOrg(ctx, org)
	if err != nil {
		return nil, mapRetailErr("place retail order", err)
	}
	ord, err := svc.PlaceOrder(ctx, org, toRetailPlaceIn(in))
	if err != nil {
		return nil, mapRetailErr("place retail order", err)
	}
	view := fromRetailOrder(ord)
	if !org.TestMode() && view != nil && view.Email != "" && view.Status != "cancelled" &&
		(view.PaymentStatus == "paid" || view.PaymentStatus == "authorized") {
		items := make([]crm.TransactionItem, 0, len(view.Lines))
		for _, l := range view.Lines {
			items = append(items, crm.TransactionItem{
				SKU:         l.SKU,
				Title:       l.Title,
				Quantity:    int64(l.Quantity),
				UnitCents:   l.UnitCents,
				AmountCents: l.TotalCents,
			})
		}
		coupon := ""
		if len(view.Promotions) > 0 {
			coupon = view.Promotions[0].Code
		}
		fileCRMTransaction(org.Name, crm.Transaction{
			Kind:          crm.TxOrder,
			Ref:           cmp.Or(view.PaymentRef, view.ID),
			OrderNumber:   strconv.Itoa(view.Number),
			Email:         view.Email,
			User:          view.UserID,
			Name:          cmp.Or(view.ShippingAddress.Name, view.BillingAddress.Name),
			Channel:       "retail",
			AmountCents:   view.TotalCents,
			SubtotalCents: view.SubtotalCents,
			TaxCents:      view.TaxCents,
			ShippingCents: view.ShippingCents,
			DiscountCents: view.DiscountCents,
			Currency:      view.Currency,
			Coupon:        coupon,
			PaymentMethod: "card",
			Items:         items,
			At:            time.Now(),
		})
	}
	return view, nil
}

// Reads one retail order from the caller org's store, including its per-line
// fulfilled counts, recorded parcels and refund history.
//
// Only an admin of the org, or SuperAdmin, reads orders through the merchant API;
// an order belonging to another tenant is absent from the org's store and answers
// 404 rather than 403.
//
// A named handler, not a closure, so zipdoc can lift this prose into the registry.
func (retailOps) read(ctx context.Context, in *RetailOrderRef) (*RetailOrder, error) {
	org, found, err := stewarded(ctx, "get retail order")
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, zip.ErrNotFound("retail order not found")
	}
	svc, err := retailServiceForOrg(ctx, org)
	if err != nil {
		return nil, mapRetailErr("get retail order", err)
	}
	ord, err := svc.Get(ctx, org, in.ID)
	if err != nil {
		return nil, mapRetailErr("get retail order", err)
	}
	return fromRetailOrder(ord), nil
}

// Records a shipment parcel for part or all of a paid retail order and deducts the
// corresponding held inventory, keyed idempotently by key.
//
// Only an admin of the seller org, or SuperAdmin, may fulfil an order. Repeating
// the same key and items returns the updated order without moving stock twice;
// shipping more units than remain unfulfilled answers 409.
//
// A named handler, not a closure, so zipdoc can lift this prose into the registry.
func (retailOps) fulfil(ctx context.Context, in *RetailFulfilIn) (*RetailOrder, error) {
	if !cloud.Admin.Admits(cloud.AuthorityIn(ctx)) {
		return nil, cloud.Admin.Refusal()
	}
	org, found, err := existingOrgOf(ctx, "fulfil retail order")
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, zip.ErrNotFound("retail order not found")
	}
	svc, err := retailServiceForOrg(ctx, org)
	if err != nil {
		return nil, mapRetailErr("fulfil retail order", err)
	}
	items := make([]retail.FulfilItem, len(in.Items))
	for i, it := range in.Items {
		items[i] = retail.FulfilItem{LineID: it.LineID, Quantity: it.Quantity}
	}
	ord, err := svc.Fulfil(ctx, org, retail.FulfilIn{
		OrderID:        in.ID,
		Key:            in.Key,
		Items:          items,
		TrackingNumber: in.TrackingNumber,
		Carrier:        in.Carrier,
	})
	if err != nil {
		return nil, mapRetailErr("fulfil retail order", err)
	}
	return fromRetailOrder(ord), nil
}

// Refunds part or all of what a paid retail order captured at the payment
// processor, bounded by refundableCents and keyed idempotently by key.
//
// Only an admin of the seller org, or SuperAdmin, may refund an order. Repeating
// the same key and amount settles a pending refund or echoes a completed one
// without refunding twice; a refund moves money only and never restocks goods.
//
// A named handler, not a closure, so zipdoc can lift this prose into the registry.
func (retailOps) refund(ctx context.Context, in *RetailRefundIn) (*RetailOrder, error) {
	if !cloud.Admin.Admits(cloud.AuthorityIn(ctx)) {
		return nil, cloud.Admin.Refusal()
	}
	org, found, err := existingOrgOf(ctx, "refund retail order")
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, zip.ErrNotFound("retail order not found")
	}
	svc, err := retailServiceForOrg(ctx, org)
	if err != nil {
		return nil, mapRetailErr("refund retail order", err)
	}
	ord, err := svc.Refund(ctx, org, retail.RefundIn{
		OrderID:     in.ID,
		Key:         in.Key,
		AmountCents: in.AmountCents,
		Reason:      in.Reason,
	})
	if err != nil {
		return nil, mapRetailErr("refund retail order", err)
	}
	view := fromRetailOrder(ord)
	if !org.TestMode() && view != nil && view.Email != "" && in.AmountCents > 0 {
		ref := view.ID + ":refund:" + cmp.Or(in.Key, strconv.FormatInt(in.AmountCents, 10))
		failed := false
		for _, rf := range view.Refunds {
			if rf.Key == in.Key {
				if rf.Status == "failed" {
					failed = true
				} else {
					ref = cmp.Or(rf.ProviderRef, rf.ID, ref)
				}
				break
			}
		}
		if !failed {
			fileCRMTransaction(org.Name, crm.Transaction{
				Kind:        crm.TxRefund,
				Ref:         ref,
				OrderNumber: strconv.Itoa(view.Number),
				Email:       view.Email,
				User:        view.UserID,
				Channel:     "retail",
				AmountCents: in.AmountCents,
				Currency:    view.Currency,
				Note:        in.Reason,
				At:          time.Now(),
			})
		}
	}
	return view, nil
}

// retailErrorStatus maps every retail sentinel to its HTTP status code.
func retailErrorStatus(err error) int {
	switch {
	case errors.Is(err, retail.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, retail.ErrOutOfStock),
		errors.Is(err, retail.ErrPriceChanged),
		errors.Is(err, retail.ErrKeyReused),
		errors.Is(err, retail.ErrInProgress),
		errors.Is(err, retail.ErrNotPaid),
		errors.Is(err, retail.ErrOverFulfil),
		errors.Is(err, retail.ErrRefundCap),
		errors.Is(err, retail.ErrConflict):
		return http.StatusConflict
	case errors.Is(err, retail.ErrPaymentDeclined),
		errors.Is(err, retail.ErrPaymentActionRequired),
		errors.Is(err, retail.ErrCaptureRefused),
		errors.Is(err, retail.ErrRefundDeclined):
		return http.StatusPaymentRequired
	case errors.Is(err, retail.ErrInvalid),
		errors.Is(err, retail.ErrNoMarket),
		errors.Is(err, retail.ErrNoCurrency),
		errors.Is(err, retail.ErrNoPrice),
		errors.Is(err, retail.ErrVariantUnavailable),
		errors.Is(err, retail.ErrNotStocked),
		errors.Is(err, retail.ErrNoTaxRegion),
		errors.Is(err, retail.ErrShippingUnavailable),
		errors.Is(err, retail.ErrPromotion),
		errors.Is(err, retail.ErrProcessorNotOffered),
		errors.Is(err, processor.ErrCurrencyNotSupported):
		return http.StatusBadRequest
	case errors.Is(err, retail.ErrPaymentUnknown):
		return http.StatusBadGateway
	default:
		return http.StatusInternalServerError
	}
}

func mapRetailErr(op string, err error) error {
	return zip.Errorf(retailErrorStatus(err), "%s: %v", op, err)
}

func toRetailAddress(a RetailAddress) ct.Address {
	return ct.Address{
		Name:       a.Name,
		Line1:      a.Line1,
		Line2:      a.Line2,
		City:       a.City,
		State:      a.State,
		PostalCode: a.PostalCode,
		Country:    a.Country,
	}
}

func fromRetailAddress(a ct.Address) RetailAddress {
	return RetailAddress{
		Name:       a.Name,
		Line1:      a.Line1,
		Line2:      a.Line2,
		City:       a.City,
		State:      a.State,
		PostalCode: a.PostalCode,
		Country:    a.Country,
	}
}

func toRetailQuoteIn(in *RetailQuoteIn) retail.QuoteIn {
	lines := make([]retail.Line, len(in.Lines))
	for i, l := range in.Lines {
		lines[i] = retail.Line{VariantID: l.VariantID, Quantity: l.Quantity}
	}
	return retail.QuoteIn{
		Lines:            lines,
		ShippingAddress:  toRetailAddress(in.ShippingAddress),
		RegionID:         in.RegionID,
		ShippingOptionID: in.ShippingOptionID,
		PromoCodes:       append([]string(nil), in.PromoCodes...),
	}
}

func toRetailPlaceIn(in *RetailPlaceIn) retail.PlaceIn {
	lines := make([]retail.Line, len(in.Lines))
	for i, l := range in.Lines {
		lines[i] = retail.Line{VariantID: l.VariantID, Quantity: l.Quantity}
	}
	return retail.PlaceIn{
		QuoteIn: retail.QuoteIn{
			Lines:            lines,
			ShippingAddress:  toRetailAddress(in.ShippingAddress),
			RegionID:         in.RegionID,
			ShippingOptionID: in.ShippingOptionID,
			PromoCodes:       append([]string(nil), in.PromoCodes...),
		},
		Customer:           retail.Customer{UserID: in.Customer.UserID, Email: in.Customer.Email},
		BillingAddress:     toRetailAddress(in.BillingAddress),
		Payment:            retail.PaymentIn{Token: in.Payment.Token, CustomerID: in.Payment.CustomerID},
		IdempotencyKey:     in.IdempotencyKey,
		ExpectedTotalCents: in.ExpectedTotalCents,
	}
}

func fromRetailShipping(s retail.QuoteShipping) RetailShipping {
	return RetailShipping{
		OptionID:      s.OptionID,
		Name:          s.Name,
		PriceCents:    s.PriceCents,
		DiscountCents: s.DiscountCents,
		TaxCents:      s.TaxCents,
	}
}

func fromRetailQuoteLine(l retail.QuoteLine) RetailQuoteLine {
	return RetailQuoteLine{
		LineID:           l.LineID,
		VariantID:        l.VariantID,
		ProductID:        l.ProductID,
		SKU:              l.SKU,
		Title:            l.Title,
		Quantity:         l.Quantity,
		UnitCents:        l.UnitCents,
		ListCents:        l.ListCents,
		DiscountCents:    l.DiscountCents,
		TaxRate:          l.TaxRate,
		TaxCents:         l.TaxCents,
		TotalCents:       l.TotalCents,
		InventoryItemIDs: append([]string(nil), l.InventoryItemIDs...),
	}
}

func fromRetailPromotions(ps []retail.AppliedPromotion) []RetailPromotion {
	if len(ps) == 0 {
		return nil
	}
	out := make([]RetailPromotion, len(ps))
	for i, p := range ps {
		out[i] = RetailPromotion{
			Code:          p.Code,
			PromotionID:   p.PromotionID,
			DiscountCents: p.DiscountCents,
		}
	}
	return out
}

func fromRetailQuote(q *retail.Quote) *RetailQuote {
	lines := make([]RetailQuoteLine, len(q.Lines))
	for i, l := range q.Lines {
		lines[i] = fromRetailQuoteLine(l)
	}
	return &RetailQuote{
		Currency:      q.Currency,
		RegionID:      q.RegionID,
		Country:       q.Country,
		TaxInclusive:  q.TaxInclusive,
		Lines:         lines,
		Shipping:      fromRetailShipping(q.Shipping),
		Promotions:    fromRetailPromotions(q.Promotions),
		SubtotalCents: q.SubtotalCents,
		DiscountCents: q.DiscountCents,
		ShippingCents: q.ShippingCents,
		TaxCents:      q.TaxCents,
		TotalCents:    q.TotalCents,
	}
}

func fromRetailOrder(o *retail.Order) *RetailOrder {
	lines := make([]RetailOrderLine, len(o.Lines))
	for i, l := range o.Lines {
		lines[i] = RetailOrderLine{
			LineID:           l.LineID,
			VariantID:        l.VariantID,
			ProductID:        l.ProductID,
			SKU:              l.SKU,
			Title:            l.Title,
			Quantity:         l.Quantity,
			Fulfilled:        l.Fulfilled,
			UnitCents:        l.UnitCents,
			ListCents:        l.ListCents,
			DiscountCents:    l.DiscountCents,
			TaxRate:          l.TaxRate,
			TaxCents:         l.TaxCents,
			TotalCents:       l.TotalCents,
			InventoryItemIDs: append([]string(nil), l.InventoryItemIDs...),
		}
	}
	var fulfs []RetailFulfilment
	if len(o.Fulfilments) > 0 {
		fulfs = make([]RetailFulfilment, len(o.Fulfilments))
		for i, f := range o.Fulfilments {
			items := make([]RetailFulfilItem, len(f.Items))
			for j, it := range f.Items {
				items[j] = RetailFulfilItem{LineID: it.LineID, Quantity: it.Quantity}
			}
			fulfs[i] = RetailFulfilment{
				ID:             f.ID,
				Key:            f.Key,
				Items:          items,
				TrackingNumber: f.TrackingNumber,
				Carrier:        f.Carrier,
				CreatedAt:      f.CreatedAt.UTC().Format(time.RFC3339),
			}
		}
	}
	var refunds []RetailRefundRecord
	if len(o.Refunds) > 0 {
		refunds = make([]RetailRefundRecord, len(o.Refunds))
		for i, r := range o.Refunds {
			refunds[i] = RetailRefundRecord{
				ID:          r.ID,
				Key:         r.Key,
				Cents:       r.Cents,
				Status:      r.Status,
				Reason:      r.Reason,
				ProviderRef: r.ProviderRef,
				CreatedAt:   r.CreatedAt.UTC().Format(time.RFC3339),
			}
		}
	}
	attempted := ""
	if !o.PaymentAttemptedAt.IsZero() {
		attempted = o.PaymentAttemptedAt.UTC().Format(time.RFC3339)
	}
	return &RetailOrder{
		ID:                 o.ID,
		Number:             o.Number,
		Currency:           o.Currency,
		Email:              o.Email,
		UserID:             o.UserID,
		Status:             o.Status,
		PaymentStatus:      o.PaymentStatus,
		FulfilmentStatus:   o.FulfilmentStatus,
		Failure:            o.Failure,
		RegionID:           o.RegionID,
		Country:            o.Country,
		TaxInclusive:       o.TaxInclusive,
		Lines:              lines,
		Shipping:           fromRetailShipping(o.Shipping),
		Promotions:         fromRetailPromotions(o.Promotions),
		SubtotalCents:      o.SubtotalCents,
		DiscountCents:      o.DiscountCents,
		ShippingCents:      o.ShippingCents,
		TaxCents:           o.TaxCents,
		TotalCents:         o.TotalCents,
		CapturedCents:      o.CapturedCents,
		RefundedCents:      o.RefundedCents,
		RefundableCents:    o.RefundableCents,
		PaymentRef:         o.PaymentRef,
		PaymentAttemptedAt: attempted,
		Fulfilments:        fulfs,
		Refunds:            refunds,
		ShippingAddress:    fromRetailAddress(o.ShippingAddress),
		BillingAddress:     fromRetailAddress(o.BillingAddress),
		CreatedAt:          o.CreatedAt.UTC().Format(time.RFC3339),
	}
}
