package livecatalog

import (
	"context"
	"errors"
	"testing"

	"hanzo.ai/cloud/client"
)

func TestLocalCatalogErrorIsFinal(t *testing.T) {
	defer local.Store(nil)
	ctx := t.Context()
	failed := errors.New("local read failed")
	calls, checks := 0, 0
	RegisterLocal(func() bool { checks++; return true }, func(got context.Context, in *client.LiveSitesIn) (*client.LiveSitesOut, error) {
		calls++
		if got != ctx || in == nil {
			t.Error("read lost its context or request")
		}
		if calls == 1 {
			return nil, failed
		}
		return &client.LiveSitesOut{Sites: []client.LiveSite{{Org: "tenant", Slug: "shop"}}}, nil
	})
	if sites, err := Sites(ctx); err != failed || sites != nil {
		t.Fatalf("local failure changed: %v %v", sites, err)
	}
	sites, err := Sites(ctx)
	if err != nil || len(sites) != 1 || sites[0].Org != "tenant" || sites[0].Slug != "shop" || checks != 2 || calls != 2 {
		t.Fatalf("read %v %v, %d checks, %d calls", sites, err, checks, calls)
	}
}
