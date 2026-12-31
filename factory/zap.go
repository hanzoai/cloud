// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package factory

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"

	cloudzt "hanzo.ai/cloud/sdk/zt"
)

const (
	// ZAPEndpointEnv configures the internal Pure-PQ mTLS 1.3 ZAP endpoint
	// (e.g. "zap+pq://git.hanzo.svc.cluster.local:9653") for Hanzo Factory
	// while keeping its public origin (Host, Origin, and IAM audience)
	// unchanged. When unset and Hanzo Factory host is HTTPS, standard HTTPS is used.
	ZAPEndpointEnv = "CLOUD_FORGE_ZAP_ENDPOINT"
)

// defaultZAPTransport is shared across Factory clients in this process so
// periodic IAM JWT rotations reuse warm pooled Pure-PQ mTLS 1.3 connections
// and cached *tls.Config instances with zero re-handshakes.
var defaultZAPTransport = NewPurePQZAPTransport()

// isZAPScheme reports whether scheme targets a Pure Native Binary PQ ZAP
// endpoint. Legacy ZAP-HTTP/1.0 schemes are always rejected fail-closed.
func isZAPScheme(scheme string) bool {
	return cloudzt.IsZAPScheme(scheme)
}

// parseZAPEndpoint validates an explicit Pure Native Binary PQ ZAP endpoint URL
// (zap+native+pq://, zap+pq://, zap+purepq://, zap://, zaps://, ...) and returns
// its host:port dial target. Legacy zap-http*:// and non-ZAP schemes (including
// http:// and https://) are rejected fail-closed.
func parseZAPEndpoint(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("factory zap: empty endpoint")
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("factory zap: bad endpoint %q: %w", raw, err)
	}
	if cloudzt.IsZapHTTPScheme(u.Scheme) {
		return "", fmt.Errorf("factory zap: %w: scheme=%q", cloudzt.ErrZapHTTPForbidden, u.Scheme)
	}
	if !isZAPScheme(u.Scheme) {
		return "", fmt.Errorf("factory zap: refusing non-ZAP endpoint scheme %q (want zap+native+pq:// or zap+pq://)", u.Scheme)
	}
	if u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("factory zap: endpoint %q must be scheme://host:port", raw)
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil || host == "" || port == "" {
		return "", fmt.Errorf("factory zap: endpoint %q must include host:port", raw)
	}
	return u.Host, nil
}

// PurePQZAPTransport is a pooled http.RoundTripper carrying Factory API and
// readiness requests over Pure Native Binary PQ ZAP (0x82/0x83/0x84,
// NextProtos nil) on Strict Pure-PQ mTLS 1.3 (ML-KEM-1024 + FIPS 204 ML-DSA-65).
//
// Security is unconditional: classical TLS, hybrid downgrade, NIST P-256,
// non-ML-DSA certificates, plaintext, and legacy ZAP-HTTP/1.0 are rejected
// fail-closed.
type PurePQZAPTransport struct {
	inner *cloudzt.PurePQZAPTransport
}

// NewPurePQZAPTransport returns a pooled Pure Native Binary PQ ZAP RoundTripper
// loading client credentials from FORGE_ZAP_TLS_{CERT,KEY,CA}, falling back to
// HANZO_ZAP_TLS_{CERT,KEY,CA}, HANZO_PQ_TLS_DIR, and canonical
// /etc/hanzo/pq-zap-tls.
func NewPurePQZAPTransport() *PurePQZAPTransport {
	return &PurePQZAPTransport{
		inner: cloudzt.NewPurePQZAPTransportWithOptions(cloudzt.PurePQZAPOptions{
			CertEnvs:       []string{"FORGE_ZAP_TLS_CERT", "HANZO_ZAP_TLS_CERT"},
			KeyEnvs:        []string{"FORGE_ZAP_TLS_KEY", "HANZO_ZAP_TLS_KEY"},
			CAEnvs:         []string{"FORGE_ZAP_TLS_CA", "HANZO_ZAP_TLS_CA"},
			ServerNameEnvs: []string{"FORGE_ZAP_TLS_SERVER_NAME", "ZAP_TLS_SERVER_NAME"},
		}),
	}
}

func newPurePQZAPTransportWithTLS(cfg *tls.Config) *PurePQZAPTransport {
	return &PurePQZAPTransport{
		inner: cloudzt.NewPurePQZAPTransportWithOptions(cloudzt.PurePQZAPOptions{
			TLSConfig: cfg,
		}),
	}
}

// NewZAPProbeTransport makes a Pure Native Binary PQ ZAP client for a local
// readiness check. Uses only the workload's identity and peer name, never
// credentials or server names selected for an external Factory target.
func NewZAPProbeTransport() *PurePQZAPTransport {
	return &PurePQZAPTransport{
		inner: cloudzt.NewPurePQZAPTransportWithOptions(cloudzt.PurePQZAPOptions{
			CertEnvs:          []string{"HANZO_ZAP_TLS_CERT"},
			KeyEnvs:           []string{"HANZO_ZAP_TLS_KEY"},
			CAEnvs:            []string{"HANZO_ZAP_TLS_CA"},
			ServerNameEnvs:    []string{"ZAP_TLS_SERVER_NAME"},
			DefaultServerName: cloudzt.DefaultPQTLSServerName,
		}),
	}
}

// forTarget returns an http.RoundTripper that dials targetAddr over Pure Native
// Binary PQ ZAP while preserving the caller's original request Host and URI.
func (z *PurePQZAPTransport) forTarget(targetAddr string) http.RoundTripper {
	return z.inner.ForTarget(targetAddr)
}

// RoundTrip executes req over a pooled Pure Native Binary PQ ZAP connection to
// req.URL.Host.
func (z *PurePQZAPTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return z.inner.RoundTrip(req)
}

// CloseIdleConnections closes all idle pooled ZAP connections across targets.
func (z *PurePQZAPTransport) CloseIdleConnections() {
	z.inner.CloseIdleConnections()
}

// Close tears down all pooled connections and clears cached TLS configs.
func (z *PurePQZAPTransport) Close() error {
	return z.inner.Close()
}

func (z *PurePQZAPTransport) tlsLoads() int64 {
	return z.inner.TLSLoads()
}
