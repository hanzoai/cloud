# Generated from typed ops. Do not edit.
# Every struct and method below is derived from one op's In and Out, and
# every offset from the layout the op-call plane encodes against.

package commerce

struct Backfilled {
    Orgs        i64 @0
    Unread      i64 @8
    Subscribers i64 @16
    Filed       i64 @24
    Skipped     i64 @32
}

struct Cart {
    ID             text        @0
    Status         text        @8
    Currency       text        @16
    Email          text        @24
    User           text        @32
    Store          text        @40
    Order          text        @48
    Items          list<bytes> @56
    LineTotalCents i64         @64
    DiscountCents  i64         @72
    SubtotalCents  i64         @80
    ShippingCents  i64         @88
    TaxCents       i64         @96
    TotalCents     i64         @104
    CreatedAt      text        @112
    UpdatedAt      text        @120
}

struct CartItemSet {
    ID       text @0
    Product  text @8
    Variant  text @16
    Quantity i64  @24
}

struct CartOpen {
    Email    text @0
    User     text @8
    Store    text @16
    Currency text @24
}

struct CartQuery {
    Email text @0
    Limit i64  @8
}

struct CartRef {
    ID text @0
}

struct Carts {
    Carts list<bytes> @0
    Count i64         @8
    Left  i64         @16
}

struct OrderQuery {
    Email text @0
    Limit i64  @8
}

struct Orders {
    Orders  list<bytes> @0
    Count   i64         @8
    Revenue list<bytes> @16
}

struct RetailFulfilIn {
    ID             text        @0
    Key            text        @8
    Items          list<bytes> @16
    TrackingNumber text        @24
    Carrier        text        @32
}

struct RetailOrder {
    ID                 text        @0
    Number             i64         @8
    Currency           text        @16
    Email              text        @24
    UserID             text        @32
    Status             text        @40
    PaymentStatus      text        @48
    FulfilmentStatus   text        @56
    Failure            text        @64
    RegionID           text        @72
    Country            text        @80
    TaxInclusive       bool        @88
    Lines              list<bytes> @96
    Shipping           bytes       @104
    Promotions         list<bytes> @112
    SubtotalCents      i64         @120
    DiscountCents      i64         @128
    ShippingCents      i64         @136
    TaxCents           i64         @144
    TotalCents         i64         @152
    CapturedCents      i64         @160
    RefundedCents      i64         @168
    RefundableCents    i64         @176
    PaymentRef         text        @184
    PaymentAttemptedAt text        @192
    Fulfilments        list<bytes> @200
    Refunds            list<bytes> @208
    ShippingAddress    bytes       @216
    BillingAddress     bytes       @224
    CreatedAt          text        @232
}

struct RetailOrderRef {
    ID text @0
}

struct RetailPlaceIn {
    Lines              list<bytes> @0
    ShippingAddress    bytes       @8
    RegionID           text        @16
    ShippingOptionID   text        @24
    PromoCodes         list<text>  @32
    Customer           bytes       @40
    BillingAddress     bytes       @48
    Payment            bytes       @56
    IdempotencyKey     text        @64
    ExpectedTotalCents list<i64>   @72
}

struct RetailQuote {
    Currency      text        @0
    RegionID      text        @8
    Country       text        @16
    TaxInclusive  bool        @24
    Lines         list<bytes> @32
    Shipping      bytes       @40
    Promotions    list<bytes> @48
    SubtotalCents i64         @56
    DiscountCents i64         @64
    ShippingCents i64         @72
    TaxCents      i64         @80
    TotalCents    i64         @88
}

struct RetailQuoteIn {
    Lines            list<bytes> @0
    ShippingAddress  bytes       @8
    RegionID         text        @16
    ShippingOptionID text        @24
    PromoCodes       list<text>  @32
}

struct RetailRefundIn {
    ID          text @0
    Key         text @8
    AmountCents i64  @16
    Reason      text @24
}

struct RetailShippingOptions {
    Options list<bytes> @0
}

struct RetailShippingQuery {
    Country  text @0
    Province text @8
    RegionID text @16
}

struct ShopCart {
    Cart   bytes @0
    Source text  @8
    AsOf   text  @16
}

struct ShopCartOpen {
    Currency text @0
}

struct ShopCartQuery {
    Limit i64 @0
}

struct ShopCarts {
    Carts  list<bytes> @0
    Count  i64         @8
    Source text        @16
    AsOf   text        @24
}

