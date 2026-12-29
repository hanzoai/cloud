package host

import (
	"hanzo.ai/cloud/sdk/readiness"
	"net/http"
	"zap-proto.io/zip"
)

// nativeReadiness changes only the representation of GET /readyz. Here runs
// the registered op through the same validation and authorization as REST.
// All other clients keep the typed handler and the original public response.
func nativeReadiness(app *zip.App) zip.Middleware {
	return func(next zip.Handler) zip.Handler {
		return func(c *zip.Ctx) error {
			if c.Header("Accept") != readiness.VerdictMedia {
				return next(c)
			}
			result, err := zip.Here[probeIn, probeOut](c.Context(), app, zip.ID(http.MethodGet, "/readyz"), &probeIn{})
			if err != nil {
				return err
			}
			ready := result != nil && result.Status == "ok" && len(result.Starting) == 0 && len(result.Unhealthy) == 0 && len(unfit(result.Absent)) == 0
			return sendVerdict(c, ready)
		}
	}
}

func sendVerdict(c *zip.Ctx, ready bool) error {
	code := http.StatusServiceUnavailable
	if ready {
		code = http.StatusOK
	}
	c.SetHeader("Vary", "Accept")
	c.SetHeader("Cache-Control", "no-store")
	c.SetHeader("Content-Type", readiness.VerdictMedia)
	return c.Bytes(code, readiness.Verdict(ready))
}
