package sync

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/factorytest"
	"zap-proto.io/zip"
)

var testCfg = zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true}

// do runs a control-plane JSON request through the Fiber test harness, carrying the
// gateway identity headers a validated principal needs.
func do(t *testing.T, app *zip.App, method, path, org string, body any) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if org != "" {
		req.Header.Set("X-Org-Id", org)
		req.Header.Set("X-User-Id", "u_"+org)
	}
	resp, err := app.Test(req, testCfg)
	if err != nil {
		t.Fatalf("Test %s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

const widgetsURL = "https://github.com/acme-gh/widgets.git"

// TestSyncCRUD proves the /v1/sync control plane: create (upsert + derived git
// target), list, get, patch, run, delete, and org-scoping.
func TestSyncCRUD(t *testing.T) {
	app := mountSync(t)

	// No validated principal → 401 (an authentication failure, not a permission one).
	if code, _ := do(t, app, http.MethodGet, "/v1/sync", "", nil); code != http.StatusUnauthorized {
		t.Fatalf("no-principal list want 401, got %d", code)
	}

	// Create a github→native link (run:false so no background git work in the test).
	code, body := do(t, app, http.MethodPost, "/v1/sync", "acme", map[string]any{
		"source":    map[string]any{"provider": "github", "locator": widgetsURL},
		"direction": "both",
	})
	if code != http.StatusOK {
		t.Fatalf("create want 200, got %d (%s)", code, body)
	}
	var v syncView
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("create json: %v (%s)", err, body)
	}
	if v.ID == "" || v.Kind != "git" || v.Direction != "both" {
		t.Fatalf("unexpected link view: %+v", v)
	}
	if v.Source.Provider != "github" || v.Source.Locator != widgetsURL {
		t.Fatalf("source not preserved: %+v", v.Source)
	}
	if v.Target.Provider != provNative || v.Target.Locator != "widgets" {
		t.Fatalf("target must derive to native widgets: %+v", v.Target)
	}

	// Re-create the same source→target is an UPSERT (same id, no duplicate).
	code, body2 := do(t, app, http.MethodPost, "/v1/sync", "acme", map[string]any{
		"source":    map[string]any{"provider": "github", "locator": widgetsURL},
		"direction": "pull",
	})
	if code != http.StatusOK {
		t.Fatalf("re-create want 200, got %d (%s)", code, body2)
	}
	var v2 syncView
	_ = json.Unmarshal(body2, &v2)
	if v2.ID != v.ID || v2.Direction != "pull" {
		t.Fatalf("upsert must keep id and update direction, got %+v", v2)
	}

	// List → exactly one link for acme.
	code, body = do(t, app, http.MethodGet, "/v1/sync", "acme", nil)
	if code != http.StatusOK {
		t.Fatalf("list want 200, got %d", code)
	}
	var listed struct {
		Data []syncView `json:"data"`
	}
	_ = json.Unmarshal(body, &listed)
	if len(listed.Data) != 1 || listed.Data[0].ID != v.ID {
		t.Fatalf("acme should list exactly [%s], got %+v", v.ID, listed.Data)
	}

	// A different org sees none (physical per-org isolation).
	code, body = do(t, app, http.MethodGet, "/v1/sync", "beta", nil)
	_ = json.Unmarshal(body, &listed)
	if code != http.StatusOK || len(listed.Data) != 0 {
		t.Fatalf("beta must see zero links, got %d %+v", code, listed.Data)
	}

	// Get by id.
	if code, _ := do(t, app, http.MethodGet, "/v1/sync/"+v.ID, "acme", nil); code != http.StatusOK {
		t.Fatalf("get want 200, got %d", code)
	}
	// Get missing → 404. Get from another org → 404 (isolation).
	if code, _ := do(t, app, http.MethodGet, "/v1/sync/sync_missing", "acme", nil); code != http.StatusNotFound {
		t.Fatalf("get missing want 404, got %d", code)
	}
	if code, _ := do(t, app, http.MethodGet, "/v1/sync/"+v.ID, "beta", nil); code != http.StatusNotFound {
		t.Fatalf("cross-org get want 404, got %d", code)
	}

	// Patch the direction in place (id + endpoints preserved).
	code, body = do(t, app, http.MethodPatch, "/v1/sync/"+v.ID, "acme", map[string]any{"direction": "push"})
	if code != http.StatusOK {
		t.Fatalf("patch want 200, got %d (%s)", code, body)
	}
	var patched syncView
	_ = json.Unmarshal(body, &patched)
	if patched.ID != v.ID || patched.Direction != "push" {
		t.Fatalf("patch must keep id + set direction=push, got %+v", patched)
	}
	// Patch with a bad direction → 400.
	if code, _ := do(t, app, http.MethodPatch, "/v1/sync/"+v.ID, "acme", map[string]any{"direction": "nope"}); code != http.StatusBadRequest {
		t.Fatalf("patch bad direction want 400, got %d", code)
	}

	// Manual run → 202 accepted (the reconcile runs detached; git unmounted here, so
	// it fails closed in the background — the endpoint still queues).
	if code, _ := do(t, app, http.MethodPost, "/v1/sync/"+v.ID+"/run", "acme", nil); code != http.StatusAccepted {
		t.Fatalf("run want 202, got %d", code)
	}

	// Delete → 204, then gone.
	if code, _ := do(t, app, http.MethodDelete, "/v1/sync/"+v.ID, "acme", nil); code != http.StatusNoContent {
		t.Fatalf("delete want 204, got %d", code)
	}
	if code, _ := do(t, app, http.MethodGet, "/v1/sync/"+v.ID, "acme", nil); code != http.StatusNotFound {
		t.Fatalf("get after delete want 404, got %d", code)
	}
}

// TestSyncValidation proves the create-time guards: provider, https, host match,
// direction, kind.
func TestSyncValidation(t *testing.T) {
	app := mountSync(t)

	cases := []struct {
		name string
		body map[string]any
		want int
	}{
		{"ok", map[string]any{"source": map[string]any{"provider": "github", "locator": widgetsURL}}, http.StatusOK},
		{"bad provider", map[string]any{"source": map[string]any{"provider": "svn", "locator": widgetsURL}}, http.StatusBadRequest},
		{"not https", map[string]any{"source": map[string]any{"provider": "github", "locator": "http://github.com/a/b.git"}}, http.StatusBadRequest},
		{"host mismatch", map[string]any{"source": map[string]any{"provider": "github", "locator": "https://gitlab.com/a/b.git"}}, http.StatusBadRequest},
		{"bad direction", map[string]any{"source": map[string]any{"provider": "github", "locator": widgetsURL}, "direction": "sideways"}, http.StatusBadRequest},
		{"bad kind", map[string]any{"kind": "db", "source": map[string]any{"provider": "github", "locator": widgetsURL}}, http.StatusBadRequest},
		{"gitlab ok", map[string]any{"source": map[string]any{"provider": "gitlab", "locator": "https://gitlab.com/acme/widgets.git"}}, http.StatusOK},
		// A GitLab namespace nests and Hanzo Factory's does not, so a source Hanzo Factory
		// has no coordinate for is refused HERE — rather than stored as a sync that
		// refuses every reconcile it is ever given. See TestNestedNamespacesDoNotCollapse.
		{"nested namespace", map[string]any{"source": map[string]any{"provider": "gitlab", "locator": "https://gitlab.com/group/sub1/widgets.git"}}, http.StatusBadRequest},
	}
	for _, tc := range cases {
		code, body := do(t, app, http.MethodPost, "/v1/sync", "acme", tc.body)
		if code != tc.want {
			t.Fatalf("%s: want %d, got %d (%s)", tc.name, tc.want, code, body)
		}
	}
}

// TestSyncListPaginationBeforeNatives proves limit and offset slice rows BEFORE
// calling natives(...) so GET /v1/sync?limit=2&offset=1 only queries the forge
// for the 2 returned repositories rather than every sync in the org.
func TestSyncListPaginationBeforeNatives(t *testing.T) {
	var (
		mu    sync.Mutex
		paths []string
	)
	srv := factorytest.Serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		seg := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/"), "/"), "/")
		if len(seg) == 3 && seg[0] == "repos" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name": seg[2], "full_name": seg[1] + "/" + seg[2],
				"default_branch": "main", "private": true,
				"ssh_url": "ssh://git@stand/" + seg[1] + "/" + seg[2] + ".git",
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("CLOUD_FACTORY_HOST", srv.URL)

	app := mountForge(t)
	for i := range 6 {
		code, body := do(t, app, http.MethodPost, "/v1/sync", forgeOrg, map[string]any{
			"source": map[string]any{
				"provider": "github",
				"locator":  fmt.Sprintf("https://github.com/acct%d/repo%d.git", i, i),
			},
		})
		if code != http.StatusOK {
			t.Fatalf("create %d: want 200, got %d (%s)", i, code, body)
		}
	}

	// Read full order first so we know exact IDs at offset 1..2.
	code, body := do(t, app, http.MethodGet, "/v1/sync", forgeOrg, nil)
	if code != http.StatusOK {
		t.Fatalf("list all: want 200, got %d (%s)", code, body)
	}
	var all syncList
	if err := json.Unmarshal(body, &all); err != nil {
		t.Fatalf("unmarshal all: %v", err)
	}
	if len(all.Data) != 6 {
		t.Fatalf("list all returned %d rows, want 6", len(all.Data))
	}

	// Reset recorded forge requests and request only limit=2&offset=1.
	mu.Lock()
	paths = nil
	mu.Unlock()

	code, body = do(t, app, http.MethodGet, "/v1/sync?limit=2&offset=1", forgeOrg, nil)
	if code != http.StatusOK {
		t.Fatalf("list paginated: want 200, got %d (%s)", code, body)
	}
	var page syncList
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatalf("unmarshal page: %v", err)
	}
	if len(page.Data) != 2 {
		t.Fatalf("paginated len = %d, want 2", len(page.Data))
	}
	if page.Data[0].ID != all.Data[1].ID || page.Data[1].ID != all.Data[2].ID {
		t.Fatalf("paginated IDs = [%s %s], want [%s %s]", page.Data[0].ID, page.Data[1].ID, all.Data[1].ID, all.Data[2].ID)
	}
	for i, row := range page.Data {
		if row.Native == nil || row.Native.Status != "synced" {
			t.Fatalf("page[%d].Native = %+v, want synced", i, row.Native)
		}
	}

	mu.Lock()
	gotPaths := append([]string(nil), paths...)
	mu.Unlock()
	if len(gotPaths) != 2 {
		t.Fatalf("forge received %d requests (%v) for limit=2, want exactly 2 (slice before natives)", len(gotPaths), gotPaths)
	}

	// Offset past the end returns empty data and makes zero forge calls.
	mu.Lock()
	paths = nil
	mu.Unlock()
	code, body = do(t, app, http.MethodGet, "/v1/sync?offset=100&limit=5", forgeOrg, nil)
	if code != http.StatusOK {
		t.Fatalf("list past end: want 200, got %d (%s)", code, body)
	}
	var empty syncList
	_ = json.Unmarshal(body, &empty)
	if len(empty.Data) != 0 {
		t.Fatalf("past end len = %d, want 0", len(empty.Data))
	}
	mu.Lock()
	pastEndCalls := len(paths)
	mu.Unlock()
	if pastEndCalls != 0 {
		t.Fatalf("past-end offset triggered %d forge calls, want 0", pastEndCalls)
	}
}

