package iam

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

// LocalDispatcher executes an HTTP request in-process against the co-resident
// Hanzo Cloud router (wired by zap.BindHostAdapters) so co-resident IAM/KMS/AI
// calls never hairpin out over the public internet or loopback HTTP.
type LocalDispatcher func(req *http.Request) (*http.Response, error)

var (
	localDispMu sync.RWMutex
	localDisp   LocalDispatcher
	localHosts  map[string]struct{}
)

// RegisterLocalDispatcher installs (or clears when nil) the process-wide
// in-process dispatcher wired by zap.BindHostAdapters.
func RegisterLocalDispatcher(fn LocalDispatcher) {
	localDispMu.Lock()
	localDisp = fn
	localDispMu.Unlock()
}

// RegisterLocalHosts replaces the set of public/cluster hostnames (or origins)
// that this process serves in-process (for example its embedded IAM issuer
// hanzo.ai/hanzo.id and API host api.hanzo.ai). Passing no hosts clears the
// registered set.
func RegisterLocalHosts(hosts ...string) {
	var set map[string]struct{}
	for _, raw := range hosts {
		h := normalizeLocalHost(raw)
		if h == "" {
			continue
		}
		if set == nil {
			set = make(map[string]struct{}, len(hosts))
		}
		set[h] = struct{}{}
	}
	localDispMu.Lock()
	localHosts = set
	localDispMu.Unlock()
}

func normalizeLocalHost(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil && u.Host != "" {
			s = u.Host
		}
	}
	if bare, _, err := net.SplitHostPort(s); err == nil {
		s = bare
	}
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(s), "."))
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
	h := normalizeLocalHost(host)
	if h == "" {
		return false
	}
	switch h {
	case "cloud", "cloud.zt", "cloud-http.zt", "cloud.hanzo.svc", "cloud.hanzo.svc.cluster.local",
		"iam", "iam.zt", "iam.hanzo.svc", "iam.hanzo.svc.cluster.local":
		return true
	}
	localDispMu.RLock()
	_, ok := localHosts[h]
	localDispMu.RUnlock()
	return ok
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
// /v1/* calls to cloud/iam hosts in-process via zap when a local dispatcher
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
			if err := req.Context().Err(); err != nil {
				return nil, err
			}
			resp, err := fn(req)
			if err != nil {
				return nil, err
			}
			if cerr := req.Context().Err(); cerr != nil {
				if resp != nil && resp.Body != nil {
					_ = resp.Body.Close()
				}
				return nil, cerr
			}
			if req.URL.Path == "/v1/iam/oauth/token" && resp != nil && resp.StatusCode/100 == 3 {
				if resp.Body != nil {
					_ = resp.Body.Close()
				}
				return nil, errors.New("iam: unexpected redirect from local token endpoint")
			}
			return resp, nil
		}
	}
	return t.next.RoundTrip(req)
}
