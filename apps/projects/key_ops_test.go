package projects

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"zap-proto.io/zip"
)

// replace calls a key route as an admin, or a plain member, of org.
func replace(t *testing.T, app *zip.App, path, org string, admin bool) (int, projectsKey) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, nil)
	req.Header.Set("X-Org-Id", org)
	req.Header.Set("X-User-Id", "u_"+org)
	if admin {
		req.Header.Set("X-User-IsOrgAdmin", "true")
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var k projectsKey
	_ = json.NewDecoder(resp.Body).Decode(&k)
	return resp.StatusCode, k
}

func TestAProjectKeyRotatesAndRevokes(t *testing.T) {
	app := mountApp(t)
	code, body := do(t, app, http.MethodPost, "/v1/project", "acme", map[string]any{"name": "Site", "slug": "keyed"})
	if code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, body)
	}
	var p projectsProject
	if err := json.Unmarshal(body, &p); err != nil || p.Key == "" {
		t.Fatalf("no key: %s", body)
	}
	r, err := currentKeyResolver()
	if err != nil {
		t.Fatal(err)
	}
	works := func(key string) bool {
		t.Helper()
		at, ok, err := r.Resolve(context.Background(), key)
		if err != nil {
			t.Fatal(err)
		}
		return ok && at.Org == "acme" && at.Project == "keyed"
	}
	const rotate, revoke = "/v1/project/keyed/key/rotate", "/v1/project/keyed/key/revoke"

	if code, _ := replace(t, app, rotate, "acme", false); code != http.StatusForbidden {
		t.Fatalf("a member rotated: %d", code)
	}
	if code, _ := replace(t, app, revoke, "rival", true); code != http.StatusNotFound {
		t.Fatalf("another org revoked: %d", code)
	}
	if !works(p.Key) {
		t.Fatal("a refused call changed the key")
	}

	code, first := replace(t, app, rotate, "acme", true)
	if code != http.StatusOK || first.Key == p.Key || !works(first.Key) || !works(p.Key) {
		t.Fatalf("rotate = %d; new and old must both work", code)
	}
	if left := time.Until(time.Unix(first.PreviousUntil, 0)); left > keyOverlap || left < keyOverlap-time.Minute {
		t.Fatalf("overlap = %v", left)
	}
	_, second := replace(t, app, rotate, "acme", true)
	if works(p.Key) || !works(first.Key) || !works(second.Key) {
		t.Fatal("a second rotation keeps only the key it replaced")
	}
	code, third := replace(t, app, revoke, "acme", true)
	if code != http.StatusOK || third.PreviousUntil != 0 || !works(third.Key) || works(second.Key) || works(first.Key) {
		t.Fatalf("revoke = %d; only the new key may work", code)
	}
}

func TestARotatedKeyExpires(t *testing.T) {
	s, err := openStore(t.TempDir(), testMaster, testKMS)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	if err = s.CreateProject(ctx, Project{ID: "p1", Org: "acme", Slug: "a", Key: "pk-old"}); err != nil {
		t.Fatal(err)
	}
	if err := s.RotateKey(ctx, "acme", "a", "pk-new", time.Now().Add(-time.Second).Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ResolveKey(ctx, "pk-old"); !errors.Is(err, errNotFound) {
		t.Fatalf("an expired key resolved: %v", err)
	}
	if _, err := s.ResolveKey(ctx, "pk-new"); err != nil {
		t.Fatal(err)
	}
}
