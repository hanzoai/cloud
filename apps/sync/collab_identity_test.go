package sync

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// collab_identity_test.go proves who the collab sync is on the platform's forge:
// the deployment's own forge client ([platformForge]), confined to the namespaces
// the org owns, and never a token from the environment or an event.

// seen records what reached a stand-in forge.
type seen struct {
	mu   sync.Mutex
	reqs []string // "<Authorization> <path>"
}

func (s *seen) list() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.reqs...)
}

// forgeAPI serves an empty issue list and records each request.
func forgeAPI(t *testing.T) (*httptest.Server, *seen) {
	t.Helper()
	rec := &seen{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.mu.Lock()
		rec.reqs = append(rec.reqs, r.Header.Get("Authorization")+" "+r.URL.Path)
		rec.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("[]"))
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

// platform mounts the app against a stand-in forge at the deployment's forge host,
// with a token in the environment and one on the event that must both go unused.
func platform(t *testing.T) *seen {
	t.Helper()
	srv, rec := forgeAPI(t)
	mountForge(t)
	t.Setenv("CLOUD_FACTORY_HOST", srv.URL)
	t.Setenv("FORGE_TOKEN", "env-forge-token")
	t.Setenv("HANZO_FORGE_TOKEN", "env-hanzo-forge-token")
	return rec
}

var eventToken = Event{Provider: provForge, Token: "event-token"}

func TestForgeCollabCallsAsTheDeployment(t *testing.T) {
	rec := platform(t)
	ctx := context.Background()
	for _, owner := range []string{forgeOwner, "hanzo-apps"} {
		c, repo, err := defaultCollabClient(ctx, forgeOrg, Endpoint{Provider: provForge, Locator: "https://forge.hanzo.ai/" + owner + "/widgets"}, eventToken)
		if err != nil {
			t.Fatalf("%s: %v", owner, err)
		}
		if _, err := c.ListIssues(ctx, repo); err != nil {
			t.Fatalf("%s: ListIssues: %v", owner, err)
		}
	}
	want := []string{
		"token " + forgeToken + " /v1/repos/hanzoai/widgets/issues",
		"token " + forgeToken + " /v1/repos/hanzo-apps/widgets/issues",
	}
	if got := rec.list(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("the forge saw\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestForgeCollabStaysInTheOrgsNamespaces(t *testing.T) {
	rec := platform(t)
	ctx := context.Background()
	for _, owner := range []string{"zooai", "luxfi", "somebody", "hanzo-sync"} {
		if _, _, err := defaultCollabClient(ctx, forgeOrg, Endpoint{Provider: provForge, Locator: "https://forge.hanzo.ai/" + owner + "/widgets"}, eventToken); err == nil {
			t.Errorf("%s/widgets: the sync of %s reached a namespace it does not own", owner, forgeOrg)
		}
	}
	if got := rec.list(); len(got) != 0 {
		t.Fatalf("the forge was called: %q", got)
	}
}

func TestForgeCollabNeverCallsAnotherHost(t *testing.T) {
	rec := platform(t)
	other, elsewhere := forgeAPI(t)
	_, _, err := defaultCollabClient(context.Background(), forgeOrg, Endpoint{Provider: provForge, Locator: other.URL + "/hanzoai/widgets"}, eventToken)
	if err == nil {
		t.Fatal("a forge endpoint on another host was accepted")
	}
	if got := append(rec.list(), elsewhere.list()...); len(got) != 0 {
		t.Fatalf("a credential left: %q", got)
	}
}