// TestSyncListBoundedOnSlowForge proves a hung/slow remote forge cannot block
// GET /v1/sync past nativesTimeout: the endpoint returns 200 with stored sync
// metadata cleanly within the timeout budget.
func TestSyncListBoundedOnSlowForge(t *testing.T) {
	srv := factorytest.Serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(6 * time.Second):
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("CLOUD_FACTORY_HOST", srv.URL)

	app := mountForge(t)
	for i := range 2 {
		code, body := do(t, app, http.MethodPost, "/v1/sync", forgeOrg, map[string]any{
			"source": map[string]any{
				"provider": "github",
				"locator":  fmt.Sprintf("https://github.com/slow%d/repo%d.git", i, i),
			},
		})
		if code != http.StatusOK {
			t.Fatalf("create %d: want 200, got %d (%s)", i, code, body)
		}
	}

	start := time.Now()
	code, body := do(t, app, http.MethodGet, "/v1/sync?limit=2", forgeOrg, nil)
	elapsed := time.Since(start)
	if code != http.StatusOK {
		t.Fatalf("list on slow forge: want 200, got %d (%s)", code, body)
	}
	var listed syncList
	if err := json.Unmarshal(body, &listed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(listed.Data) != 2 {
		t.Fatalf("returned %d syncs, want 2 stored rows", len(listed.Data))
	}
	for i, row := range listed.Data {
		if row.Native != nil {
			t.Errorf("row[%d].Native = %+v, want nil on slow forge timeout", i, row.Native)
		}
	}
	if elapsed > 2500*time.Millisecond {
		t.Fatalf("GET /v1/sync took %v on hung forge (want bounded near %v)", elapsed, nativesTimeout)
	}
}
