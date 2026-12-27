package benchmark

import (
	"net/http"

	"hanzo.ai/cloud/sdk/spec"
)

// What a caller reads with no credential: each answers a stranger with the same public facts it answers anyone.
func init() {
	spec.Open("/v1/benchmark/catalog", http.MethodGet)
	spec.Open("/v1/benchmark/claims", http.MethodGet)
	spec.Open("/v1/benchmark/history", http.MethodGet)
	spec.Open("/v1/benchmark/leaderboard", http.MethodGet)
	spec.Open("/v1/benchmark/presets", http.MethodGet)
}
