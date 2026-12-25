package review

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"zap-proto.io/zip"
)

type callerKey struct{}

// rig is the service mounted the way a host mounts it, with a shop whose orders
// the test writes and every photo form and link it signs recorded.
type rig struct {
	t     *testing.T
	app   *zip.App
	store *memory
	mu    sync.Mutex
	// orders are the shop's orders by org and number; asked counts lookups.
	orders map[string]*Order
	asked  int
	// allow answers every rate check while it is true; names records them.
	allow bool
	names []string
	// uploads are the keys forms were signed for.
	uploads []string
}

func mount(t *testing.T, with ...func(*Deps)) *rig {
	t.Helper()
	r := &rig{t: t, store: newMemory(), orders: map[string]*Order{}, allow: true}
	d := Deps{
		Store:    r.store,
		Platform: "admin",
		Caller: func(ctx context.Context) Caller {
			c, _ := ctx.Value(callerKey{}).(Caller)
			return c
		},
		IP: func(context.Context) string { return "203.0.113.7" },
		Allow: func(_ context.Context, name, _ string, _ int, _ time.Duration) bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.names = append(r.names, name)
			return r.allow
		},
		Order: func(_ context.Context, org, number string) (*Order, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.asked++
			return r.orders[org+"#"+number], nil
		},
		Upload: func(_ context.Context, _, key string) (*ReviewUpload, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.uploads = append(r.uploads, key)
			return &ReviewUpload{URL: "https://s3.test/reviews", Key: key, Expiry: 300, Fields: []ReviewField{{Name: "key", Value: key}}}, nil
		},
		Links: func(_ context.Context, org string, keys []string) ([]string, error) {
			out := make([]string, len(keys))
			for i, k := range keys {
				out[i] = "https://s3.test/" + org + "/" + k
			}
			return out, nil
		},
		Now: func() time.Time { return time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC) },
	}
	for _, set := range with {
		set(&d)
	}
	host := zip.New(zip.Config{BodyLimit: 1 << 20})
	host.Use(zip.H(func(c *zip.Ctx) error {
		who := Caller{Org: c.Header("X-Test-Org"), Admin: c.Header("X-Test-Admin") == "true"}
		c.SetContext(context.WithValue(c.Context(), callerKey{}, who))
		return c.Next()
	}))
	host.Use(New(d))
	r.app = host
	return r
}

// do sends a request; as is the org an admin acts in, "" for a stranger.
func (r *rig) do(method, path, as string, body any) (int, string) {
	r.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = strings.NewReader(string(b))
	}
	req := httptest.NewRequest(method, path, rd)
	req.Header.Set("Content-Type", "application/json")
	if as != "" {
		req.Header.Set("X-Test-Org", as)
		req.Header.Set("X-Test-Admin", "true")
	}
	resp, err := r.app.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		r.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// shop is a rig with the carbon org's site and one delivered order: #1001,
// placed by buyer@example.ie, with product 5 fulfilled and product 6 not yet.
func shop(t *testing.T) *rig {
	t.Helper()
	r := mount(t)
	if code, body := r.do("POST", "/v1/review/sites", "carbon", map[string]any{"name": "store"}); code != http.StatusCreated {
		t.Fatalf("create site: %d %s", code, body)
	}
	r.orders["carbon#1001"] = &Order{Email: "Buyer@Example.ie", Delivered: map[string]bool{"5": true}}
	return r
}

func review(product, order, email string) map[string]any {
	return map[string]any{
		"product": product, "handle": "m4-carbon-lip", "order": order, "email": email,
		"rating": 5, "title": "Perfect fit", "body": "Fitted in an hour, weave is flawless.", "name": "Seán",
	}
}

const (
	site     = "/v1/review/public/carbon.store"
	rating5  = site + "/products/5"
	reviews5 = site + "/products/5/reviews"
)

func TestAProductWithNoReviewsIsACountOfZero(t *testing.T) {
	r := shop(t)
	code, body := r.do("GET", rating5, "", nil)
	if code != http.StatusOK {
		t.Fatalf("rating: %d %s", code, body)
	}
	var got ReviewRating
	_ = json.Unmarshal([]byte(body), &got)
	if got.Count != 0 || got.Average != 0 || len(got.Stars) != 5 {
		t.Fatalf("rating of an unreviewed product = %+v", got)
	}
	code, body = r.do("GET", reviews5, "", nil)
	var page PublicReviews
	_ = json.Unmarshal([]byte(body), &page)
	if code != http.StatusOK || page.Items == nil || len(page.Items) != 0 || page.Total != 0 {
		t.Fatalf("reviews of an unreviewed product: %d %s", code, body)
	}
	if code, _ := r.do("GET", "/v1/review/public/carbon.nosuch/products/5", "", nil); code != http.StatusNotFound {
		t.Fatalf("an unknown site answered %d", code)
	}
}

