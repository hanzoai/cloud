// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// TestClientStorefrontContract verifies end-to-end contract convergence across
// plugin/commerce/openapi.json, plugin/commerce/app.zap, composed openapi.yaml,
// private.yaml, client/catalog.json (Published("commerce")), client/mcp.json,
// and the Go SDK's StorefrontRoutes table.
func TestClientStorefrontContract(t *testing.T) {
	if len(StorefrontRoutes) != 12 {
		t.Fatalf("expected 12 canonical storefront routes, got %d", len(StorefrontRoutes))
	}

	// 1. plugin/commerce/openapi.json
	pluginSpecRaw, err := os.ReadFile(filepath.Join("..", "plugin", "commerce", "openapi.json"))
	if err != nil {
		t.Fatalf("read plugin/commerce/openapi.json: %v", err)
	}
	var pluginSpec struct {
		Paths map[string]map[string]struct {
			OperationID string         `json:"operationId"`
			Summary     string         `json:"summary"`
			Tool        bool           `json:"x-tool"`
			Responses   map[string]any `json:"responses"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(pluginSpecRaw, &pluginSpec); err != nil {
		t.Fatalf("parse plugin/commerce/openapi.json: %v", err)
	}

	// 2. plugin/commerce/app.zap
	zapRaw, err := os.ReadFile(filepath.Join("..", "plugin", "commerce", "app.zap"))
	if err != nil {
		t.Fatalf("read plugin/commerce/app.zap: %v", err)
	}
	zapText := string(zapRaw)

	// 3. Composed openapi.yaml (public contract) and private.yaml (fleet contract)
	publicSpecRaw, err := os.ReadFile(filepath.Join("..", "openapi.yaml"))
	if err != nil {
		t.Fatalf("read openapi.yaml: %v", err)
	}
	var publicSpec struct {
		Paths map[string]map[string]struct {
			OperationID string `json:"operationId"`
			Tool        bool   `json:"x-tool"`
		} `json:"paths"`
	}
	if err := yaml.Unmarshal(publicSpecRaw, &publicSpec); err != nil {
		t.Fatalf("parse openapi.yaml: %v", err)
	}

	privateSpecRaw, err := os.ReadFile(filepath.Join("..", "private.yaml"))
	if err != nil {
		t.Fatalf("read private.yaml: %v", err)
	}
	var privateSpec struct {
		Paths map[string]map[string]struct {
			OperationID string `json:"operationId"`
			Tool        bool   `json:"x-tool"`
		} `json:"paths"`
	}
	if err := yaml.Unmarshal(privateSpecRaw, &privateSpec); err != nil {
		t.Fatalf("parse private.yaml: %v", err)
	}

	// 4. Embedded host catalog (client/catalog.json)
	publishedOps := map[string]Op{}
	for _, op := range Published("commerce") {
		publishedOps[op.ID] = op
	}

	// 5. Projected MCP runtime catalog (client/mcp.json)
	mcpRaw, err := os.ReadFile("mcp.json")
	if err != nil {
		t.Fatalf("read client/mcp.json: %v", err)
	}
	var mcpCatalog map[string]struct {
		Ops []string `json:"ops"`
	}
	if err := json.Unmarshal(mcpRaw, &mcpCatalog); err != nil {
		t.Fatalf("parse client/mcp.json: %v", err)
	}
	mcpCommerce := map[string]bool{}
	for _, opID := range mcpCatalog["commerce"].Ops {
		mcpCommerce[opID] = true
	}

	for _, r := range StorefrontRoutes {
		if !strings.HasPrefix(r.Path, StorefrontPathPrefix+"/") {
			t.Errorf("route %s has non-canonical path %q", r.OperationID, r.Path)
		}
		method := strings.ToLower(r.Method)

		// Check plugin/commerce/openapi.json
		pItem, ok := pluginSpec.Paths[r.Path]
		if !ok {
			t.Errorf("plugin/commerce/openapi.json missing path %s", r.Path)
			continue
		}
		pOp, ok := pItem[method]
		if !ok {
			t.Errorf("plugin/commerce/openapi.json missing %s %s", r.Method, r.Path)
			continue
		}
		if pOp.OperationID != r.OperationID {
			t.Errorf("plugin/commerce/openapi.json %s %s operationId = %q, want %q", r.Method, r.Path, pOp.OperationID, r.OperationID)
		}
		if !pOp.Tool {
			t.Errorf("plugin/commerce/openapi.json %s %s missing x-tool: true", r.Method, r.Path)
		}
		if len(pOp.Responses) == 0 {
			t.Errorf("plugin/commerce/openapi.json %s %s missing responses schema", r.Method, r.Path)
		}

		// Check plugin/commerce/app.zap (ZAP schemas account for every typed op by
		// operationId — either as a service method or in the blocked-field ledger).
		if !strings.Contains(zapText, r.OperationID) {
			t.Errorf("plugin/commerce/app.zap missing operationId %q", r.OperationID)
		}

		// Check openapi.yaml
		pubOp, ok := publicSpec.Paths[r.Path][method]
		if !ok || pubOp.OperationID != r.OperationID || !pubOp.Tool {
			t.Errorf("openapi.yaml missing typed op %s %s (%s): got %+v", r.Method, r.Path, r.OperationID, pubOp)
		}

		// Check private.yaml
		privOp, ok := privateSpec.Paths[r.Path][method]
		if !ok || privOp.OperationID != r.OperationID || !privOp.Tool {
			t.Errorf("private.yaml missing typed op %s %s (%s): got %+v", r.Method, r.Path, r.OperationID, privOp)
		}

		// Check client/catalog.json (host lazy MCP catalog)
		catOp, ok := publishedOps[r.OperationID]
		if !ok {
			t.Errorf("client/catalog.json (Published(\"commerce\")) missing %q — run `go run ./plugin/gen-client-catalog .`", r.OperationID)
		} else {
			if !catOp.Read {
				t.Errorf("client/catalog.json op %q should have read=true", r.OperationID)
			}
			if strings.TrimSpace(catOp.Doc) == "" {
				t.Errorf("client/catalog.json op %q has empty doc", r.OperationID)
			}
		}

		// Check client/mcp.json
		if !mcpCommerce[r.OperationID] {
			t.Errorf("client/mcp.json missing commerce op %q — run `go run ./plugin/gen-mcp-catalog .`", r.OperationID)
		}
	}

	// Ensure non-canonical storefront paths are absent from both plugin and public specs.
	nonCanonical := []string{
		"/store/regions",
		"/store/products",
		"/store/search-index",
		"/store/collections",
		"/store/product-categories",
		"/store/locales",
		"/store/payment-providers",
		"/store/shipping-options",
		"/v1/store/products",
		"/api/v1/commerce/store/products",
	}
	for _, bad := range nonCanonical {
		if _, exists := pluginSpec.Paths[bad]; exists {
			t.Errorf("plugin/commerce/openapi.json must not publish non-canonical path %q", bad)
		}
		if _, exists := publicSpec.Paths[bad]; exists {
			t.Errorf("openapi.yaml must not publish non-canonical path %q", bad)
		}
	}
}

// TestClientStorefrontHTTPTransport exercises all 12 typed StorefrontClient
// methods over HTTP, checking canonical /v1/commerce/store/* path routing,
// query serialization, auth headers, response decoding, and error handling.
func TestClientStorefrontHTTPTransport(t *testing.T) {
	seen := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected method %s for %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("x-publishable-api-key") == "" && r.Header.Get("Authorization") == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"authentication required"}`))
			return
		}
		seen[r.URL.Path]++
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/v1/commerce/store/regions":
			if r.URL.Query().Get("limit") != "10" || r.URL.Query().Get("offset") != "2" {
				t.Errorf("unexpected regions query: %s", r.URL.RawQuery)
			}
			_ = json.NewEncoder(w).Encode(StoreRegionsOut{
				Regions: []StoreRegion{{ID: "reg_eu", Name: "Europe", CurrencyCode: "eur", AutomaticTaxes: true}},
				Count:   1, Limit: 10, Offset: 2,
			})
		case "/v1/commerce/store/regions/reg_eu":
			_ = json.NewEncoder(w).Encode(StoreRegionOut{
				Region: StoreRegion{ID: "reg_eu", Name: "Europe", CurrencyCode: "eur"},
			})
		case "/v1/commerce/store/products":
			q := r.URL.Query()
			if q.Get("region_id") != "reg_eu" || q.Get("q") != "carbon" || q.Get("collection_id") != "col_1" || q.Get("order") != "title" {
				t.Errorf("unexpected products query: %s", r.URL.RawQuery)
			}
			_ = json.NewEncoder(w).Encode(StoreProductsOut{
				Products: []StoreProduct{{ID: "prod_1", Title: "Carbon Lip", Handle: "carbon-lip", Status: "published"}},
				Count:    1, Limit: 20, Offset: 0,
			})
		case "/v1/commerce/store/products/carbon-lip":
			_ = json.NewEncoder(w).Encode(StoreProductOut{
				Product: StoreProduct{ID: "prod_1", Title: "Carbon Lip", Handle: "carbon-lip", Status: "published"},
			})
		case "/v1/commerce/store/search-index":
			_ = json.NewEncoder(w).Encode(StoreSearchIndexOut{
				Version: "deadbeef01234567",
				Count:   1,
				Items:   []StoreSearchItem{{ID: "prod_1", Title: "Carbon Lip", Handle: "carbon-lip", Price: 899, Currency: "eur"}},
			})
		case "/v1/commerce/store/collections":
			if r.URL.Query().Get("handle") != "aero" {
				t.Errorf("unexpected collections query: %s", r.URL.RawQuery)
			}
			_ = json.NewEncoder(w).Encode(StoreCollectionsOut{
				Collections: []StoreCollection{{ID: "col_1", Title: "Aero", Handle: "aero", ProductCount: 1}},
				Count:       1, Limit: 20, Offset: 0,
			})
		case "/v1/commerce/store/collections/col_1":
			_ = json.NewEncoder(w).Encode(StoreCollectionOut{
				Collection: StoreCollection{ID: "col_1", Title: "Aero", Handle: "aero", ProductCount: 1},
			})
		case "/v1/commerce/store/product-categories":
			if r.URL.Query().Get("handle") != "kits" {
				t.Errorf("unexpected categories query: %s", r.URL.RawQuery)
			}
			_ = json.NewEncoder(w).Encode(StoreCategoriesOut{
				ProductCategories: []StoreCategory{{ID: "cat_1", Name: "Kits", Handle: "kits", Rank: 1}},
				Count:             1, Limit: 20, Offset: 0,
			})
		case "/v1/commerce/store/product-variants/var_1":
			_ = json.NewEncoder(w).Encode(StoreVariantOut{
				Variant: StoreVariant{ID: "var_1", Title: "Gloss Carbon", SKU: "GLOSS-1"},
			})
		case "/v1/commerce/store/locales":
			_ = json.NewEncoder(w).Encode(StoreLocalesOut{
				Locales: []StoreLocale{{Code: "en-IE", Name: "English (Ireland)"}},
			})
		case "/v1/commerce/store/payment-providers":
			_ = json.NewEncoder(w).Encode(StorePaymentProvidersOut{
				PaymentProviders: []StorePaymentProvider{{ID: "pp_system_default", IsEnabled: true}},
				Count:            1,
			})
		case "/v1/commerce/store/shipping-options":
			_ = json.NewEncoder(w).Encode(StoreShippingOptionsOut{
				ShippingOptions: []StoreShippingOption{{ID: "ship_1", Name: "DHL Express", PriceType: "flat_rate", Amount: 45}},
				Count:           1,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	c := NewStorefrontClient(srv.URL,
		WithStorefrontPublishableKey("pk_test_123"),
		WithStorefrontAcceptLanguage("en-IE"),
		WithStorefrontHTTPClient(srv.Client()),
	)

	if out, err := c.ListStoreRegions(ctx, &StorePageQuery{Limit: 10, Offset: 2}); err != nil || len(out.Regions) != 1 || out.Regions[0].ID != "reg_eu" {
		t.Fatalf("ListStoreRegions: err=%v out=%+v", err, out)
	}
	if out, err := c.GetStoreRegion(ctx, "reg_eu"); err != nil || out.Region.ID != "reg_eu" {
		t.Fatalf("GetStoreRegion: err=%v out=%+v", err, out)
	}
	if out, err := c.ListStoreProducts(ctx, &StoreProductsQuery{RegionID: "reg_eu", Q: "carbon", CollectionID: "col_1", Order: "title"}); err != nil || len(out.Products) != 1 {
		t.Fatalf("ListStoreProducts: err=%v out=%+v", err, out)
	}
	if out, err := c.GetStoreProduct(ctx, "carbon-lip"); err != nil || out.Product.ID != "prod_1" {
		t.Fatalf("GetStoreProduct: err=%v out=%+v", err, out)
	}
	if out, err := c.GetStoreSearchIndex(ctx); err != nil || out.Version != "deadbeef01234567" || len(out.Items) != 1 {
		t.Fatalf("GetStoreSearchIndex: err=%v out=%+v", err, out)
	}
	if out, err := c.ListStoreCollections(ctx, &StoreHandlePageQuery{Handle: "aero"}); err != nil || len(out.Collections) != 1 {
		t.Fatalf("ListStoreCollections: err=%v out=%+v", err, out)
	}
	if out, err := c.GetStoreCollection(ctx, "col_1"); err != nil || out.Collection.ID != "col_1" {
		t.Fatalf("GetStoreCollection: err=%v out=%+v", err, out)
	}
	if out, err := c.ListStoreCategories(ctx, &StoreHandlePageQuery{Handle: "kits"}); err != nil || len(out.ProductCategories) != 1 {
		t.Fatalf("ListStoreCategories: err=%v out=%+v", err, out)
	}
	if out, err := c.GetStoreVariant(ctx, "var_1"); err != nil || out.Variant.ID != "var_1" {
		t.Fatalf("GetStoreVariant: err=%v out=%+v", err, out)
	}
	if out, err := c.ListStoreLocales(ctx); err != nil || len(out.Locales) != 1 || out.Locales[0].Code != "en-IE" {
		t.Fatalf("ListStoreLocales: err=%v out=%+v", err, out)
	}
	if out, err := c.ListStorePaymentProviders(ctx); err != nil || out.Count != 1 {
		t.Fatalf("ListStorePaymentProviders: err=%v out=%+v", err, out)
	}
	if out, err := c.ListStoreShippingOptions(ctx); err != nil || out.Count != 1 || out.ShippingOptions[0].Amount != 45 {
		t.Fatalf("ListStoreShippingOptions: err=%v out=%+v", err, out)
	}
	if len(seen) != 12 {
		t.Fatalf("expected 12 distinct canonical paths invoked, got %d: %v", len(seen), seen)
	}

	// Empty path IDs are rejected client-side before sending a malformed request.
	if _, err := c.GetStoreRegion(ctx, "   "); err == nil {
		t.Error("GetStoreRegion(\"\") should fail")
	}
	if _, err := c.GetStoreProduct(ctx, ""); err == nil {
		t.Error("GetStoreProduct(\"\") should fail")
	}
	if _, err := c.GetStoreCollection(ctx, ""); err == nil {
		t.Error("GetStoreCollection(\"\") should fail")
	}
	if _, err := c.GetStoreVariant(ctx, ""); err == nil {
		t.Error("GetStoreVariant(\"\") should fail")
	}

	// Non-canonical path guard inside transport helper.
	if err := c.get(ctx, "/store/products", nil, nil); err == nil {
		t.Error("expected non-canonical path /store/products to be rejected")
	}

	// Unauthenticated client surfaces structured 401 StorefrontAPIError.
	anon := NewStorefrontClient(srv.URL, WithStorefrontHTTPClient(srv.Client()))
	_, err := anon.ListStoreProducts(ctx, nil)
	var apiErr *StorefrontAPIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 StorefrontAPIError, got %v", err)
	}
}
