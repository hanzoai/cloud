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

// InternalZAPEndpoint promotes internal Hanzo KV addresses (both *.zt fabric
// targets like kv.zt / zt://kv / kv+zt://kv and in-cluster K8s services like
// kv.hanzo.svc:6379 / kv.hanzo.svc.cluster.local:6379 / valkey.hanzo.svc, plus
// explicit ZAP port :9653) to a Pure-PQ mTLS 1.3 ZAP URL (zap+pq://...:9653).
//
// Loopback / local dev addresses on non-ZAP ports (e.g. kv://127.0.0.1:6379,
// redis://localhost:6379) and external BYO Redis/Valkey hosts return ("", false)
// so local development and unit test fixtures continue using RESP cleanly.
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

	targetHost, ok := canonicalInternalKVHost(s, u.Hostname(), u.Port())
	if !ok {
		return "", false
	}

	out := &url.URL{
		Scheme: "zap+pq",
		User:   u.User,
		Host:   net.JoinHostPort(targetHost, zapKVDefaultPort),
		Path:   u.Path,
	}
	if sn := strings.TrimSpace(u.Query().Get("server_name")); sn != "" {
		q := url.Values{}
		q.Set("server_name", sn)
		out.RawQuery = q.Encode()
	}
	return out.String(), true
}

func canonicalInternalKVHost(raw, host, port string) (string, bool) {
	if svc, ok := cloudzt.ServiceName(raw); ok {
		switch strings.ToLower(strings.TrimSpace(svc)) {
		case "kv", "kv-zap", "kv-ha":
			return "kv.zt", true
		}
	}
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return "", false
	}
	switch h {
	case "kv.zt", "kv-zap.zt", "kv-ha.zt":
		return "kv.zt", true
	case "kv.hanzo.svc",
		"kv.hanzo.svc.cluster.local",
		"kv-ha.hanzo.svc",
		"kv-ha.hanzo.svc.cluster.local",
		"valkey.hanzo.svc",
		"valkey.hanzo.svc.cluster.local":
		return h, true
	}
	if port == zapKVDefaultPort {
		return h, true
	}
	return "", false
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
