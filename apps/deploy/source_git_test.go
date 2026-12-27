package deploy

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestResolveFactoryCloneRewritesAndMintsIAMToken(t *testing.T) {
	orig := mintFactoryReadToken
	t.Cleanup(func() { mintFactoryReadToken = orig })

	calls := 0
	const fakeToken = "eyJ.fake.iamtoken"
	mintFactoryReadToken = func(context.Context) (string, error) {
		calls++
		return fakeToken, nil
	}

	cases := []struct {
		in   string
		want string
	}{
		{"ssh://git@git.zt:2222/hanzo-inc/universe.git", "https://factory.hanzo.ai/hanzo-inc/universe.git"},
		{"git@git.zt:hanzo-inc/universe.git", "https://factory.hanzo.ai/hanzo-inc/universe.git"},
		{"https://git.hanzo.ai/hanzo-inc/universe.git", "https://factory.hanzo.ai/hanzo-inc/universe.git"},
		{"https://factory.hanzo.ai/hanzo-inc/universe", "https://factory.hanzo.ai/hanzo-inc/universe.git"},
		{"https://forge.hanzo.ai/v1/git/HanzoAI/Cloud.git", "https://factory.hanzo.ai/HanzoAI/Cloud.git"},
	}

	for _, tc := range cases {
		gotURL, gotTok, err := resolveFactoryClone(context.Background(), tc.in)
		if err != nil {
			t.Fatalf("resolveFactoryClone(%q) err = %v", tc.in, err)
		}
		if gotURL != tc.want {
			t.Fatalf("resolveFactoryClone(%q) url = %q, want %q", tc.in, gotURL, tc.want)
		}
		if gotTok != fakeToken {
			t.Fatalf("resolveFactoryClone(%q) token mismatch", tc.in)
		}
	}
	if calls != len(cases) {
		t.Fatalf("mintFactoryReadToken calls = %d, want %d", calls, len(cases))
	}

	t.Setenv("GIT_SSH_COMMAND", "ssh -i /should-not-be-used")
	env := hardenedGitEnvWithToken(fakeToken)
	for _, want := range []string{
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http.extraHeader",
		"GIT_CONFIG_VALUE_0=Authorization: Bearer " + fakeToken,
	} {
		if !slices.Contains(env, want) {
			t.Fatalf("env missing %q: %v", want, env)
		}
	}
	for _, kv := range env {
		if strings.HasPrefix(kv, "GIT_SSH_COMMAND=") {
			t.Fatalf("GIT_SSH_COMMAND leaked into IAM token env: %q", kv)
		}
	}
}

func TestResolveFactoryCloneSkipsNonFactoryAndLocalRepos(t *testing.T) {
	orig := mintFactoryReadToken
	t.Cleanup(func() { mintFactoryReadToken = orig })

	mintFactoryReadToken = func(context.Context) (string, error) {
		t.Fatal("mintFactoryReadToken must not be called for non-Factory repos")
		return "", nil
	}

	for _, repo := range []string{
		"/tmp/local-repo",
		"file:///tmp/local-repo",
		"https://github.com/hanzo-inc/universe.git",
	} {
		gotURL, gotTok, err := resolveFactoryClone(context.Background(), repo)
		if err != nil {
			t.Fatalf("resolveFactoryClone(%q) err = %v", repo, err)
		}
		if gotURL != repo || gotTok != "" {
			t.Fatalf("resolveFactoryClone(%q) = (%q, %q), want unchanged with empty token", repo, gotURL, gotTok)
		}
	}
	env := hardenedGitEnvWithToken("")
	for _, kv := range env {
		if strings.HasPrefix(kv, "GIT_CONFIG_COUNT=") || strings.HasPrefix(kv, "GIT_CONFIG_VALUE_0=") {
			t.Fatalf("unexpected auth env for empty token: %q", kv)
		}
	}
}

func TestResolveFactoryCloneFailsClosedAndScrubsToken(t *testing.T) {
	orig := mintFactoryReadToken
	t.Cleanup(func() { mintFactoryReadToken = orig })

	mintFactoryReadToken = func(context.Context) (string, error) {
		return "", errors.New("iam unavailable")
	}
	if _, _, err := resolveFactoryClone(context.Background(), "ssh://git@git.zt:2222/hanzo-inc/universe.git"); err == nil {
		t.Fatal("expected error when IAM mint fails")
	}

	const tok = "secret-jwt-value"
	scrubbed := scrubToken("fatal: auth failed with "+tok+" in header", tok)
	if strings.Contains(scrubbed, tok) || !strings.Contains(scrubbed, "[REDACTED]") {
		t.Fatalf("scrubToken leaked secret: %q", scrubbed)
	}
}
