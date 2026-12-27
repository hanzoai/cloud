package ai

import (
	"net/http"

	"hanzo.ai/cloud/sdk/spec"
)

// What a caller reads with no credential: each answers a stranger with the same public facts it answers anyone.
func init() {
	spec.Open("/v1/models", http.MethodGet)
	spec.Open("/v1/models/providers", http.MethodGet)
	spec.Open("/v1/ai/mcp/models", http.MethodGet)
	spec.Open("/v1/ai/traffic/globe", http.MethodGet)
}
