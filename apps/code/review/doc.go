// Package review is product reviews from verified buyers: a shop's storefront
// shows a product's published reviews and what they add up to, and a buyer
// sends a review, with photos, of a product of their order, proving the
// purchase with the order's number and email against the store the org
// connected (auto's shopify_find_order). Every review waits until an org admin
// publishes it.
//
//	/v1/review/public/{site}/products/{product}[/reviews]  rating and published reviews (no credential)
//	/v1/review/public/{site}/{uploads,reviews}             a photo form and a review (no credential)
//	/v1/review/sites                                       the org's sites (org admin)
//	/v1/review/reviews[/{id}]                              the queue, moderation and erasure (org admin)
//
// Reviews live in the org's own Base; the public index of sites is in the
// platform org's, as forms keep theirs. Photos are JPEGs in the org's "reviews"
// bucket, posted through a signed form and shown through one-hour signed links.
package review
