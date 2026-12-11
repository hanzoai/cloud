package commerce

import "testing"

func TestStorefrontETagMatches(t *testing.T) {
	const etag = `"4893972e41c4799e4799df3f"`
	cases := []struct {
		inm  string
		want bool
	}{
		{etag, true},
		{`W/` + etag, true},
		{`"other", ` + etag, true},
		{`"other", W/` + etag, true},
		{"*", true},
		{`"different"`, false},
		{"", false},
	}
	for _, tc := range cases {
		if got := storefrontETagMatches(tc.inm, etag); got != tc.want {
			t.Errorf("storefrontETagMatches(%q, %q) = %v, want %v", tc.inm, etag, got, tc.want)
		}
	}
}
