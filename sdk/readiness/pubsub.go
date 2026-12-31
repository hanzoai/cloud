// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package readiness

import (
	"context"
	"sync"
)

// PubSubVarz carries the folded broker telemetry that formerly required a
// standalone HTTP monitor listener (:8222 /varz).
type PubSubVarz struct {
	ServerID      string `json:"server_id,omitempty"`
	ServerName    string `json:"server_name,omitempty"`
	Version       string `json:"version,omitempty"`
	Connections   int    `json:"connections"`
	Subscriptions uint32 `json:"subscriptions"`
	Routes        int    `json:"routes"`
	InMsgs        int64  `json:"in_msgs"`
	OutMsgs       int64  `json:"out_msgs"`
	Mem           int64  `json:"mem"`
	SlowConsumers int64  `json:"slow_consumers"`
	Uptime        string `json:"uptime,omitempty"`
}

// PubSubJsz carries the folded JetStream summary that formerly required a
// standalone HTTP monitor listener (:8222 /jsz).
type PubSubJsz struct {
	Streams     int    `json:"streams"`
	Consumers   int    `json:"consumers"`
	Messages    uint64 `json:"messages"`
	Bytes       uint64 `json:"bytes"`
	Memory      uint64 `json:"memory"`
	Storage     uint64 `json:"storage"`
	MetaCluster string `json:"meta_cluster,omitempty"`
	MetaLeader  string `json:"meta_leader,omitempty"`
	MetaSize    int    `json:"meta_size,omitempty"`
}

// PubSubHAStatus carries the folded Quasar HA lease state that formerly
// required a standalone HTTP probe listener (:8223 /healthz, /primary, /replica).
type PubSubHAStatus struct {
	Enabled         bool   `json:"enabled"`
	NodeID          string `json:"node_id,omitempty"`
	LeaseKey        string `json:"lease_key,omitempty"`
	Role            string `json:"role,omitempty"`
	IsPrimary       bool   `json:"is_primary"`
	WriteAuthorized bool   `json:"write_authorized"`
	QuorumDegraded  bool   `json:"quorum_degraded"`
	Epoch           uint64 `json:"epoch"`
	HighWaterEpoch  uint64 `json:"high_water_epoch"`
	LeaderID        string `json:"leader_id,omitempty"`
	LastError       string `json:"last_error,omitempty"`
}

// PubSubHealth is the unified PubSub/event-bus health snapshot served directly
// over cloud's Pure-PQ ZAP listener (:9653) at /v1/events/health and reflected
// into /readyz via RegisterVitalProbe.
type PubSubHealth struct {
	Status string          `json:"status"`
	Mode   string          `json:"mode"`
	Ready  bool            `json:"ready"`
	Varz   *PubSubVarz     `json:"varz,omitempty"`
	Jsz    *PubSubJsz      `json:"jsz,omitempty"`
	HA     *PubSubHAStatus `json:"ha,omitempty"`
	Error  string          `json:"error,omitempty"`
}

var pubsubHealth struct {
	mu sync.RWMutex
	fn func(context.Context) PubSubHealth
}

// RegisterPubSubHealth installs the embedded PubSub health snapshot provider
// queried by cloud's unified /v1/events/health handler on :9653 ZAP.
func RegisterPubSubHealth(fn func(context.Context) PubSubHealth) {
	pubsubHealth.mu.Lock()
	pubsubHealth.fn = fn
	pubsubHealth.mu.Unlock()
}

// UnregisterPubSubHealth removes the registered PubSub health snapshot provider.
func UnregisterPubSubHealth() {
	pubsubHealth.mu.Lock()
	pubsubHealth.fn = nil
	pubsubHealth.mu.Unlock()
}

// CheckPubSubHealth evaluates the registered PubSub health provider, if any.
func CheckPubSubHealth(ctx context.Context) (PubSubHealth, bool) {
	pubsubHealth.mu.RLock()
	fn := pubsubHealth.fn
	pubsubHealth.mu.RUnlock()
	if fn == nil {
		return PubSubHealth{}, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return fn(ctx), true
}
