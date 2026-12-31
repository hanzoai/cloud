// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package commerce

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	commercestore "hanzo.ai/commerce/api/store"
	commercedatastore "hanzo.ai/commerce/datastore"
	"hanzo.ai/commerce/models/collection"
	"hanzo.ai/commerce/models/organization"
	"hanzo.ai/commerce/models/product"
	"hanzo.ai/commerce/models/productcategory"
	"hanzo.ai/commerce/models/region"
	"hanzo.ai/commerce/models/shippingoption"
	"hanzo.ai/commerce/models/types/currency"
	"hanzo.ai/commerce/models/variant"
	"hanzo.ai/commerce/util/permission"
	"zap-proto.io/zip"

	"hanzo.ai/authz"
	"hanzo.ai/cloud/sdk"
)

type storefrontFixture struct {
	app            *zip.App
	carbonOrg      *organization.Organization
	acmeOrg        *organization.Organization
	carbonPub      string
	acmePub        string
	carbonRegionID string
	carbonProdID   string
	carbonHiddenID string
	carbonCollID   string
	carbonVarID    string
	acmeProdID     string
}

func seedStorefrontFixture(t *testing.T, app *zip.App) storefrontFixture {
	t.Helper()
	commercestore.InvalidateStoreCatalogCache("")
	t.Cleanup(func() { commercestore.InvalidateStoreCatalogCache("") })

	ctx := context.Background()
	sysDB := commercedatastore.New(ctx)

	carbon := organization.New(sysDB)
	carbon.Name = "carbon"
	carbon.FullName = "Carbon District"
	carbon.Currency = currency.EUR
	if err := carbon.Create(); err != nil {
		t.Fatalf("create carbon org: %v", err)
	}
	carbonPub := carbon.AddToken("storefront", permission.Published)
	if err := carbon.Update(); err != nil {
		t.Fatalf("save carbon pub token: %v", err)
	}

	acme := organization.New(sysDB)
	acme.Name = "acme"
	acme.FullName = "Acme Corp"
	acme.Currency = currency.USD
	if err := acme.Create(); err != nil {
		t.Fatalf("create acme org: %v", err)
	}
	acmePub := acme.AddToken("storefront", permission.Published)
	if err := acme.Update(); err != nil {
		t.Fatalf("save acme pub token: %v", err)
	}

	// Seed carbon catalog in carbon's isolated namespace.
	carbonDB := commercedatastore.NewNamespaced(carbon.Namespaced(ctx))

	reg := region.New(carbonDB)
	reg.Name = "Europe"
	reg.CurrencyCode = "eur"
	reg.AutomaticTaxes = true
	reg.Countries = []region.Country{
		{ISO2: "ie", ISO3: "irl", NumCode: 372, Name: "IRELAND", DisplayName: "Ireland"},
		{ISO2: "gb", ISO3: "gbr", NumCode: 826, Name: "UNITED KINGDOM", DisplayName: "United Kingdom"},
	}
	if err := reg.Create(); err != nil {
		t.Fatalf("create carbon region: %v", err)
	}

	cat := productcategory.New(carbonDB)
	cat.Name = "Aero Kits"
	cat.Handle = "aero-kits"
	cat.Description = "Carbon fiber aerodynamic kits"
	cat.IsActive = true
	cat.IsInternal = false
	cat.Rank = 1
	if err := cat.Create(); err != nil {
		t.Fatalf("create carbon active category: %v", err)
	}

	internalCat := productcategory.New(carbonDB)
	internalCat.Name = "Internal Staging"
	internalCat.Handle = "internal-staging"
	internalCat.IsActive = true
	internalCat.IsInternal = true
	internalCat.Rank = 2
	if err := internalCat.Create(); err != nil {
		t.Fatalf("create internal category: %v", err)
	}

	coll := collection.New(carbonDB)
	coll.Name = "BMW G80 Aero"
	coll.Slug = "bmw-g80-aero"
	coll.Description = "G80 carbon parts"
	coll.Published = true
	if err := coll.Create(); err != nil {
		t.Fatalf("create carbon collection: %v", err)
	}

	prod := product.New(carbonDB)
	prod.Name = "G80 Carbon Front Lip"
	prod.Slug = "g80-carbon-front-lip"
	prod.Headline = "Autoclave pre-preg lip"
	prod.Description = "Direct bolt-on front splitter"
	prod.SKU = "CD-G80-LIP"
	prod.Currency = currency.EUR
	prod.Price = 89900
	prod.MSRP = 99900
	prod.Inventory = 5
	prod.Available = true
	prod.Metadata = map[string]any{
		"collection_id":   coll.Id(),
		"category_id":     cat.Id(),
		"category_handle": cat.Handle,
		"tags":            []string{"bmw", "g80"},
	}
	if err := prod.Create(); err != nil {
		t.Fatalf("create carbon product: %v", err)
	}

	v := variant.New(carbonDB)
	v.ProductId = prod.Id()
	v.Name = "Gloss Carbon"
	v.SKU = "CD-G80-LIP-GLOSS"
	v.Currency = currency.EUR
	v.Price = 89900
	v.MSRP = 99900
	v.Inventory = 5
	v.Available = true
	if err := v.Create(); err != nil {
		t.Fatalf("create carbon variant: %v", err)
	}

	coll.ProductIds = []string{prod.Id()}
	if err := coll.Update(); err != nil {
		t.Fatalf("link collection product: %v", err)
	}

	hidden := product.New(carbonDB)
	hidden.Name = "Internal Draft Lip"
	hidden.Slug = "internal-draft-lip"
	hidden.SKU = "CD-DRAFT"
	hidden.Hidden = true
	if err := hidden.Create(); err != nil {
		t.Fatalf("create hidden product: %v", err)
	}

	ship := shippingoption.New(carbonDB)
	ship.Name = "DHL Express EU"
	ship.PriceType = shippingoption.FlatRate
	ship.Amount = 4500
	ship.ProviderId = "dhl"
	if err := ship.Create(); err != nil {
		t.Fatalf("create shipping option: %v", err)
	}

	// Seed acme catalog in acme's isolated namespace.
	acmeDB := commercedatastore.NewNamespaced(acme.Namespaced(ctx))
	acmeReg := region.New(acmeDB)
	acmeReg.Name = "United States"
	acmeReg.CurrencyCode = "usd"
	acmeReg.Countries = []region.Country{{ISO2: "us", ISO3: "usa", NumCode: 840, Name: "UNITED STATES", DisplayName: "United States"}}
	if err := acmeReg.Create(); err != nil {
		t.Fatalf("create acme region: %v", err)
	}

	acmeProd := product.New(acmeDB)
	acmeProd.Name = "Acme Anvil"
	acmeProd.Slug = "acme-anvil"
	acmeProd.SKU = "ACME-ANVIL"
	acmeProd.Currency = currency.USD
	acmeProd.Price = 2500
	acmeProd.Inventory = 10
	acmeProd.Available = true
	if err := acmeProd.Create(); err != nil {
		t.Fatalf("create acme product: %v", err)
	}

	return storefrontFixture{
		app:            app,
		carbonOrg:      carbon,
		acmeOrg:        acme,
		carbonPub:      carbonPub,
		acmePub:        acmePub,
		carbonRegionID: reg.Id(),
		carbonProdID:   prod.Id(),
		carbonHiddenID: hidden.Id(),
		carbonCollID:   coll.Id(),
		carbonVarID:    v.Id(),
		acmeProdID:     acmeProd.Id(),
	}
}

