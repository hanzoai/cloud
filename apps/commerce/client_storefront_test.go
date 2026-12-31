// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package commerce

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"zap-proto.io/zip"
)

// newLiveCommerceHTTPServer exposes the embedded commerce *zip.App over a real
// loopback httptest.Server so the typed Go SDK (*client.StorefrontClient) exercises
// the full HTTP transport, auth middleware, namespace isolation and JSON wire codec.
func newLiveCommerceHTTPServer(t *testing.T, app *zip.App) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := r.URL.RequestURI()
		req := httptest.NewRequest(r.Method, target, r.Body)
		req.Header = r.Header.Clone()
		req.Host = r.Host

		resp, err := app.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestClientStorefrontLiveIntegration exercises all 12 typed Go SDK methods in
// hanzo.ai/cloud/client against the live embedded commerce server, verifying:
//   - all 12 canonical GET /v1/commerce/store/* operations decode valid typed DTOs
//   - strict tenant isolation (publishable key binds org; forged X-Org-Id is ignored)
//   - unauthenticated requests return 401 on all 12 operations
//   - non-canonical storefront paths (/store/*, /v1/store/*, /api/v1/commerce/store/*) return 404
func TestClientStorefrontLiveIntegration(t *testing.T) {
	app := surfaceApp(t)
	fx := seedStorefrontFixture(t, app)
	srv := newLiveCommerceHTTPServer(t, app)
	ctx := context.Background()

	carbon := client.NewStorefrontClient(srv.URL,
		client.WithStorefrontPublishableKey(fx.carbonPub),
		client.WithStorefrontHTTPClient(srv.Client()),
	)

	// 1. listStoreRegions
	regions, err := carbon.ListStoreRegions(ctx, &client.StorePageQuery{Limit: 10})
	if err != nil {
		t.Fatalf("ListStoreRegions: %v", err)
	}
	if regions.Count != 1 || len(regions.Regions) != 1 || regions.Regions[0].ID != fx.carbonRegionID || regions.Regions[0].CurrencyCode != "eur" {
		t.Fatalf("unexpected ListStoreRegions: %+v", regions)
	}

	// 2. getStoreRegion
	reg, err := carbon.GetStoreRegion(ctx, fx.carbonRegionID)
	if err != nil {
		t.Fatalf("GetStoreRegion: %v", err)
	}
	if reg.Region.ID != fx.carbonRegionID || reg.Region.Name != "Europe" || len(reg.Region.Countries) != 2 {
		t.Fatalf("unexpected GetStoreRegion: %+v", reg)
	}

	// 3. listStoreProducts (verifies filters, calculated sale pricing, hidden exclusion)
	prods, err := carbon.ListStoreProducts(ctx, &client.StoreProductsQuery{
		RegionID:     fx.carbonRegionID,
		Q:            "carbon",
		CollectionID: "bmw-g80-aero",
		Limit:        10,
	})
	if err != nil {
		t.Fatalf("ListStoreProducts: %v", err)
	}
	if prods.Count != 1 || len(prods.Products) != 1 || prods.Products[0].Handle != "g80-carbon-front-lip" {
		t.Fatalf("unexpected ListStoreProducts: %+v", prods)
	}
	cp := prods.Products[0].Variants[0].CalculatedPrice
	if cp == nil || cp.CalculatedAmount != 899 || cp.OriginalAmount != 999 || cp.CurrencyCode != "eur" || cp.CalculatedPrice.PriceListType != "sale" {
		t.Fatalf("unexpected calculated price: %+v", cp)
	}

	// 4. getStoreProduct (by ID, by slug, hidden -> 404)
	prod, err := carbon.GetStoreProduct(ctx, fx.carbonProdID)
	if err != nil || prod.Product.ID != fx.carbonProdID {
		t.Fatalf("GetStoreProduct(id): err=%v out=%+v", err, prod)
	}
	prodBySlug, err := carbon.GetStoreProduct(ctx, "g80-carbon-front-lip")
	if err != nil || prodBySlug.Product.ID != fx.carbonProdID {
		t.Fatalf("GetStoreProduct(slug): err=%v out=%+v", err, prodBySlug)
	}
	if _, err := carbon.GetStoreProduct(ctx, fx.carbonHiddenID); !isStorefrontStatus(err, http.StatusNotFound) {
		t.Fatalf("GetStoreProduct(hidden): got %v, want 404", err)
	}

	// 5. getStoreSearchIndex
	idx, err := carbon.GetStoreSearchIndex(ctx)
	if err != nil {
		t.Fatalf("GetStoreSearchIndex: %v", err)
	}
	if idx.Version == "" || idx.Count != 1 || len(idx.Items) != 1 || idx.Items[0].Handle != "g80-carbon-front-lip" {
		t.Fatalf("unexpected GetStoreSearchIndex: %+v", idx)
	}

	// 6. listStoreCollections
	colls, err := carbon.ListStoreCollections(ctx, &client.StoreHandlePageQuery{Handle: "bmw-g80-aero"})
	if err != nil {
		t.Fatalf("ListStoreCollections: %v", err)
	}
	if colls.Count != 1 || len(colls.Collections) != 1 || colls.Collections[0].ID != fx.carbonCollID {
		t.Fatalf("unexpected ListStoreCollections: %+v", colls)
	}

	// 7. getStoreCollection
	coll, err := carbon.GetStoreCollection(ctx, fx.carbonCollID)
	if err != nil || coll.Collection.Handle != "bmw-g80-aero" {
		t.Fatalf("GetStoreCollection: err=%v out=%+v", err, coll)
	}

	// 8. listStoreCategories (internal category must be excluded)
	cats, err := carbon.ListStoreCategories(ctx, &client.StoreHandlePageQuery{Limit: 10})
	if err != nil {
		t.Fatalf("ListStoreCategories: %v", err)
	}
	if cats.Count != 1 || len(cats.ProductCategories) != 1 || cats.ProductCategories[0].Handle != "aero-kits" {
		t.Fatalf("unexpected ListStoreCategories: %+v", cats)
	}

	// 9. getStoreVariant
	vr, err := carbon.GetStoreVariant(ctx, fx.carbonVarID)
	if err != nil || vr.Variant.ID != fx.carbonVarID || vr.Variant.SKU != "CD-G80-LIP-GLOSS" {
		t.Fatalf("GetStoreVariant: err=%v out=%+v", err, vr)
	}

	// 10. listStoreLocales
	locales, err := carbon.ListStoreLocales(ctx)
	if err != nil || len(locales.Locales) == 0 {
		t.Fatalf("ListStoreLocales: err=%v out=%+v", err, locales)
	}

	// 11. listStorePaymentProviders
	providers, err := carbon.ListStorePaymentProviders(ctx)
	// Carbon has set up no way to take money, so it is offered none.
	if err != nil || providers.Count != 0 || len(providers.PaymentProviders) != 0 {
		t.Fatalf("ListStorePaymentProviders: err=%v out=%+v", err, providers)
	}

	// 12. listStoreShippingOptions
	shipping, err := carbon.ListStoreShippingOptions(ctx)
	if err != nil {
		t.Fatalf("ListStoreShippingOptions: %v", err)
	}
	if shipping.Count != 1 || len(shipping.ShippingOptions) != 1 || shipping.ShippingOptions[0].Name != "DHL Express EU" || shipping.ShippingOptions[0].Amount != 45 {
		t.Fatalf("unexpected ListStoreShippingOptions: %+v", shipping)
	}

	// Tenant isolation: Acme publishable key + forged X-Org-Id: carbon MUST NOT read Carbon data.
	acmeSpoofed := client.NewStorefrontClient(srv.URL,
		client.WithStorefrontPublishableKey(fx.acmePub),
		client.WithStorefrontHeader("X-Org-Id", "carbon"),
		client.WithStorefrontHTTPClient(srv.Client()),
	)
	acmeProds, err := acmeSpoofed.ListStoreProducts(ctx, nil)
	if err != nil {
		t.Fatalf("acme ListStoreProducts: %v", err)
	}
	if acmeProds.Count != 1 || len(acmeProds.Products) != 1 || acmeProds.Products[0].Handle != "acme-anvil" {
		t.Fatalf("tenant leak on forged X-Org-Id: got %+v", acmeProds)
	}
	if _, err := acmeSpoofed.GetStoreProduct(ctx, fx.carbonProdID); !isStorefrontStatus(err, http.StatusNotFound) {
		t.Fatalf("cross-tenant GetStoreProduct: got %v, want 404", err)
	}

	// Unauthenticated client MUST receive HTTP 401 on every single one of the 12 methods.
	anon := client.NewStorefrontClient(srv.URL, client.WithStorefrontHTTPClient(srv.Client()))
	unauthCalls := []struct {
		name string
		call func() error
	}{
		{client.OpListStoreRegions, func() error { _, err := anon.ListStoreRegions(ctx, nil); return err }},
		{client.OpGetStoreRegion, func() error { _, err := anon.GetStoreRegion(ctx, fx.carbonRegionID); return err }},
		{client.OpListStoreProducts, func() error { _, err := anon.ListStoreProducts(ctx, nil); return err }},
		{client.OpGetStoreProduct, func() error { _, err := anon.GetStoreProduct(ctx, fx.carbonProdID); return err }},
		{client.OpGetStoreSearchIndex, func() error { _, err := anon.GetStoreSearchIndex(ctx); return err }},
		{client.OpListStoreCollections, func() error { _, err := anon.ListStoreCollections(ctx, nil); return err }},
		{client.OpGetStoreCollection, func() error { _, err := anon.GetStoreCollection(ctx, fx.carbonCollID); return err }},
		{client.OpListStoreCategories, func() error { _, err := anon.ListStoreCategories(ctx, nil); return err }},
		{client.OpGetStoreVariant, func() error { _, err := anon.GetStoreVariant(ctx, fx.carbonVarID); return err }},
		{client.OpListStoreLocales, func() error { _, err := anon.ListStoreLocales(ctx); return err }},
		{client.OpListStorePaymentProviders, func() error { _, err := anon.ListStorePaymentProviders(ctx); return err }},
		{client.OpListStoreShippingOptions, func() error { _, err := anon.ListStoreShippingOptions(ctx); return err }},
	}
	for _, tc := range unauthCalls {
		if err := tc.call(); !isStorefrontStatus(err, http.StatusUnauthorized) {
			t.Errorf("unauthenticated %s: got %v, want HTTP 401", tc.name, err)
		}
	}

	// Non-canonical routes MUST NOT be served (404).
	nonCanonicalPaths := []string{
		"/store/regions",
		"/store/products",
		"/store/search-index",
		"/v1/store/products",
		"/api/v1/commerce/store/products",
	}
	for _, bad := range nonCanonicalPaths {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+bad, nil)
		if err != nil {
			t.Fatalf("new request %s: %v", bad, err)
		}
		req.Header.Set("x-publishable-api-key", fx.carbonPub)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", bad, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("non-canonical GET %s returned HTTP %d, want 404", bad, resp.StatusCode)
		}
	}
}

