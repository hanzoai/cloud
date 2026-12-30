package commerce

import (
	"zap-proto.io/zip"

	checkoutapi "hanzo.ai/commerce/api/checkout"
	commercesource "hanzo.ai/commerce/source"
)

// mountSource mounts the connected store: /v1/commerce/source/... and the one
// checkout entry point, POST /v1/commerce/checkout/sessions.
//
// Commerce authenticates each source route itself. A store's webhooks carry no
// IAM token and are admitted by their own signature (HMAC over the raw body,
// X-Shopify-Hmac-Sha256); the group's IAMTokenRequired lets an anonymous request
// through to that check and nowhere else, because every other route here asks for
// a token or a signature of its own.
//
// The session is the whole of checkout Cloud serves: commerce's checkoutApi.Route
// also registers confirm, cancel, PayPal and wire, which Cloud does not mount.
func mountSource(v1 *zip.Group) {
	commercesource.Route(v1)
	checkoutapi.RouteSessions(v1)
}
