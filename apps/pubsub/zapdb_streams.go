// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// Licensed under the Apache License, Version 2.0.

package pubsub

import (
	"fmt"
	"strings"
	"sync"

	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/pubsub/zapstream"
	luxlog "lux.network/log"
)

const (
	// defaultZapDBEndpoint is the canonical 0600 Unix domain socket exposed by
	// hanzod for sub-0.1ms ZapDB 0x05 Hanzo Streams operations.
	defaultZapDBEndpoint = "unix:///run/hanzo/zapdb.sock"
)

var (
	zapStreamsMu       sync.RWMutex
	zapStreamsClient   *zapstream.Client
	zapStreamsEndpoint string
)

// zapdbStreamsBackend reports whether stateless ZapDB 0x05 Hanzo Streams mode
// is enabled via HANZO_STREAMS_BACKEND=zapdb (or CLOUD_STREAMS_BACKEND=zapdb).
func zapdbStreamsBackend() bool {
	return strings.EqualFold(env.First("HANZO_STREAMS_BACKEND", "CLOUD_STREAMS_BACKEND"), "zapdb")
}

// resolveZapDBEndpoint resolves the ZapDB 0x05 endpoint for Hanzo Streams:
//  1. Explicit HANZO_ZAPDB_ENDPOINT / CLOUD_ZAPDB_ENDPOINT
//  2. First entry of HANZO_QUASAR_ZAP_ENDPOINTS / QUASAR_ZAP_ENDPOINTS
//  3. Default local 0600 UDS socket unix:///run/hanzo/zapdb.sock
func resolveZapDBEndpoint() string {
	if ep := env.First("HANZO_ZAPDB_ENDPOINT", "CLOUD_ZAPDB_ENDPOINT"); ep != "" {
		return ep
	}
	if csv := env.First("HANZO_QUASAR_ZAP_ENDPOINTS", "QUASAR_ZAP_ENDPOINTS"); csv != "" {
		for _, part := range strings.Split(csv, ",") {
			if ep := strings.TrimSpace(part); ep != "" {
				return ep
			}
		}
	}
	return defaultZapDBEndpoint
}

// ZapStreamsClient returns the active stateless ZapDB 0x05 Hanzo Streams client,
// or nil when HANZO_STREAMS_BACKEND=zapdb is not active.
func ZapStreamsClient() *zapstream.Client {
	zapStreamsMu.RLock()
	defer zapStreamsMu.RUnlock()
	return zapStreamsClient
}

func openZapDBStreams(log luxlog.Logger) (*zapstream.Client, error) {
	endpoint := resolveZapDBEndpoint()
	client, err := zapstream.Open(endpoint)
	if err != nil {
		return nil, fmt.Errorf("open hanzo streams zapdb %s: %w", endpoint, err)
	}
	zapStreamsMu.Lock()
	prev := zapStreamsClient
	zapStreamsClient = client
	zapStreamsEndpoint = endpoint
	zapStreamsMu.Unlock()
	if prev != nil {
		_ = prev.Close()
	}
	if log != nil {
		log.Info("hanzo streams backed by zapdb 0x05; no embedded disk broker", "endpoint", endpoint)
	}
	return client, nil
}

func closeZapDBStreams() error {
	zapStreamsMu.Lock()
	client := zapStreamsClient
	zapStreamsClient = nil
	zapStreamsEndpoint = ""
	zapStreamsMu.Unlock()
	if client == nil {
		return nil
	}
	return client.Close()
}
