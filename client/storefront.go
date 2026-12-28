// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Canonical storefront read route paths served by the commerce app.
// Every storefront client call targets these exact /v1/commerce/store/* routes;
// non-canonical prefixes (/store/*, /api/v1/commerce/store/*, /v1/store/*) are
// never emitted by this client.
const (
	StorefrontPathPrefix           = "/v1/commerce/store"
	StorefrontRegionsPath          = "/v1/commerce/store/regions"
	StorefrontRegionPath           = "/v1/commerce/store/regions/{regionid}"
	StorefrontProductsPath         = "/v1/commerce/store/products"
	StorefrontProductPath          = "/v1/commerce/store/products/{productid}"
	StorefrontSearchIndexPath      = "/v1/commerce/store/search-index"
	StorefrontCollectionsPath      = "/v1/commerce/store/collections"
	StorefrontCollectionPath       = "/v1/commerce/store/collections/{collectionid}"
	StorefrontCategoriesPath       = "/v1/commerce/store/product-categories"
	StorefrontVariantPath          = "/v1/commerce/store/product-variants/{variantid}"
	StorefrontLocalesPath          = "/v1/commerce/store/locales"
	StorefrontPaymentProvidersPath = "/v1/commerce/store/payment-providers"
	StorefrontShippingOptionsPath  = "/v1/commerce/store/shipping-options"
)

// Canonical OpenAPI / ZAP / MCP operation IDs for the 12 typed storefront reads.
const (
	OpListStoreRegions          = "listStoreRegions"
	OpGetStoreRegion            = "getStoreRegion"
	OpListStoreProducts         = "listStoreProducts"
	OpGetStoreProduct           = "getStoreProduct"
	OpGetStoreSearchIndex       = "getStoreSearchIndex"
	OpListStoreCollections      = "listStoreCollections"
	OpGetStoreCollection        = "getStoreCollection"
	OpListStoreCategories       = "listStoreCategories"
	OpGetStoreVariant           = "getStoreVariant"
	OpListStoreLocales          = "listStoreLocales"
	OpListStorePaymentProviders = "listStorePaymentProviders"
	OpListStoreShippingOptions  = "listStoreShippingOptions"
)

// StorefrontRouteSpec binds one storefront operation's HTTP method, canonical
// /v1/commerce/store/* path template, and OpenAPI/ZAP/MCP operationId.
type StorefrontRouteSpec struct {
	Method      string
	Path        string
	OperationID string
}

// StorefrontRoutes enumerates all 12 canonical GET /v1/commerce/store/*
// operations in deterministic order for contract verification and discovery.
var StorefrontRoutes = []StorefrontRouteSpec{
	{Method: http.MethodGet, Path: StorefrontRegionsPath, OperationID: OpListStoreRegions},
	{Method: http.MethodGet, Path: StorefrontRegionPath, OperationID: OpGetStoreRegion},
	{Method: http.MethodGet, Path: StorefrontProductsPath, OperationID: OpListStoreProducts},
	{Method: http.MethodGet, Path: StorefrontProductPath, OperationID: OpGetStoreProduct},
	{Method: http.MethodGet, Path: StorefrontSearchIndexPath, OperationID: OpGetStoreSearchIndex},
	{Method: http.MethodGet, Path: StorefrontCollectionsPath, OperationID: OpListStoreCollections},
	{Method: http.MethodGet, Path: StorefrontCollectionPath, OperationID: OpGetStoreCollection},
	{Method: http.MethodGet, Path: StorefrontCategoriesPath, OperationID: OpListStoreCategories},
	{Method: http.MethodGet, Path: StorefrontVariantPath, OperationID: OpGetStoreVariant},
	{Method: http.MethodGet, Path: StorefrontLocalesPath, OperationID: OpListStoreLocales},
	{Method: http.MethodGet, Path: StorefrontPaymentProvidersPath, OperationID: OpListStorePaymentProviders},
	{Method: http.MethodGet, Path: StorefrontShippingOptionsPath, OperationID: OpListStoreShippingOptions},
}

// ---- Request query types ----

