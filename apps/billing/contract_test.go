package billing

import (
	"testing"

	"hanzo.ai/cloud/internal/authztest"
	"hanzo.ai/cloud/sdk"
)

// TestAuthorizationContract holds billing's routes and tools to the shared
// authorization contract (internal/authztest).
func TestAuthorizationContract(t *testing.T) {
	authztest.Run(t, authztest.Contract{
		Plugin: cloud.Plugin{Name: "billing", Price: cloud.Free, Use: Use},
	})
}
