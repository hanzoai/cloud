// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package commerce

// THE SHOPPER SURFACE — what a shopping agent may do with the CALLER'S OWN carts.
//
// It is a thin, narrower door onto the cart that cart.go already serves, and it
// adds no cart logic of its own: a read is loadCart, a change is cartOps.set (which
// is the module's own SetItem), an open is cartOps.open. What is new is only what an
// agent needs and the org-wide cart surface does not give it:
//
//   - SHOPPER SCOPE. /v1/commerce/cart reads any cart of the org by id and lists the
//     org's carts to an admin. Here a cart is the caller's only when it names the
//     caller as its shopper (Cart.User == the validated subject). Another person's
//     cart, a guest cart and another org's cart are all 404 — never 403, so the id
//     space cannot be probed.
//   - IDENTITY IS NEVER AN INPUT. The org and the shopper come from the validated
//     principal parked on the context; no request field names either.
//   - PROVENANCE. Every answer says which store it was read from (source) and when
//     (as_of), so an agent can cite the figure it quotes and a reader can see how
//     stale it may be.
//
// WHAT THIS GROUP NEVER DOES, and a test walks its routes to hold it there: take
// money. There is no pay, complete or checkout op under /v1/commerce/shop. Turning
// a cart into an order needs a human's payment authorisation (an idempotency key and
// a shared payment token) that a model must never hold, so that step stays on the
// checkout family and out of reach of this group.
//
// The rest of the surface: fitment and product reads (shop_fit.go) and the shopper's
// own orders (shop_order.go). NOT HERE, because nothing real backs it in this
// repository: free-text part search (that is /v1/search), a server-side garage and a
// handoff to a person. They are left out rather than stubbed — see apps/commerce/LLM.md.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"net/http"
	"strings"
	"time"

	commercedatastore "hanzo.ai/commerce/datastore"
	cartmodel "hanzo.ai/commerce/models/cart"
	"zap-proto.io/zip"

	"hanzo.ai/cloud/sdk/principal"
)

// shopPrefix is the group's address. It is a constant so the guard test and the
// registration cannot name different groups.
const shopPrefix = "/v1/commerce/shop"

// shopSource names the store every answer here is read from.
const shopSource = "commerce.cart"

// ShopCartQuery narrows the shopper's own carts listed.
type ShopCartQuery struct {
	// Limit is how many carts to answer, newest first; absent is 50, and at most 200.
	Limit int `json:"limit,omitempty"`
}

// ShopCartOpen is a new cart for the caller to fill. The shopper and the org are the
// caller's own and cannot be named here.
type ShopCartOpen struct {
	// Currency is the ISO 4217 code the cart is priced in. Empty means usd.
	Currency string `json:"currency,omitempty" url:"-"`
}

// ShopItemSet sets one line's quantity in the caller's own cart.
type ShopItemSet struct {
	// ID is the cart to amend, from the path.
	ID string `json:"id"`
	// Product names the catalog product to set, by its id or URL slug. Give this or
	// Variant, never both.
	Product string `json:"product,omitempty" url:"-"`
	// Variant names the sellable variant to set, by its id or SKU.
	Variant string `json:"variant,omitempty" url:"-"`
	// Quantity is how many the cart should hold AFTER this call, not a delta. Zero
	// removes the line.
	Quantity int `json:"quantity" url:"-"`
}

