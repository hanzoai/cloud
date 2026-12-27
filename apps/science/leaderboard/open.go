package leaderboard

import (
	"net/http"

	"hanzo.ai/cloud/sdk/spec"
)

// What a caller reads with no credential: each answers a stranger with the same public facts it answers anyone.
func init() {
	spec.Open("/v1/leaderboard/bounty", http.MethodGet)
	spec.Open("/v1/leaderboard/galaxy", http.MethodGet)
	spec.Open("/v1/leaderboard/pulse", http.MethodGet)
	spec.Open("/v1/leaderboard/standing", http.MethodGet)
}