// StorePageQuery pages a storefront list endpoint.
type StorePageQuery struct {
	Limit  int `json:"limit,omitempty"`
	Offset int `json:"offset,omitempty"`
}

// StoreHandlePageQuery filters a storefront list by handle or id and pages the result.
type StoreHandlePageQuery struct {
	Handle string `json:"handle,omitempty"`
	Limit  int    `json:"limit,omitempty"`
	Offset int    `json:"offset,omitempty"`
}

// StoreProductsQuery filters, sorts, and pages published storefront products.
type StoreProductsQuery struct {
	RegionID     string `json:"region_id,omitempty"`
	Handle       string `json:"handle,omitempty"`
	Q            string `json:"q,omitempty"`
	Order        string `json:"order,omitempty"`
	ID           string `json:"id,omitempty"`
	CollectionID string `json:"collection_id,omitempty"`
	CategoryID   string `json:"category_id,omitempty"`
	Limit        int    `json:"limit,omitempty"`
	Offset       int    `json:"offset,omitempty"`
}

// ---- Response DTOs (wire-exact parity with apps/commerce/storefront.go) ----

// StoreCountry is one country enabled within a storefront sales region.
type StoreCountry struct {
	ID          string `json:"id"`
	ISO2        string `json:"iso_2"`
	ISO3        string `json:"iso_3,omitempty"`
	NumCode     int    `json:"num_code,omitempty"`
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	RegionID    string `json:"region_id"`
}

// StoreRegion is a storefront sales region defining currency, tax behaviour and enabled countries.
type StoreRegion struct {
	ID             string         `json:"id"`
	Name           string         `json:"name"`
	CurrencyCode   string         `json:"currency_code"`
	AutomaticTaxes bool           `json:"automatic_taxes"`
	Countries      []StoreCountry `json:"countries"`
	Metadata       map[string]any `json:"metadata,omitempty"`
}

// StoreRegionsOut is a paginated page of storefront sales regions.
type StoreRegionsOut struct {
	Regions []StoreRegion `json:"regions"`
	Count   int           `json:"count"`
	Limit   int           `json:"limit"`
	Offset  int           `json:"offset"`
}

// StoreRegionOut wraps a single storefront region response.
type StoreRegionOut struct {
	Region StoreRegion `json:"region"`
}

// StoreImage is a product or variant media image URL.
type StoreImage struct {
	ID  string `json:"id"`
	URL string `json:"url"`
}

// StoreOptionValue is one selectable value of a product option.
type StoreOptionValue struct {
	ID       string `json:"id"`
	Value    string `json:"value"`
	OptionID string `json:"option_id"`
}

// StoreProductOption is a configurable option axis on a storefront product.
type StoreProductOption struct {
	ID     string             `json:"id"`
	Title  string             `json:"title"`
	Values []StoreOptionValue `json:"values"`
}

// StoreCalculatedPriceDetail identifies the price-list tier applied to a calculated price.
type StoreCalculatedPriceDetail struct {
	PriceListType string `json:"price_list_type"`
}

// StoreCalculatedPrice is a storefront price expressed in major currency units.
type StoreCalculatedPrice struct {
	CalculatedAmount float64                    `json:"calculated_amount"`
	OriginalAmount   float64                    `json:"original_amount"`
	CurrencyCode     string                     `json:"currency_code"`
	CalculatedPrice  StoreCalculatedPriceDetail `json:"calculated_price"`
}

// StoreVariant is a sellable product variant exposed on the storefront.
type StoreVariant struct {
	ID                string                `json:"id"`
	Title             string                `json:"title"`
	SKU               string                `json:"sku,omitempty"`
	InventoryQuantity int                   `json:"inventory_quantity"`
	ManageInventory   bool                  `json:"manage_inventory"`
	AllowBackorder    bool                  `json:"allow_backorder"`
	Options           []StoreOptionValue    `json:"options"`
	Images            []StoreImage          `json:"images,omitempty"`
	CalculatedPrice   *StoreCalculatedPrice `json:"calculated_price,omitempty"`
}

// StoreProductTag is one display tag attached to a storefront product.
type StoreProductTag struct {
	ID    string `json:"id"`
	Value string `json:"value"`
}

