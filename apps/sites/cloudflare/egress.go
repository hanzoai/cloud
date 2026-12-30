package cloudflare

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk/egress"
	cloudzt "hanzo.ai/cloud/sdk/zt"
	luxlog "lux.network/log"
	"zap-proto.io/go/transport"
)

const (
	defaultEgressIAM      = "https://hanzo.id"
	defaultEgressAudience = "hanzo-egress"
	egressTokenMargin     = 60 * time.Second
	cloudflareRoutePrefix = "/v1/route/cloudflare/client/v4"
)

// EgressConfigured reports whether EGRESS_URL is set to
// a valid hanzo-egress endpoint URL.
func EgressConfigured() bool {
	_, err := parseEgressBaseURL(firstEnv("EGRESS_URL"))
	return err == nil
}

// EgressEnforced reports whether EGRESS_ENFORCE is
// enabled alongside a valid EGRESS_URL.
func EgressEnforced() bool {
	if !EgressConfigured() {
		return false
	}
	v := strings.ToLower(firstEnv("EGRESS_ENFORCE"))
	return v == "1" || v == "true" || v == "yes"
}

// WithEgress constructs an Edge that routes Cloudflare v4 API calls through
// hanzo-egress (<EGRESS_URL>/v1/route/cloudflare/client/v4/...) over
// Pure-PQ mTLS 1.3 ZAP (:9653) or PQ TLS 1.3 HTTP, authenticating with a
// short-lived Hanzo IAM JWT (aud=hanzo-egress) instead of a raw CF_API_TOKEN.
// When EGRESS_URL is unset or invalid, returns an unconfigured Edge.
func WithEgress(zoneID string, log luxlog.Logger) *Edge {
	ec := newEgressClientFromEnv()
	if ec == nil {
		return WithEndpoint("", zoneID, "", nil, log)
	}
	apiBase := strings.TrimRight(ec.baseURL.String(), "/") + cloudflareRoutePrefix
	client := &http.Client{
		Timeout:   15 * time.Second,
		Transport: newEgressRoundTripper(http.DefaultTransport),
	}
	e := WithEndpoint("", zoneID, apiBase, client, log)
	e.egress = ec
	return e
}

type egressClient struct {
	mu       sync.Mutex
	baseURL  *url.URL
	iamURL   string
	appID    string
	appKey   string
	audience string
	static   string

	token   string
	expires time.Time
	http    *http.Client
	now     func() time.Time
}

func newEgressClientFromEnv() *egressClient {
	base, err := parseEgressBaseURL(firstEnv("EGRESS_URL"))
	if err != nil {
		return nil
	}
	iamURL := strings.TrimRight(firstEnv("EGRESS_IAM_URL", "HANZO_IAM_URL", "IAM_ENDPOINT"), "/")
	if iamURL == "" {
		iamURL = defaultEgressIAM
	}
	aud := firstEnv("EGRESS_AUDIENCE")
	if aud == "" {
		aud = defaultEgressAudience
	}
	return &egressClient{
		baseURL:  base,
		iamURL:   iamURL,
		appID:    firstEnv("EGRESS_CLIENT_ID", "IAM_CLIENT_ID"),
		appKey:   firstEnv("EGRESS_CLIENT_SECRET", "IAM_CLIENT_SECRET"),
		audience: aud,
		static:   firstEnv("EGRESS_TOKEN"),
		http:     &http.Client{Timeout: 10 * time.Second, Transport: cloudzt.HTTPTransport(nil)},
		now:      time.Now,
	}
}

func (c *egressClient) bearer(ctx context.Context) (string, error) {
	c.mu.Lock()
	if c.token != "" && c.now().Add(egressTokenMargin).Before(c.expires) {
		tok := c.token
		c.mu.Unlock()
		return tok, nil
	}
	iamURL, appID, appKey, aud, staticTok, hc := c.iamURL, c.appID, c.appKey, c.audience, c.static, c.http
	c.mu.Unlock()

	if appID == "" || appKey == "" {
		if staticTok != "" {
			return staticTok, nil
		}
		return "", fmt.Errorf("cloudflare egress: IAM credentials not configured")
	}

	form := url.Values{
		"grant_type": {"client_credentials"},
		"resource":   {aud},
	}
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, iamURL+"/v1/iam/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(appID, appKey)

	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("cloudflare egress: iam token %s", resp.Status)
	}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.AccessToken == "" {
		return "", fmt.Errorf("cloudflare egress: iam token response missing access_token")
	}
	ttl := time.Duration(out.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}

	c.mu.Lock()
	c.token = out.AccessToken
	c.expires = c.now().Add(ttl)
	c.mu.Unlock()
	return out.AccessToken, nil
}

func parseEgressBaseURL(raw string) (*url.URL, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, fmt.Errorf("cloudflare egress: empty URL")
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("cloudflare egress: invalid URL %q", raw)
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if cloudzt.IsZapHTTPScheme(u.Scheme) {
		return nil, fmt.Errorf("cloudflare egress: %w: scheme=%q", cloudzt.ErrZapHTTPForbidden, u.Scheme)
	}
	if u.Scheme != "http" && u.Scheme != "https" && !isZAPScheme(u.Scheme) {
		return nil, fmt.Errorf("cloudflare egress: unsupported scheme %q", u.Scheme)
	}
	u.Path = strings.TrimSuffix(strings.TrimRight(u.Path, "/"), "/v1/relay")
	u.RawQuery = ""
	u.Fragment = ""
	promoteInternalEgressURL(u)
	return u, nil
}

const defaultEgressZAPPort = "9653"

