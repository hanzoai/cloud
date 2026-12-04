package account

import (
	"testing"

	"hanzo.ai/cloud/internal/authztest"
	"hanzo.ai/cloud/sdk"
)

// TestAuthorizationContract holds account's routes and tools to the shared
// authorization contract (internal/authztest).
func TestAuthorizationContract(t *testing.T) {
	authztest.Run(t, authztest.Contract{
		Plugin: cloud.Plugin{Name: "account", Price: cloud.Free, Use: Use},
	})
}
