// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package datastore

import (
	"net"
	"net/url"
	"os"
	"strings"

	cloudzt "hanzo.ai/cloud/sdk/zt"
)

const (
	envAuditZAPAddr = "CLOUD_AUDIT_DATASTORE_ZAP_ADDR"
	envDSZAPAddr    = "DATASTORE_ZAP_ADDR"
	envDSZAPURL     = "DATASTORE_ZAP_URL"
)

// InternalZAPEndpoint promotes internal Hanzo Datastore addresses (both *.zt
// Zero-Trust fabric names like datastore-zap.zt / datastore.zt /
// datastore-http.zt / zt://datastore and in-cluster K8s services like
// datastore:9440 or datastore.hanzo.svc.cluster.local:9010, plus explicit ZAP
// port :9996) to a Pure-PQ mTLS 1.3 ZAP URL (zap+pq://...:9996).
//
// Loopback / local dev addresses on non-ZAP ports (e.g. 127.0.0.1:9000,
// http://127.0.0.1:8123) and external BYO ClickHouse hosts return ("", false)
// so local development and unit test fixtures remain unaffected.
func InternalZAPEndpoint(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	if IsZAPURL(s) {
		return s, true
	}

	var u *url.URL
	if strings.Contains(s, "://") {
		parsed, err := url.Parse(s)
		if err != nil || parsed.Hostname() == "" {
			return "", false
		}
		u = parsed
	} else {
		parsed, err := url.Parse("tcp://" + s)
		if err != nil || parsed.Hostname() == "" {
			return "", false
		}
		u = parsed
	}

	targetHost, ok := canonicalInternalDSHost(s, u.Hostname(), u.Port())
	if !ok {
		return "", false
	}

	out := &url.URL{
		Scheme: "zap+pq",
		User:   u.User,
		Host:   net.JoinHostPort(targetHost, zapDSDefaultPort),
		Path:   u.Path,
	}
	q := u.Query()
	keep := url.Values{}
	for _, k := range []string{"username", "password", "token", "database", "server_name"} {
		if v := strings.TrimSpace(q.Get(k)); v != "" {
			keep.Set(k, v)
		}
	}
	if sn := strings.TrimSpace(q.Get("tls_server_name")); sn != "" && keep.Get("server_name") == "" {
		keep.Set("server_name", sn)
	}
	out.RawQuery = keep.Encode()
	return out.String(), true
}

// canonicalInternalDSHost reports whether (raw, host, port) targets an internal
// Hanzo Datastore instance (or explicit ZAP port :9996) and returns the target
// host to dial on :9996.
//
// Over Zero Trust, zt-registry maps `datastore.zt` to native TCP :9010 and
// `datastore-zap.zt` to Pure-PQ ZAP :9996, so ZT datastore names promote to
// `datastore-zap.zt`.
func canonicalInternalDSHost(raw, host, port string) (string, bool) {
	if svc, ok := cloudzt.ServiceName(raw); ok {
		switch strings.ToLower(strings.TrimSpace(svc)) {
		case "datastore", "datastore-http", "datastore-zap":
			return "datastore-zap.zt", true
		}
	}

	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return "", false
	}
	switch h {
	case "datastore.zt", "datastore-http.zt", "datastore-zap.zt":
		return "datastore-zap.zt", true
	case "datastore",
		"datastore-headless",
		"datastore.hanzo.svc",
		"datastore.hanzo.svc.cluster.local",
		"datastore-headless.hanzo.svc",
		"datastore-headless.hanzo.svc.cluster.local":
		return h, true
	}
	if strings.HasSuffix(h, ".datastore-headless.hanzo.svc") ||
		strings.HasSuffix(h, ".datastore-headless.hanzo.svc.cluster.local") {
		return h, true
	}
	if port == zapDSDefaultPort {
		return h, true
	}
	return "", false
}

// normalizeExplicitZAPAddr ensures an explicit *_ZAP_ADDR override carries a
// Pure-PQ ZAP scheme (defaulting bare host[:port] to zap+pq://host:9996).
func normalizeExplicitZAPAddr(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if IsZAPURL(s) {
		return s
	}
	if promoted, ok := InternalZAPEndpoint(s); ok {
		return promoted
	}
	if strings.Contains(s, "://") {
		return s
	}
	if _, _, err := net.SplitHostPort(s); err != nil {
		s = net.JoinHostPort(s, zapDSDefaultPort)
	}
	return "zap+pq://" + s
}

// ResolveAuditEndpoint resolves the effective address for the audit OLAP mirror.
// CLOUD_AUDIT_DATASTORE_ZAP_ADDR takes precedence; otherwise internal Hanzo
// Datastore addresses (e.g. tcps://datastore:9440,
// datastore.hanzo.svc.cluster.local:9010, datastore-zap.zt:9996) are promoted
// to Pure-PQ ZAP (:9996) by default.
func ResolveAuditEndpoint(raw string) (effective string, isZAP bool) {
	if z := strings.TrimSpace(os.Getenv(envAuditZAPAddr)); z != "" {
		eff := normalizeExplicitZAPAddr(z)
		return eff, IsZAPURL(eff)
	}
	if promoted, ok := InternalZAPEndpoint(raw); ok {
		return promoted, true
	}
	return strings.TrimSpace(raw), false
}

// ExplicitZAPAddr returns DATASTORE_ZAP_ADDR or DATASTORE_ZAP_URL normalized as
// a Pure-PQ ZAP URL when configured.
func ExplicitZAPAddr() string {
	for _, k := range []string{envDSZAPAddr, envDSZAPURL} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return normalizeExplicitZAPAddr(v)
		}
	}
	return ""
}

// IsQueryIDEmptyErr reports whether a Datastore ZAP server rejected an RPC
// because its Cap'n Proto executor omitted a ClickHouse query_id (Code 49).
func IsQueryIDEmptyErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "Query id cannot be empty")
}
