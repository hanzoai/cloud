// Copyright © 2026 Hanzo AI. MIT License.

package commerce

import (
	"context"
	"net/http"
	"testing"

	commercedatastore "github.com/hanzoai/commerce/datastore"
	ordermodel "github.com/hanzoai/commerce/models/order"
	"github.com/hanzoai/commerce/models/types/currency"
	commerceorg "github.com/hanzoai/commerce/pkg/org"
	"github.com/zap-proto/zip"
)

// placed stores an order of user's in org, paid 30000 cents, in the store the order
// list reads.
func placed(t *testing.T, org, user string) string {
	t.Helper()
	ctx := context.Background()
	o, err := commerceorg.Resolve(ctx, org)
	if err != nil {
		t.Fatalf("resolve %s: %v", org, err)
	}
	ord := ordermodel.New(commercedatastore.New(o.Namespaced(ctx)))
	ord.UserId, ord.Email, ord.Currency = user, user+"@example.test", currency.EUR
	ord.Total, ord.Paid = currency.Cents(30000), currency.Cents(30000)
	if err := ord.Create(); err != nil {
		t.Fatalf("seed order: %v", err)
	}
	return ord.Id()
}

func TestAShopperReadsTheirOwnOrdersAndNoOneElses(t *testing.T) {
	boot(t)
	org, other := fresh("ord-a"), fresh("ord-b")
	mine := placed(t, org, "ada")
	placed(t, org, "ada")
	theirs := placed(t, org, "grace")
	guest := placed(t, org, "")
	elsewhere := placed(t, other, "ada")
	me := shopper(org, "ada")

	list, err := shopOps{}.orders(me, &ShopOrderQuery{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if list.Count != 2 || len(list.Orders) != 1 || list.Source != shopOrderSource || list.AsOf == "" {
		t.Errorf("list = %+v, want 2 owned orders and a page of 1", list)
	}
	for _, o := range list.Orders {
		if o.User != "ada" {
			t.Errorf("listed another buyer's order: %+v", o)
		}
	}
	got, err := shopOps{}.order(me, &ShopOrderRef{ID: mine})
	if err != nil || got.Order.ID != mine || got.Order.PaidCents != 30000 || got.Source != shopOrderSource {
		t.Errorf("own order = %+v, %v", got, err)
	}
	for name, id := range map[string]string{"another shopper's": theirs, "a guest's": guest, "another org's": elsewhere, "an unknown": "no-such-order"} {
		if _, err := (shopOps{}).order(me, &ShopOrderRef{ID: id}); shopStatus(err) != http.StatusNotFound {
			t.Errorf("%s order: %v, want 404", name, err)
		}
	}
}

func TestOrdersNeedASubjectAndACancelledCallAnswersNothing(t *testing.T) {
	boot(t)
	org := fresh("ord-c")
	id := placed(t, org, "ada")
	nobody := zip.WithCaller(context.Background(), zip.Caller{Org: org})
	if _, err := (shopOps{}).orders(nobody, &ShopOrderQuery{}); shopStatus(err) != http.StatusForbidden {
		t.Errorf("list with no subject: %v, want 403", err)
	}
	if _, err := (shopOps{}).order(nobody, &ShopOrderRef{ID: id}); shopStatus(err) != http.StatusForbidden {
		t.Errorf("read with no subject: %v, want 403", err)
	}
	ctx, cancel := context.WithCancel(shopper(org, "ada"))
	cancel()
	if _, err := (shopOps{}).orders(ctx, &ShopOrderQuery{}); err == nil {
		t.Error("a cancelled list answered")
	}
	if _, err := (shopOps{}).order(ctx, &ShopOrderRef{ID: id}); err == nil {
		t.Error("a cancelled read answered")
	}
}
