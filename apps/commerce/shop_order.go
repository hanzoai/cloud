// Copyright © 2026 Hanzo AI. MIT License.

package commerce

// THE SHOPPER'S OWN ORDERS — what a shopping agent may tell a shopper about what they
// bought. It is the order list in order.go narrowed to ONE buyer, the caller: an order
// is the caller's only when it names the caller as its buyer (Order.UserId equals the
// validated subject). Another person's order, a guest order and another org's order
// are one answer, 404, and the buyer is never an input field.
//
// The amounts are the stored order's, carried and never derived, and every answer says
// which store it was read from (source) and when (as_of). Nothing here changes an
// order, refunds it or pays for it.

import (
	"context"
	"net/http"
	"strings"

	commercedatastore "github.com/hanzoai/commerce/datastore"
	ordermodel "github.com/hanzoai/commerce/models/order"
	"github.com/zap-proto/zip"
)

// shopOrderSource names the store every order answer is read from.
const shopOrderSource = "commerce.order"

// ShopOrderQuery narrows the shopper's own orders listed.
type ShopOrderQuery struct {
	// Limit is how many orders to answer, newest first; absent is 50, and at most 200.
	Limit int `json:"limit,omitempty"`
}

// ShopOrderRef names one of the shopper's orders.
type ShopOrderRef struct {
	// ID is the order's id, from the path.
	ID string `json:"id"`
}

// ShopOrder is one of the caller's orders and where it was read from.
type ShopOrder struct {
	// Order is the order, as the store holds it.
	Order Order `json:"order"`
	// Source names the store the order was read from.
	Source string `json:"source"`
	// AsOf is when it was read, RFC3339 UTC.
	AsOf string `json:"as_of"`
}

// ShopOrders is the caller's own orders and where they were read from.
type ShopOrders struct {
	// Orders is the page, newest first.
	Orders []Order `json:"orders"`
	// Count is how many orders the caller has placed, whatever the page shows.
	Count int `json:"count"`
	// Source names the store the orders were read from.
	Source string `json:"source"`
	// AsOf is when they were read, RFC3339 UTC.
	AsOf string `json:"as_of"`
}

// Lists the caller's own orders, newest first.
//
// Only orders that name the caller as their buyer are listed; other people's orders and
// guest orders are not, whoever asks. Status is the fulfilment, paymentStatus the
// payment, and every amount is the stored order's, in cents. The answer says which store
// it was read from (source) and when (as_of).
func (shopOps) orders(ctx context.Context, in *ShopOrderQuery) (*ShopOrders, error) {
	const op = "list shop orders"
	who, err := shopperOf(ctx, op)
	if err != nil {
		return nil, err
	}
	out := &ShopOrders{Orders: []Order{}, Source: shopOrderSource}
	org, found, err := existingOrgOf(ctx, op)
	if err != nil {
		return nil, err
	}
	if found {
		var rows []*ordermodel.Order
		q := ordermodel.Query(commercedatastore.New(org.Namespaced(ctx))).
			Filter("UserId=", who).Order("-CreatedAt")
		if _, err := q.GetAll(&rows); err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "%s: %v", op, err)
		}
		limit := pageOf(in.Limit)
		for _, r := range rows {
			if r.UserId != who { // the filter is the query; this is the invariant
				continue
			}
			if out.Count < limit {
				out.Orders = append(out.Orders, orderAnswer(r))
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

// Reads one of the caller's own orders: what was bought, where its fulfilment and payment
// stand, and the amounts the store holds.
//
// An order that is not found, belongs to another person or another org, or has no buyer
// (a guest order) answers 404 — the same answer, so ids cannot be probed. The answer
// says which store it was read from (source) and when (as_of).
func (shopOps) order(ctx context.Context, in *ShopOrderRef) (*ShopOrder, error) {
	const op = "read shop order"
	who, err := shopperOf(ctx, op)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return nil, zip.ErrBadRequest(op + ": order id is required")
	}
	org, found, err := existingOrgOf(ctx, op)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, zip.ErrNotFound("order not found")
	}
	o := ordermodel.New(commercedatastore.New(org.Namespaced(ctx)))
	if err := o.GetById(id); err != nil || o.UserId != who {
		return nil, zip.ErrNotFound("order not found")
	}
	if err := ctx.Err(); err != nil {
		return nil, cancelled(err)
	}
	return &ShopOrder{Order: orderAnswer(o), Source: shopOrderSource, AsOf: asOf()}, nil
}