// ShopCartView is a cart as the shop surface shows it: the cart's identity and lines as
// stored, and totals DERIVED from those lines. The totals are pointers so a cart that
// cannot be priced publishes none at all: an unpriced cart must never read as free.
type ShopCartView struct {
	// ID is the cart's id.
	ID string `json:"id"`
	// Status is "active", "ordered" or "discarded".
	Status string `json:"status"`
	// Currency is the ISO 4217 code every amount is denominated in.
	Currency string `json:"currency"`
	// Email is the shopper's address, when the cart carries one.
	Email string `json:"email,omitempty"`
	// User is the shopper the cart belongs to.
	User string `json:"user,omitempty"`
	// Store is the storefront the cart is being filled on.
	Store string `json:"store,omitempty"`
	// Order is the order this cart became, once checkout completed it.
	Order string `json:"order,omitempty"`
	// Items are the cart's lines, in the order they were added.
	Items []CartItem `json:"items"`
	// LineTotalCents is the sum of the lines, in whole cents. Absent when Priced is false.
	LineTotalCents *int64 `json:"lineTotalCents,omitempty"`
	// DiscountCents is always zero when present: a cart with a discount is not priced.
	DiscountCents *int64 `json:"discountCents,omitempty"`
	// SubtotalCents equals LineTotalCents. Absent when Priced is false.
	SubtotalCents *int64 `json:"subtotalCents,omitempty"`
	// TotalCents is the merchandise total BEFORE shipping and tax, never what the
	// shopper will pay (see ShippingAndTaxIncluded). Absent when Priced is false.
	TotalCents *int64 `json:"totalCents,omitempty"`
	// Priced reports whether the totals were derived from the lines.
	Priced bool `json:"priced"`
	// Unpriced says why no totals are published, when Priced is false: a coupon or
	// discount, a line in another currency, or a sum too large to add up.
	Unpriced string `json:"unpriced,omitempty"`
	// ShippingAndTaxIncluded is always false: shipping and tax are resolved at checkout.
	ShippingAndTaxIncluded bool `json:"shipping_and_tax_included"`
	// CreatedAt is when the cart was opened, RFC3339.
	CreatedAt string `json:"createdAt,omitempty"`
	// UpdatedAt is when the cart was last amended, RFC3339.
	UpdatedAt string `json:"updatedAt,omitempty"`
}

// ShopCart is one of the caller's carts and where it was read from.
type ShopCart struct {
	// Cart is the cart, priced from its lines or marked unpriced.
	Cart ShopCartView `json:"cart"`
	// Source names the store the cart was read from.
	Source string `json:"source"`
	// AsOf is when it was read, RFC3339 UTC.
	AsOf string `json:"as_of"`
}

// ShopCarts is the caller's own carts and where they were read from.
type ShopCarts struct {
	// Carts is the page, newest first.
	Carts []ShopCartView `json:"carts"`
	// Count is how many carts the caller holds, whatever the page shows.
	Count int `json:"count"`
	// Source names the store the carts were read from.
	Source string `json:"source"`
	// AsOf is when they were read, RFC3339 UTC.
	AsOf string `json:"as_of"`
}

// ShopQuoteLine is one priced line of a quote.
type ShopQuoteLine struct {
	// ID is the line's id, as setShopCartItem addresses it.
	ID string `json:"id"`
	// Name is the item's display name cached on the line.
	Name string `json:"name,omitempty"`
	// SKU is the line's stock-keeping unit, when it has one.
	SKU string `json:"sku,omitempty"`
	// Quantity is how many units the line holds.
	Quantity int `json:"quantity"`
	// UnitCents is the price cached on the line when it was added, in whole cents.
	UnitCents int64 `json:"unit_cents"`
	// LineCents is UnitCents times Quantity, or zero for a line a promotion made free.
	LineCents int64 `json:"line_cents"`
}

// ShopQuote is what the lines of a cart come to, from the prices cached on them.
type ShopQuote struct {
	// Cart is the cart quoted.
	Cart string `json:"cart"`
	// Currency is the ISO 4217 code every amount is denominated in.
	Currency string `json:"currency"`
	// Lines are the priced lines.
	Lines []ShopQuoteLine `json:"lines"`
	// MerchandiseCents is the sum of the lines, in whole cents.
	MerchandiseCents int64 `json:"merchandise_cents"`
	// DiscountCents is always zero: a cart carrying a coupon or discount is refused, not quoted.
	DiscountCents int64 `json:"discount_cents"`
	// SubtotalCents equals MerchandiseCents.
	SubtotalCents int64 `json:"subtotal_cents"`
	// ShippingAndTaxIncluded is always false: shipping and tax are resolved at
	// checkout, so nothing here may be quoted to a shopper as what they will pay.
	ShippingAndTaxIncluded bool `json:"shipping_and_tax_included"`
	// Final is always false: a quote is an estimate from cached prices, not an offer.
	Final bool `json:"final"`
	// Source names where the lines and prices were read from.
	Source string `json:"source"`
	// AsOf is when they were read, RFC3339 UTC.
	AsOf string `json:"as_of"`
}

// shopOps binds the shopper ops. Methods, so cmd/zipdoc can lift their prose.
type shopOps struct{}