// TestClientStorefrontMCPDiscovery verifies that the live embedded commerce app's
// MCP endpoint (/mcp) advertises all 12 typed storefront operations with schemas.
func TestClientStorefrontMCPDiscovery(t *testing.T) {
	app := surfaceApp(t)
	_ = seedStorefrontFixture(t, app)

	body := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`
	code, _, raw := doStorefront(t, app, http.MethodPost, "/mcp", map[string]string{
		"Content-Type": "application/json",
		"Accept":       "application/json",
	}, body)
	if code != http.StatusOK {
		t.Fatalf("POST /mcp tools/list: HTTP %d: %s", code, raw)
	}

	var rpc struct {
		Result struct {
			Tools []struct {
				Name        string         `json:"name"`
				Description string         `json:"description"`
				InputSchema map[string]any `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
		Error any `json:"error"`
	}
	if err := json.Unmarshal(raw, &rpc); err != nil {
		t.Fatalf("decode /mcp tools/list: %v (%s)", err, raw)
	}
	if rpc.Error != nil {
		t.Fatalf("/mcp tools/list returned error: %v", rpc.Error)
	}

	byName := map[string]struct {
		desc   string
		schema map[string]any
	}{}
	for _, tool := range rpc.Result.Tools {
		byName[tool.Name] = struct {
			desc   string
			schema map[string]any
		}{desc: tool.Description, schema: tool.InputSchema}
	}

	for _, r := range client.StorefrontRoutes {
		tool, ok := byName[r.OperationID]
		if !ok {
			t.Errorf("live /mcp tools/list missing storefront op %q (%s %s)", r.OperationID, r.Method, r.Path)
			continue
		}
		if strings.TrimSpace(tool.desc) == "" {
			t.Errorf("live /mcp tool %q has empty description", r.OperationID)
		}
		if len(tool.schema) == 0 {
			t.Errorf("live /mcp tool %q has empty inputSchema", r.OperationID)
		}
	}
}

func isStorefrontStatus(err error, want int) bool {
	var apiErr *client.StorefrontAPIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == want
}
