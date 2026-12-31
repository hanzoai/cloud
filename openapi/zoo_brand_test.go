package openapi

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/spec"
	"zap-proto.io/zip"
)

func zooBrandParts() []Part {
	return []Part{
		{App: "science", Doc: &spec.Document{
			Info: spec.Info{Description: "Package science is experiments and model zoo."},
			Paths: map[string]spec.PathItem{
				"/v1/science/studies": {"get": op("get_science_studies", "List studies")},
				"/v1/zoo/models":      {"get": op("get_zoo_models", "List Zoo models")},
				"/v1/zoo/health":      {"get": op("get_zoo_health", "Zoo liveness")},
			},
		}},
	}
}

func TestZooBrandIsolationInIndexAndOpenAPI(t *testing.T) {
	app := zip.New(zip.Config{DisableStartupMessage: true})
	subsets := func() ([]Part, error) { return zooBrandParts(), nil }
	UseIndex(app, Read(subsets))
	serve(app, func() (*spec.Document, error) {
		d, err := Fleet(zooBrandParts())
		if err != nil {
			return nil, err
		}
		return Publish(d)
	})

	get := func(host, target string) (int, []byte, http.Header) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Host = host
		resp, err := app.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("GET %s (Host=%s): %v", target, host, err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b, resp.Header
	}

	// Non-Zoo brand hosts (hanzo.ai, lux.network) must NOT advertise /v1/zoo/*
	// in GET /v1/science, GET /v1/zoo, GET /v1/openapi.json, or sliced OpenAPI.
	for _, host := range []string{"api.hanzo.ai", "api.lux.network", "api.pars.network"} {
		code, body, hdr := get(host, Path)
		if code != http.StatusOK {
			t.Fatalf("GET %s (Host=%s) = %d, want 200", Path, host, code)
		}
		if hdr.Get("Vary") != "Host" {
			t.Errorf("GET %s (Host=%s) missing Vary: Host (got %q)", Path, host, hdr.Get("Vary"))
		}
		if strings.Contains(string(body), "/v1/zoo") {
			t.Errorf("GET %s (Host=%s) leaked /v1/zoo paths", Path, host)
		}
		if !strings.Contains(string(body), "/v1/science/studies") {
			t.Errorf("GET %s (Host=%s) dropped non-Zoo /v1/science/studies", Path, host)
		}

		if code, _, _ := get(host, Path+"?path=/v1/zoo"); code != http.StatusNotFound {
			t.Errorf("GET %s?path=/v1/zoo (Host=%s) = %d, want 404", Path, host, code)
		}

		code, body, _ = get(host, "/v1/science")
		if code != http.StatusOK {
			t.Fatalf("GET /v1/science (Host=%s) = %d, want 200", host, code)
		}
		var ix Index
		if err := json.Unmarshal(body, &ix); err != nil {
			t.Fatalf("decode /v1/science (Host=%s): %v", host, err)
		}
		for _, o := range ix.Operations {
			if isZooPath(o.Href) {
				t.Errorf("GET /v1/science (Host=%s) advertised Zoo op %s %s", host, o.Method, o.Href)
			}
		}

		if code, _, _ := get(host, "/v1/zoo"); code != http.StatusNotFound {
			t.Errorf("GET /v1/zoo index (Host=%s) = %d, want 404", host, code)
		}
	}

	// Zoo brand hosts (zoo.ngo, zoo.network) DO advertise /v1/zoo/*.
	for _, host := range []string{"api.zoo.ngo", "api.zoo.network"} {
		code, body, _ := get(host, Path)
		if code != http.StatusOK {
			t.Fatalf("GET %s (Host=%s) = %d, want 200", Path, host, code)
		}
		if !strings.Contains(string(body), "/v1/zoo/models") {
			t.Errorf("GET %s (Host=%s) missing /v1/zoo/models", Path, host)
		}

		code, body, _ = get(host, "/v1/science")
		if code != http.StatusOK {
			t.Fatalf("GET /v1/science (Host=%s) = %d, want 200", host, code)
		}
		if !strings.Contains(string(body), "/v1/zoo/models") {
			t.Errorf("GET /v1/science (Host=%s) missing /v1/zoo/models", host)
		}

		if code, _, _ := get(host, "/v1/zoo"); code != http.StatusOK {
			t.Errorf("GET /v1/zoo index (Host=%s) = %d, want 200", host, code)
		}
	}
}