// StoreProduct is a published, non-hidden catalog product projected for the storefront.
type StoreProduct struct {
	ID           string               `json:"id"`
	Title        string               `json:"title"`
	Subtitle     string               `json:"subtitle,omitempty"`
	Handle       string               `json:"handle"`
	Description  string               `json:"description,omitempty"`
	Thumbnail    string               `json:"thumbnail,omitempty"`
	Status       string               `json:"status"`
	CollectionID string               `json:"collection_id,omitempty"`
	Images       []StoreImage         `json:"images"`
	Options      []StoreProductOption `json:"options"`
	Variants     []StoreVariant       `json:"variants"`
	Tags         []StoreProductTag    `json:"tags"`
	Metadata     map[string]any       `json:"metadata,omitempty"`
	CreatedAt    string               `json:"created_at,omitempty"`
	UpdatedAt    string               `json:"updated_at,omitempty"`
}

// StoreProductsOut is a filtered, sorted page of published storefront products.
type StoreProductsOut struct {
	Products []StoreProduct `json:"products"`
	Count    int            `json:"count"`
	Limit    int            `json:"limit"`
	Offset   int            `json:"offset"`
}

// StoreProductOut wraps a single storefront product response.
type StoreProductOut struct {
	Product StoreProduct `json:"product"`
}

// StoreSearchItem is one compact product entry in the storefront client search index.
type StoreSearchItem struct {
	ID       string   `json:"id"`
	Title    string   `json:"t"`
	Handle   string   `json:"h"`
	SKU      string   `json:"s,omitempty"`
	Price    float64  `json:"p"`
	Orig     float64  `json:"o,omitempty"`
	Currency string   `json:"c"`
	Thumb    string   `json:"img,omitempty"`
	CollID   string   `json:"cid,omitempty"`
	Coll     string   `json:"col,omitempty"`
	CatID    string   `json:"cat,omitempty"`
	CatH     string   `json:"ch,omitempty"`
	VarID    string   `json:"vid,omitempty"`
	Created  string   `json:"cr,omitempty"`
	Tags     []string `json:"tg,omitempty"`
}

// StoreSearchIndexOut is the compact tenant-scoped search index snapshot.
type StoreSearchIndexOut struct {
	Version string            `json:"version"`
	Count   int               `json:"count"`
	Items   []StoreSearchItem `json:"items"`
}

// StoreCollection is a curated storefront product collection.
type StoreCollection struct {
	ID           string         `json:"id"`
	Title        string         `json:"title"`
	Handle       string         `json:"handle"`
	Description  string         `json:"description,omitempty"`
	Image        string         `json:"image,omitempty"`
	ProductCount int            `json:"product_count"`
	Metadata     map[string]any `json:"metadata,omitempty"`
	CreatedAt    string         `json:"created_at,omitempty"`
	UpdatedAt    string         `json:"updated_at,omitempty"`
}

// StoreCollectionsOut is a paginated page of storefront product collections.
type StoreCollectionsOut struct {
	Collections []StoreCollection `json:"collections"`
	Count       int               `json:"count"`
	Limit       int               `json:"limit"`
	Offset      int               `json:"offset"`
}

// StoreCollectionOut wraps a single storefront collection response.
type StoreCollectionOut struct {
	Collection StoreCollection `json:"collection"`
}

// StoreCategory is an active, public storefront product category.
type StoreCategory struct {
	ID               string          `json:"id"`
	Name             string          `json:"name"`
	Handle           string          `json:"handle"`
	Description      string          `json:"description,omitempty"`
	ParentCategoryID string          `json:"parent_category_id,omitempty"`
	Rank             int             `json:"rank"`
	CategoryChildren []StoreCategory `json:"category_children"`
	Metadata         map[string]any  `json:"metadata,omitempty"`
}

// StoreCategoriesOut is a paginated page of active public product categories.
type StoreCategoriesOut struct {
	ProductCategories []StoreCategory `json:"product_categories"`
	Count             int             `json:"count"`
	Limit             int             `json:"limit"`
	Offset            int             `json:"offset"`
}

// StoreVariantOut wraps a single storefront variant response.
type StoreVariantOut struct {
	Variant StoreVariant `json:"variant"`
}