// exposeShop publishes the shopper surface. Mount calls it. There is deliberately
// no registration here that can move money; the guard test walks this group.
func exposeShop(app *zip.App) {
	o := shopOps{}
	g := app.Group(shopPrefix)
	g.Get("/carts", o.list,
		zip.WithOperationID("listShopCarts"),
		zip.WithSummary("List the caller's own carts, newest first"),
		zip.WithTags("shop"))
	g.Post("/carts", o.open,
		zip.WithOperationID("openShopCart"),
		zip.WithSummary("Open an empty cart for the caller"),
		zip.WithTags("shop"),
		zip.WithStatus(http.StatusCreated))
	g.Get("/carts/:id", o.read,
		zip.WithOperationID("getShopCart"),
		zip.WithSummary("Read one of the caller's own carts"),
		zip.WithTags("shop"))
	g.Post("/carts/:id/item", o.set,
		zip.WithOperationID("setShopCartItem"),
		zip.WithSummary("Set one item's quantity in the caller's cart; zero removes it"),
		zip.WithTags("shop"))
	g.Get("/carts/:id/quote", o.quote,
		zip.WithOperationID("quoteShopCart"),
		zip.WithSummary("Price the lines of the caller's cart, before shipping and tax"),
		zip.WithTags("shop"))
	g.Get("/fit", o.fit,
		zip.WithOperationID("getShopFit"),
		zip.WithSummary("Whether one part fits one car, from the merchant's recorded verdict"),
		zip.WithTags("shop"))
	g.Get("/fits", o.fits,
		zip.WithOperationID("listShopFits"),
		zip.WithSummary("Every part that may be offered for one car"),
		zip.WithTags("shop"))
	g.Get("/products/:id", o.product,
		zip.WithOperationID("getShopProduct"),
		zip.WithSummary("Read one part as the store's catalogue holds it"),
		zip.WithTags("shop"))
	g.Get("/orders", o.orders,
		zip.WithOperationID("listShopOrders"),
		zip.WithSummary("List the caller's own orders, newest first"),
		zip.WithTags("shop"))
	g.Get("/orders/:id", o.order,
		zip.WithOperationID("getShopOrder"),
		zip.WithSummary("Read one of the caller's own orders"),
		zip.WithTags("shop"))
}

// Lists the caller's own carts, newest first.
//
// Only carts that name the caller as their shopper are listed; guest carts and other
// people's carts in the same org are not, whoever asks. The org and the shopper come
// from the signed-in principal, never from the request. The answer says which store it
// was read from (source) and when (as_of).
func (shopOps) list(ctx context.Context, in *ShopCartQuery) (*ShopCarts, error) {
	who, err := shopperOf(ctx, "list shop carts")
	if err != nil {
		return nil, err
	}
	out := &ShopCarts{Carts: []ShopCartView{}, Source: shopSource}
	org, found, err := existingOrgOf(ctx, "list shop carts")
	if err != nil {
		return nil, err
	}
	if found {
		var rows []*cartmodel.Cart
		q := cartmodel.Query(commercedatastore.New(org.Namespaced(ctx))).
			Filter("UserId=", who).Order("-CreatedAt")
		if _, err := q.GetAll(&rows); err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "list shop carts: %v", err)
		}
		limit := pageOf(in.Limit)
		for _, c := range rows {
			if c.UserId != who { // the filter is the query; this is the invariant
				continue
			}
			if out.Count < limit {
				out.Carts = append(out.Carts, shopAnswer(c).Cart)
			}
			out.Count++
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, cancelled(err)
	}
	out.AsOf = asOf()
	return out, nil
}

// Opens an empty cart that belongs to the caller.
//
// The caller becomes the cart's shopper; the request cannot name another shopper, org
// or store. Hold the id and add items with setShopCartItem.
func (shopOps) open(ctx context.Context, in *ShopCartOpen) (*ShopCart, error) {
	who, err := shopperOf(ctx, "open shop cart")
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, cancelled(err)
	}
	if err := refuseSupport(ctx, "open shop cart"); err != nil {
		return nil, err
	}
	c, err := cartOps{}.open(ctx, &CartOpen{User: who, Currency: in.Currency})
	if err != nil {
		return nil, err
	}
	return shopOut(c), nil
}

// Reads one of the caller's own carts: its lines and status, and totals derived from the lines.
//
// A cart that is not found, belongs to another person or another org, or has no shopper
// (a guest cart) answers 404 — the same answer, so ids cannot be probed. Nothing is
// invented: a cart that is not there is an error. The answer says which store it was
// read from (source) and when (as_of).
func (shopOps) read(ctx context.Context, in *CartRef) (*ShopCart, error) {
	c, err := ownCart(ctx, in.ID, "read shop cart")
	if err != nil {
		return nil, err
	}
	a := shopAnswer(c)
	return &a, nil
}

