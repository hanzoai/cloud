package client

// CommerceCheckoutRelease sweeps expired native-checkout StockLedger holds,
// cancels their payment intents, and dispatches human-approved customer mail
// across every organization with native checkout enabled.
const CommerceCheckoutRelease = "commerce_checkout_release"

// CheckoutReleaseOut reports how many expired checkouts a sweep released.
type CheckoutReleaseOut struct {
	// Released is the number of expired checkout orders whose stock holds were released.
	Released int `json:"released"`
}