func doStorefront(t *testing.T, app *zip.App, method, path string, headers map[string]string, body string) (int, http.Header, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rdr)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s read body: %v", method, path, err)
	}
	return resp.StatusCode, resp.Header, b
}

func TestStorefrontTypedRoutesHappyPath(t *testing.T) {
	app := surfaceApp(t)
	fx := seedStorefrontFixture(t, app)
	pub := map[string]string{"x-publishable-api-key": fx.carbonPub}

	// 1. GET /v1/commerce/store/regions
	code, _, body := doStorefront(t, app, http.MethodGet, "/v1/commerce/store/regions", pub, "")
	if code != http.StatusOK {
		t.Fatalf("GET /regions: %d %s", code, body)
	}
	var regionsOut StoreRegionsOut
	if err := json.Unmarshal(body, &regionsOut); err != nil {
		t.Fatalf("decode regions: %v", err)
	}
	if regionsOut.Count != 1 || len(regionsOut.Regions) != 1 || regionsOut.Regions[0].CurrencyCode != "eur" {
		t.Fatalf("unexpected regions: %+v", regionsOut)
	}

	// 2. GET /v1/commerce/store/regions/:regionid
	code, _, body = doStorefront(t, app, http.MethodGet, "/v1/commerce/store/regions/"+fx.carbonRegionID, pub, "")
	if code != http.StatusOK {
		t.Fatalf("GET /regions/:id: %d %s", code, body)
	}
	var regionOut StoreRegionOut
	if err := json.Unmarshal(body, &regionOut); err != nil || regionOut.Region.ID != fx.carbonRegionID {
		t.Fatalf("unexpected region: err=%v out=%+v", err, regionOut)
	}
	if code, _, _ := doStorefront(t, app, http.MethodGet, "/v1/commerce/store/regions/no-such-region", pub, ""); code != http.StatusNotFound {
		t.Fatalf("GET unknown region: %d, want 404", code)
	}

	// 3. GET /v1/commerce/store/products (with filter, sale pricing, cache headers, hidden exclusion)
	code, hdrs, body := doStorefront(t, app, http.MethodGet, "/v1/commerce/store/products?region_id="+fx.carbonRegionID+"&q=carbon&collection_id=bmw-g80-aero", pub, "")
	if code != http.StatusOK {
		t.Fatalf("GET /products: %d %s", code, body)
	}
	var prodsOut StoreProductsOut
	if err := json.Unmarshal(body, &prodsOut); err != nil {
		t.Fatalf("decode products: %v", err)
	}
	if prodsOut.Count != 1 || len(prodsOut.Products) != 1 || prodsOut.Products[0].Handle != "g80-carbon-front-lip" {
		t.Fatalf("unexpected products: %+v", prodsOut)
	}
	cp := prodsOut.Products[0].Variants[0].CalculatedPrice
	if cp == nil || cp.CalculatedAmount != 899 || cp.OriginalAmount != 999 || cp.CurrencyCode != "eur" || cp.CalculatedPrice.PriceListType != "sale" {
		t.Fatalf("unexpected calculated price: %+v", cp)
	}
	if !strings.Contains(hdrs.Get("Cache-Control"), "private") || hdrs.Get("CDN-Cache-Control") != "no-store" || hdrs.Get("ETag") == "" || hdrs.Get("X-Catalog-Version") == "" {
		t.Fatalf("missing tenant-safe cache headers on /products: %v", hdrs)
	}

	// 4. GET /v1/commerce/store/products/:productid (by ID, by slug, hidden -> 404)
	code, _, body = doStorefront(t, app, http.MethodGet, "/v1/commerce/store/products/"+fx.carbonProdID, pub, "")
	if code != http.StatusOK {
		t.Fatalf("GET /products/:id: %d %s", code, body)
	}
	var prodOut StoreProductOut
	if err := json.Unmarshal(body, &prodOut); err != nil || prodOut.Product.ID != fx.carbonProdID {
		t.Fatalf("unexpected product: err=%v out=%+v", err, prodOut)
	}
	if code, _, _ := doStorefront(t, app, http.MethodGet, "/v1/commerce/store/products/g80-carbon-front-lip", pub, ""); code != http.StatusOK {
		t.Fatalf("GET /products/:slug: %d, want 200", code)
	}
	if code, _, _ := doStorefront(t, app, http.MethodGet, "/v1/commerce/store/products/"+fx.carbonHiddenID, pub, ""); code != http.StatusNotFound {
		t.Fatalf("GET hidden product: %d, want 404", code)
	}

	// 5. GET /v1/commerce/store/search-index
	code, hdrs, body = doStorefront(t, app, http.MethodGet, "/v1/commerce/store/search-index", pub, "")
	if code != http.StatusOK {
		t.Fatalf("GET /search-index: %d %s", code, body)
	}
	var idxOut StoreSearchIndexOut
	if err := json.Unmarshal(body, &idxOut); err != nil || idxOut.Count != 1 || idxOut.Version == "" || idxOut.Items[0].Handle != "g80-carbon-front-lip" {
		t.Fatalf("unexpected search-index: err=%v out=%+v", err, idxOut)
	}
	if hdrs.Get("ETag") == "" || hdrs.Get("CDN-Cache-Control") != "no-store" {
		t.Fatalf("missing cache headers on /search-index: %v", hdrs)
	}

	// 6. GET /v1/commerce/store/collections
	code, _, body = doStorefront(t, app, http.MethodGet, "/v1/commerce/store/collections?handle=bmw-g80-aero", pub, "")
	if code != http.StatusOK {
		t.Fatalf("GET /collections: %d %s", code, body)
	}
	var collsOut StoreCollectionsOut
	if err := json.Unmarshal(body, &collsOut); err != nil || collsOut.Count != 1 || collsOut.Collections[0].ProductCount != 1 {
		t.Fatalf("unexpected collections: err=%v out=%+v", err, collsOut)
	}

	// 7. GET /v1/commerce/store/collections/:collectionid
	code, _, body = doStorefront(t, app, http.MethodGet, "/v1/commerce/store/collections/"+fx.carbonCollID, pub, "")
	if code != http.StatusOK {
		t.Fatalf("GET /collections/:id: %d %s", code, body)
	}
	var collOut StoreCollectionOut
	if err := json.Unmarshal(body, &collOut); err != nil || collOut.Collection.Handle != "bmw-g80-aero" {
		t.Fatalf("unexpected collection: err=%v out=%+v", err, collOut)
	}
	if code, _, _ := doStorefront(t, app, http.MethodGet, "/v1/commerce/store/collections/no-such-coll", pub, ""); code != http.StatusNotFound {
		t.Fatalf("GET unknown collection: %d, want 404", code)
	}

	// 8. GET /v1/commerce/store/product-categories (excludes internal category)
	code, _, body = doStorefront(t, app, http.MethodGet, "/v1/commerce/store/product-categories", pub, "")
	if code != http.StatusOK {
		t.Fatalf("GET /product-categories: %d %s", code, body)
	}
	var catsOut StoreCategoriesOut
	if err := json.Unmarshal(body, &catsOut); err != nil || catsOut.Count != 1 || catsOut.ProductCategories[0].Handle != "aero-kits" {
		t.Fatalf("unexpected categories: err=%v out=%+v", err, catsOut)
	}

	// 9. GET /v1/commerce/store/product-variants/:variantid
	code, _, body = doStorefront(t, app, http.MethodGet, "/v1/commerce/store/product-variants/"+fx.carbonVarID, pub, "")
	if code != http.StatusOK {
		t.Fatalf("GET /product-variants/:id: %d %s", code, body)
	}
	var varOut StoreVariantOut
	if err := json.Unmarshal(body, &varOut); err != nil || varOut.Variant.ID != fx.carbonVarID || varOut.Variant.SKU != "CD-G80-LIP-GLOSS" {
		t.Fatalf("unexpected variant: err=%v out=%+v", err, varOut)
	}
	if code, _, _ := doStorefront(t, app, http.MethodGet, "/v1/commerce/store/product-variants/no-such-var", pub, ""); code != http.StatusNotFound {
		t.Fatalf("GET unknown variant: %d, want 404", code)
	}

	// 10. GET /v1/commerce/store/locales
	code, _, body = doStorefront(t, app, http.MethodGet, "/v1/commerce/store/locales", pub, "")
	if code != http.StatusOK {
		t.Fatalf("GET /locales: %d %s", code, body)
	}
	var locOut StoreLocalesOut
	if err := json.Unmarshal(body, &locOut); err != nil || len(locOut.Locales) != 2 || locOut.Locales[0].Code != "en-IE" {
		t.Fatalf("unexpected locales: err=%v out=%+v", err, locOut)
	}

	// 11. GET /v1/commerce/store/payment-providers: carbon has set up no way to take
	// money, so it is offered none.
	code, _, body = doStorefront(t, app, http.MethodGet, "/v1/commerce/store/payment-providers", pub, "")
	if code != http.StatusOK {
		t.Fatalf("GET /payment-providers: %d %s", code, body)
	}
	var ppOut StorePaymentProvidersOut
	if err := json.Unmarshal(body, &ppOut); err != nil || ppOut.Count != 0 {
		t.Fatalf("unexpected payment providers: err=%v out=%+v", err, ppOut)
	}

	// 12. GET /v1/commerce/store/shipping-options
	code, _, body = doStorefront(t, app, http.MethodGet, "/v1/commerce/store/shipping-options", pub, "")
	if code != http.StatusOK {
		t.Fatalf("GET /shipping-options: %d %s", code, body)
	}
	var shipOut StoreShippingOptionsOut
	if err := json.Unmarshal(body, &shipOut); err != nil || shipOut.Count != 1 || shipOut.ShippingOptions[0].Amount != 45 {
		t.Fatalf("unexpected shipping options: err=%v out=%+v", err, shipOut)
	}
}

