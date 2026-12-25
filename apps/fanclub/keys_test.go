// SPDX-License-Identifier: Apache-2.0 OR MIT

package fanclub

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	cloud "hanzo.ai/cloud/sdk"
)

// The key set is the one the issuer's discovery document names, and none while
// the document cannot be read.
func TestTheKeySetIsWhatDiscoveryNames(t *testing.T) {
	var issuer string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != cloud.WellKnown {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, `{"issuer":%q,"jwks_uri":%q}`, issuer, issuer+"/keys/here")
	}))
	defer srv.Close()
	issuer = srv.URL
	if got := keySet(issuer); got != issuer+"/keys/here" {
		t.Fatalf("key set %q", got)
	}
	if got := keySet(issuer + "/absent"); got != "" {
		t.Fatalf("an unreadable document named %q", got)
	}
}
