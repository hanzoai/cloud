package env

import "testing"

func TestStateless(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{"", false},
		{"false", false},
		{"0", false},
		{"no", false},
		{"off", false},
		{"true", true},
		{"1", true},
		{"yes", true},
		{"on", true},
		{"  TRUE ", true},
	}
	for _, tc := range cases {
		t.Run("raw="+tc.raw, func(t *testing.T) {
			t.Setenv(StatelessKey, tc.raw)
			if got := Stateless(); got != tc.want {
				t.Fatalf("Stateless(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}