func TestStorefrontTypedRoutesAuthAndCrossTenantIsolation(t *testing.T) {
	app, _, sign := authorityApp(t)
	fx := seedStorefrontFixture(t, app)

	allPaths := []string{
		"/v1/commerce/store/regions",
		"/v1/commerce/store/regions/" + fx.carbonRegionID,
		"/v1/commerce/store/products",
		"/v1/commerce/store/products/" + fx.carbonProdID,
		"/v1/commerce/store/search-index",
		"/v1/commerce/store/collections",
		"/v1/commerce/store/collections/" + fx.carbonCollID,
		"/v1/commerce/store/product-categories",
		"/v1/commerce/store/product-variants/" + fx.carbonVarID,
		"/v1/commerce/store/locales",
		"/v1/commerce/store/payment-providers",
		"/v1/commerce/store/shipping-options",
	}

	// 1. Anonymous & opaque bearer requests are refused 401/403 on ALL 12 routes,
	//    even when forging X-Org-Id: carbon.
	for _, path := range allPaths {
		for name, hdrs := range map[string]map[string]string{
			"anonymous":     {"X-Org-Id": "carbon"},
			"opaque bearer": {"Authorization": "Bearer not-a-jwt", "X-Org-Id": "carbon"},
		} {
			code, _, body := doStorefront(t, app, http.MethodGet, path, hdrs, "")
			if code != http.StatusUnauthorized && code != http.StatusForbidden {
				t.Errorf("GET %s (%s): got %d %s, want 401 or 403", path, name, code, body)
			}
		}
	}

	// 2. Cross-tenant isolation: acme's publishable key with forged X-Org-Id: carbon
	//    only reads acme's own store and 404s on carbon's resource IDs.
	acmeForged := map[string]string{
		"x-publishable-api-key": fx.acmePub,
		"X-Org-Id":              "carbon",
	}
	code, _, body := doStorefront(t, app, http.MethodGet, "/v1/commerce/store/products", acmeForged, "")
	if code != http.StatusOK {
		t.Fatalf("acme GET /products: %d %s", code, body)
	}
	if strings.Contains(string(body), "g80-carbon-front-lip") || !strings.Contains(string(body), "acme-anvil") {
		t.Fatalf("cross-tenant leak in acme /products: %s", body)
	}
	for _, foreignPath := range []string{
		"/v1/commerce/store/regions/" + fx.carbonRegionID,
		"/v1/commerce/store/products/" + fx.carbonProdID,
		"/v1/commerce/store/collections/" + fx.carbonCollID,
		"/v1/commerce/store/product-variants/" + fx.carbonVarID,
	} {
		code, _, body := doStorefront(t, app, http.MethodGet, foreignPath, acmeForged, "")
		if code != http.StatusNotFound {
			t.Errorf("acme probing carbon %s: got %d %s, want 404", foreignPath, code, body)
		}
	}

	// 3. Publishable key is strictly read-only: POST /v1/commerce/store is refused 403.
	code, _, _ = doStorefront(t, app, http.MethodPost, "/v1/commerce/store",
		map[string]string{"x-publishable-api-key": fx.carbonPub}, `{"name":"hack","currency":"eur"}`)
	if code != http.StatusForbidden {
		t.Errorf("POST /v1/commerce/store with publishable key: got %d, want 403", code)
	}

	// 4. Authenticated IAM org owner receives 200 and Cache-Control: no-store, private.
	carbonOwner := sign("owner", authz.Membership{Org: "carbon", Role: authz.Owner})
	code, hdrs, body := doStorefront(t, app, http.MethodGet, "/v1/commerce/store/products",
		map[string]string{"Authorization": "Bearer " + carbonOwner}, "")
	if code != http.StatusOK {
		t.Fatalf("IAM owner GET /products: %d %s", code, body)
	}
	if !strings.Contains(hdrs.Get("Cache-Control"), "no-store") || hdrs.Get("ETag") != "" {
		t.Fatalf("authenticated /products must emit Cache-Control: no-store without ETag; got %v", hdrs)
	}

	// 5. Direct typed / MCP invocation without a caller principal is refused;
	//    with a validated org caller reads only that org and never creates an unknown org.
	ops := storefrontOps{}
	if _, err := ops.products(context.Background(), &StoreProductsQuery{}); err == nil {
		t.Fatal("direct ops.products with empty context succeeded; want error")
	}
	got, err := ops.products(cloud.For(context.Background(), "carbon"), &StoreProductsQuery{})
	if err != nil || got.Count != 1 || got.Products[0].ID != fx.carbonProdID {
		t.Fatalf("direct ops.products for carbon: err=%v out=%+v", err, got)
	}
	empty, err := ops.products(cloud.For(context.Background(), "uncreated-org"), &StoreProductsQuery{})
	if err != nil || empty.Count != 0 {
		t.Fatalf("direct ops.products for uncreated org: err=%v out=%+v", err, empty)
	}
	if _, err := ops.product(cloud.For(context.Background(), "uncreated-org"), &StoreProductRef{ProductID: fx.carbonProdID}); err == nil {
		t.Fatal("direct ops.product for uncreated org found carbon product; want 404")
	}
}
