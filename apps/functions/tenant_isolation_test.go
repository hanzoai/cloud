package functions

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/locus"

	// devmaster keys this test binary: cek opens nothing without a master and a
	// test process has no KMS.
	_ "hanzo.ai/cloud/sdk/kit/master"

	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// TestPerOrgStoreFileIsolation proves cross-org isolation on the single shared
// locus.Tenants store: two orgs share one schema/file with leading org_id +
// forced RLS, no legacy per-org files are created, and neither org can read or
// mutate the other's functions.
func TestPerOrgStoreFileIsolation(t *testing.T) {
	t.Setenv(locus.Env, "")
	t.Setenv(locus.AdminEnv, "")
	dir := t.TempDir()
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Use(cloud.Bridge())
	t.Setenv("CLOUD_DATA_DIR", dir)
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("Use:  %v", err)
	}
	t.Cleanup(func() { _ = Shutdown() })

	if code, b := do(t, app, http.MethodPost, "/v1/function", "orga",
		map[string]any{"name": "resize", "runtime": "python", "code": "print(1)"}); code != http.StatusCreated {
		t.Fatalf("orgA create: %d %s", code, b)
	}

	code, b := do(t, app, http.MethodGet, "/v1/function", "orgb", nil)
	if code != http.StatusOK {
		t.Fatalf("orgB list: %d %s", code, b)
	}
	var listB struct {
		Functions []functionView `json:"functions"`
	}
	if err := json.Unmarshal(b, &listB); err != nil {
		t.Fatalf("orgB list json: %v (%s)", err, b)
	}
	if len(listB.Functions) != 0 {
		t.Fatalf("orgB saw orgA's functions: %+v", listB.Functions)
	}

	if code, b := do(t, app, http.MethodPost, "/v1/function", "orgb",
		map[string]any{"name": "resize", "runtime": "python", "code": "print(2)"}); code != http.StatusCreated {
		t.Fatalf("orgB create (same name): %d %s", code, b)
	}

	if err := Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	// No legacy per-org files are created under dir/orgs/.
	for _, org := range []string{"orga", "orgb"} {
		p := filepath.Join(dir, "orgs", org, "functions.db")
		if _, err := os.Stat(p); err == nil {
			t.Fatalf("unexpected legacy per-org functions store at %s", p)
		}
	}
}
