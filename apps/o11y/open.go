package o11y

import (
	"net/http"

	"hanzo.ai/cloud/sdk/spec"
)

// What a caller reads with no credential: each answers a stranger with the same public facts it answers anyone.
func init() {
	spec.Open("/v1/o11y/global/config", http.MethodGet)
	spec.Open("/v1/o11y/health", http.MethodGet)
	spec.Open("/v1/o11y/healthz", http.MethodGet)
	spec.Open("/v1/o11y/livez", http.MethodGet)
	spec.Open("/v1/o11y/readyz", http.MethodGet)
	spec.Open("/v1/o11y/version", http.MethodGet)
}