// StoreLocale is a storefront display locale derived from configured region countries.
type StoreLocale struct {
	Code string `json:"code"`
	Name string `json:"name"`
}

// StoreLocalesOut lists the locales supported by the organization's storefront.
type StoreLocalesOut struct {
	Locales []StoreLocale `json:"locales"`
}

// StorePaymentProvider is a payment provider advertised to the storefront checkout.
type StorePaymentProvider struct {
	ID        string `json:"id"`
	IsEnabled bool   `json:"is_enabled"`
}

// StorePaymentProvidersOut lists enabled storefront payment providers.
type StorePaymentProvidersOut struct {
	PaymentProviders []StorePaymentProvider `json:"payment_providers"`
	Count            int                    `json:"count"`
}

// StoreShippingOption is one shipping method offered by the storefront.
type StoreShippingOption struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	PriceType  string  `json:"price_type"`
	Amount     float64 `json:"amount"`
	ProviderID string  `json:"provider_id,omitempty"`
}

// StoreShippingOptionsOut lists available storefront shipping options.
type StoreShippingOptionsOut struct {
	ShippingOptions []StoreShippingOption `json:"shipping_options"`
	Count           int                   `json:"count"`
}

// ---- Typed HTTP client ----

// StorefrontAPIError describes a non-2xx HTTP response from a storefront endpoint.
type StorefrontAPIError struct {
	StatusCode int
	Method     string
	Path       string
	Message    string
	Body       string
}

func (e *StorefrontAPIError) Error() string {
	msg := strings.TrimSpace(e.Message)
	if msg == "" {
		msg = http.StatusText(e.StatusCode)
	}
	return fmt.Sprintf("storefront %s %s: HTTP %d: %s", e.Method, e.Path, e.StatusCode, msg)
}

// StorefrontOption configures a StorefrontClient.
type StorefrontOption func(*StorefrontClient)

// WithStorefrontPublishableKey authenticates requests using x-publishable-api-key.
func WithStorefrontPublishableKey(key string) StorefrontOption {
	return func(c *StorefrontClient) {
		c.publishableKey = strings.TrimSpace(key)
	}
}

// WithStorefrontBearerToken authenticates requests using Authorization: Bearer.
func WithStorefrontBearerToken(token string) StorefrontOption {
	return func(c *StorefrontClient) {
		c.bearerToken = strings.TrimSpace(token)
	}
}

// WithStorefrontHTTPClient overrides the underlying *http.Client.
func WithStorefrontHTTPClient(hc *http.Client) StorefrontOption {
	return func(c *StorefrontClient) {
		if hc != nil {
			c.http = hc
		}
	}
}

// WithStorefrontAcceptLanguage sets the Accept-Language header on storefront requests.
func WithStorefrontAcceptLanguage(lang string) StorefrontOption {
	return func(c *StorefrontClient) {
		c.acceptLanguage = strings.TrimSpace(lang)
	}
}

// WithStorefrontHeader attaches an additional request header on every call.
func WithStorefrontHeader(key, value string) StorefrontOption {
	return func(c *StorefrontClient) {
		k := strings.TrimSpace(key)
		if k == "" {
			return
		}
		if c.headers == nil {
			c.headers = http.Header{}
		}
		c.headers.Set(k, value)
	}
}

// StorefrontClient is a typed Go HTTP client for all 12 canonical
// GET /v1/commerce/store/* storefront read operations.
type StorefrontClient struct {
	baseURL        string
	publishableKey string
	bearerToken    string
	acceptLanguage string
	headers        http.Header
	http           *http.Client
}

