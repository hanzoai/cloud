package zoo

import (
	"strings"

	"hanzo.ai/cloud/sdk/brand"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// zooBrandGate enforces white-label brand isolation on /v1/zoo/*.
//
// Per Hanzo brand-isolation rules (hanzo.ai != lux.network != zoo.ngo), Zoo
// routes must never cross-show on competing white-label brand hosts (Lux, Pars,
// Bootnode) and must not be surfaced on unscoped Hanzo web hosts without an
// explicit Zoo brand context or CLI caller:
//
//   - Zoo brand hosts (zoo.ngo, zoo.network, zoo.cloud and subdomains) -> allow.
//   - Unbranded / loopback / internal mesh / test hosts (brand.ForHostOK == false) -> allow.
//   - Competing white-label brand hosts (lux, pars, bootnode, ...) -> 404 Not Found.
//   - Hanzo brand hosts (hanzo.ai, hanzo.cloud, hanzo.app) -> allow only with
//     explicit Zoo brand context (X-Brand: zoo or X-Hanzo-Brand: zoo), the
//     `hanzo zoo` CLI (User-Agent: hanzo-cli/...), or a verified Zoo-brand IAM
//     principal (principal.Brand == "zoo"); otherwise 404 Not Found.
//
// Reads the request's own Host header (never X-Forwarded-Host, which a caller
// can forge).
func zooBrandGate(c *zip.Ctx) error {
	if allowsZooBrand(c) {
		return c.Next()
	}
	return zip.ErrNotFound("not found")
}

func allowsZooBrand(c *zip.Ctx) bool {
	host := string(c.Fiber().Request().Header.Host())
	hostBrand, knownHost := brand.ForHostOK(host)
	if !knownHost || hostBrand == "zoo" {
		return true
	}
	// Competing white-label brand hosts (e.g. lux.network, pars.network) never
	// serve Zoo routes under any header or user-agent.
	if hostBrand != brand.Default {
		return false
	}
	// On Hanzo hosts (e.g. api.hanzo.ai), permit explicit Zoo brand context,
	// `hanzo zoo` CLI calls, or Zoo-issuer IAM credentials.
	if strings.EqualFold(strings.TrimSpace(c.Header("X-Brand")), "zoo") ||
		strings.EqualFold(strings.TrimSpace(c.Header("X-Hanzo-Brand")), "zoo") {
		return true
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(c.Header("User-Agent"))), "hanzo-cli/") {
		return true
	}
	if b, ok := principal.Brand(c); ok && b == "zoo" {
		return true
	}
	return false
}
