package bus

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/env"
	cloudzt "hanzo.ai/cloud/sdk/zt"
	zaptransport "zap-proto.io/go/transport"
)

const (
	envZAPTLSCert               = "HANZO_ZAP_TLS_CERT"
	envZAPTLSKey                = "HANZO_ZAP_TLS_KEY"
	envZAPTLSCA                 = "HANZO_ZAP_TLS_CA"
	envPQTLSDIR                 = "HANZO_PQ_TLS_DIR"
	envZAPRequirePQ             = "HANZO_ZAP_REQUIRE_PQ"
	envPubSubTLSServerName      = "PUBSUB_TLS_SERVER_NAME"
	envCloudPubSubTLSServerName = "CLOUD_PUBSUB_TLS_SERVER_NAME"
	envPubSubPQTLS              = "PUBSUB_PQ_TLS"
	envCloudPubSubPQTLS         = "CLOUD_PUBSUB_PQ_TLS"
)

// pqCurves enforces 100% pure post-quantum TLS 1.3 key exchange (FIPS 203
// ML-KEM-1024 only; zero hybrid X25519MLKEM768 and zero classical fallback).
var pqCurves = []tls.CurveID{
	tls.MLKEM1024,
}

// IsPQCurve reports whether c is the approved pure post-quantum TLS 1.3 key exchange.
func IsPQCurve(c tls.CurveID) bool {
	return c == tls.MLKEM1024
}

// URLRequiresTLS reports whether rawURL (which may be a comma-separated list of
// PubSub URLs) requests Pure-PQ TLS or ZAP transport (zap://, zaps://,
// pubsub+pq://, pubsub+tls://, zap+pq://, zap+native+pq://, zap+purepq://,
// tls://, wss://, zt://).
func URLRequiresTLS(rawURL string) bool {
	for _, part := range strings.Split(rawURL, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		u, err := url.Parse(part)
		if err != nil {
			continue
		}
		switch strings.ToLower(u.Scheme) {
		case "zap", "zaps", "tls", "pubsub+pq", "pubsub+tls", "pubsub+zt", "pubsub+pq+zt",
			"zap+pq", "zap+native", "zap+native+pq", "zap+purepq", "zap+zt", "zap+pq+zt",
			"zap+purepq+zt", "zap+native+pq+zt",
			"nats+tls", "wss", "zt":
			return true
		}
	}
	return false
}

// IsZAPNativeURL reports whether rawURL addresses a native Pure-PQ ZAP endpoint
// (canonical zap://, plus fleet cutover aliases zap+pq://, zap+native+pq://,
// zap+purepq://, zaps://, zap+zt://, zap+pq+zt://).
func IsZAPNativeURL(rawURL string) bool {
	for _, part := range strings.Split(rawURL, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		u, err := url.Parse(part)
		if err != nil {
			continue
		}
		switch strings.ToLower(u.Scheme) {
		case "zap", "zaps", "zap+pq", "zap+native", "zap+native+pq", "zap+purepq",
			"zap+zt", "zap+pq+zt", "zap+purepq+zt", "zap+native+pq+zt":
			return true
		}
	}
	return false
}

// NormalizeDialURL rewrites PubSub/ZAP schemes (zap://, pubsub+pq://,
// pubsub+tls://, zap+pq://, zap+native+pq://, zap+purepq://) into
// driver-compatible tls:// / zt:// URLs while preserving credentials, host,
// port, and query parameters.
func NormalizeDialURL(rawURL string) string {
	return cloudzt.NormalizePubSubURL(rawURL)
}

// HasPQTLSFiles reports whether a complete, readable Pure-PQ mTLS 1.3 bundle
// (ca.crt, tls.crt, tls.key) is configured via env vars or the canonical
// Pure-PQ TLS directory.
func HasPQTLSFiles() bool {
	resolved, err := cloudzt.ResolvePQTLSFiles(cloudzt.PQTLSFiles{})
	if err != nil {
		return false
	}
	if resolved.CertFile == "" || resolved.KeyFile == "" || resolved.CAFile == "" {
		return false
	}
	return isReadableFile(resolved.CertFile) &&
		isReadableFile(resolved.KeyFile) &&
		isReadableFile(resolved.CAFile)
}

func isReadableFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}

func pqDefaultEnabled() bool {
	if raw := env.First(envPubSubPQTLS, envCloudPubSubPQTLS); raw != "" {
		switch strings.ToLower(raw) {
		case "1", "true", "yes", "on":
			return true
		case "0", "false", "no", "off":
			return false
		}
	}
	if env.Bool(envZAPRequirePQ, false) || env.ZAPOnly() {
		return true
	}
	return HasPQTLSFiles()
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.Trim(strings.TrimSpace(host), "[]"), "."))
	if h == "" {
		return false
	}
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func redactPart(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	return u.Redacted()
}

