// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package zt

import (
	"context"
	"crypto/tls"
	"net"
	neturl "net/url"
	"strings"

	"hanzo.ai/fabric"
)

// CustomDialer matches the Dial(network, address) interface accepted by
// pubsub-go clients.
type CustomDialer = fabric.CustomDialer

// SetPubSubDialerForTest overrides the hanzozt dialer used by PreparePubSubURL
// and returns a restore function.
func SetPubSubDialerForTest(fn func(context.Context, string) (net.Conn, error)) func() {
	return fabric.SetPubSubDialerForTest(fn)
}

// NormalizePubSubURL normalizes Hanzo PubSub and Pure-PQ ZAP URL schemes
// (pubsub+pq://, pubsub+tls://, zap+pq://, zap+native+pq://, zap+purepq://,
// nats+tls://) onto tls:// (and pubsub+zt://, pubsub+pq+zt:// onto zt://) so
// underlying PubSub transport drivers negotiate Pure-PQ TLS 1.3 cleanly while
// preserving credentials, hosts, ports, and query parameters.
func NormalizePubSubURL(rawURL string) string {
	parts := strings.Split(rawURL, ",")
	changed := false
	out := make([]string, 0, len(parts))
	for _, raw := range parts {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		u, err := neturl.Parse(p)
		if err != nil {
			out = append(out, p)
			continue
		}
		switch strings.ToLower(u.Scheme) {
		case "pubsub+pq", "pubsub+tls", "zap+pq", "zap+native+pq", "zap+purepq", "nats+tls":
			u.Scheme = "tls"
			changed = true
			out = append(out, u.String())
		case "pubsub+zt", "pubsub+pq+zt", "zap+zt", "zap+pq+zt":
			u.Scheme = "zt"
			changed = true
			out = append(out, u.String())
		default:
			out = append(out, p)
		}
	}
	if !changed {
		return rawURL
	}
	return strings.Join(out, ",")
}

// PreparePubSubURL normalizes PubSub/Pure-PQ ZAP schemes and any zt://<svc> or
// *.zt PubSub URLs, attaching the hanzozt fabric dialer when needed.
func PreparePubSubURL(rawURL string, tlsCfg *tls.Config) (string, CustomDialer) {
	return fabric.PreparePubSubURL(NormalizePubSubURL(rawURL), tlsCfg)
}
