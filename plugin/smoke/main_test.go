package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProbesAreUniqueAndExistInPrivateSpec(t *testing.T) {
	specPath := filepath.Join("..", "..", "private.yaml")
	raw, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatalf("read %s: %v", specPath, err)
	}
	spec := string(raw)

	seenNames := map[string]string{}
	seenPaths := map[string]string{}
	for _, p := range probes {
		if prev, ok := seenNames[p.name]; ok {
			t.Errorf("duplicate probe name %q (%s and %s)", p.name, prev, p.path)
		}
		seenNames[p.name] = p.path
		if prev, ok := seenPaths[p.path]; ok {
			t.Errorf("duplicate probe path %q (%s and %s)", p.path, prev, p.name)
		}
		seenPaths[p.path] = p.name

		routePath, _, _ := strings.Cut(p.path, "?")
		if routePath == "/readyz" || strings.HasSuffix(routePath, "/health") {
			continue
		}
		if !strings.Contains(spec, "  "+routePath+":\n") {
			t.Errorf("probe %q targets %q, which is not a registered path in private.yaml", p.name, routePath)
		}
	}
}

// TestAbsentApp: a missing app fails the release gate and the healthcheck, and passes
// only for the partial copy that says so.
func TestAbsentApp(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"code":"not_enabled"}`))
	}))
	defer srv.Close()
	client := &http.Client{Timeout: 5 * time.Second}
	for _, p := range probes {
		status, absent, err := do(client, srv.URL, "", p)
		if err != nil || !absent {
			t.Fatalf("%s: status %d absent %v err %v", p.name, status, absent, err)
		}
		if r := judge(p, status, absent, false, false, false); r.pass || r.absent {
			t.Errorf("%s: a missing app passed by default", p.name)
		}
		if r := judge(p, status, absent, false, false, true); !r.pass || !r.absent {
			t.Errorf("%s: a partial copy did not skip it", p.name)
		}
	}
}

func TestElsewhere(t *testing.T) {
	mounted := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		if r.URL.Path == "/v1/cd" && !mounted {
			_, _ = w.Write([]byte(`{"code":"not_enabled"}`))
		}
	}))
	defer srv.Close()
	client := &http.Client{Timeout: 5 * time.Second}
	if !elsewhere(client, srv.URL, "", "/v1/deploy/health") {
		t.Error("cd is not mounted, so its deploy path is not in the set")
	}
	if elsewhere(client, srv.URL, "", "/v1/health") {
		t.Error("a path of the host was excused")
	}
	mounted = true
	if elsewhere(client, srv.URL, "", "/v1/deploy/health") {
		t.Error("cd is mounted, so a 404 is a failure")
	}
}

func TestEvaluate(t *testing.T) {
	pub := probe{name: "models", method: http.MethodGet, path: "/v1/models", class: classPublic}
	auth := probe{name: "router-stats", method: http.MethodGet, path: "/v1/ai/router/stats", class: classAuthed}

	if ok, _ := evaluate(pub, http.StatusOK, false, false); !ok {
		t.Error("public 200 without token must pass")
	}
	if ok, _ := evaluate(pub, http.StatusPaymentRequired, false, false); ok {
		t.Error("402 on read must always fail")
	}
	if ok, _ := evaluate(auth, http.StatusUnauthorized, false, false); !ok {
		t.Error("authed 401 without token must pass")
	}
	if ok, _ := evaluate(auth, http.StatusNotFound, false, false); ok {
		t.Error("authed 404 must fail")
	}
	if ok, _ := evaluate(auth, http.StatusUnauthorized, true, true); ok {
		t.Error("authed 401 with token in strict mode must fail")
	}
	if ok, _ := evaluate(auth, http.StatusOK, true, true); !ok {
		t.Error("authed 200 with token in strict mode must pass")
	}
}