// ValidateURL enforces fail-closed Pure-PQ transport policy on rawURL. When
// HANZO_ZAP_REQUIRE_PQ=true or CLOUD_ZAP_ONLY=true / HANZO_ZAP_ONLY=true is
// set, any non-loopback plaintext PubSub URL (pubsub://, nats://, ws://, or
// bare non-loopback host) is refused.
func ValidateURL(rawURL string) error {
	for _, part := range strings.Split(rawURL, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if u, err := url.Parse(part); err == nil && cloudzt.IsZapHTTPScheme(u.Scheme) {
			return fmt.Errorf("bus pq-tls: %w: scheme=%q", cloudzt.ErrZapHTTPForbidden, u.Scheme)
		}
	}
	if !env.Bool(envZAPRequirePQ, false) && !env.ZAPOnly() {
		return nil
	}
	for _, part := range strings.Split(rawURL, ",") {
		part = strings.TrimSpace(part)
		if part == "" || URLRequiresTLS(part) {
			continue
		}
		parseTarget := part
		if !strings.Contains(parseTarget, "://") {
			parseTarget = "pubsub://" + parseTarget
		}
		u, err := url.Parse(parseTarget)
		if err != nil {
			return fmt.Errorf("bus pq-tls: malformed pubsub URL %q: %w", redactPart(part), err)
		}
		host := u.Hostname()
		if !isLoopbackHost(host) {
			return fmt.Errorf("bus pq-tls: plaintext pubsub URL %q to non-loopback host %q is forbidden when %s or %s is enabled (use zap:// or pubsub+pq://): %w",
				redactPart(part), host, envZAPRequirePQ, env.CloudZAPOnlyEnv, cloudzt.ErrPQRequired)
		}
	}
	return nil
}

// TLSConfig builds a Pure-PQ TLS 1.3 *tls.Config for dialing PubSub when
// rawURL uses a PQ/TLS scheme (zap://, pubsub+pq://, pubsub+tls://, zap+pq://,
// zap+native+pq://, zap+purepq://, tls://, wss://, zt://) or
// HANZO_ZAP_REQUIRE_PQ is true.
//
// Non-loopback plaintext URLs fail closed when HANZO_ZAP_REQUIRE_PQ=true or
// CLOUD_ZAP_ONLY=true / HANZO_ZAP_ONLY=true.
//
// It loads CA and optional client mTLS certs from HANZO_ZAP_TLS_CA,
// HANZO_ZAP_TLS_CERT, and HANZO_ZAP_TLS_KEY (falling back to
// HANZO_PQ_TLS_DIR and canonical /etc/hanzo/pq-zap-tls/{ca.crt,tls.crt,tls.key}).
// ServerName resolves from PUBSUB_TLS_SERVER_NAME, CLOUD_PUBSUB_TLS_SERVER_NAME,
// HANZO_ZAP_TLS_SERVER_NAME, or ZAP_TLS_SERVER_NAME, defaulting to canonical
// "hanzo-pq-zap.internal" while keeping full certificate verification. Partial
// cert/key configuration or non-ML-DSA (e.g. P-256) certificates fail closed.
// Plaintext loopback URLs return (nil, nil) when HANZO_ZAP_REQUIRE_PQ is not true.
func TLSConfig(rawURL string) (*tls.Config, error) {
	if err := ValidateURL(rawURL); err != nil {
		return nil, err
	}
	requirePQ := env.Bool(envZAPRequirePQ, false)
	if !URLRequiresTLS(rawURL) && !requirePQ {
		return nil, nil
	}

	certFile, keyFile, caFile, err := resolveTLSEnvPaths()
	if err != nil {
		return nil, err
	}

	serverName := env.First(
		envPubSubTLSServerName,
		envCloudPubSubTLSServerName,
		"HANZO_ZAP_TLS_SERVER_NAME",
		"ZAP_TLS_SERVER_NAME",
	)
	if serverName == "" {
		serverName = cloudzt.DefaultPQTLSServerName
	}

	cfg := &tls.Config{
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
		NextProtos:             nil,
		CurvePreferences:       append([]tls.CurveID(nil), pqCurves...),
		ServerName:             serverName,
	}

	if caFile != "" {
		caPEM, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("bus pq-tls: read CA %s: %w", caFile, err)
		}
		if err := verifyMLDSAPEM(caPEM, caFile); err != nil {
			return nil, err
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, fmt.Errorf("bus pq-tls: no certificates parsed from CA %s", caFile)
		}
		cfg.RootCAs = pool
	}

	if certFile != "" || keyFile != "" {
		if certFile == "" || keyFile == "" {
			return nil, fmt.Errorf("bus pq-tls: partial client cert config (%s=%t %s=%t)",
				envZAPTLSCert, certFile != "", envZAPTLSKey, keyFile != "")
		}
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, fmt.Errorf("bus pq-tls: load client keypair (%s, %s): %w", certFile, keyFile, err)
		}
		for i, der := range cert.Certificate {
			parsed, perr := x509.ParseCertificate(der)
			if perr != nil {
				return nil, fmt.Errorf("bus pq-tls: parse client cert[%d]: %w", i, perr)
			}
			if verr := cloudzt.VerifyMLDSACert(parsed); verr != nil {
				return nil, fmt.Errorf("bus pq-tls: client cert[%d]: %w", i, verr)
			}
		}
		cfg.Certificates = []tls.Certificate{cert}
	}

	// Enforce 100% Pure-PQ TLS 1.3 (MLKEM1024 + FIPS 204 ML-DSA certificates only).
	return zaptransport.PurePQTLSConfig(cfg), nil
}

