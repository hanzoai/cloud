package secret

import (
	"strings"
	"testing"
)

func TestOrgPathAndSubpathBoundaries(t *testing.T) {
	for org, want := range map[string]string{"": "", "acme": "/orgs/acme/app/id", "../../etc/passwd": "/orgs/etc-passwd-3754d6cb3a38e118/app/id"} {
		if got := OrgPath(org, " /app/ ", "", "/id"); got != want {
			t.Errorf("OrgPath(%q)=%q, want %q", org, got, want)
		}
	}
	for _, path := range []string{"", "/", "/orgs/acme/app/id", strings.Repeat("x", 253)} {
		if !ValidSubpath(path) {
			t.Errorf("refused %q", path)
		}
	}
	for _, path := range []string{"a//b", "a/./b", "a/../b", "a/\x00", "\xff", "\x7f", strings.Repeat("x", 254)} {
		if ValidSubpath(path) {
			t.Errorf("accepted %q", path)
		}
	}
}
