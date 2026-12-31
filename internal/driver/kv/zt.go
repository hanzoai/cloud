// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package kv

import (
	"context"
	"net"
	"strings"

	kvc "github.com/hanzokv/go/v9"

	cloudzt "hanzo.ai/cloud/sdk/zt"
)

// ztDialFunc can be overridden in unit tests; production always uses cloudzt.DialContext.
var ztDialFunc = cloudzt.DialContext

// normalizeKVURL normalizes rawURL for kvc.ParseURL while preserving Pure-PQ
// ZAP schemes (zap+pq://, zap+purepq://, zap://) and embedded hanzod :9182
// ports verbatim without rewriting them to kv:// or :6381.
func normalizeKVURL(rawURL string) (norm, svc string, isZT bool) {
	trimmed := strings.TrimSpace(rawURL)
	defaultScheme := "kv"
	defaultPort := "6381"
	if IsZAPURL(trimmed) {
		defaultScheme = "zap+pq"
		defaultPort = "9653"
		if s, ok := cloudzt.ServiceName(trimmed); ok && strings.EqualFold(s, "hanzod") {
			defaultPort = "9182"
		}
	}
	return cloudzt.NormalizeURL(trimmed, defaultScheme, defaultPort)
}

// parseKVURL parses rawURL into *kvc.Options and wires the canonical hanzozt
// fabric dialer whenever rawURL targets a *.zt host or zt:// / kv+zt:// /
// kvs+zt:// / zap*://*.zt scheme.
func parseKVURL(rawURL string) (*kvc.Options, error) {
	norm, svc, isZT := normalizeKVURL(rawURL)
	opt, err := kvc.ParseURL(norm)
	if err != nil {
		return nil, err
	}
	if isZT {
		dialFn := ztDialFunc
		opt.Dialer = func(ctx context.Context, _, addr string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				host = addr
			}
			if cloudzt.IsHost(host) {
				return dialFn(ctx, host)
			}
			return dialFn(ctx, svc)
		}
	}
	return opt, nil
}