func TestABuyersReviewWaitsUntilItIsPublished(t *testing.T) {
	r := shop(t)
	code, body := r.do("POST", site+"/reviews", "", review("5", "#1001", " buyer@example.ie "))
	if code != http.StatusCreated {
		t.Fatalf("submit: %d %s", code, body)
	}
	var receipt ReviewReceipt
	_ = json.Unmarshal([]byte(body), &receipt)
	if receipt.Status != Pending || receipt.ID != derived("review", "carbon.store\x001001\x005") {
		t.Fatalf("receipt = %+v", receipt)
	}

	// Waiting, it is nowhere a shopper looks.
	if _, body := r.do("GET", rating5, "", nil); !strings.Contains(body, `"count":0`) {
		t.Fatalf("a pending review was counted: %s", body)
	}
	if _, body := r.do("GET", reviews5, "", nil); !strings.Contains(body, `"items":[]`) {
		t.Fatalf("a pending review was listed: %s", body)
	}
	if _, body := r.do("GET", "/v1/review/reviews?status=pending", "carbon", nil); !strings.Contains(body, receipt.ID) || strings.Contains(body, "buyer@") {
		t.Fatalf("the queue should hold the review and no email: %s", body)
	}

	if code, body := r.do("PATCH", "/v1/review/reviews/"+receipt.ID, "carbon", map[string]any{"status": "published", "reply": "Thanks Seán!"}); code != http.StatusOK {
		t.Fatalf("publish: %d %s", code, body)
	}
	_, body = r.do("GET", rating5, "", nil)
	var got ReviewRating
	_ = json.Unmarshal([]byte(body), &got)
	if got.Count != 1 || got.Average != 5 || got.Stars[4] != 1 {
		t.Fatalf("rating after publishing = %+v", got)
	}
	_, body = r.do("GET", reviews5, "", nil)
	var page PublicReviews
	_ = json.Unmarshal([]byte(body), &page)
	if len(page.Items) != 1 || page.Items[0].Reply != "Thanks Seán!" || page.Items[0].Published != "2026-11-27T12:00:00Z" {
		t.Fatalf("published reviews = %s", body)
	}

	// Rejected, it leaves again.
	if code, _ := r.do("PATCH", "/v1/review/reviews/"+receipt.ID, "carbon", map[string]any{"status": "rejected"}); code != http.StatusBadRequest {
		t.Fatalf("a rejection without a reason answered %d", code)
	}
	if code, _ := r.do("PATCH", "/v1/review/reviews/"+receipt.ID, "carbon", map[string]any{"status": "rejected", "reason": "personal data"}); code != http.StatusOK {
		t.Fatalf("reject: %d", code)
	}
	if _, body := r.do("GET", rating5, "", nil); !strings.Contains(body, `"count":0`) {
		t.Fatalf("a rejected review was counted: %s", body)
	}
}

func TestEveryFailedPurchaseCheckIsTheSameAnswer(t *testing.T) {
	r := shop(t)
	_, want := r.do("POST", site+"/reviews", "", review("5", "#1001", "someone@else.ie"))
	for name, in := range map[string]map[string]any{
		"no such order":       review("5", "#9999", "buyer@example.ie"),
		"product not ordered": review("7", "#1001", "buyer@example.ie"),
		"not yet fulfilled":   review("6", "#1001", "buyer@example.ie"),
		"not an order number": review("5", "1001 OR 1", "buyer@example.ie"),
	} {
		code, body := r.do("POST", site+"/reviews", "", in)
		if code != http.StatusForbidden || body != want {
			t.Errorf("%s: %d %s, want the 403 a wrong email gets: %s", name, code, body, want)
		}
	}
	if r.count("carbon", Reviews) != 0 {
		t.Fatalf("a refused review was kept")
	}
}

func TestOneOrderHoldsOneReviewOfAProduct(t *testing.T) {
	r := shop(t)
	if code, body := r.do("POST", site+"/reviews", "", review("5", "1001", "buyer@example.ie")); code != http.StatusCreated {
		t.Fatalf("first: %d %s", code, body)
	}
	if code, _ := r.do("POST", site+"/reviews", "", review("5", "#1001", "buyer@example.ie")); code != http.StatusConflict {
		t.Fatalf("second review of the same order line answered %d", code)
	}
	if r.count("carbon", Reviews) != 1 {
		t.Fatalf("reviews kept = %d", r.count("carbon", Reviews))
	}
}

func TestAnOrderNumberIsTriedAtMostItsShareADay(t *testing.T) {
	r := shop(t)
	r.allow = false
	if code, _ := r.do("POST", site+"/reviews", "", review("5", "#1001", "buyer@example.ie")); code != http.StatusTooManyRequests {
		t.Fatalf("over the rate: %d", code)
	}
	if r.asked != 0 {
		t.Fatalf("the shop was asked %d times past the rate", r.asked)
	}
	r.allow = true
	in := review("5", "#1001", "buyer@example.ie")
	in["website"] = "http://spam.example"
	if code, _ := r.do("POST", site+"/reviews", "", in); code != http.StatusBadRequest || r.asked != 0 {
		t.Fatalf("a filled hidden field answered %d after %d lookups", code, r.asked)
	}
	_, _ = r.do("POST", site+"/reviews", "", review("5", "#1001", "buyer@example.ie"))
	var order bool
	for _, n := range r.names {
		order = order || n == "review-order/carbon.store/1001"
	}
	if !order {
		t.Fatalf("no per-order budget was spent: %v", r.names)
	}
}

