package treasury

import (
	"testing"

	"hanzo.ai/cloud/harness/authztest"
	"hanzo.ai/cloud/manifest"
	"hanzo.ai/cloud/sdk"
)

// TestAuthorizationContract holds treasury's routes and tools to the shared
// authorization contract, the reserve's operator routes to the SuperAdmin floor.
func TestAuthorizationContract(t *testing.T) {
	authztest.Run(t, authztest.Contract{
		Plugin: cloud.Plugin{Name: "treasury", Price: cloud.Free, Use: Use, Prefixes: manifest.PrefixesFor("treasury")},
		Floors: map[string]authztest.Floor{
			"/v1/finance/treasury/anchor": authztest.Super,
			"/v1/finance/treasury/policy": authztest.Super,
			"/v1/finance/treasury/report": authztest.Super,
			"/v1/finance/treasury/seed":   authztest.Super,
			"/v1/finance/treasury/sweep":  authztest.Super,
		},
	})
}
