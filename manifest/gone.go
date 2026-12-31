package manifest

import (
	"net/http"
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

// Gone reports whether path is at or under a retired address, in any case.
func Gone(path string) bool {
	path = strings.ToLower(path)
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