func TestAPhotoIsOneAnUploadForThatOrderAnswered(t *testing.T) {
	r := shop(t)
	code, body := r.do("POST", site+"/uploads", "", map[string]any{"product": "5", "order": "#1001", "email": "buyer@example.ie"})
	if code != http.StatusCreated {
		t.Fatalf("upload: %d %s", code, body)
	}
	var up ReviewUpload
	_ = json.Unmarshal([]byte(body), &up)
	if !photoKey(up.Key, "5", "1001") || len(r.uploads) != 1 {
		t.Fatalf("upload key = %q", up.Key)
	}
	if code, _ := r.do("POST", site+"/uploads", "", map[string]any{"product": "5", "order": "#1001", "email": "x@y.ie"}); code != http.StatusForbidden || len(r.uploads) != 1 {
		t.Fatalf("a stranger was signed an upload (%d)", code)
	}

	in := review("5", "#1001", "buyer@example.ie")
	in["photos"] = []string{"5/1002/aaaaaaaaaaaaaaa.jpg"}
	if code, _ := r.do("POST", site+"/reviews", "", in); code != http.StatusBadRequest {
		t.Fatalf("another order's photo answered %d", code)
	}
	in["photos"] = []string{up.Key}
	code, body = r.do("POST", site+"/reviews", "", in)
	if code != http.StatusCreated {
		t.Fatalf("submit with photo: %d %s", code, body)
	}
	var receipt ReviewReceipt
	_ = json.Unmarshal([]byte(body), &receipt)
	_, _ = r.do("PATCH", "/v1/review/reviews/"+receipt.ID, "carbon", map[string]any{"status": "published"})
	_, body = r.do("GET", reviews5, "", nil)
	if !strings.Contains(body, "https://s3.test/carbon/"+up.Key) {
		t.Fatalf("published photo link missing: %s", body)
	}
}

func TestAnOrgSeesOnlyItsOwnReviews(t *testing.T) {
	r := shop(t)
	_, body := r.do("POST", site+"/reviews", "", review("5", "#1001", "buyer@example.ie"))
	var receipt ReviewReceipt
	_ = json.Unmarshal([]byte(body), &receipt)

	if _, body := r.do("GET", "/v1/review/reviews", "other", nil); strings.Contains(body, receipt.ID) {
		t.Fatalf("another org listed carbon's review: %s", body)
	}
	if code, _ := r.do("PATCH", "/v1/review/reviews/"+receipt.ID, "other", map[string]any{"status": "published"}); code != http.StatusNotFound {
		t.Fatalf("another org moderated carbon's review: %d", code)
	}
	if code, _ := r.do("DELETE", "/v1/review/reviews/"+receipt.ID, "other", nil); code != http.StatusNotFound {
		t.Fatalf("another org erased carbon's review: %d", code)
	}
	if code, _ := r.do("GET", "/v1/review/reviews", "", nil); code != http.StatusUnauthorized {
		t.Fatalf("a stranger read the queue: %d", code)
	}
	// A site named for one org is not another org's.
	if code, body := r.do("POST", "/v1/review/sites", "other", map[string]any{"name": "store"}); code != http.StatusCreated || !strings.Contains(body, `"other.store"`) {
		t.Fatalf("other's site: %d %s", code, body)
	}
	if code, _ := r.do("DELETE", "/v1/review/reviews/"+receipt.ID, "carbon", nil); code != http.StatusNoContent || r.count("carbon", Reviews) != 0 {
		t.Fatalf("carbon could not erase its own review: %d", code)
	}
}

func TestShopifysAnswerIsReadAsDeliveredLines(t *testing.T) {
	o, err := parseOrder([]byte(`{"id":"gid://shopify/Order/9","name":"#1001","email":"a@b.ie","lineItems":{"nodes":[
		{"product":{"id":"gid://shopify/Product/5"},"currentQuantity":1,"unfulfilledQuantity":0},
		{"product":{"id":"gid://shopify/Product/6"},"currentQuantity":2,"unfulfilledQuantity":2},
		{"product":{"id":"gid://shopify/Product/7"},"currentQuantity":0,"unfulfilledQuantity":0},
		{"product":null,"currentQuantity":1,"unfulfilledQuantity":0}]}}`))
	if err != nil || o.Email != "a@b.ie" || !o.Delivered["5"] || o.Delivered["6"] || o.Delivered["7"] || len(o.Delivered) != 1 {
		t.Fatalf("parseOrder = %+v, %v", o, err)
	}
	if o, err := parseOrder([]byte(`null`)); o != nil || err != nil {
		t.Fatalf("no order = %+v, %v", o, err)
	}
}

// count is how many records org's collection holds.
func (r *rig) count(org, collection string) int {
	r.store.mu.Lock()
	defer r.store.mu.Unlock()
	return len(r.store.table(org, collection))
}
