package zoo

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"zap-proto.io/zip"
)

func TestBrandIsolation(t *testing.T) {
	app := mountTestApp(t, Options{
		Research: stubResearch{data: fixtureResearch()},
		Models:   stubModels{rows: fixtureCatalog()},
		Chain:    stubChain{snap: fixtureChain()},
	})

	cases := []struct {
		name    string
		host    string
		path    string
		headers map[string]string
		want    int
	}{
		{
			name: "zoo.ngo host allowed",
			host: "api.zoo.ngo",
			path: "/v1/zoo/health",
			want: http.StatusOK,
		},
		{
			name: "zoo.network host allowed",
			host: "api.zoo.network",
			path: "/v1/zoo/models",
			want: http.StatusOK,
		},
		{
			name: "zoo.cloud host allowed",
			host: "console.zoo.cloud",
			path: "/v1/zoo/overview",
			want: http.StatusOK,
		},
		{
			name: "lux.network host denied",
			host: "api.lux.network",
			path: "/v1/zoo/health",
			want: http.StatusNotFound,
		},
		{
			name:    "lux.network denied even with X-Brand zoo and CLI user-agent",
			host:    "api.lux.network",
			path:    "/v1/zoo/models",
			headers: map[string]string{"X-Brand": "zoo", "User-Agent": "hanzo-cli/8.6.8"},
			want:    http.StatusNotFound,
		},
		{
			name:    "lux.network denied even with forged X-Forwarded-Host",
			host:    "api.lux.network",
			path:    "/v1/zoo/overview",
			headers: map[string]string{"X-Forwarded-Host": "api.zoo.ngo"},
			want:    http.StatusNotFound,
		},
		{
			name: "pars.network host denied",
			host: "api.pars.network",
			path: "/v1/zoo/health",
			want: http.StatusNotFound,
		},
		{
			name: "unscoped hanzo.ai JSON request denied",
			host: "api.hanzo.ai",
			path: "/v1/zoo/models",
			want: http.StatusNotFound,
		},
		{
			name:    "unscoped hanzo.ai HTML dashboard request denied",
			host:    "api.hanzo.ai",
			path:    "/v1/zoo",
			headers: map[string]string{"Accept": "text/html"},
			want:    http.StatusNotFound,
		},
		{
			name: "unscoped hanzo.ai dashboard route denied",
			host: "api.hanzo.ai",
			path: "/v1/zoo/dashboard",
			want: http.StatusNotFound,
		},
		{
			name:    "hanzo.ai with hanzo-cli User-Agent allowed for hanzo zoo CLI",
			host:    "api.hanzo.ai",
			path:    "/v1/zoo/models",
			headers: map[string]string{"User-Agent": "hanzo-cli/8.6.8"},
			want:    http.StatusOK,
		},
		{
			name:    "hanzo.ai with explicit X-Brand zoo allowed",
			host:    "api.hanzo.ai",
			path:    "/v1/zoo/health",
			headers: map[string]string{"X-Brand": "zoo"},
			want:    http.StatusOK,
		},
		{
			name:    "hanzo.ai with explicit X-Hanzo-Brand zoo allowed",
			host:    "api.hanzo.ai",
			path:    "/v1/zoo/overview",
			headers: map[string]string{"X-Hanzo-Brand": "zoo"},
			want:    http.StatusOK,
		},
		{
			name:    "hanzo.ai with verified Zoo IAM brand principal allowed",
			host:    "api.hanzo.ai",
			path:    "/v1/zoo/health",
			headers: map[string]string{"X-User-Id": "z", "X-User-Brand": "zoo"},
			want:    http.StatusOK,
		},
		{
			name: "localhost unbranded host allowed",
			host: "localhost:8080",
			path: "/v1/zoo/health",
			want: http.StatusOK,
		},
		{
			name: "internal zt mesh host allowed",
			host: "cloud-http.zt:8000",
			path: "/v1/zoo/health",
			want: http.StatusOK,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.Host = tc.host
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			resp, err := app.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
			if err != nil {
				t.Fatalf("GET %s (Host=%s): %v", tc.path, tc.host, err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("GET %s (Host=%s, hdr=%v) = %d, want %d", tc.path, tc.host, tc.headers, resp.StatusCode, tc.want)
			}
		})
	}
}
