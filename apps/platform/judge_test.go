package platform

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/harness/sqltest"
)

// A REPOSITORY ON HANZO FACTORY IS JUDGED BY HANZO FACTORY. An org's CI building
// a commit main holds builds on the estate lane, so it may publish two platforms
// at several tags; a commit only an unprotected branch holds, one only a fork
// holds, and a Factory that refuses are a customer's build, which may not.
func TestAFactoryRepositoryIsJudgedByTheFactory(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		const main, held, side, fork = "1111111111111111111111111111111111111111",
			"2222222222222222222222222222222222222222",
			"3333333333333333333333333333333333333333",
			"4444444444444444444444444444444444444444"
		self, fh := selfGitHost, forgeHost
		selfGitHost, forgeHost = "hanzo.ai", "factory.hanzo.ai"
		t.Cleanup(func() { selfGitHost, forgeHost = self, fh })

		var refuse bool
		standFactory(t, func(w http.ResponseWriter, r *http.Request) {
			switch p := strings.TrimPrefix(r.URL.Path, "/v1/repos/hanzoai/app"); {
			case refuse:
				w.WriteHeader(http.StatusForbidden)
			case p == "":
				_, _ = w.Write([]byte(`{"default_branch":"main"}`))
			case p == "/branch_protections":
				_, _ = w.Write([]byte(`[]`))
			case p == "/branches/main":
				_ = json.NewEncoder(w).Encode(map[string]any{"commit": map[string]any{"id": main}})
			case p == "/compare/"+main+"^0.."+held+"^0":
				_, _ = w.Write([]byte(`{"total_commits":0}`))
			case p == "/compare/"+main+"^0.."+side+"^0":
				_, _ = w.Write([]byte(`{"total_commits":2}`))
			default:
				http.NotFound(w, r)
			}
		})
		post := func(sha string) (int, []byte) {
			app, _ := runnerAppStore(t)
			return postRunnerWith(t, app, appIdentity("hanzo-ci", "hanzo"), "", map[string]any{
				"repo": "https://factory.hanzo.ai/hanzoai/app.git", "sha": sha,
				"image": "ghcr.io/hanzoai/app:sha-" + sha[:7], "tags": []string{"v1.0.0"},
				"platforms": []string{"linux/amd64", "linux/arm64"}})
		}
		for _, sha := range []string{main, held} {
			if code, body := post(sha); code != http.StatusAccepted {
				t.Fatalf("a commit main holds (%s): want 202, got %d (%s)", sha[:1], code, body)
			}
		}
		refused := func(name, sha string) {
			t.Helper()
			code, body := post(sha)
			if code != http.StatusBadRequest || !strings.Contains(string(body), "one platform at one tag") {
				t.Errorf("%s: want the customer's 400, got %d (%s)", name, code, body)
			}
		}
		refused("an unprotected branch's commit", side)
		refused("a fork's commit", fork)
		refuse = true
		refused("a Factory that refuses", main)
	})
}

// A Factory that does not answer in time is not a yes.
func TestAFactoryThatDoesNotAnswerWithholdsTheEstateLane(t *testing.T) {
	fh := forgeHost
	forgeHost = "factory.hanzo.ai"
	t.Cleanup(func() { forgeHost = fh })
	hold := make(chan struct{})
	standFactory(t, func(http.ResponseWriter, *http.Request) { <-hold })
	t.Cleanup(func() { close(hold) })
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	l, ref := ownLane(ctx, estate, "hanzo", "https://factory.hanzo.ai/hanzoai/app.git", "main")
	if l != customer || ref != "main" {
		t.Fatalf("ownLane = (%v, %q), want (customer, main)", l, ref)
	}
}
