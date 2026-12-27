package review

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"zap-proto.io/zip"
)

//go:generate go run zap-proto.io/zip/cmd/zipdoc

// Prefix is the address every op is under.
const Prefix = "/v1/review"

// Bucket is the org's bucket customer photos go into, by its friendly name.
const Bucket = "reviews"

// The bounds on what a stranger may send.
const (
	maxTitle   = 120
	maxBody    = 2000
	maxName    = 60
	maxReason  = 200
	maxHandle  = 255
	maxPhotos  = 4
	photoBytes = 2 << 20
	pageSize   = 10
	adminPage  = 50
	// perAddress is how many uploads and submissions one address makes in an
	// hour; perOrder how many purchase checks one order number takes in a day,
	// which bounds guessing the email of an order whose number is known.
	perAddress = 30
	perOrder   = 20
	// perShop is how many purchase checks a day a shop without a paid plan takes.
	perShop = 100
)

// The statuses a review is in. Every review starts pending, and only an org
// admin publishes one.
const (
	Pending   = "pending"
	Published = "published"
	Rejected  = "rejected"
)

// Caller is who an org-scoped request is, as the host's identity boundary
// attested it.
type Caller struct {
	// Org is the org the caller acts in; empty for nobody.
	Org string
	// Admin is whether they administer Org (or hold platform authority).
	Admin bool
}

// Order is one order of the org's store, as the purchase check needs it.
type Order struct {
	// Email is the address the order was placed with.
	Email string
	// Delivered are the store's product ids at least one unit of which has
	// been fulfilled.
	Delivered map[string]bool
}

// Deps is what a host hands the service. Every field but Intended, Log and Now
// is required.
type Deps struct {
	// Store is where every record lives: one Base per org.
	Store Store
	// Platform is the org whose Base holds the public index.
	Platform string
	// Caller is who an org-scoped request is.
	Caller func(ctx context.Context) Caller
	// IP is the address a request came from; empty inside the cluster.
	IP func(ctx context.Context) string
	// Intended is the anti-forgery verdict on an admin's change; nil admits.
	Intended func(ctx context.Context) error
	// Allow spends one of limit per window from what the address ip has for
	// name, across the deployment, and reports whether there was one to spend.
	// An empty ip is one shared budget for name, never none.
	Allow func(ctx context.Context, name, ip string, limit int, window time.Duration) bool
	// Paid reports whether org's purchase checks cost it nothing: it pays for a
	// plan, or its plan cannot be read, when no fee is charged either. Nil is
	// no org's.
	Paid func(ctx context.Context, org string) bool
	// Order finds the org's order of that number in its connected store; nil
	// when the store has none.
	Order func(ctx context.Context, org, number string) (*Order, error)
	// Upload signs a form a browser posts one JPEG of at most photoBytes
	// through, to key in the org's Bucket.
	Upload func(ctx context.Context, org, key string) (*ReviewUpload, error)
	// Links signs read links for keys in the org's Bucket, one per key, in order.
	Links func(ctx context.Context, org string, keys []string) ([]string, error)
	// Log is where the service says what it could not do.
	Log *slog.Logger
	// Now is the clock. Nil is time.Now.
	Now func() time.Time
}

// service carries the dependencies onto every typed op.
type service struct {
	d   Deps
	org installs
}

