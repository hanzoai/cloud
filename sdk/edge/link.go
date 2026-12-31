package edge

import "strings"

// OwnsCORS reports whether path answers CORS itself, so the edge says nothing
// about it. A link's holder is served to the pages of one organization's
// applications, which the edge's one allowlist cannot express (apps/base).
func OwnsCORS(path string) bool {
	rest, ok := strings.CutPrefix(path, "/v1/base/link/")
	if !ok {
		return false
	}
	org, grant, ok := strings.Cut(rest, "/")
	return ok && org != "" && grant != "" && !strings.Contains(grant, "/") &&
		!strings.ContainsAny(rest, "%.")
}
