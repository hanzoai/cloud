// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

// Package zt delegates Hanzo Cloud's Zero Trust (hanzozt) fabric dialing to
// the canonical standalone module hanzo.ai/fabric, wiring Cloud's IAM machine
// token source (sdk/iam.Machine) and egress-aware HTTP transport
// (sdk/egress.CloneTransport).
package zt

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	sdkzt "github.com/hanzozt/sdk-golang/zt"
	"golang.org/x/oauth2"

	"hanzo.ai/cloud/sdk/egress"
	"hanzo.ai/cloud/sdk/iam"
	"hanzo.ai/fabric"
)

func init() {
	fabric.SetTokenSourceProvider(iam.Machine)
	fabric.SetDefaultTransportClone(egress.CloneTransport)
}

// Suffix marks a hostname as a Hanzo Zero Trust fabric service name.
const Suffix = fabric.Suffix

// MeshInternalSNI is the shared CN/SAN on Hanzo's internal Pure-PQ ML-DSA-65
// mesh certificate bundle (Secret/hanzo-pq-zap-tls).
const MeshInternalSNI = fabric.MeshInternalSNI

// IsHost reports whether host addresses the Hanzo Zero Trust namespace.
func IsHost(host string) bool { return fabric.IsHost(host) }

// MeshServerName selects the TLS SNI/verification hostname for a dial target.
// When clientCert is the shared Pure-PQ mesh certificate (CN=hanzo-pq-zap.internal)
// and dialHost is a mesh/cluster target (not loopback), it defaults to
// MeshInternalSNI ("hanzo-pq-zap.internal") so workloads need zero *_SERVER_NAME
// env vars.
func MeshServerName(dialHost string, clientCert tls.Certificate) string {
	if sn := fabric.MeshServerName(dialHost, clientCert); sn != "" && sn != dialHost {
		return sn
	}
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(dialHost), "."))
	if h == "" {
		return DefaultPQTLSServerName
	}
	if h != "localhost" && h != "127.0.0.1" && h != "::1" && len(clientCert.Certificate) > 0 {
		if leaf, err := x509.ParseCertificate(clientCert.Certificate[0]); err == nil && leaf.Subject.CommonName == MeshInternalSNI {
			return MeshInternalSNI
		}
	}
	return dialHost
}

// ServiceName extracts the logical hanzozt service name from an endpoint or host.
func ServiceName(endpoint string) (string, bool) { return fabric.ServiceName(endpoint) }

// NormalizeURL rewrites any ZT endpoint into a canonical "<svc>.zt" URL or
// host:port. Port-less zap:// (and cutover zap+*://) URLs default to
// DefaultZAPPort ("9999", HIP-0114) when defaultPort is empty, while preserving
// any explicit :port verbatim.
func NormalizeURL(raw, defaultScheme, defaultPort string) (normalized, service string, isZT bool) {
	if defaultPort == "" {
		trimmed := strings.TrimSpace(raw)
		if idx := strings.Index(trimmed, "://"); idx > 0 {
			if IsZAPScheme(trimmed[:idx]) {
				defaultPort = DefaultZAPPort
			}
		} else if IsZAPScheme(defaultScheme) {
			defaultPort = DefaultZAPPort
		}
	}
	return fabric.NormalizeURL(raw, defaultScheme, defaultPort)
}

// ParseLogicalService parses a bare logical service label.
func ParseLogicalService(raw string) (string, bool) { return fabric.ParseLogicalService(raw) }

// Context returns the cloud's authenticated fabric context.
func Context() (sdkzt.Context, error) { return fabric.Context() }

// Open builds a fabric context on the controller at base.
func Open(base string, src oauth2.TokenSource, roots *x509.CertPool) (sdkzt.Context, error) {
	return fabric.Open(base, src, roots)
}

// lastResetNs rate-limits fabric.Reset() during ZT controller/router rollouts
// so concurrent callers share a single reconnect instead of thrashing.
var lastResetNs atomic.Int64

const resetCooldown = 2 * time.Second

// isBrokenFabricErr reports whether a ZT dial error indicates that the
// underlying edge router channel was reset (e.g. during a deploy/zt rollout)
// rather than an invalid API session (which fabric.DialContext already retries
// once on its own).
func isBrokenFabricErr(err error) bool {
	if err == nil || fabric.IsInvalidSessionErr(err) {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no edge routers available") ||
		strings.Contains(msg, "edge router") ||
		strings.Contains(msg, "channel closed") ||
		strings.Contains(msg, "failed to create network session") ||
		strings.Contains(msg, "unable to dial service") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "eof")
}

func resetOnceForRollout() {
	now := time.Now().UnixNano()
	prev := lastResetNs.Load()
	if now-prev < int64(resetCooldown) {
		return
	}
	if lastResetNs.CompareAndSwap(prev, now) {
		fabric.Reset()
	}
}

// DialContext dials a logical hanzozt service name over the fabric,
// transparently recovering from stale sessions or edge-router disconnects
// (e.g. during deploy/zt rollouts) without crashing the host process.
func DialContext(ctx context.Context, service string) (net.Conn, error) {
	conn, err := fabric.DialContext(ctx, service)
	if err == nil || ctx.Err() != nil || !isBrokenFabricErr(err) {
		return conn, err
	}
	resetOnceForRollout()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return fabric.DialContext(ctx, service)
}

// DialAddr dials a "<service>.zt[:port]" (or zap://<service>.zt[:port]) address
// over the fabric.
func DialAddr(ctx context.Context, network string, addr string) (net.Conn, error) {
	if strings.Contains(addr, "://") {
		if h, p, err := ResolveZAPTarget(addr); err == nil {
			addr = net.JoinHostPort(h, p)
		}
	}
	return fabric.DialAddr(ctx, network, addr)
}

// HTTPClient returns a timed-out *http.Client using the ZT- and Pure-PQ-ZAP-aware transport.
func HTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = egress.DefaultTimeout
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: HTTPTransport(nil),
	}
}

// HTTPTransport returns an *http.Transport whose DialContext routes *.zt and
// zt://<service> over the hanzozt fabric and whose protocol table routes
// zap:// (and fleet cutover zap+*:// aliases) over Pure-PQ mTLS 1.3 ZAP.
func HTTPTransport(base *http.Transport) *http.Transport {
	tr := fabric.HTTPTransport(base)
	registerZAPProtocols(tr, defaultPurePQZAP)
	return tr
}
