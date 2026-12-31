// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package pubsub

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"hanzo.ai/cloud/sdk/readiness"
	"hanzo.ai/pubsub/quasarha"
	"hanzo.ai/pubsub/server"
)

const healthReadyCheckTimeout = 50 * time.Millisecond

// healthSnapshot gathers the embedded broker's Varz, Jsz, and Quasar HA status
// directly in-process so cloud serves them over its unified Pure-PQ ZAP
// listener (:9653) at /v1/events/health without opening standalone :8222/:8223 ports.
func (b *embeddedBroker) healthSnapshot(_ context.Context) readiness.PubSubHealth {
	mode := "embedded"
	if b != nil && b.zapOnly {
		mode = "zap-only"
	}
	snap := readiness.PubSubHealth{
		Status: "degraded",
		Mode:   mode,
	}
	ns := b.NATS()
	if ns == nil || !ns.Running() || !ns.ReadyForConnections(healthReadyCheckTimeout) {
		snap.Error = "embedded pubsub broker not ready"
		return snap
	}

	if vz, err := ns.Varz(&server.VarzOptions{}); err == nil && vz != nil {
		snap.Varz = &readiness.PubSubVarz{
			ServerID:      vz.ID,
			ServerName:    vz.Name,
			Version:       vz.Version,
			Connections:   vz.Connections,
			Subscriptions: vz.Subscriptions,
			Routes:        vz.Routes,
			InMsgs:        vz.InMsgs,
			OutMsgs:       vz.OutMsgs,
			Mem:           vz.Mem,
			SlowConsumers: vz.SlowConsumers,
			Uptime:        vz.Uptime,
		}
	}

	if jsz, err := ns.Jsz(&server.JSzOptions{}); err == nil && jsz != nil {
		j := &readiness.PubSubJsz{
			Streams:   jsz.Streams,
			Consumers: jsz.Consumers,
			Messages:  jsz.Messages,
			Bytes:     jsz.Bytes,
			Memory:    jsz.Memory,
			Storage:   jsz.Store,
		}
		if jsz.Meta != nil {
			j.MetaCluster = jsz.Meta.Name
			j.MetaLeader = jsz.Meta.Leader
			j.MetaSize = jsz.Meta.Size
		}
		snap.Jsz = j
	}

	if b != nil && b.haSup != nil {
		st := b.haSup.Status()
		snap.HA = &readiness.PubSubHAStatus{
			Enabled:         true,
			NodeID:          st.NodeID,
			LeaseKey:        st.LeaseKey,
			Role:            string(st.Role),
			IsPrimary:       st.IsPrimary,
			WriteAuthorized: st.WriteAuthorized,
			QuorumDegraded:  st.QuorumDegraded,
			Epoch:           st.Epoch,
			HighWaterEpoch:  st.HighWaterEpoch,
			LeaderID:        st.LeaderID,
			LastError:       st.LastError,
		}
		if st.QuorumDegraded || (st.Role != quasarha.RolePrimary && st.Role != quasarha.RoleReplica) {
			snap.Error = cmp.Or(st.LastError, "pubsub quasar ha role "+string(st.Role))
			return snap
		}
	}

	snap.Status = "ok"
	snap.Ready = true
	return snap
}

// readinessProbe is registered with sdk/readiness.RegisterVitalProbe so cloud's
// unified /readyz on :9653 ZAP reflects embedded broker and Quasar HA health.
func (b *embeddedBroker) readinessProbe(_ context.Context) error {
	ns := b.NATS()
	if ns == nil || !ns.Running() || !ns.ReadyForConnections(healthReadyCheckTimeout) {
		return errors.New("embedded pubsub broker not ready")
	}
	if b != nil && b.haSup != nil {
		st := b.haSup.Status()
		if st.QuorumDegraded {
			return fmt.Errorf("pubsub quasar ha quorum degraded: %s", cmp.Or(st.LastError, "quorum lost"))
		}
		if st.Role == quasarha.RoleDemoted {
			return fmt.Errorf("pubsub quasar ha demoted: %s", cmp.Or(st.LastError, "lease lost"))
		}
	}
	return nil
}
