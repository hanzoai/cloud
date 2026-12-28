package dns

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	cloudzt "hanzo.ai/cloud/sdk/zt"
)

// The Hanzo DNS control plane (hanzoai/dns, plugin/hanzodns) — the plane this
// surface serves from.
//
// Primary transport is native Pure-PQ mTLS 1.3 ZAP (:9654) configured via
// HANZO_DNS_ZAP_ADDR (defaulting to hanzo-dns-zap.kube-system.svc:9654 /
// dns.zt:9654). When HANZO_DNS_URL is explicitly configured to an http(s)
// endpoint, clean HTTP fallback is used instead.

// maxBody bounds the upstream response read: zone/record listings are small JSON, so
// this caps a hostile or runaway upstream body.
const maxBody = 4 << 20 // 4 MiB

// callTimeout bounds a single upstream call so a hung plane cannot wedge a console
// request. The caller's context deadline (if tighter) still wins.
const callTimeout = 15 * time.Second

// hanzoPlane relays to hanzoai/dns. It holds no credential of its own: the plane is
// OIDC-gated and keys every zone per-org, so each call travels under the CALLER'S own
// validated bearer and the server-validated org, and cloud substitutes no service
// credential (which would collapse tenants).
type hanzoPlane struct {
	zap  *zapPlaneClient
	base string
	http *http.Client
}

func newHanzoPlane() *hanzoPlane {
	httpClient := &http.Client{
		Timeout:   callTimeout,
		Transport: cloudzt.HTTPTransport(nil),
		// Do NOT follow upstream 3xx. Relay the redirect verbatim (status +
		// Location) so responses pass through as claimed and a redirect can never
		// silently re-target the request onto another host or path under this
		// head's own (fresh-request, bearer-relay) identity.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	zapEnv := strings.TrimSpace(os.Getenv("HANZO_DNS_ZAP_ADDR"))
	urlEnv := strings.TrimSpace(os.Getenv("HANZO_DNS_URL"))

	// 1. Explicit Pure-PQ ZAP address always wins.
	if zapEnv != "" {
		addrs := parseZAPAddrs(zapEnv)
		var fallbackBase string
		if urlEnv != "" && !isZAPSchemeURL(urlEnv) {
			fallbackBase = strings.TrimRight(urlEnv, "/")
		}
		return &hanzoPlane{
			zap:  newZAPPlaneClient(addrs),
			base: fallbackBase,
			http: httpClient,
		}
	}

	// 2. Explicit HANZO_DNS_URL: supports zap:// / zap+pq://, auto-promotes
	// internal Hanzo DNS hosts to Pure-PQ ZAP (:9654), and preserves clean
	// HTTP fallback for local/external test endpoints.
	// A degenerate value (e.g. "/") trims to "" and fails closed with 503.
	if urlEnv != "" {
		if isZAPSchemeURL(urlEnv) {
			return &hanzoPlane{
				zap:  newZAPPlaneClient(parseZAPAddrs(urlEnv)),
				http: httpClient,
			}
		}
		if zapAddr, ok := internalDNSZAPAddr(urlEnv); ok {
			return &hanzoPlane{
				zap:  newZAPPlaneClient([]string{zapAddr}),
				http: httpClient,
			}
		}
		return &hanzoPlane{
			base: strings.TrimRight(urlEnv, "/"),
			http: httpClient,
		}
	}

	// 3. Default: Pure-PQ ZAP (:9654) — zero dead :8443 HTTP dependency.
	return &hanzoPlane{
		zap:  newZAPPlaneClient(defaultZAPAddrs),
		http: httpClient,
	}
}

// send issues one call to the plane and returns its answer verbatim: its status code,
// its Content-Type, and its Location on a redirect it never follows.
//
// It builds a FRESH request and sets only the headers it means to send, so no inbound
// header (a stray cookie, a forged X-*, an injected Authorization copy) is blindly
// relayed. The host comes only from deployment config, never from the call, so no
// path can re-target another host.
func (h *hanzoPlane) send(ctx context.Context, c Call) (Answer, error) {
	if h.zap != nil {
		ans, err := h.zap.send(ctx, c)
		if err == nil || h.base == "" {
			return ans, err
		}
		// Fall back to explicitly configured HTTP URL only when both were set.
	}
	if h.base == "" {
		return Answer{}, ErrUnconfigured
	}
	return h.sendHTTP(ctx, c)
}

func internalDNSZAPAddr(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" {
		return "", false
	}
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(u.Hostname()), "."))
	port := u.Port()
	switch h {
	case "dns.zt", "hanzo-dns.zt", "hanzo-dns-zap.zt":
		return net.JoinHostPort("dns.zt", defaultZAPPort), true
	case "hanzo-dns.kube-system.svc",
		"hanzo-dns.kube-system.svc.cluster.local",
		"hanzo-dns-zap.kube-system.svc",
		"hanzo-dns-zap.kube-system.svc.cluster.local",
		"dns.hanzo.svc",
		"dns.hanzo.svc.cluster.local":
		return net.JoinHostPort("hanzo-dns-zap.kube-system.svc", defaultZAPPort), true
	default:
		if port == defaultZAPPort {
			return net.JoinHostPort(h, defaultZAPPort), true
		}
		return "", false
	}
}

func (h *hanzoPlane) sendHTTP(ctx context.Context, c Call) (Answer, error) {
	if strings.HasPrefix(strings.ToLower(h.base), "http://") && cloudzt.RequirePQ() {
		return Answer{}, fmt.Errorf("%w: dns refuses plaintext http:// when %s=true", cloudzt.ErrPQRequired, cloudzt.RequirePQEnv)
	}
	target := h.base + c.Path
	if c.Query != "" {
		target += "?" + c.Query
	}

	var body io.Reader
	if len(c.Body) > 0 {
		body = strings.NewReader(string(c.Body))
	}
	req, err := http.NewRequestWithContext(ctx, c.Method, target, body)
	if err != nil {
		return Answer{}, ErrUnreachable
	}
	// BEARER RELAY — the caller's OWN validated bearer, unchanged. The plane
	// re-validates it and derives the org from the `owner` claim; X-Org-Id carries the
	// server-validated org for a trusted-proxy mode. Both are the caller's own
	// identity, so org A can never reach org B.
	if c.Bearer != "" {
		req.Header.Set("Authorization", "Bearer "+c.Bearer)
	}
	if c.Org != "" {
		req.Header.Set("X-Org-Id", c.Org)
	}
	if c.ContentType != "" {
		req.Header.Set("Content-Type", c.ContentType)
	}
	req.Header.Set("Accept", "application/json")

	res, err := h.http.Do(req)
	if err != nil {
		return Answer{}, ErrUnreachable
	}
	defer func() { _ = res.Body.Close() }()

	out, _ := io.ReadAll(io.LimitReader(res.Body, maxBody))
	return Answer{
		Status:      res.StatusCode,
		ContentType: res.Header.Get("Content-Type"),
		Location:    res.Header.Get("Location"),
		Body:        out,
	}, nil
}
