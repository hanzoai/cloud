package iam

import (
	"net/http"

	"hanzo.ai/cloud/sdk/spec"
)

// What a caller reads with no credential: each answers a stranger with the same public facts it answers anyone.
func init() {
	spec.Open("/v1/iam/.well-known/jwks", http.MethodGet)
	spec.Open("/v1/iam/.well-known/jwks.json", http.MethodGet)
	spec.Open("/v1/iam/.well-known/oauth-authorization-server", http.MethodGet)
	spec.Open("/v1/iam/.well-known/openid-configuration", http.MethodGet)
}
