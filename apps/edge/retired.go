package edge

import (
	"net/http"

	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// retired pairs each old prefix with its successor. A prefix nested in another
// comes first, since the first registered match answers.
var retired = [...]struct{ old, next string }{
	{"/v1/ingress", "/v1/edge"},
	{"/v1/gateway", "/v1/edge"},
	{"/v1/dns/domain", "/v1/edge/domains"},
	{"/v1/dns", "/v1/edge/dns"},
}

// gone answers 410 for every method at and beneath each retired prefix (RFC 9110
// §15.5.11). The routes are undeclared, so no document or tool lists them.
func gone(app cloud.Router) {
	for _, r := range retired {
		h := func(*zip.Ctx) error {
			return zip.Errorf(http.StatusGone, "%s is gone: use %s", r.old, r.next)
		}
		g := app.Group(r.old).Undeclared()
		for _, m := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			g.Raw(m, "", cloud.Terminal(h))
			g.Raw(m, "/*", cloud.Terminal(h))
		}
	}
}
