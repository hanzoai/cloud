package zoo

// dashboard.go — Serves the self-contained, zero-external-dependency
// Hanzo × Zoo Global AI Zoo Dashboard at GET /v1/zoo/dashboard.

import (
	_ "embed"
	"net/http"

	"hanzo.ai/cloud/sdk/spec"
	"zap-proto.io/zip"
)

//go:embed dashboard.html
var dashboardHTML []byte

func init() {
	spec.Register("/v1/zoo/dashboard", http.MethodGet, nil, spec.Bytes{Type: "text/html"})
	spec.Describe("/v1/zoo/dashboard", http.MethodGet,
		"Serve the Hanzo × Zoo Global AI Zoo Dashboard",
		"Self-contained interactive dark research dashboard covering all 10 AI species "+
			"(Zen 1–8, Kai, Enso, Sekai, Jin, Satori, Zoo, Search, Guard, Agents), 12/12 dual-format "+
			"hanzo-gate readiness, live SSE status feed, and authenticated management controls.")
}

func (o ops) dashboard(c *zip.Ctx) error {
	c.SetHeader("Content-Type", "text/html; charset=utf-8")
	c.SetHeader("Cache-Control", "no-store")
	return c.Bytes(http.StatusOK, dashboardHTML)
}
