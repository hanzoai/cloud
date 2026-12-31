package flow

import "testing"

func TestLinksIsAPlatformPath(t *testing.T) {
	for _, p := range []string{"/v1/links", "/v1/links/abc"} {
		if _, err := validatePlatformPath(p); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
}
