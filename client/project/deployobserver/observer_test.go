package deployobserver

import (
	"context"
	"testing"
)

type capture func(context.Context, string, string, string, string)

func (f capture) OnDeploy(ctx context.Context, org, slug, url, id string) { f(ctx, org, slug, url, id) }

func TestDeploymentObserverCanReplaceItself(t *testing.T) {
	defer Set(nil)
	ctx := t.Context()
	calls := 0
	Set(capture(func(context.Context, string, string, string, string) { t.Fatal("stale observer invoked") }))
	Set(capture(func(got context.Context, org, slug, url, id string) {
		calls++
		if got != ctx || org != "tenant" || slug != "shop" || url != "https://shop.example" || id != "d1" {
			t.Error("deployment identity changed")
		}
		Set(nil)
	}))
	Notify(ctx, "tenant", "shop", "https://shop.example", "d1")
	Notify(ctx, "tenant", "other", "https://other.example", "d2")
	if calls != 1 {
		t.Fatalf("got %d notifications", calls)
	}
}
