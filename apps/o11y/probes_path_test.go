package o11y

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"hanzo.ai/cloud/sdk/zapmux"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// A probe URL that names no route measures the static file server.
//
// The rule is narrow on purpose. It cannot know which path a given service
// serves — that is the service's business — so it refuses only what is provably
// wrong: an empty path, and `/health` on a service that answers `/v1/`. Anything
// it cannot prove wrong, it permits. A gate that guesses gets disabled.
func TestProbePathNamesARoute(t *testing.T) {
	for _, p := range fleetTargets {
		u, err := url.Parse(p.URL)
		if err != nil {
			t.Errorf("%s: unparseable probe URL %q: %v", p.Name, p.URL, err)
			continue
		}
		if u.Path == "" || u.Path == "/" {
			t.Errorf("%s: probe URL %q names no path — it measures whatever answers the root, "+
				"which on a service with a static passthrough is index.html at 200", p.Name, p.URL)
		}
	}
}

// The zip fleet serves under /v1/. A bare /health on one of those hosts is the
// shape that costs a blind probe, so it is named rather than inferred.
func TestZipServicesAreProbedUnderV1(t *testing.T) {
	zipHosts := []string{"cloud-http.zt"}

	for _, p := range fleetTargets {
		u, err := url.Parse(p.URL)
		if err != nil {
			continue // the test above owns this failure
		}
		for _, h := range zipHosts {
			if u.Hostname() != strings.Split(h, ":")[0] {
				continue
			}
			if !strings.HasPrefix(u.Path, "/v1/") {
				t.Errorf("%s: probes %q on %s, which serves under /v1/. Outside /v1/ the "+
					"request falls to the static passthrough and answers 200 with HTML, so this "+
					"probe is green whatever the service is doing.", p.Name, u.Path, h)
			}
		}
	}
}

// TestRetiredVisorProbeRemoved ensures the retired standalone visor service is
// no longer probed (visor was replaced by canonical native VM inside cloud).
func TestRetiredVisorProbeRemoved(t *testing.T) {
	if u, ok := address("visor"); ok {
		t.Fatalf("visor was retired and must not be probed; got %q", u)
	}
	for _, tg := range fleetTargets {
		if tg.Name == "visor" || strings.Contains(tg.URL, "visor.") || strings.Contains(tg.URL, ":19000") {
			t.Fatalf("retired visor target still present in fleetTargets: %+v", tg)
		}
	}
}

// TestCoResidentCloudProbesUseZapMuxDirect verifies that co-resident Cloud
// fleet probes dispatch in-process via zapmux.Default().DispatchDirect instead
// of opening a loopback HTTP connection to http://cloud-http.zt:8000.
func TestCoResidentCloudProbesUseZapMuxDirect(t *testing.T) {
	t.Cleanup(func() {
		zapmux.Default().HandleDirect(zapmux.DirectOpLocalHTTP, nil)
		resetProbeTransportCache()
	})
	resetProbeTransportCache()

	var hits atomic.Int32
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Raw(http.MethodGet, "/v1/kms/health", func(c *zip.Ctx) error {
		hits.Add(1)
		return c.JSON(http.StatusOK, map[string]string{"status": "ok"})
	})
	zapmux.Default().BindHostAdapters(app)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://cloud-http.zt:8000/v1/kms/health", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := probeHTTPTransport().RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip co-resident cloud probe via zapmux: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Hanzo-Transport"); got != "zap+direct" {
		t.Fatalf("X-Hanzo-Transport = %q, want zap+direct", got)
	}
	if hits.Load() != 1 {
		t.Fatalf("in-process handler hits = %d, want 1", hits.Load())
	}
}
