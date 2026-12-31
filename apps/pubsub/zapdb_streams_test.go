// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// Licensed under the Apache License, Version 2.0.

package pubsub

import "testing"

func TestZapDBStreamsBackendAndEndpointResolution(t *testing.T) {
	t.Run("disabled by default", func(t *testing.T) {
		t.Setenv("HANZO_STREAMS_BACKEND", "")
		t.Setenv("CLOUD_STREAMS_BACKEND", "")
		if zapdbStreamsBackend() {
			t.Fatal("zapdbStreamsBackend() = true, want false by default")
		}
	})

	t.Run("HANZO_STREAMS_BACKEND=zapdb disables embedded disk broker", func(t *testing.T) {
		t.Setenv("HANZO_STREAMS_BACKEND", "zapdb")
		t.Setenv("CLOUD_STREAMS_BACKEND", "")
		t.Setenv("PUBSUB_EMBED", "true")
		t.Setenv("CLOUD_PUBSUB_EMBED", "true")
		t.Setenv("PUBSUB_CONFIG", "/etc/pubsub/server.conf")
		t.Setenv("CLOUD_PUBSUB_CONFIG", "/etc/pubsub/server.conf")
		if !zapdbStreamsBackend() {
			t.Fatal("zapdbStreamsBackend() = false, want true")
		}
		if shouldEmbed() {
			t.Fatal("shouldEmbed() = true, want false when HANZO_STREAMS_BACKEND=zapdb")
		}
	})

	t.Run("endpoint precedence", func(t *testing.T) {
		t.Setenv("HANZO_ZAPDB_ENDPOINT", "")
		t.Setenv("CLOUD_ZAPDB_ENDPOINT", "")
		t.Setenv("HANZO_QUASAR_ZAP_ENDPOINTS", "")
		t.Setenv("QUASAR_ZAP_ENDPOINTS", "")
		if got := resolveZapDBEndpoint(); got != defaultZapDBEndpoint {
			t.Fatalf("default endpoint = %q, want %q", got, defaultZapDBEndpoint)
		}

		t.Setenv("HANZO_QUASAR_ZAP_ENDPOINTS", "zap+pq://hanzod-0.zt:9182,zap+pq://hanzod-1.zt:9182")
		if got := resolveZapDBEndpoint(); got != "zap+pq://hanzod-0.zt:9182" {
			t.Fatalf("quasar fallback endpoint = %q, want zap+pq://hanzod-0.zt:9182", got)
		}

		t.Setenv("HANZO_ZAPDB_ENDPOINT", "unix:///var/run/hanzo/custom.sock")
		if got := resolveZapDBEndpoint(); got != "unix:///var/run/hanzo/custom.sock" {
			t.Fatalf("explicit endpoint = %q, want unix:///var/run/hanzo/custom.sock", got)
		}
	})
}
