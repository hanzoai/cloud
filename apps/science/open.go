package science

import (
	"net/http"

	"hanzo.ai/cloud/sdk/spec"
)

// What a caller reads with no credential: each answers a stranger with the same public facts it answers anyone.
func init() {
	spec.Open("/v1/science/benchmarks", http.MethodGet)
	spec.Open("/v1/science/health", http.MethodGet)
	spec.Open("/v1/science/protocols", http.MethodGet)
	spec.Open("/v1/science/topology", http.MethodGet)
}
