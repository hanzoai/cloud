package git

import "testing"

func TestGitSweepEnabled(t *testing.T) {
	cases := []struct {
		val  string
		want bool
	}{
		{"", true},
		{"true", true},
		{"1", true},
		{"yes", true},
		{"false", false},
		{"FALSE", false},
		{" 0 ", false},
		{"off", false},
		{"no", false},
	}
	for _, tc := range cases {
		t.Setenv(gitSweepEnv, tc.val)
		if got := gitSweepEnabled(); got != tc.want {
			t.Errorf("%s=%q: gitSweepEnabled() = %v, want %v", gitSweepEnv, tc.val, got, tc.want)
		}
	}
}