// NewStorefrontClient constructs a typed storefront client targeting baseURL
// (for example "https://api.hanzo.ai").
func NewStorefrontClient(baseURL string, opts ...StorefrontOption) *StorefrontClient {
	c := &StorefrontClient{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		http:    &http.Client{Timeout: 30 * time.Second},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

func (c *StorefrontClient) get(ctx context.Context, path string, query url.Values, out any) error {
	if c == nil {
		return errors.New("storefront client is nil")
	}
	if c.baseURL == "" {
		return errors.New("storefront client baseURL is required")
	}
	if !strings.HasPrefix(path, StorefrontPathPrefix+"/") {
		return fmt.Errorf("storefront: non-canonical path %q (must start with %s/)", path, StorefrontPathPrefix)
	}
	fullURL := c.baseURL + path
	if len(query) > 0 {
		fullURL += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
	if err != nil {
		return fmt.Errorf("storefront request %s: %w", path, err)
	}
	req.Header.Set("Accept", "application/json")
	if c.publishableKey != "" {
		req.Header.Set("x-publishable-api-key", c.publishableKey)
	}
	if c.bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearerToken)
	}
	if c.acceptLanguage != "" {
		req.Header.Set("Accept-Language", c.acceptLanguage)
	}
	for k, vals := range c.headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("storefront GET %s: %w", path, err)
	}
	defer resp.Body.Close()

	const maxBody = 16 << 20 // 16 MiB bound
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return fmt.Errorf("storefront GET %s read body: %w", path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &StorefrontAPIError{
			StatusCode: resp.StatusCode,
			Method:     http.MethodGet,
			Path:       path,
			Message:    extractStorefrontErrorMessage(raw),
			Body:       string(raw),
		}
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("storefront GET %s decode response: %w", path, err)
		}
	}
	return nil
}

func extractStorefrontErrorMessage(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var flat struct {
		Error   any    `json:"error"`
		Message string `json:"message"`
		Detail  string `json:"detail"`
	}
	if err := json.Unmarshal(raw, &flat); err == nil {
		if flat.Message != "" {
			return flat.Message
		}
		if flat.Detail != "" {
			return flat.Detail
		}
		switch v := flat.Error.(type) {
		case string:
			if v != "" {
				return v
			}
		case map[string]any:
			if m, ok := v["message"].(string); ok && m != "" {
				return m
			}
		}
	}
	s := strings.TrimSpace(string(raw))
	if len(s) > 256 {
		return s[:256]
	}
	return s
}

func encodePageQuery(limit, offset int) url.Values {
	v := url.Values{}
	if limit > 0 {
		v.Set("limit", strconv.Itoa(limit))
	}
	if offset > 0 {
		v.Set("offset", strconv.Itoa(offset))
	}
	return v
}

func requirePathID(op, name, val string) (string, error) {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return "", fmt.Errorf("storefront %s: %s is required", op, name)
	}
	return url.PathEscape(trimmed), nil
}

