package factory

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// The commits the stand's repository holds: main's head, one main contains, an
// unprotected branch's, the protected release branch's, one it contains, and a
// commit with no history in common with any branch.
var (
	pubTip     = strings.Repeat("1", 40)
	pubOld     = strings.Repeat("2", 40)
	pubSide    = strings.Repeat("3", 40)
	pubRelease = strings.Repeat("4", 40)
	pubPatch   = strings.Repeat("5", 40)
	pubOrphan  = strings.Repeat("6", 40)
	pubFork    = strings.Repeat("7", 40)
	pubTag     = strings.Repeat("8", 40)
	pubBrace   = strings.Repeat("9", 40)
)

// standPublished is hanzoai/app: default branch main, a rule naming release/1, the
// `**` rule a synced repository carries, an unprotected branch side, and a branch
// spelled like the glob rule {main,next}.
func standPublished(t *testing.T) *Client {
	t.Helper()
	heads := map[string]string{"main": pubTip, "release/1": pubRelease, "side": pubSide, "{main,next}": pubBrace}
	holds := map[string][]string{pubTip: {pubTip, pubOld}, pubRelease: {pubRelease, pubPatch}, pubBrace: {pubBrace}}
	known := []string{pubTip, pubOld, pubSide, pubRelease, pubPatch, pubOrphan, pubBrace}
	tags := map[string]string{"v1": pubOld, "v2": pubSide}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Sudo") != "" {
			t.Errorf("%s was asked as a person", r.URL.Path)
		}
		reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		p := strings.TrimPrefix(r.URL.Path, "/v1/repos/hanzoai/app")
		switch {
		case p == "":
			reply(map[string]any{"name": "app", "default_branch": "main"})
		case strings.HasPrefix(p, "/branches/") && heads[p[len("/branches/"):]] != "":
			reply(map[string]any{"commit": map[string]any{"id": heads[p[len("/branches/"):]]}})
		case p == "/branch_protections":
			reply([]map[string]any{{"rule_name": "release/1"}, {"rule_name": "**"}, {"rule_name": "{main,next}"}})
		case p == "/branch_protections/release/1":
			reply(map[string]any{"rule_name": "release/1"})
		case p == "/branch_protections/{main,next}":
			reply(map[string]any{"rule_name": "{main,next}"})
		case strings.HasPrefix(p, "/git/refs/tags/") && tags[p[len("/git/refs/tags/"):]] != "":
			name := p[len("/git/refs/tags/"):]
			if name == "v1" { // an annotated tag
				reply(map[string]any{"ref": "refs/tags/v1", "object": map[string]any{"type": "tag", "sha": pubTag}})
				return
			}
			reply(map[string]any{"ref": "refs/tags/" + name, "object": map[string]any{"type": "commit", "sha": tags[name]}})
		case p == "/git/tags/"+pubTag:
			reply(map[string]any{"object": map[string]any{"type": "commit", "sha": pubOld}})
		case strings.HasPrefix(p, "/compare/"):
			base, head, ok := strings.Cut(p[len("/compare/"):], "^0..")
			head, suffixed := strings.CutSuffix(head, "^0")
			if !ok || !suffixed || strings.HasPrefix(head, ".") {
				t.Errorf("compare %q is not a two-dot comparison of two objects", p)
			}
			if !slices.Contains(known, head) {
				http.NotFound(w, r)
				return
			}
			total := 1
			if slices.Contains(holds[base], head) {
				total = 0
			}
			reply(map[string]any{"total_commits": total})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	c, err := New(srv.URL, "t")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestPublishedIsOnlyWhatTheRepositoryPublishesFrom(t *testing.T) {
	c := standPublished(t)
	for _, tc := range []struct{ ref, want string }{
		{"main", pubTip},
		{"refs/heads/main", pubTip},
		{pubTip, pubTip},
		{pubOld, pubOld},
		{"release/1", pubRelease},
		{pubPatch, pubPatch},
		{"v1", pubOld},
		{"refs/tags/v1", pubOld},
		{"v2", ""},          // a tag on a commit only an unprotected branch holds
		{"side", ""},        // the ** rule protects nothing here
		{pubSide, ""},       // nor the commit on it
		{"{main,next}", ""}, // a glob names no branch, even one spelled like it
		{"refs/heads/{main,next}", ""},
		{pubBrace, ""},
		{pubOrphan, ""}, // no history in common
		{pubFork, ""},   // a commit the repository does not hold
		{"refs/pull/7/head", ""},
		{"pull/7/head", ""},
		{"gone", ""},
	} {
		got, err := c.Published(context.Background(), "hanzoai", "app", tc.ref)
		if err != nil || got != tc.want {
			t.Errorf("Published(%q) = (%q, %v), want %q", tc.ref, got, err, tc.want)
		}
	}
}

func TestPublishedIsNotYesWhenTheForgeDoesNotAnswer(t *testing.T) {
	for name, status := range map[string]int{"a failure": http.StatusBadGateway, "a refusal": http.StatusForbidden} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		t.Cleanup(srv.Close)
		c, err := New(srv.URL, "t")
		if err != nil {
			t.Fatal(err)
		}
		if got, err := c.Published(context.Background(), "hanzoai", "app", "main"); got != "" || err == nil {
			t.Errorf("%s: Published = (%q, %v), want an error and no commit", name, got, err)
		}
	}
}