struct ShopFit {
    Vehicle   bytes @0
    Part      bytes @8
    Offerable bool  @16
    Source    text  @24
    AsOf      text  @32
}

struct ShopFitQuery {
    Vehicle text @0
    Product text @8
    Variant text @16
}

struct ShopFits {
    Vehicle bytes       @0
    Parts   list<bytes> @8
    Count   i64         @16
    Unknown bool        @24
    Source  text        @32
    AsOf    text        @40
}

struct ShopFitsQuery {
    Vehicle text @0
    Unknown bool @8
}

struct ShopItemSet {
    ID       text @0
    Product  text @8
    Variant  text @16
    Quantity i64  @24
}

struct ShopOrder {
    Order  bytes @0
    Source text  @8
    AsOf   text  @16
}

struct ShopOrderQuery {
    Limit i64 @0
}

struct ShopOrderRef {
    ID text @0
}

struct ShopOrders {
    Orders list<bytes> @0
    Count  i64         @8
    Source text        @16
    AsOf   text        @24
}

struct ShopProduct {
    ID         text        @0
    Slug       text        @8
    SKU        text        @16
    Name       text        @24
    Headline   text        @32
    PriceCents i64         @40
    Currency   text        @48
    Available  bool        @56
    Variants   list<bytes> @64
    Source     text        @72
    AsOf       text        @80
}

struct ShopProductRef {
    ID text @0
}

struct ShopQuote {
    Cart                   text        @0
    Currency               text        @8
    Lines                  list<bytes> @16
    MerchandiseCents       i64         @24
    DiscountCents          i64         @32
    SubtotalCents          i64         @40
    ShippingAndTaxIncluded bool        @48
    Final                  bool        @49
    Source                 text        @56
    AsOf                   text        @64
}

struct StoreCollectionRef {
    CollectionID text @0
}

struct StoreHandlePageQuery {
    Handle text @0
    Limit  i64  @8
    Offset i64  @16
}

struct StoreLocalesOut {
    Locales list<bytes> @0
}

struct StorePageQuery {
    Limit  i64 @0
    Offset i64 @8
}

struct StorePaymentProvidersOut {
    PaymentProviders list<bytes> @0
    Count            i64         @8
}

struct StoreProductRef {
    ProductID text @0
}

struct StoreProductsQuery {
    RegionID     text @0
    Handle       text @8
    Q            text @16
    Order        text @24
    ID           text @32
    CollectionID text @40
    CategoryID   text @48
    Limit        i64  @56
    Offset       i64  @64
}

struct StoreRegionRef {
    RegionID text @0
}

struct StoreSearchIndexOut {
    Version text        @0
    Count   i64         @8
    Items   list<bytes> @16
}

struct StoreShippingOptionsOut {
    ShippingOptions list<bytes> @0
    Count           i64         @8
}

struct StoreVariantOut {
    Variant bytes @0
}

struct StoreVariantRef {
    VariantID text @0
}

struct liveness {
    Service text @0
    Status  text @8
}

