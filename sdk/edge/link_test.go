package edge

import "testing"

func TestOnlyALinkHoldersRoutesOwnTheirCORS(t *testing.T) {
	if !OwnsCORS("/v1/base/link/acme/abc123") {
		t.Error("the holder's route is the app's to answer")
	}
	for _, p := range []string{"/v1/base/link", "/v1/base/link/abc", "/v1/base/link/acme/", "/v1/base/link/acme/a/b",
		"/v1/base/link/acme/..", "/v1/base/link/%61/b", "/v1/iam/link/a/b", "/v1/base/collections/a/records"} {
		if OwnsCORS(p) {
			t.Errorf("%s is the edge's", p)
		}
	}
}