// Sets how many of one item the caller's cart holds, and answers the whole cart.
//
// It is the cart's own set, behind the shopper check: the quantity is the RESULT, zero
// removes the line, and an item the catalog cannot resolve is refused 400 with the cart
// left as it was. Only an active cart of the caller's can be changed. This moves no
// money and cannot place an order.
func (shopOps) set(ctx context.Context, in *ShopItemSet) (*ShopCart, error) {
	if err := refuseSupport(ctx, "set shop cart item"); err != nil {
		return nil, err
	}
	c, err := ownCart(ctx, in.ID, "set shop cart item")
	if err != nil {
		return nil, err
	}
	if in.Quantity > shopMaxLineQuantity {
		return nil, zip.Errorf(http.StatusBadRequest, "set shop cart item: quantity %d is above the %d a cart line may hold", in.Quantity, shopMaxLineQuantity)
	}
	if c.Status != cartmodel.Active {
		return nil, zip.Errorf(http.StatusConflict, "set shop cart item: the cart is %s, not active", c.Status)
	}
	if in.Quantity > 0 {
		if err := offeredShopItem(c, in.Product, in.Variant); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, cancelled(err)
	}
	if _, err := (cartOps{}).set(ctx, &CartItemSet{ID: in.ID, Product: in.Product, Variant: in.Variant, Quantity: in.Quantity}); err != nil {
		return nil, err
	}
	// Answer from the stored cart, not from the cart op's own answer, so this reply is
	// priced by the one tally every shop answer is priced by.
	c2, err := ownCart(ctx, in.ID, "set shop cart item")
	if err != nil {
		return nil, err
	}
	a := shopAnswer(c2)
	return &a, nil
}

// Prices the lines of the caller's cart from the unit prices cached on them.
//
// merchandise_cents is the sum of unit price times quantity, with a free line costing
// nothing; subtotal_cents equals it. Shipping and tax are NOT included
// (shipping_and_tax_included is false) and the quote is never final: say it is an
// estimate before shipping and tax, never what the shopper will pay. A cart that carries
// a coupon or a discount, holds a line priced in another currency than the cart, or is
// too large to add up is refused 422 rather than quoted wrongly. Unknown carts are 404.
func (shopOps) quote(ctx context.Context, in *CartRef) (*ShopQuote, error) {
	c, err := ownCart(ctx, in.ID, "quote shop cart")
	if err != nil {
		return nil, err
	}
	t, err := tally(c)
	if err != nil {
		return nil, zip.ErrUnprocessable("quote shop cart: " + err.Error())
	}
	return &ShopQuote{
		Cart: c.Id(), Currency: string(c.Currency), Lines: t.lines,
		MerchandiseCents: t.merchandise, DiscountCents: 0, SubtotalCents: t.merchandise,
		Source: shopSource, AsOf: asOf(),
	}, nil
}

// shopMaxLineQuantity is the most units of one item a shopper cart line may hold. A
// shopper's basket of car parts is a handful of each; a larger order is a trade order
// that staff take through checkout. The bound is not what keeps the arithmetic safe
// (tally checks every product and sum for overflow) but it keeps a mistaken or hostile
// call from producing a cart nobody can price.
const shopMaxLineQuantity = 1000

// priced is what a cart's lines come to, computed once from the lines alone.
type priced struct {
	lines       []ShopQuoteLine
	merchandise int64
}

// tally is the ONE computation every shop answer is priced by. The stored LineTotal,
// Subtotal and Total are not used: SetItem never refreshes them, so they describe the
// cart as it was last checked out. A line is its cached unit price times its quantity
// (the module's LineItem.TotalPrice, restated only to be overflow-checked), and a free
// line costs nothing. It REFUSES, rather than guesses, a cart it cannot price honestly:
// one carrying a coupon or a discount (nothing here prices either), one with a line in
// another currency than the cart's, a negative quantity or price, or a sum that
// overflows.
func tally(c *cartmodel.Cart) (priced, error) {
	if len(c.Coupons) > 0 {
		return priced{}, errors.New("the cart carries a coupon, which is priced at checkout")
	}
	if c.Discount != 0 {
		return priced{}, errors.New("the cart carries a discount, which is priced at checkout")
	}
	out := priced{lines: []ShopQuoteLine{}}
	for _, li := range c.Items {
		if li.Currency != "" && li.Currency != c.Currency {
			return priced{}, fmt.Errorf("a line is priced in %s and the cart in %s", li.Currency, c.Currency)
		}
		l := cartLine(li)
		if l.Quantity < 0 || l.PriceCents < 0 {
			return priced{}, errors.New("a line has a negative price or quantity")
		}
		line := ShopQuoteLine{ID: l.ID, Name: l.Name, SKU: l.SKU, Quantity: l.Quantity, UnitCents: l.PriceCents}
		if !l.Free {
			n, ok := mulCents(l.PriceCents, int64(l.Quantity))
			if !ok {
				return priced{}, errors.New("a line is too large to add up")
			}
			line.LineCents = n
		}
		sum, ok := addCents(out.merchandise, line.LineCents)
		if !ok {
			return priced{}, errors.New("the cart is too large to add up")
		}
		out.merchandise = sum
		out.lines = append(out.lines, line)
	}
	return out, nil
}

