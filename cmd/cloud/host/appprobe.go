package host

import (
	"context"
	"net/http"
	"sync"
	"time"

	"hanzo.ai/cloud/openapi"
	"hanzo.ai/cloud/sdk/readiness"
	"zap-proto.io/zip"
)

// appProbePath answers one app's health from the host's own plugin table.
const appProbePath = openapi.CapabilitiesPath + "/:app"

// retryAfter is the least time between two restart attempts of one failed app,
// so a monitor polling a broken app does not become a restart loop.
const retryAfter = 30 * time.Second

type appProbeIn struct {
	App string `path:"app"`
}

// appProbeOut is one app's health. State is "running", "idle" (stopped and
// startable), "failed" or "disabled"; Reason is a closed code and only present
// when the app is not healthy.
type appProbeOut struct {
	App    string `json:"app"`
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}

// StatusCode is 503 for an app that cannot serve and 200 otherwise.
func (o *appProbeOut) StatusCode() int {
	if o.State == "failed" || o.State == "disabled" {
		return http.StatusServiceUnavailable
	}
	return http.StatusOK
}

// probeApp mounts GET /v1/platform/capabilities/{app}: whether one app can serve,
// answered from the host's plugin table so asking starts nothing.
//
// A stopped app nobody has asked for is healthy: it starts on its first
// request. An app whose last start failed is not, and that is the only case that
// touches a process: the probe retries the start (at most once per retryAfter),
// because the failure is held until something asks again and a recovered
// dependency would otherwise read red until a user happened to call.
func probeApp(app *zip.App) {
	var (
		mu    sync.Mutex
		tried = map[string]time.Time{}
	)
	retry := func(name string) bool {
		mu.Lock()
		if t, ok := tried[name]; ok && time.Since(t) < retryAfter {
			mu.Unlock()
			return false
		}
		tried[name] = time.Now()
		mu.Unlock()
		_, err := app.Start(name)
		return err == nil
	}
	app.Get(appProbePath, func(_ context.Context, in *appProbeIn) (*appProbeOut, error) {
		out := &appProbeOut{App: in.App, State: "idle"}
		found := false
		for _, s := range app.Plugins() {
			if s.Name != in.App {
				continue
			}
			found = true
			switch {
			case s.Disabled:
				out.State, out.Reason = "disabled", openapi.ReasonNotConfigured
			case s.Running || s.Source == "remote":
				out.State = "running"
			case s.Error != "":
				if retry(in.App) {
					out.State = "running"
				} else {
					out.State, out.Reason = "failed", openapi.FailureReason(s.Error)
				}
			}
			break
		}
		if !found {
			return nil, zip.Errorf(http.StatusNotFound, "no such app")
		}
		if why, bad := readiness.Degradations()[in.App]; bad {
			out.State, out.Reason = "failed", openapi.FailureReason(why)
		}
		return out, nil
	}, zip.WithStatus(http.StatusOK, http.StatusServiceUnavailable),
		zip.WithSummary("Report whether one app can serve, without starting it"))
}
