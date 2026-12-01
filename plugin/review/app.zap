# Generated from typed ops. Do not edit.
# Every struct and method below is derived from one op's In and Out, and
# every offset from the layout the op-call plane encodes against.

package review

struct PublicReviews {
    Items list<bytes> @0
    Page  i64         @8
    Total i64         @16
}

struct ReviewPage {
    Site    text @0
    Product text @8
    Page    i64  @16
}

struct ReviewPatch {
    ID     text       @0
    Status text       @8
    Reason text       @16
    Reply  list<text> @24
}

struct ReviewProduct {
    Site    text @0
    Product text @8
}

struct ReviewQuery {
    Status  text @0
    Product text @8
    Page    i64  @16
}

struct ReviewRating {
    Product text      @0
    Count   i64       @8
    Average f64       @16
    Stars   list<i64> @24
}

struct ReviewReceipt {
    ID     text @0
    Status text @8
}

struct ReviewRecord {
    ID        text       @0
    Site      text       @8
    Product   text       @16
    Handle    text       @24
    Order     text       @32
    Rating    i64        @40
    Title     text       @48
    Body      text       @56
    Name      text       @64
    Photos    list<text> @72
    Status    text       @80
    Reason    text       @88
    Reply     text       @96
    Created   text       @104
    Published text       @112
}

struct ReviewRecords {
    Items list<bytes> @0
    Page  i64         @8
    Total i64         @16
}

struct ReviewRef {
    ID text @0
}

struct ReviewSite {
    ID   text @0
    Name text @8
}

struct ReviewSiteIn {
    Name text @0
}

struct ReviewSites {
    Items list<bytes> @0
}

struct ReviewSubmission {
    Site    text       @0
    Product text       @8
    Handle  text       @16
    Order   text       @24
    Email   text       @32
    Rating  i64        @40
    Title   text       @48
    Body    text       @56
    Name    text       @64
    Photos  list<text> @72
    Website text       @80
}

struct ReviewUpload {
    URL    text        @0
    Fields list<bytes> @8
    Key    text        @16
    Expiry i64         @24
}

struct ReviewUploadIn {
    Site    text @0
    Product text @8
    Order   text @16
    Email   text @24
    Website text @32
}

interface review {
    # Makes a site the org's storefront sends reviews from and shows them
    # on. Making one that exists answers it unchanged. Org admins only.
    create_review_site(req: ReviewSiteIn) returns (rep: ReviewSite)
    # Signs a form a buyer posts one photo through: a JPEG of at most 2 MB,
    # for a product of an order they prove with its number and email. The key it
    # answers goes in the review's photos; at most four go in one review. No
    # credential is needed.
    create_review_upload(req: ReviewUploadIn) returns (rep: ReviewUpload)
    # Erases one review. Its photos stay in the org's bucket, where no
    # link to them is signed again. Org admins only.
    delete_review(req: ReviewRef)
    # Is what a product's published reviews add up to: how many, their mean
    # rating and how many gave each rating. A product nobody has reviewed, or one
    # whose reviews are all still waiting, is a count of 0. No credential is needed.
    get_review_rating(req: ReviewProduct) returns (rep: ReviewRating)
    # Is a page of one product's published reviews, newest first, ten
    # at a time, each with links to its photos. A review that is waiting or was
    # rejected is never in it. No credential is needed.
    list_product_reviews(req: ReviewPage) returns (rep: PublicReviews)
    # Lists the org's sites. Org admins only.
    list_review_sites() returns (rep: ReviewSites)
    # Is a page of the org's reviews, newest first, fifty at a time:
    # the moderation queue when asked for status pending. Org admins only.
    list_reviews(req: ReviewQuery) returns (rep: ReviewRecords)
    # Publishes, rejects or returns to pending one review, or sets the
    # shop's reply to it. A rejection needs a reason. Org admins only.
    moderate_review(req: ReviewPatch) returns (rep: ReviewRecord)
    # Receives a buyer's review of one product of their order. The order's
    # number and email must match a fulfilled order of that product in the shop's
    # connected store; any mismatch is the same 403, so the answer says nothing
    # about which part was wrong. One order holds one review of each product: a
    # second is a 409. Every review waits as pending until the shop publishes it.
    # No credential is needed.
    submit_review(req: ReviewSubmission) returns (rep: ReviewReceipt)
}

# ---------------------------------------------------------------------
# 9 op(s) here. What follows is what this schema does not carry.
#
# opaque (4) — crosses, arrives without its name:
#   PublicReviews.Items  review.PublicReview (list element)
#   ReviewRecords.Items  review.ReviewRecord (list element)
#   ReviewSites.Items  review.ReviewSite (list element)
#   ReviewUpload.Fields  review.ReviewField (list element)