func mulCents(a, b int64) (int64, bool) {
	if a == 0 || b == 0 {
		return 0, true
	}
	hi, lo := bits.Mul64(uint64(a), uint64(b))
	if hi != 0 || lo > math.MaxInt64 {
		return 0, false
	}
	return int64(lo), true
}

func addCents(a, b int64) (int64, bool) {
	if a > math.MaxInt64-b {
		return 0, false
	}
	return a + b, true
}

// shopAnswer is how EVERY shop op shows a cart: the cart surface's own projection with
// its totals replaced by tally's, or withheld (with the reason) when tally refuses. It is
// the one constructor, so read, list, set and open cannot disagree about a cart.
func shopAnswer(c *cartmodel.Cart) ShopCart {
	t, err := tally(c)
	return ShopCart{Cart: shopViewOf(*cartAnswer(c), t, err), Source: shopSource, AsOf: asOf()}
}

func shopViewOf(a Cart, t priced, err error) ShopCartView {
	v := ShopCartView{
		ID: a.ID, Status: a.Status, Currency: a.Currency, Email: a.Email, User: a.User,
		Store: a.Store, Order: a.Order, Items: a.Items, CreatedAt: a.CreatedAt, UpdatedAt: a.UpdatedAt,
	}
	if err != nil {
		v.Unpriced = err.Error()
		return v
	}
	zero, sum := int64(0), t.merchandise
	v.LineTotalCents, v.DiscountCents, v.SubtotalCents, v.TotalCents = &sum, &zero, &sum, &sum
	v.Priced = true
	return v
}

// shopOut is an opened cart: new and empty, so its tally is nothing.
func shopOut(c *Cart) *ShopCart {
	return &ShopCart{Cart: shopViewOf(*c, priced{}, nil), Source: shopSource, AsOf: asOf()}
}

// refuseSupport keeps an operator's support session from changing a shopper's cart. The
// session acts AS the shopper, which is why it may look at what the shopper sees, and
// why a write would be the operator spending the shopper's identity.
func refuseSupport(ctx context.Context, op string) error {
	if a := principal.ActFrom(ctx); a.Sub != "" {
		return zip.ErrForbidden(op + ": a support session may read a shopper's cart but not change it")
	}
	return nil
}

// shopperOf is the caller as a cart's shopper: the validated subject, and only that.
// A caller whose credential names no stable subject owns no cart here.
func shopperOf(ctx context.Context, op string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", cancelled(err)
	}
	who, ok := principal.SubjectFrom(ctx)
	who = strings.TrimSpace(who)
	if !ok || who == "" {
		return "", zip.ErrForbidden(op + ": no signed-in shopper on the call")
	}
	return who, nil
}

// ownCart is the ONE place a shop cart id becomes a cart: loadCart (so the org scope is
// the cart surface's own) and then the shopper check. Every refusal is the same 404.
func ownCart(ctx context.Context, id, op string) (*cartmodel.Cart, error) {
	who, err := shopperOf(ctx, op)
	if err != nil {
		return nil, err
	}
	c, err := loadCart(ctx, id, op)
	if err != nil {
		return nil, err
	}
	if c.UserId != who {
		return nil, zip.ErrNotFound("cart not found")
	}
	if err := ctx.Err(); err != nil {
		return nil, cancelled(err)
	}
	return c, nil
}

func cancelled(err error) error {
	return zip.Errorf(http.StatusRequestTimeout, "the call was cancelled: %v", err)
}

func asOf() string { return time.Now().UTC().Format(time.RFC3339) }