// promoteInternalEgressURL upgrades internal Hanzo Egress endpoints (egress.zt,
// hanzo-egress.zt, egress.hanzo.svc*, hanzo-egress.hanzo.svc*, or port :9653)
// from http(s):// to native Pure-PQ ZAP (zap+pq://...:9653).
func promoteInternalEgressURL(u *url.URL) {
	if u == nil || isZAPScheme(u.Scheme) {
		return
	}
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(u.Hostname()), "."))
	port := u.Port()
	switch h {
	case "egress.zt", "hanzo-egress.zt":
		u.Scheme = "zap+pq"
		u.Host = net.JoinHostPort("egress.zt", defaultEgressZAPPort)
	case "egress.hanzo.svc",
		"egress.hanzo.svc.cluster.local",
		"hanzo-egress.hanzo.svc",
		"hanzo-egress.hanzo.svc.cluster.local":
		u.Scheme = "zap+pq"
		if port == "" || port == "80" || port == "443" || port == "8080" {
			port = defaultEgressZAPPort
		}
		u.Host = net.JoinHostPort(h, port)
	default:
		if port == defaultEgressZAPPort {
			u.Scheme = "zap+pq"
		}
	}
}

func isZAPScheme(scheme string) bool {
	s := strings.ToLower(strings.TrimSpace(scheme))
	return s == "zt" || cloudzt.IsZAPScheme(s)
}

func firstEnv(names ...string) string {
	for _, n := range names {
		if v := strings.TrimSpace(getenv(n)); v != "" {
			return v
		}
	}
	return ""
}

func resolveEgressPQTLSFiles() (cloudzt.PQTLSFiles, error) {
	return cloudzt.ResolvePQTLSFiles(cloudzt.PQTLSFiles{
		CAFile:     firstEnv("EGRESS_TLS_CA", "HANZO_ZAP_TLS_CA"),
		CertFile:   firstEnv("EGRESS_TLS_CERT", "HANZO_ZAP_TLS_CERT"),
		KeyFile:    firstEnv("EGRESS_TLS_KEY", "HANZO_ZAP_TLS_KEY"),
		ServerName: firstEnv("EGRESS_TLS_SERVER_NAME", "ZAP_TLS_SERVER_NAME"),
	})
}

type egressRoundTripper struct {
	base    http.RoundTripper
	once    sync.Once
	pq      http.RoundTripper
	zapOnce sync.Once
	zap     *cloudzt.PurePQZAPTransport
}

func newCloudflareZAPTransport(dialZT func(context.Context, string) (net.Conn, error)) *cloudzt.PurePQZAPTransport {
	return cloudzt.NewPurePQZAPTransportWithOptions(cloudzt.PurePQZAPOptions{
		CertEnvs:       []string{"EGRESS_TLS_CERT", "HANZO_ZAP_TLS_CERT"},
		KeyEnvs:        []string{"EGRESS_TLS_KEY", "HANZO_ZAP_TLS_KEY"},
		CAEnvs:         []string{"EGRESS_TLS_CA", "HANZO_ZAP_TLS_CA"},
		ServerNameEnvs: []string{"EGRESS_TLS_SERVER_NAME", "ZAP_TLS_SERVER_NAME"},
		Getenv:         func(k string) string { return getenv(k) },
		DialZT:         dialZT,
	})
}

func newEgressRoundTripper(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return &egressRoundTripper{base: base}
}

func (e *egressRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req != nil && req.URL != nil && cloudzt.IsZapHTTPScheme(req.URL.Scheme) {
		return nil, fmt.Errorf("%w: scheme=%q", cloudzt.ErrZapHTTPForbidden, req.URL.Scheme)
	}
	if req != nil && req.URL != nil && isZAPScheme(req.URL.Scheme) {
		e.zapOnce.Do(func() {
			e.zap = newCloudflareZAPTransport(nil)
		})
		return e.zap.RoundTrip(req)
	}
	if req != nil && req.URL != nil && strings.EqualFold(req.URL.Scheme, "https") {
		e.once.Do(func() {
			if tlsCfg, err := egressHTTPTLSConfig(); err == nil && tlsCfg != nil {
				var tr *http.Transport
				if bt, ok := e.base.(*http.Transport); ok && bt != nil {
					tr = bt.Clone()
				} else {
					tr = egress.CloneTransport()
				}
				tr.TLSClientConfig = tlsCfg
				e.pq = tr
			}
		})
		if e.pq != nil {
			return e.pq.RoundTrip(req)
		}
	}
	if req != nil && req.URL != nil && strings.EqualFold(req.URL.Scheme, "http") && cloudzt.RequirePQ() {
		return nil, fmt.Errorf("%w: cloudflare egress refuses plaintext http:// when %s=true", cloudzt.ErrPQRequired, cloudzt.RequirePQEnv)
	}
	return e.base.RoundTrip(req)
}

func egressHTTPTLSConfig() (*tls.Config, error) {
	files, err := resolveEgressPQTLSFiles()
	if err != nil {
		return nil, fmt.Errorf("cloudflare egress: %w", err)
	}
	caFile, certFile, keyFile := files.CAFile, files.CertFile, files.KeyFile
	if caFile == "" && certFile == "" && keyFile == "" {
		return nil, nil
	}
	if (certFile == "") != (keyFile == "") {
		return nil, fmt.Errorf("cloudflare egress: EGRESS_TLS_CERT and EGRESS_TLS_KEY must both be set")
	}
	cfg := &tls.Config{
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
	}
	if caFile != "" {
		pemBytes, err := os.ReadFile(caFile)
		if err != nil {
			return nil, err
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("cloudflare egress: parse CA %q: no certificates found", caFile)
		}
		cfg.RootCAs = pool
	}
	if certFile != "" {
		pair, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, err
		}
		cfg.Certificates = []tls.Certificate{pair}
	}
	return transport.PurePQTLSConfig(cfg), nil
}