interface commerce {
    # Files every person who has paid for a plan as a customer of the org they pay, in that
    # org's CRM, for the subscribers held before payments filed their payers.
    # The subscriptions are the fleet's (the board's read) and the addresses IAM's
    # directory: a subscriber is a person with their own billing account, "<org>/<name>",
    # who paid for a plan outside a sandbox. Each is filed as a payment files its payer:
    # lifecycle and type customer unless the team gave another type, and the commerce user
    # linked once. It is idempotent, so a repeat changes nothing. A subscriber with no
    # verified address in IAM, or whose org holds no CRM, is skipped and counted; an org the
    # read ran out of time before is counted unread, and the call is made again. No CRM is
    # installed, and no money is read or moved.
    # SuperAdmin of the platform only. The run is on the audit trail before it starts
    # (admin.customers.backfill); a trail that does not take it refuses the run (503).
    # A named handler, not a closure, so zipdoc can lift this prose into the registry.
    backfillCustomers() returns (rep: Backfilled)
    # Discards a cart the shopper abandoned, and answers it in its final state.
    # A discarded cart is CLOSED, not deleted: the row stays, so abandoned-basket
    # reporting and any follow-up that keys on it still have something to read. It
    # stops being a cart anything will check out, which is the point — it is how a
    # storefront says "this basket is over" without destroying the evidence that it
    # existed.
    # Discarding is idempotent: a cart already discarded answers its stored state
    # rather than failing, so a retry is safe.
    # The cart is resolved inside the caller's own org namespace, so another tenant's
    # id answers 404.
    # A named handler, not a closure, so zipdoc can lift this prose into the registry.
    discardCart(req: CartRef) returns (rep: Cart)
    # Records a shipment parcel for part or all of a paid retail order and deducts the
    # corresponding held inventory, keyed idempotently by key.
    # Only an admin of the seller org, or SuperAdmin, may fulfil an order. Repeating
    # the same key and items returns the updated order without moving stock twice;
    # shipping more units than remain unfulfilled answers 409.
    # A named handler, not a closure, so zipdoc can lift this prose into the registry.
    fulfilRetailOrder(req: RetailFulfilIn) returns (rep: RetailOrder)
    # Reads one cart: its lines, its status and what it comes to.
    # This is what a storefront calls to render the basket, and what a support agent
    # calls to see what a shopper is looking at. The totals are the cart's STORED
    # tally — shipping and tax stay zero until checkout resolves a shipping option
    # and a tax region, so a cart total before checkout is the merchandise total and
    # is meant to be.
    # The org scopes the read by construction: the store is namespaced to it, so a
    # cart id belonging to another tenant is simply not found rather than found and
    # then filtered, and answers 404 rather than 403 so the id space cannot be probed.
    # A named handler, not a closure, so zipdoc can lift this prose into the registry.
    getCart(req: CartRef) returns (rep: Cart)
    # Reads one retail order from the caller org's store, including its per-line
    # fulfilled counts, recorded parcels and refund history.
    # Only an admin of the org, or SuperAdmin, reads orders through the merchant API;
    # an order belonging to another tenant is absent from the org's store and answers
    # 404 rather than 403.
    # A named handler, not a closure, so zipdoc can lift this prose into the registry.
    getRetailOrder(req: RetailOrderRef) returns (rep: RetailOrder)
    # Reads one of the caller's own carts: its lines and status, and totals derived from the lines.
    # A cart that is not found, belongs to another person or another org, or has no shopper
    # (a guest cart) answers 404 — the same answer, so ids cannot be probed. Nothing is
    # invented: a cart that is not there is an error. The answer says which store it was
    # read from (source) and when (as_of).
    getShopCart(req: CartRef) returns (rep: ShopCart)
    # Whether one part fits one car, from the verdict the merchant recorded.
    # verdict is verified, conditional (say its conditions), incompatible, or unknown.
    # Unknown means no verdict is recorded: say the fit is not confirmed, never that it
    # fits. offerable is true only for verified and conditional. A variant's own verdict
    # beats its product's; a product-level answer lists in exceptVariants the variants that
    # do NOT fit, so say which. A vehicle or part that is not this store's (or that the
    # store hides) is 404. The answer says which record answered (fitment), which store it
    # was read from (source) and when (as_of).
    getShopFit(req: ShopFitQuery) returns (rep: ShopFit)
    # Reads one of the caller's own orders: what was bought, where its fulfilment and payment
    # stand, and the amounts the store holds.
    # An order that is not found, belongs to another person or another org, or has no buyer
    # (a guest order) answers 404 — the same answer, so ids cannot be probed. The answer
    # says which store it was read from (source) and when (as_of).
    getShopOrder(req: ShopOrderRef) returns (rep: ShopOrder)
    # Reads one part as the store's catalogue holds it: name, SKU, price and whether it is
    # for sale, with its variants.
    # The price is the catalogue price before shipping and tax; a cart quote is what the
    # lines come to. A part that is not in this store, or that the merchant hides, is 404.
    # The answer says which store it was read from (source) and when (as_of).
    getShopProduct(req: ShopProductRef) returns (rep: ShopProduct)
    # Returns the compact storefront catalog search index for instant client-side search.
    # Built from a per-organization cached snapshot of visible (non-deleted, non-hidden) products
    # ordered newest first, carrying a deterministic catalog version hash. Emits tenant-safe cache
    # headers (no-store for authenticated sessions, private + Vary + ETag for publishable-key reads).
    # Requires an Admin, Published (x-publishable-api-key) or ReadStore credential.
    getStoreSearchIndex() returns (rep: StoreSearchIndexOut)
    # Reads one sellable storefront product variant by its identifier.
    # Answers 404 when the variant is deleted, unknown, or belongs to another organization.
    # Pricing is projected in major currency units using the variant's currency or the store's
    # default region currency. Requires an Admin, Published or ReadStore credential.
    getStoreVariant(req: StoreVariantRef) returns (rep: StoreVariantOut)
    # Answers ok whenever the commerce subsystem is mounted. It is registered
    # before the module embed boots, so it keeps answering even when the embed
    # failed and every business route serves the fail-closed 503 — which is the
    # point: it reports that the process is reachable, never that the money plane
    # is healthy. Unauthenticated: a probe that needs a credential is a probe that
    # reports the credential.
    # A named handler, not a closure, so zipdoc can lift this prose into the registry.
    get_commerce_health() returns (rep: liveness)
    # Lists the org's carts, newest first, with how many of the matched carts were left.
    # Name one shopper by address to read what they put in a basket; name none to read
    # the org's. A cart is LEFT when it never became an order: it is still being filled
    # or the shopper discarded it. The address is matched lower-cased, which is how a
    # cart opened here stores it; the page holds at most 200 carts, and the count and the
    # left are taken over every cart the query matched.
    # Only an admin of the org, or SuperAdmin, reads: the list names every shopper. The
    # org is the caller's, taken from the validated principal.
    # A named handler, not a closure, so zipdoc can lift this prose into the registry.
    listCarts(req: CartQuery) returns (rep: Carts)
    # Lists the org's orders, newest first, with the count and the revenue of every order
    # the query matched.
    # Name one buyer by address to read what they bought; name none to read the org's
    # sales. The address is matched as commerce stores it, lower-cased. The page holds at
    # most 200 orders, and the count and the revenue are taken over all of them, so a
    # total is the same at any page size.
    # Only an admin of the org, or SuperAdmin, reads: the list names every buyer. The org
    # is the caller's, taken from the validated principal, so another tenant's orders
    # are not there to be found.
    # A named handler, not a closure, so zipdoc can lift this prose into the registry.
    listOrders(req: OrderQuery) returns (rep: Orders)
    # Lists the shipping options that serve a destination in the caller org's store,
    # priced in the destination market's currency and ordered cheapest first.
    # Options that do not cover the destination or carry no price in the market's
    # currency are omitted rather than guessed at. An empty list means the market
    # exists and nothing currently ships to that destination.
    # A named handler, not a closure, so zipdoc can lift this prose into the registry.
    listRetailShippingOptions(req: RetailShippingQuery) returns (rep: RetailShippingOptions)
    # Lists the caller's own carts, newest first.
    # Only carts that name the caller as their shopper are listed; guest carts and other
    # people's carts in the same org are not, whoever asks. The org and the shopper come
    # from the signed-in principal, never from the request. The answer says which store it
    # was read from (source) and when (as_of).
    listShopCarts(req: ShopCartQuery) returns (rep: ShopCarts)
    # Every part that may be offered for one car, from the verdicts the merchant recorded.
    # Verified and conditional parts are listed (a conditional one with its conditions);
    # incompatible parts never are; parts with no confirmed fit only when unknown is true,
    # and then labelled unknown. A part the store hides or no longer holds is not listed.
    # Nothing is listed on a guess. A vehicle that is not this store's is 404. The answer
    # says which store it was read from (source) and when (as_of).
    listShopFits(req: ShopFitsQuery) returns (rep: ShopFits)
    # Lists the caller's own orders, newest first.
    # Only orders that name the caller as their buyer are listed; other people's orders and
    # guest orders are not, whoever asks. Status is the fulfilment, paymentStatus the
    # payment, and every amount is the stored order's, in cents. The answer says which store
    # it was read from (source) and when (as_of).
    listShopOrders(req: ShopOrderQuery) returns (rep: ShopOrders)
    # Lists the display locales derived from the authenticated organization's storefront regions.
    # Maps configured region countries to BCP 47 locale tags (e.g. en-IE, en-GB, en-US), falling
    # back to en-US when no mapped country is present. Requires an Admin, Published or ReadStore
    # credential.
    listStoreLocales() returns (rep: StoreLocalesOut)
    # Lists the payment providers enabled for the authenticated organization's storefront.
    # Strictly read-only and exposes only provider identifiers and enabled flags (never secrets
    # or credentials). Requires an Admin, Published (x-publishable-api-key) or ReadStore credential.
    listStorePaymentProviders() returns (rep: StorePaymentProvidersOut)
    # Lists non-deleted shipping options offered by the authenticated organization's storefront.
    # Amounts are projected in major currency units of the store's default region and sorted by
    # amount ascending, then name ascending. Strictly scoped to the authenticated organization's
    # namespace. Requires an Admin, Published (x-publishable-api-key) or ReadStore credential.
    listStoreShippingOptions() returns (rep: StoreShippingOptionsOut)
    # Opens an empty cart for a shopper to fill, and answers it with its new id.
    # This is the first step of a sale: hold the id, add items to it with
    # setCartItem, then hand it to checkout. Every field of the request is optional —
    # an empty body opens a perfectly good anonymous cart — and the fields exist only
    # to pre-fill what is already known about the shopper.
    # The STORE defaults to the org's own default storefront, so a merchant selling
    # through one storefront never has to name it. The CURRENCY defaults to usd; note
    # that checkout overrides it with the store's own currency when the sale is
    # authorized, so a currency set here is a hint rather than a commitment.
    # The cart is created in the CALLER'S OWN org namespace, taken from the validated
    # principal and never from the body, so a cart can never be opened on another
    # tenant's books.
    # A named handler, not a closure, so zipdoc can lift this prose into the registry.
    openCart(req: CartOpen) returns (rep: Cart)
    # Opens an empty cart that belongs to the caller.
    # The caller becomes the cart's shopper; the request cannot name another shopper, org
    # or store. Hold the id and add items with setShopCartItem.
    openShopCart(req: ShopCartOpen) returns (rep: ShopCart)
    # Places a retail order in the caller org's store: prices the basket on the server,
    # checks expectedTotalCents when given, reserves stock, authorizes the payment token
    # and captures it.
    # Placement is idempotent on idempotencyKey: repeating the same key and request
    # returns the same order without reserving stock or charging twice, while reusing a
    # key with different lines or another payment token answers 409. If the processor
    # outcome was unknown, repeating the identical request reconciles capture before
    # retrying.
    # A named handler, not a closure, so zipdoc can lift this prose into the registry.
    placeRetailOrder(req: RetailPlaceIn) returns (rep: RetailOrder)
    # Prices a retail basket entirely from the caller org's catalog in the destination
    # market's currency, evaluating promotions, tax and shipping and verifying stock on
    # hand without holding inventory or charging a card.
    # Client-supplied prices do not exist on the input: every unit amount comes from
    # the catalog for the market serving shippingAddress.country, and a missing price,
    # tax region or stock item refuses the quote rather than defaulting.
    # A named handler, not a closure, so zipdoc can lift this prose into the registry.
    quoteRetailOrder(req: RetailQuoteIn) returns (rep: RetailQuote)
    # Prices the lines of the caller's cart from the unit prices cached on them.
    # merchandise_cents is the sum of unit price times quantity, with a free line costing
    # nothing; subtotal_cents equals it. Shipping and tax are NOT included
    # (shipping_and_tax_included is false) and the quote is never final: say it is an
    # estimate before shipping and tax, never what the shopper will pay. A cart that carries
    # a coupon or a discount, holds a line priced in another currency than the cart, or is
    # too large to add up is refused 422 rather than quoted wrongly. Unknown carts are 404.
    quoteShopCart(req: CartRef) returns (rep: ShopQuote)
    # Refunds part or all of what a paid retail order captured at the payment
    # processor, bounded by refundableCents and keyed idempotently by key.
    # Only an admin of the seller org, or SuperAdmin, may refund an order. Repeating
    # the same key and amount settles a pending refund or echoes a completed one
    # without refunding twice; a refund moves money only and never restocks goods.
    # A named handler, not a closure, so zipdoc can lift this prose into the registry.
    refundRetailOrder(req: RetailRefundIn) returns (rep: RetailOrder)
    # Sets how many of one item a cart holds, and answers the whole updated cart.
    # This is the ONE way a cart's contents change. The quantity is the RESULT, not a
    # delta: sending 3 leaves 3 however many were there before, so a retry is safe and
    # a double-submit cannot double an order. ZERO REMOVES the line — there is
    # deliberately no separate delete, because removal is the same act at the boundary
    # value and a second spelling would be a second set of edge cases.
    # Name the item with EITHER product OR variant, never both. Prefer variant for
    # anything sold in sizes, colours or tiers: the price and the stock belong to the
    # variant, so a product-level line on a varianted product prices the wrong thing.
    # Either may be given as an id or as the human key — a product's URL slug, a
    # variant's SKU — which is what lets a storefront add to cart straight from a
    # product page URL without a lookup first.
    # The item's price and name are CACHED onto the line as it is added, so the cart
    # keeps the price the shopper was shown even if the catalog moves underneath it.
    # An item that resolves to nothing in the catalog is refused 400 and the cart is
    # left exactly as it was; nothing is partially applied.
    # A named handler, not a closure, so zipdoc can lift this prose into the registry.
    setCartItem(req: CartItemSet) returns (rep: Cart)
    # Sets how many of one item the caller's cart holds, and answers the whole cart.
    # It is the cart's own set, behind the shopper check: the quantity is the RESULT, zero
    # removes the line, and an item the catalog cannot resolve is refused 400 with the cart
    # left as it was. Only an active cart of the caller's can be changed. This moves no
    # money and cannot place an order.
    setShopCartItem(req: ShopItemSet) returns (rep: ShopCart)
}

