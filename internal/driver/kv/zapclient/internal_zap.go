// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package zapclient

import (
	"net"
	"net/url"
	"os"
	"strings"

	cloudzt "hanzo.ai/cloud/sdk/zt"
)

const envKVZAPURL = "KV_ZAP_URL"

// InternalZAPEndpoint promotes explicit Hanzo KV ZAP targets (zap*:// schemes,
// explicit ZAP port :9653, embedded hanzod Quasar ZapDB KV :9182 / hanzod.zt,
// and explicit kv-zap.* / zt://kv-zap service names) to a Pure-PQ mTLS 1.3 ZAP
// URL (zap+pq://...:9182 or zap+pq://...:9653).
//
// Plain RESP endpoints on RESP ports (e.g. kv://kv-ha.hanzo.svc.cluster.local:6381,
// kv://kv.hanzo.svc.cluster.local:6380, kv://127.0.0.1:6379) return ("", false)
// because live sts/kv serves RESP on :6380 (proxied via kv-ha:6381) and does
// not yet expose a Pure-PQ ZAP listener on :9653; silently rewriting :6380/:6381
// to :9653 would break live KV connectivity. Plaintext RESP still fails closed
// under HANZO_ZAP_REQUIRE_PQ=true via pq.EnforceTLS / cloudzt.RequirePQ.
// Operators switching to KV ZAP set KV_ZAP_URL or a zap+pq:// / :9182 / :9653 KV_URL.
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
		parsed, err := url.Parse("kv://" + s)
		if err != nil || parsed.Hostname() == "" {
			return "", false
		}
		u = parsed
	}

	targetHost, targetPort, ok := canonicalInternalKVHost(s, u.Hostname(), u.Port())
	if !ok {
		return "", false
	}

	out := &url.URL{
		Scheme: "zap+pq",
		User:   u.User,
		Host:   net.JoinHostPort(targetHost, targetPort),
		Path:   u.Path,
	}
	if sn := strings.TrimSpace(u.Query().Get("server_name")); sn != "" {
		q := url.Values{}
		q.Set("server_name", sn)
		out.RawQuery = q.Encode()
	}
	return out.String(), true
}

func isEmbeddedHanzodHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	return h == "hanzod" || h == "hanzod.zt"
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func canonicalInternalKVHost(raw, host, port string) (string, string, bool) {
	if svc, ok := cloudzt.ServiceName(raw); ok {
		switch strings.ToLower(strings.TrimSpace(svc)) {
		case "kv-zap":
			return "kv-zap.zt", zapKVDefaultPort, true
		case "hanzod":
			p := port
			if p == "" {
				p = zapKVEmbeddedPort
			}
			return "hanzod.zt", p, true
		}
	}
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return "", "", false
	}
	switch h {
	case "kv-zap.zt":
		return "kv-zap.zt", zapKVDefaultPort, true
	case "kv-zap.hanzo.svc",
		"kv-zap.hanzo.svc.cluster.local":
		return h, zapKVDefaultPort, true
	case "hanzod.zt":
		p := port
		if p == "" {
			p = zapKVEmbeddedPort
		}
		return "hanzod.zt", p, true
	}
	switch port {
	case zapKVEmbeddedPort:
		return h, zapKVEmbeddedPort, true
	case zapKVDefaultPort:
		return h, zapKVDefaultPort, true
	}
	return "", "", false
}

// ResolveEndpoint checks KV_ZAP_URL first, then promotes internal Hanzo KV
// endpoints in raw to Pure-PQ ZAP (:9653).
func ResolveEndpoint(raw string) (effective string, isZAP bool) {
	if z := strings.TrimSpace(os.Getenv(envKVZAPURL)); z != "" {
		if promoted, ok := InternalZAPEndpoint(z); ok {
			return promoted, true
		}
		if !strings.Contains(z, "://") {
			if _, _, err := net.SplitHostPort(z); err != nil {
				z = net.JoinHostPort(z, zapKVDefaultPort)
			}
			return "zap+pq://" + z, true
		}
		return z, IsZAPURL(z)
	}
	if promoted, ok := InternalZAPEndpoint(raw); ok {
		return promoted, true
	}
	return strings.TrimSpace(raw), false
}
