package manifest

import (
	"net/http"
	gopath "path"
	"strings"

	"zap-proto.io/zip"
)

// dead are the addresses that answer 410.
var dead = []string{
	"/v1/admin/treasury",
	"/v1/engine",
	"/v1/engines",
	"/v1/ml",
	"/v1/prompt",
	"/v1/prompts",
	"/v1/resp",
	"/v1/tax",
	"/v1/treasury",
}

// Gone reports whether path is at or under a retired address, in any case
// and with repeated slashes.
func Gone(path string) bool {
	path = gopath.Clean("/" + strings.ToLower(path))
	for _, p := range dead {
		if path == p || strings.HasPrefix(path, p+"/") {
			return true
		}
	}
	return false
}

// Retire answers 410 on a retired address and passes every other request on.
func Retire(c *zip.Ctx) error {
	if Gone(c.Path()) {
		return c.JSON(http.StatusGone, map[string]string{"code": "gone", "why": "this address is retired"})
	}
	return c.Next()
}

// health lists the apps whose liveness address is not /v1/<name>/health.
var health = map[string]string{
	"engine": "/v1/ai/engine/health",
	"ml":     "/v1/ai/serving/health",
	"prompt": "/v1/ai/prompts/health",
}

// Health is the liveness address of the named app: its own entry above, else its
// first prefix when /v1/<name> is retired, else /v1/<name>/health.
func Health(name string) string {
	if p, ok := health[name]; ok {
		return p
	}
	base := "/v1/" + name
	if own := PrefixesFor(name); Gone(base) && len(own) > 0 {
		base = own[0]
	}
	return base + "/health"
}