// New is the reviews App, every route registered. A host composes it with Use.
func New(d Deps) *zip.App {
	if d.Log == nil {
		d.Log = slog.Default()
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	s := &service{d: d}
	app := zip.New(zip.Config{AppName: "review", DisableStartupMessage: true})
	routes(app, s)
	if err := app.Build(); err != nil {
		panic("review: app does not compose: " + err.Error())
	}
	return app
}

// routes registers every op. The public half needs no credential: a shopper's
// page reads what is published and a buyer sends a review, proving the purchase
// with the order's number and email.
func routes(app *zip.App, s *service) {
	g := app.Group(Prefix)

	p := g.Group("/public")
	p.Get("/:site/products/:product", s.rating, zip.WithOperationID("get_review_rating"))
	p.Get("/:site/products/:product/reviews", s.publicReviews, zip.WithOperationID("list_product_reviews"))
	p.Post("/:site/uploads", s.upload, zip.WithOperationID("create_review_upload"), zip.WithStatus(http.StatusCreated))
	p.Post("/:site/reviews", s.submit, zip.WithOperationID("submit_review"), zip.WithStatus(http.StatusCreated))

	g.Get("/sites", s.listSites, zip.WithOperationID("list_review_sites"))
	g.Post("/sites", s.createSite, zip.WithOperationID("create_review_site"), zip.WithStatus(http.StatusCreated))
	g.Get("/reviews", s.listReviews, zip.WithOperationID("list_reviews"))
	g.Patch("/reviews/:id", s.moderate, zip.WithOperationID("moderate_review"))
	g.Delete("/reviews/:id", s.deleteReview, zip.WithOperationID("delete_review"), zip.WithStatus(http.StatusNoContent))
}

// ── the public half ───────────────────────────────────────────────────────────

// ReviewProduct names one product of one site.
type ReviewProduct struct {
	// Site is the site's public id, "<org>.<name>", from the path.
	Site string `json:"site"`
	// Product is the store's numeric product id, from the path.
	Product string `json:"product"`
}

// ReviewRating is what a product's published reviews add up to.
type ReviewRating struct {
	// Product is the product's id.
	Product string `json:"product"`
	// Count is how many reviews are published; 0 when none are, and then a page
	// shows nothing.
	Count int `json:"count"`
	// Average is the mean rating to one decimal place; 0 when Count is 0.
	Average float64 `json:"average"`
	// Stars counts the published reviews of each rating, five entries, one
	// star first.
	Stars []int `json:"stars"`
}

// rating is what a product's published reviews add up to: how many, their mean
// rating and how many gave each rating. A product nobody has reviewed, or one
// whose reviews are all still waiting, is a count of 0. No credential is needed.
func (s *service) rating(ctx context.Context, in *ReviewProduct) (*ReviewRating, error) {
	org, err := s.site(ctx, in.Site)
	if err != nil {
		return nil, err
	}
	if !productID(in.Product) {
		return nil, zip.ErrBadRequest("review: product is the store's numeric product id")
	}
	// shortcut: sums the first 1000 published reviews of one product; read
	// Base's aggregate route once a product has more.
	page, err := s.d.Store.List(ctx, org, Reviews, Query{Where: published(in.Site, in.Product), PerPage: 1000})
	if err != nil {
		return nil, s.failed("the reviews could not be read", org, err)
	}
	out := &ReviewRating{Product: in.Product, Stars: make([]int, 5)}
	sum := 0
	for _, r := range page.Items {
		n := int(number(r, "rating"))
		if n < 1 || n > 5 {
			continue
		}
		out.Stars[n-1]++
		out.Count++
		sum += n
	}
	if out.Count > 0 {
		out.Average = math.Round(float64(sum)/float64(out.Count)*10) / 10
	}
	return out, nil
}

// ReviewPage asks for a page of one product's published reviews.
type ReviewPage struct {
	// Site is the site's public id, from the path.
	Site string `json:"site"`
	// Product is the store's numeric product id, from the path.
	Product string `json:"product"`
	// Page is 1-based; anything below 1 is the first page.
	Page int `json:"page"`
}

// PublicReview is one published review as a shopper sees it.
type PublicReview struct {
	// ID is the review's id.
	ID string `json:"id"`
	// Rating is 1 to 5.
	Rating int `json:"rating"`
	// Title is the review's headline.
	Title string `json:"title"`
	// Body is what the buyer wrote, as plain text: a page shows it as text and
	// never as markup.
	Body string `json:"body"`
	// Name is the name the buyer chose to show.
	Name string `json:"name"`
	// Photos are links to the buyer's photos, each good for an hour.
	Photos []string `json:"photos"`
	// Reply is the shop's answer, when it gave one.
	Reply string `json:"reply,omitempty"`
	// Published is when the shop published it, RFC 3339.
	Published string `json:"published"`
}

// PublicReviews is a page of one product's published reviews.
type PublicReviews struct {
	// Items are the reviews, newest first; empty when there are none.
	Items []PublicReview `json:"items"`
	// Page is this page; Total counts every published review of the product.
	Page  int `json:"page"`
	Total int `json:"total"`
}

// publicReviews is a page of one product's published reviews, newest first, ten
// at a time, each with links to its photos. A review that is waiting or was
// rejected is never in it. No credential is needed.
func (s *service) publicReviews(ctx context.Context, in *ReviewPage) (*PublicReviews, error) {
	org, err := s.site(ctx, in.Site)
	if err != nil {
		return nil, err
	}
	if !productID(in.Product) {
		return nil, zip.ErrBadRequest("review: product is the store's numeric product id")
	}
	pg := max(in.Page, 1)
	page, err := s.d.Store.List(ctx, org, Reviews, Query{Where: published(in.Site, in.Product), Sort: "-published,id", Page: pg, PerPage: pageSize, Count: true})
	if err != nil {
		return nil, s.failed("the reviews could not be read", org, err)
	}
	links, err := s.photos(ctx, org, page.Items)
	if err != nil {
		return nil, err
	}
	out := &PublicReviews{Items: make([]PublicReview, 0, len(page.Items)), Page: pg, Total: page.Total}
	for i, r := range page.Items {
		out.Items = append(out.Items, PublicReview{
			ID: field(r, "id"), Rating: int(number(r, "rating")), Title: field(r, "title"), Body: field(r, "body"),
			Name: field(r, "name"), Photos: links[i], Reply: field(r, "reply"), Published: stamp(r, "published"),
		})
	}
	return out, nil
}

// ReviewUploadIn asks for a form to upload one photo for a review.
type ReviewUploadIn struct {
	// Site is the site's public id, from the path.
	Site string `json:"site"`
	// Product is the store's numeric product id the review is of.
	Product string `json:"product"`
	// Order is the order number the buyer was given, e.g. #1001.
	Order string `json:"order"`
	// Email is the address the order was placed with.
	Email string `json:"email"`
	// Website is a field no person sees and no person fills: a request that
	// fills it is refused.
	Website string `json:"website"`
}

// ReviewUpload is a signed form: post Fields, then the file, to URL.
type ReviewUpload struct {
	// URL is where the form posts.
	URL string `json:"url"`
	// Fields go in the form ahead of the file, exactly as given, in order.
	Fields []ReviewField `json:"fields"`
	// Key is the photo's key: send it in the review's photos.
	Key string `json:"key"`
	// Expiry is how long the form is good for, in seconds.
	Expiry int64 `json:"expiry"`
}

// ReviewField is one field of a signed form.
type ReviewField struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// upload signs a form a buyer posts one photo through: a JPEG of at most 2 MB,
// for a product of an order they prove with its number and email. The key it
// answers goes in the review's photos; at most four go in one review. No
// credential is needed.
func (s *service) upload(ctx context.Context, in *ReviewUploadIn) (*ReviewUpload, error) {
	org, err := s.site(ctx, in.Site)
	if err != nil {
		return nil, err
	}
	if err := s.stranger(ctx, in.Website); err != nil {
		return nil, err
	}
	n, err := s.bought(ctx, org, in.Site, in.Order, in.Email, in.Product)
	if err != nil {
		return nil, err
	}
	up, err := s.d.Upload(ctx, org, photoPrefix(in.Product, n)+fresh()+".jpg")
	if err != nil {
		return nil, s.failed("a photo cannot be taken now", org, err)
	}
	return up, nil
}

// ReviewSubmission is one buyer's review of one product of their order.
type ReviewSubmission struct {
	// Site is the site's public id, from the path.
	Site string `json:"site"`
	// Product is the store's numeric product id.
	Product string `json:"product"`
	// Handle is the product's handle, kept for links to it; at most 255
	// lowercase letters, digits and dashes.
	Handle string `json:"handle"`
	// Order is the order number the buyer was given, e.g. #1001.
	Order string `json:"order"`
	// Email is the address the order was placed with. It is checked and not
	// kept.
	Email string `json:"email"`
	// Rating is 1 to 5.
	Rating int `json:"rating"`
	// Title is the headline, at most 120 characters.
	Title string `json:"title"`
	// Body is the review, at most 2000 characters.
	Body string `json:"body"`
	// Name is the name to show, at most 60 characters.
	Name string `json:"name"`
	// Photos are keys an upload for this product and order answered, at most 4.
	Photos []string `json:"photos"`
	// Website is a field no person sees and no person fills: a submission that
	// fills it is refused.
	Website string `json:"website"`
}

// ReviewReceipt says a review was received.
type ReviewReceipt struct {
	// ID is the review's id.
	ID string `json:"id"`
	// Status is pending: the shop reads every review before it is shown.
	Status string `json:"status"`
}

// submit receives a buyer's review of one product of their order. The order's
// number and email must match a fulfilled order of that product in the shop's
// connected store; any mismatch is the same 403, so the answer says nothing
// about which part was wrong. One order holds one review of each product: a
// second is a 409. Every review waits as pending until the shop publishes it.
// No credential is needed.
func (s *service) submit(ctx context.Context, in *ReviewSubmission) (*ReviewReceipt, error) {
	org, err := s.site(ctx, in.Site)
	if err != nil {
		return nil, err
	}
	if err := s.stranger(ctx, in.Website); err != nil {
		return nil, err
	}
	rec, err := written(in)
	if err != nil {
		return nil, err
	}
	n, err := s.bought(ctx, org, in.Site, in.Order, in.Email, in.Product)
	if err != nil {
		return nil, err
	}
	for _, k := range in.Photos {
		if !photoKey(k, in.Product, n) {
			return nil, zip.ErrBadRequest("review: a photo is one an upload for this product and order answered")
		}
	}
	if err := s.ready(ctx, org); err != nil {
		return nil, err
	}
	id := derived("review", in.Site+"\x00"+n+"\x00"+in.Product)
	switch _, err := s.d.Store.Get(ctx, org, Reviews, id); {
	case err == nil:
		return nil, zip.Errorf(http.StatusConflict, "review: this order's review of this product was already sent")
	case !errors.Is(err, ErrNotFound):
		return nil, s.failed("the review could not be kept", org, err)
	}
	rec["id"], rec["site"], rec["order"], rec["status"] = id, in.Site, n, Pending
	rec["photos"] = append([]string{}, in.Photos...)
	if err := s.d.Store.Put(ctx, org, Reviews, rec); err != nil {
		return nil, s.failed("the review could not be kept", org, err)
	}
	return &ReviewReceipt{ID: id, Status: Pending}, nil
}

// written is a submission's own fields as a record, each held to its bounds.
func written(in *ReviewSubmission) (Record, error) {
	title, body, name := strings.TrimSpace(in.Title), strings.TrimSpace(in.Body), strings.TrimSpace(in.Name)
	switch {
	case !productID(in.Product):
		return nil, zip.ErrBadRequest("review: product is the store's numeric product id")
	case in.Handle != "" && !handle(in.Handle):
		return nil, zip.ErrBadRequest("review: handle is the product's handle")
	case in.Rating < 1 || in.Rating > 5:
		return nil, zip.ErrBadRequest("review: rating is 1 to 5")
	case body == "":
		return nil, zip.ErrBadRequest("review: write a few words")
	case utf8.RuneCountInString(title) > maxTitle, utf8.RuneCountInString(body) > maxBody, utf8.RuneCountInString(name) > maxName:
		return nil, zip.ErrBadRequest("review: title is at most 120 characters, body 2000 and name 60")
	case len(in.Photos) > maxPhotos:
		return nil, zip.ErrBadRequest("review: at most 4 photos")
	}
	if name == "" {
		name = "Verified buyer"
	}
	return Record{"product": in.Product, "handle": in.Handle, "rating": in.Rating, "title": title, "body": body, "name": name}, nil
}

// stranger admits a stranger's write: one that leaves the hidden field empty, at
// the rate one address may write.
func (s *service) stranger(ctx context.Context, website string) error {
	if website != "" {
		return zip.ErrBadRequest("review: refused")
	}
	if !s.d.Allow(ctx, "review", s.d.IP(ctx), perAddress, time.Hour) {
		return zip.Errorf(http.StatusTooManyRequests, "review: too many reviews from this address; try again in an hour")
	}
	return nil
}

// refused is the one answer to every failed purchase check.
var refused = zip.ErrForbidden("review: that order number and email do not match a delivered order of this product")

// bought checks that the order of number, placed with email, holds a fulfilled
// unit of product, and answers the order number's digits. Every mismatch is the
// same refusal. An order number takes perOrder checks a day, so the email of an
// order whose number is known cannot be guessed. A shop that pays for each check
// takes perShop a day in all, so strangers cannot spend more than that of it.
func (s *service) bought(ctx context.Context, org, site, number, email, product string) (string, error) {
	n := orderNumber(number)
	email = strings.ToLower(strings.TrimSpace(email))
	if n == "" || email == "" || !productID(product) {
		return "", refused
	}
	if !s.d.Allow(ctx, "review-order/"+site+"/"+n, "", perOrder, 24*time.Hour) {
		return "", zip.Errorf(http.StatusTooManyRequests, "review: this order has been tried too often today; try again tomorrow")
	}
	if (s.d.Paid == nil || !s.d.Paid(ctx, org)) && !s.d.Allow(ctx, "review-shop/"+org, "", perShop, 24*time.Hour) {
		if s.d.Allow(ctx, "review-shop-told/"+org, "", 1, 24*time.Hour) {
			s.d.Log.Warn("review: the shop has reached its purchase checks for the day", "org", org, "limit", perShop)
		}
		return "", zip.Errorf(http.StatusTooManyRequests, "review: this shop has reached its purchase checks for today; try again tomorrow")
	}
	o, err := s.d.Order(ctx, org, n)
	if err != nil {
		return "", s.failed("the shop's orders could not be read", org, err)
	}
	if o == nil || strings.ToLower(strings.TrimSpace(o.Email)) != email || !o.Delivered[product] {
		return "", refused
	}
	return n, nil
}

// ── the org's half ────────────────────────────────────────────────────────────

// ReviewSiteIn names a new site.
type ReviewSiteIn struct {
	// Name is the site's name in the org: 1 to 40 lowercase letters, digits
	// and dashes. Its public id is "<org>.<name>".
	Name string `json:"name"`
}

// ReviewSite is one site reviews are sent from and shown on.
type ReviewSite struct {
	// ID is the site's public id, "<org>.<name>": the storefront names it.
	ID string `json:"id"`
	// Name is the site's name in the org.
	Name string `json:"name"`
}

// ReviewSites are the org's sites.
type ReviewSites struct {
	Items []ReviewSite `json:"items"`
}

// createSite makes a site the org's storefront sends reviews from and shows them
// on. Making one that exists answers it unchanged. Org admins only.
func (s *service) createSite(ctx context.Context, in *ReviewSiteIn) (*ReviewSite, error) {
	org, err := s.change(ctx)
	if err != nil {
		return nil, err
	}
	if !slug(in.Name, 40) {
		return nil, zip.ErrBadRequest("review: name is 1 to 40 lowercase letters, digits and dashes")
	}
	public := org + "." + in.Name
	if err := s.indexReady(ctx); err != nil {
		return nil, err
	}
	if err := s.d.Store.Put(ctx, s.d.Platform, Index, Record{"id": derived("site", public), "public": public, "org": org, "name": in.Name}); err != nil {
		return nil, s.failed("the site could not be kept", org, err)
	}
	return &ReviewSite{ID: public, Name: in.Name}, nil
}

// reviewSitesQuery asks for every site; it has nothing to narrow by.
type reviewSitesQuery struct{}

// listSites lists the org's sites. Org admins only.
func (s *service) listSites(ctx context.Context, _ *reviewSitesQuery) (*ReviewSites, error) {
	org, err := s.admin(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.indexReady(ctx); err != nil {
		return nil, err
	}
	page, err := s.d.Store.List(ctx, s.d.Platform, Index, Query{Where: leaf("org", "is", org), Sort: "name", PerPage: 100})
	if err != nil {
		return nil, s.failed("the sites could not be read", org, err)
	}
	out := &ReviewSites{Items: make([]ReviewSite, 0, len(page.Items))}
	for _, r := range page.Items {
		out.Items = append(out.Items, ReviewSite{ID: field(r, "public"), Name: field(r, "name")})
	}
	return out, nil
}

// ReviewQuery asks for a page of the org's reviews.
type ReviewQuery struct {
	// Status narrows to pending, published or rejected; empty is every review.
	Status string `json:"status"`
	// Product narrows to one store product id; empty is every product.
	Product string `json:"product"`
	// Page is 1-based; anything below 1 is the first page.
	Page int `json:"page"`
}

// ReviewRecord is one review as the shop sees it.
type ReviewRecord struct {
	// ID is the review's id.
	ID string `json:"id"`
	// Site is the site's public id it was sent from.
	Site string `json:"site"`
	// Product and Handle are the store product it is of.
	Product string `json:"product"`
	Handle  string `json:"handle"`
	// Order is the order number it was proved with, digits only.
	Order string `json:"order"`
	// Rating is 1 to 5.
	Rating int `json:"rating"`
	// Title, Body and Name are what the buyer wrote.
	Title string `json:"title"`
	Body  string `json:"body"`
	Name  string `json:"name"`
	// Photos are links to the buyer's photos, each good for an hour.
	Photos []string `json:"photos"`
	// Status is pending, published or rejected; Reason is why one was rejected.
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
	// Reply is the shop's answer, shown under the review.
	Reply string `json:"reply,omitempty"`
	// Created is when it was sent; Published when it was published, RFC 3339.
	Created   string `json:"created"`
	Published string `json:"published,omitempty"`
}

// ReviewRecords is a page of the org's reviews.
type ReviewRecords struct {
	// Items are the reviews, newest first.
	Items []ReviewRecord `json:"items"`
	// Page is this page; Total counts every review the query matches.
	Page  int `json:"page"`
	Total int `json:"total"`
}

// listReviews is a page of the org's reviews, newest first, fifty at a time:
// the moderation queue when asked for status pending. Org admins only.
func (s *service) listReviews(ctx context.Context, in *ReviewQuery) (*ReviewRecords, error) {
	org, err := s.admin(ctx)
	if err != nil {
		return nil, err
	}
	var where []Record
	switch in.Status {
	case "":
	case Pending, Published, Rejected:
		where = append(where, leaf("status", "is", in.Status))
	default:
		return nil, zip.ErrBadRequest("review: status is pending, published or rejected")
	}
	if in.Product != "" {
		if !productID(in.Product) {
			return nil, zip.ErrBadRequest("review: product is the store's numeric product id")
		}
		where = append(where, leaf("product", "is", in.Product))
	}
	if err := s.ready(ctx, org); err != nil {
		return nil, err
	}
	pg := max(in.Page, 1)
	q := Query{Sort: "-created,id", Page: pg, PerPage: adminPage, Count: true}
	if len(where) > 0 {
		q.Where = and(where...)
	}
	page, err := s.d.Store.List(ctx, org, Reviews, q)
	if err != nil {
		return nil, s.failed("the reviews could not be read", org, err)
	}
	links, err := s.photos(ctx, org, page.Items)
	if err != nil {
		return nil, err
	}
	out := &ReviewRecords{Items: make([]ReviewRecord, 0, len(page.Items)), Page: pg, Total: page.Total}
	for i, r := range page.Items {
		out.Items = append(out.Items, record(r, links[i]))
	}
	return out, nil
}

// ReviewPatch moderates one review.
type ReviewPatch struct {
	// ID is the review's id, from the path.
	ID string `json:"id"`
	// Status is published, rejected or pending; empty leaves it.
	Status string `json:"status"`
	// Reason is why a review is rejected, and required to reject one: abuse,
	// off-topic or personal data, never a low rating. At most 200 characters.
	Reason string `json:"reason"`
	// Reply is the shop's answer shown under the review; empty removes it,
	// absent leaves it. At most 2000 characters.
	Reply *string `json:"reply"`
}

// moderate publishes, rejects or returns to pending one review, or sets the
// shop's reply to it. A rejection needs a reason. Org admins only.
func (s *service) moderate(ctx context.Context, in *ReviewPatch) (*ReviewRecord, error) {
	org, err := s.change(ctx)
	if err != nil {
		return nil, err
	}
	r, err := s.held(ctx, org, in.ID)
	if err != nil {
		return nil, err
	}
	reason := strings.TrimSpace(in.Reason)
	patch := Record{"id": in.ID}
	switch in.Status {
	case "":
	case Published:
		patch["status"], patch["reason"] = Published, ""
		if field(r, "published") == "" {
			patch["published"] = baseTime(s.d.Now())
		}
	case Rejected:
		if reason == "" || utf8.RuneCountInString(reason) > maxReason {
			return nil, zip.ErrBadRequest("review: a rejection needs a reason of at most 200 characters")
		}
		patch["status"], patch["reason"] = Rejected, reason
	case Pending:
		patch["status"], patch["reason"] = Pending, ""
	default:
		return nil, zip.ErrBadRequest("review: status is published, rejected or pending")
	}
	if in.Reply != nil {
		reply := strings.TrimSpace(*in.Reply)
		if utf8.RuneCountInString(reply) > maxBody {
			return nil, zip.ErrBadRequest("review: a reply is at most 2000 characters")
		}
		patch["reply"] = reply
	}
	if err := s.d.Store.Put(ctx, org, Reviews, patch); err != nil {
		return nil, s.failed("the review could not be kept", org, err)
	}
	for k, v := range patch {
		r[k] = v
	}
	links, err := s.photos(ctx, org, []Record{r})
	if err != nil {
		return nil, err
	}
	out := record(r, links[0])
	return &out, nil
}

// ReviewRef names one review.
type ReviewRef struct {
	// ID is the review's id, from the path.
	ID string `json:"id"`
}

// deleteReview erases one review. Its photos stay in the org's bucket, where no
// link to them is signed again. Org admins only.
func (s *service) deleteReview(ctx context.Context, in *ReviewRef) (*struct{}, error) {
	org, err := s.change(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := s.held(ctx, org, in.ID); err != nil {
		return nil, err
	}
	if err := s.d.Store.Delete(ctx, org, Reviews, in.ID); err != nil {
		return nil, s.failed("the review could not be erased", org, err)
	}
	return &struct{}{}, nil
}

// ── shared ────────────────────────────────────────────────────────────────────

// site is the org a public site id is in. An id the index does not hold is a
// 404 that opened no org's Base.
func (s *service) site(ctx context.Context, public string) (string, error) {
	org, name, ok := strings.Cut(public, ".")
	if !ok || org == "" || !slug(name, 40) || len(public) > 120 {
		return "", zip.ErrNotFound("review: no such site")
	}
	if err := s.indexReady(ctx); err != nil {
		return "", err
	}
	r, err := s.d.Store.Get(ctx, s.d.Platform, Index, derived("site", public))
	switch {
	case errors.Is(err, ErrNotFound):
		return "", zip.ErrNotFound("review: no such site")
	case err != nil:
		return "", s.failed("the site could not be read", s.d.Platform, err)
	case field(r, "org") != org:
		return "", zip.ErrNotFound("review: no such site")
	}
	if err := s.ready(ctx, org); err != nil {
		return "", err
	}
	return org, nil
}

// held reads one of the org's reviews; a 404 for one it does not hold.
func (s *service) held(ctx context.Context, org, id string) (Record, error) {
	if !recordID(id) {
		return nil, zip.ErrNotFound("review: no such review")
	}
	if err := s.ready(ctx, org); err != nil {
		return nil, err
	}
	r, err := s.d.Store.Get(ctx, org, Reviews, id)
	switch {
	case errors.Is(err, ErrNotFound):
		return nil, zip.ErrNotFound("review: no such review")
	case err != nil:
		return nil, s.failed("the review could not be read", org, err)
	}
	return r, nil
}

// photos signs links to every photo of the records in one call, and answers
// them per record, in order.
func (s *service) photos(ctx context.Context, org string, rs []Record) ([][]string, error) {
	var all []string
	for _, r := range rs {
		all = append(all, keys(r, "photos")...)
	}
	out := make([][]string, len(rs))
	for i := range out {
		out[i] = []string{}
	}
	if len(all) == 0 {
		return out, nil
	}
	links, err := s.d.Links(ctx, org, all)
	if err != nil || len(links) != len(all) {
		return nil, s.failed("the photos could not be shown", org, err)
	}
	for i, r := range rs {
		n := len(keys(r, "photos"))
		out[i], links = links[:n], links[n:]
	}
	return out, nil
}

// record is a review as the shop sees it.
func record(r Record, photos []string) ReviewRecord {
	return ReviewRecord{
		ID: field(r, "id"), Site: field(r, "site"), Product: field(r, "product"), Handle: field(r, "handle"),
		Order: field(r, "order"), Rating: int(number(r, "rating")), Title: field(r, "title"), Body: field(r, "body"),
		Name: field(r, "name"), Photos: photos, Status: field(r, "status"), Reason: field(r, "reason"),
		Reply: field(r, "reply"), Created: stamp(r, "created"), Published: stamp(r, "published"),
	}
}

// published is the where clause of one product's published reviews on one site.
func published(site, product string) Record {
	return and(leaf("site", "is", site), leaf("product", "is", product), leaf("status", "is", Published))
}

// admin admits an administrator of the org the caller acts in, and answers it.
func (s *service) admin(ctx context.Context) (string, error) {
	c := s.d.Caller(ctx)
	if c.Org == "" {
		return "", zip.ErrUnauthorized("review: sign in to an org")
	}
	if !c.Admin {
		return "", zip.ErrForbidden("review: an org admin manages its reviews")
	}
	return c.Org, nil
}

// change admits an administrator's change: admin, then the anti-forgery verdict.
func (s *service) change(ctx context.Context) (string, error) {
	org, err := s.admin(ctx)
	if err != nil {
		return "", err
	}
	if s.d.Intended != nil {
		if err := s.d.Intended(ctx); err != nil {
			return "", err
		}
	}
	return org, s.ready(ctx, org)
}

// ready grows org's Base by the reviews collection, once per process.
func (s *service) ready(ctx context.Context, org string) error {
	if err := s.org.once(ctx, s.d.Store, org, org, collections); err != nil {
		return s.failed("the org's store could not hold reviews", org, err)
	}
	return nil
}

// indexReady grows the platform org's Base by the public index, once per process.
func (s *service) indexReady(ctx context.Context) error {
	if err := s.org.once(ctx, s.d.Store, s.d.Platform, "\x00index", indexCollection); err != nil {
		return s.failed("the public index could not be held", s.d.Platform, err)
	}
	return nil
}

// failed is the answer to a dependency that did not answer: logged here, a 503
// there. A refusal it carries (a 4xx) passes through as it was, but for one for
// want of credit, which is the shop's to read and not the shopper's.
func (s *service) failed(what, org string, err error) error {
	var he *zip.HTTPError
	if errors.As(err, &he) && he.Status < 500 && he.Status != http.StatusPaymentRequired {
		return err
	}
	s.d.Log.Warn("review: "+what, "org", org, "err", err)
	return zip.Errorf(http.StatusServiceUnavailable, "review: %s", what)
}

// orderNumber is an order number's digits, from "#1001", "1001" or " #1001 ",
// and empty for anything else.
func orderNumber(s string) string {
	s = strings.TrimPrefix(strings.TrimSpace(s), "#")
	if s == "" || len(s) > 20 || strings.Trim(s, "0123456789") != "" {
		return ""
	}
	return s
}

// productID reports whether s is a store's numeric product id.
func productID(s string) bool {
	return s != "" && len(s) <= 20 && strings.Trim(s, "0123456789") == ""
}

// slug reports whether s is 1 to max lowercase letters, digits and dashes.
func slug(s string, max int) bool {
	return s != "" && len(s) <= max && strings.Trim(s, "abcdefghijklmnopqrstuvwxyz0123456789-") == ""
}

// handle reports whether s is a product handle.
func handle(s string) bool { return slug(s, maxHandle) }

// photoPrefix is where an order's photos of one product are kept in the bucket.
func photoPrefix(product, order string) string { return product + "/" + order + "/" }

// photoKey reports whether k is a key an upload for product and order answered.
func photoKey(k, product, order string) bool {
	rest, ok := strings.CutPrefix(k, photoPrefix(product, order))
	name, jpg := strings.CutSuffix(rest, ".jpg")
	return ok && jpg && recordID(name)
}

// parseOrder reads the shopify_find_order action's answer: null for no order,
// else the order's email and the products with a fulfilled unit.
func parseOrder(raw []byte) (*Order, error) {
	var o *struct {
		Email     string `json:"email"`
		LineItems struct {
			Nodes []struct {
				Product *struct {
					ID string `json:"id"`
				} `json:"product"`
				Current     int `json:"currentQuantity"`
				Unfulfilled int `json:"unfulfilledQuantity"`
			} `json:"nodes"`
		} `json:"lineItems"`
	}
	if len(raw) == 0 {
		return nil, nil
	}
	if err := json.Unmarshal(raw, &o); err != nil {
		return nil, err
	}
	if o == nil {
		return nil, nil
	}
	out := &Order{Email: o.Email, Delivered: map[string]bool{}}
	for _, l := range o.LineItems.Nodes {
		if l.Product == nil || l.Current-l.Unfulfilled <= 0 {
			continue
		}
		if id, ok := strings.CutPrefix(l.Product.ID, "gid://shopify/Product/"); ok && productID(id) {
			out.Delivered[id] = true
		}
	}
	return out, nil
}
