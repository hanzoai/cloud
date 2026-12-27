package iam

import (
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

// LocalDispatcher executes an HTTP request in-process against the co-resident
// Hanzo Cloud router (wired by zapmux.BindHostAdapters) so co-resident IAM/KMS
// calls never leave the process over loopback HTTP (http://cloud:8000 or
// http://cloud.zt:8000).
type LocalDispatcher func(req *http.Request) (*http.Response, error)

var (
	localDispMu sync.RWMutex
	localDisp   LocalDispatcher
)

// RegisterLocalDispatcher installs (or clears when nil) the process-wide
// in-process dispatcher wired by zapmux.BindHostAdapters.
func RegisterLocalDispatcher(fn LocalDispatcher) {
	localDispMu.Lock()
	localDisp = fn
	localDispMu.Unlock()
}

// HasLocalDispatcher reports whether an in-process Cloud router dispatcher is
// active in this process.
func HasLocalDispatcher() bool {
	localDispMu.RLock()
	ok := localDisp != nil
	localDispMu.RUnlock()
	return ok
}

func activeLocalDispatcher() LocalDispatcher {
	localDispMu.RLock()
	fn := localDisp
	localDispMu.RUnlock()
	return fn
}

// IsLocalCloudHost reports whether host addresses the co-resident Hanzo Cloud
// or embedded IAM service rather than an external/test server.
func IsLocalCloudHost(host string) bool {
	h := strings.TrimSpace(host)
	if h == "" {
		return false
	}
	if bare, _, err := net.SplitHostPort(h); err == nil {
		h = bare
	}
	switch strings.ToLower(strings.TrimSuffix(h, ".")) {
	case "cloud", "cloud.zt", "cloud-http.zt", "cloud.hanzo.svc", "cloud.hanzo.svc.cluster.local",
		"iam", "iam.zt", "iam.hanzo.svc", "iam.hanzo.svc.cluster.local":
		return true
	}
	return false
}

// IsLocalURL reports whether rawURL targets a co-resident Hanzo Cloud / IAM host.
func IsLocalURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return false
	}
	return IsLocalCloudHost(u.Host)
}

type localRoundTripper struct {
	next http.RoundTripper
}

// WrapLocalTransport returns an http.RoundTripper that dispatches co-resident
// /v1/* calls to cloud/iam hosts in-process via zapmux when a local dispatcher
// is registered, falling back to next for remote/external hosts.
func WrapLocalTransport(next http.RoundTripper) http.RoundTripper {
	if next == nil {
		next = http.DefaultTransport
	}
	return &localRoundTripper{next: next}
}

func (t *localRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req != nil && req.URL != nil && IsLocalCloudHost(req.URL.Host) && strings.HasPrefix(req.URL.Path, "/v1/") {
		if fn := activeLocalDispatcher(); fn != nil {
			return fn(req)
		}
	}
	return t.next.RoundTrip(req)
}