func verifyMLDSAPEM(caPEM []byte, caFile string) error {
	rest := caPEM
	found := 0
	for len(rest) > 0 {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		parsed, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return fmt.Errorf("bus pq-tls: parse CA %s[%d]: %w", caFile, found, err)
		}
		if err := cloudzt.VerifyMLDSACert(parsed); err != nil {
			return fmt.Errorf("bus pq-tls: CA %s[%d]: %w", caFile, found, err)
		}
		found++
	}
	if found == 0 {
		return fmt.Errorf("bus pq-tls: no certificates parsed from CA %s", caFile)
	}
	return nil
}

func resolveDialTarget(first string, tlsCfg *tls.Config) (host, port string, ztDialer cloudzt.CustomDialer, err error) {
	dialURL, ztDialer := cloudzt.PreparePubSubURL(first, tlsCfg)
	if !strings.Contains(dialURL, "://") {
		dialURL = "pubsub://" + dialURL
	}
	u, err := url.Parse(dialURL)
	if err != nil {
		return "", "", nil, fmt.Errorf("bus dial: parse %q: %w", redactPart(first), err)
	}
	host = u.Hostname()
	port = u.Port()
	if port == "" {
		if IsZAPNativeURL(first) {
			port = cloudzt.DefaultZAPPort
		} else {
			port = strconv.Itoa(defaultPort)
		}
	}
	return host, port, ztDialer, nil
}

// Dial establishes a transport connection to rawURL (supporting canonical
// zap://, plus pubsub+pq://, pubsub+tls://, zap+pq://, zap+native+pq://,
// zap+purepq://, tls://, zt://, and local pubsub://), enforcing Pure-PQ TLS 1.3
// (MLKEM1024 + ML-DSA-65, NextProtos: nil) and failing closed on forbidden
// non-loopback plaintext URLs. Port-less zap:// (and cutover zap+*://) URLs
// default to canonical port 9999 (HIP-0114) while preserving explicit :port.
func Dial(ctx context.Context, rawURL string) (net.Conn, error) {
	if strings.TrimSpace(rawURL) == "" {
		rawURL = URL()
	}
	if err := ValidateURL(rawURL); err != nil {
		return nil, err
	}
	first := strings.TrimSpace(strings.Split(rawURL, ",")[0])
	tlsCfg, err := TLSConfig(first)
	if err != nil {
		return nil, err
	}
	host, port, ztDialer, err := resolveDialTarget(first, tlsCfg)
	if err != nil {
		return nil, err
	}
	addr := net.JoinHostPort(host, port)

	var rawConn net.Conn
	if ztDialer != nil {
		rawConn, err = ztDialer.Dial("tcp", addr)
	} else {
		d := &net.Dialer{Timeout: 5 * time.Second}
		rawConn, err = d.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return nil, fmt.Errorf("bus dial %s: %w", redactPart(first), err)
	}
	if tlsCfg == nil {
		return rawConn, nil
	}
	cfg := tlsCfg.Clone()
	if cfg.ServerName == "" {
		cfg.ServerName = host
	}
	tlsConn := tls.Client(rawConn, cfg)
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		_ = rawConn.Close()
		return nil, fmt.Errorf("bus pq-tls handshake %s: %w", redactPart(first), err)
	}
	return tlsConn, nil
}

func resolveTLSEnvPaths() (certFile, keyFile, caFile string, err error) {
	resolved, err := cloudzt.ResolvePQTLSFiles(cloudzt.PQTLSFiles{})
	if err != nil {
		return "", "", "", fmt.Errorf("bus pq-tls: %w", err)
	}
	return resolved.CertFile, resolved.KeyFile, resolved.CAFile, nil
}