// ListStoreRegions calls GET /v1/commerce/store/regions (listStoreRegions).
func (c *StorefrontClient) ListStoreRegions(ctx context.Context, q *StorePageQuery) (*StoreRegionsOut, error) {
	var vals url.Values
	if q != nil {
		vals = encodePageQuery(q.Limit, q.Offset)
	}
	var out StoreRegionsOut
	if err := c.get(ctx, StorefrontRegionsPath, vals, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetStoreRegion calls GET /v1/commerce/store/regions/{regionid} (getStoreRegion).
func (c *StorefrontClient) GetStoreRegion(ctx context.Context, regionID string) (*StoreRegionOut, error) {
	id, err := requirePathID(OpGetStoreRegion, "regionid", regionID)
	if err != nil {
		return nil, err
	}
	var out StoreRegionOut
	if err := c.get(ctx, StorefrontRegionsPath+"/"+id, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListStoreProducts calls GET /v1/commerce/store/products (listStoreProducts).
func (c *StorefrontClient) ListStoreProducts(ctx context.Context, q *StoreProductsQuery) (*StoreProductsOut, error) {
	vals := url.Values{}
	if q != nil {
		if q.RegionID != "" {
			vals.Set("region_id", q.RegionID)
		}
		if q.Handle != "" {
			vals.Set("handle", q.Handle)
		}
		if q.Q != "" {
			vals.Set("q", q.Q)
		}
		if q.Order != "" {
			vals.Set("order", q.Order)
		}
		if q.ID != "" {
			vals.Set("id", q.ID)
		}
		if q.CollectionID != "" {
			vals.Set("collection_id", q.CollectionID)
		}
		if q.CategoryID != "" {
			vals.Set("category_id", q.CategoryID)
		}
		if q.Limit > 0 {
			vals.Set("limit", strconv.Itoa(q.Limit))
		}
		if q.Offset > 0 {
			vals.Set("offset", strconv.Itoa(q.Offset))
		}
	}
	var out StoreProductsOut
	if err := c.get(ctx, StorefrontProductsPath, vals, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetStoreProduct calls GET /v1/commerce/store/products/{productid} (getStoreProduct).
func (c *StorefrontClient) GetStoreProduct(ctx context.Context, productID string) (*StoreProductOut, error) {
	id, err := requirePathID(OpGetStoreProduct, "productid", productID)
	if err != nil {
		return nil, err
	}
	var out StoreProductOut
	if err := c.get(ctx, StorefrontProductsPath+"/"+id, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetStoreSearchIndex calls GET /v1/commerce/store/search-index (getStoreSearchIndex).
func (c *StorefrontClient) GetStoreSearchIndex(ctx context.Context) (*StoreSearchIndexOut, error) {
	var out StoreSearchIndexOut
	if err := c.get(ctx, StorefrontSearchIndexPath, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListStoreCollections calls GET /v1/commerce/store/collections (listStoreCollections).
func (c *StorefrontClient) ListStoreCollections(ctx context.Context, q *StoreHandlePageQuery) (*StoreCollectionsOut, error) {
	vals := url.Values{}
	if q != nil {
		vals = encodePageQuery(q.Limit, q.Offset)
		if q.Handle != "" {
			vals.Set("handle", q.Handle)
		}
	}
	var out StoreCollectionsOut
	if err := c.get(ctx, StorefrontCollectionsPath, vals, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetStoreCollection calls GET /v1/commerce/store/collections/{collectionid} (getStoreCollection).
func (c *StorefrontClient) GetStoreCollection(ctx context.Context, collectionID string) (*StoreCollectionOut, error) {
	id, err := requirePathID(OpGetStoreCollection, "collectionid", collectionID)
	if err != nil {
		return nil, err
	}
	var out StoreCollectionOut
	if err := c.get(ctx, StorefrontCollectionsPath+"/"+id, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListStoreCategories calls GET /v1/commerce/store/product-categories (listStoreCategories).
func (c *StorefrontClient) ListStoreCategories(ctx context.Context, q *StoreHandlePageQuery) (*StoreCategoriesOut, error) {
	vals := url.Values{}
	if q != nil {
		vals = encodePageQuery(q.Limit, q.Offset)
		if q.Handle != "" {
			vals.Set("handle", q.Handle)
		}
	}
	var out StoreCategoriesOut
	if err := c.get(ctx, StorefrontCategoriesPath, vals, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetStoreVariant calls GET /v1/commerce/store/product-variants/{variantid} (getStoreVariant).
func (c *StorefrontClient) GetStoreVariant(ctx context.Context, variantID string) (*StoreVariantOut, error) {
	id, err := requirePathID(OpGetStoreVariant, "variantid", variantID)
	if err != nil {
		return nil, err
	}
	var out StoreVariantOut
	if err := c.get(ctx, StorefrontPathPrefix+"/product-variants/"+id, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListStoreLocales calls GET /v1/commerce/store/locales (listStoreLocales).
func (c *StorefrontClient) ListStoreLocales(ctx context.Context) (*StoreLocalesOut, error) {
	var out StoreLocalesOut
	if err := c.get(ctx, StorefrontLocalesPath, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListStorePaymentProviders calls GET /v1/commerce/store/payment-providers (listStorePaymentProviders).
func (c *StorefrontClient) ListStorePaymentProviders(ctx context.Context) (*StorePaymentProvidersOut, error) {
	var out StorePaymentProvidersOut
	if err := c.get(ctx, StorefrontPaymentProvidersPath, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListStoreShippingOptions calls GET /v1/commerce/store/shipping-options (listStoreShippingOptions).
func (c *StorefrontClient) ListStoreShippingOptions(ctx context.Context) (*StoreShippingOptionsOut, error) {
	var out StoreShippingOptionsOut
	if err := c.get(ctx, StorefrontShippingOptionsPath, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
