package event

import (
	"net/http"

	"hanzo.ai/cloud/sdk/spec"
)

// What a caller reads with no credential: each answers a stranger with the same public facts it answers anyone.
func init() {
	spec.Open("/v1/event/health", http.MethodGet)
	spec.Open("/v1/event/insights/health", http.MethodGet)
	spec.Open("/v1/event/tag.js", http.MethodGet)
}