# ---------------------------------------------------------------------
# 29 op(s) here. What follows is what this schema does not carry.
#
# blocked (7) — the op is absent; the field has no wire form:
#   getStoreCollection  StoreCollectionOut.Collection  commerce.StoreCollection  (reaches one)
#   getStoreProduct  StoreProductOut.Product  commerce.StoreProduct  (reaches one)
#   getStoreRegion  StoreRegionOut.Region  commerce.StoreRegion  (reaches one)
#   listStoreCategories  StoreCategoriesOut.ProductCategories  []commerce.StoreCategory  (no wire form)
#   listStoreCollections  StoreCollectionsOut.Collections  []commerce.StoreCollection  (no wire form)
#   listStoreProducts  StoreProductsOut.Products  []commerce.StoreProduct  (no wire form)
#   listStoreRegions  StoreRegionsOut.Regions  []commerce.StoreRegion  (no wire form)
#
# opaque (38) — crosses, arrives without its name:
#   Cart.Items  commerce.CartItem (list element)
#   Carts.Carts  commerce.Cart (list element)
#   Orders.Orders  commerce.Order (list element)
#   Orders.Revenue  commerce.Sum (list element)
#   RetailFulfilIn.Items  commerce.RetailFulfilItem (list element)
#   RetailOrder.BillingAddress  commerce.RetailAddress
#   RetailOrder.Fulfilments  commerce.RetailFulfilment (list element)
#   RetailOrder.Lines  commerce.RetailOrderLine (list element)
#   RetailOrder.Promotions  commerce.RetailPromotion (list element)
#   RetailOrder.Refunds  commerce.RetailRefundRecord (list element)
#   RetailOrder.Shipping  commerce.RetailShipping
#   RetailOrder.ShippingAddress  commerce.RetailAddress
#   RetailPlaceIn.BillingAddress  commerce.RetailAddress
#   RetailPlaceIn.Customer  commerce.RetailCustomerIn
#   RetailPlaceIn.Lines  commerce.RetailLineIn (list element)
#   RetailPlaceIn.Payment  commerce.RetailPaymentIn
#   RetailPlaceIn.ShippingAddress  commerce.RetailAddress
#   RetailQuote.Lines  commerce.RetailQuoteLine (list element)
#   RetailQuote.Promotions  commerce.RetailPromotion (list element)
#   RetailQuote.Shipping  commerce.RetailShipping
#   RetailQuoteIn.Lines  commerce.RetailLineIn (list element)
#   RetailQuoteIn.ShippingAddress  commerce.RetailAddress
#   RetailShippingOptions.Options  commerce.RetailShipping (list element)
#   ShopCart.Cart  commerce.ShopCartView
#   ShopCarts.Carts  commerce.ShopCartView (list element)
#   ShopFit.Part  commerce.ShopFitRow
#   ShopFit.Vehicle  commerce.ShopVehicle
#   ShopFits.Parts  commerce.ShopFitRow (list element)
#   ShopFits.Vehicle  commerce.ShopVehicle
#   ShopOrder.Order  commerce.Order
#   ShopOrders.Orders  commerce.Order (list element)
#   ShopProduct.Variants  commerce.ShopVariant (list element)
#   ShopQuote.Lines  commerce.ShopQuoteLine (list element)
#   StoreLocalesOut.Locales  commerce.StoreLocale (list element)
#   StorePaymentProvidersOut.PaymentProviders  commerce.StorePaymentProvider (list element)
#   StoreSearchIndexOut.Items  commerce.StoreSearchItem (list element)
#   StoreShippingOptionsOut.ShippingOptions  commerce.StoreShippingOption (list element)
#   StoreVariantOut.Variant  commerce.StoreVariant
