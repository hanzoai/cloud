// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package pubsub

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/env"
	luxlog "lux.network/log"
)

func TestPubSubBroker_ZAPOnlyDisablesHTTPMonitorAndHAProbe(t *testing.T) {
	for _, envKey := range []string{env.CloudZAPOnlyEnv, env.HanzoZAPOnlyEnv} {
		t.Run(envKey+"=true", func(t *testing.T) {
			var mu sync.Mutex
			var rev uint64
			type rec struct {
				modRev uint64
				val    string
			}
			records := map[string]rec{}
			hanzodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch r.URL.Path {
				case "/v1/quasar/get":
					k := r.URL.Query().Get("key")
					v, ok := records[k]
					if !ok {
						_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "exists": false})
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "exists": true, "mod_rev": v.modRev, "key": k, "value": v.val})
				case "/v1/quasar/cas":
					var body struct {
						Key    string `json:"key"`
						Value  string `json:"value"`
						Expect uint64 `json:"expect_mod_rev"`
					}
					_ = json.NewDecoder(r.Body).Decode(&body)
					cur := records[body.Key]
					if cur.modRev != body.Expect {
						_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "exists": cur.modRev > 0, "mod_rev": cur.modRev, "value": cur.val})
						return
					}
					rev++
					records[body.Key] = rec{modRev: rev, val: body.Value}
					_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "exists": true, "mod_rev": rev, "key": body.Key, "value": body.Value})
				default:
					w.WriteHeader(http.StatusMethodNotAllowed)
				}
			}))
			defer hanzodSrv.Close()

			tlsDir := generatePurePQTLSBundle(t)
			clientPort := freeTCPPort(t)
			httpMonPort := freeTCPPort(t)
			haProbePort := freeTCPPort(t)

			t.Setenv(env.CloudZAPOnlyEnv, "")
			t.Setenv(env.HanzoZAPOnlyEnv, "")
			t.Setenv(envKey, "true")
			t.Setenv("HANZO_PQ_TLS_DIR", tlsDir)
			t.Setenv("CLOUD_PUBSUB_PQ_TLS", "true")
			t.Setenv("CLOUD_PUBSUB_HTTP_PORT", strconv.Itoa(httpMonPort))
			t.Setenv("CLOUD_PUBSUB_HTTP_HOST", "127.0.0.1")
			t.Setenv("CLOUD_PUBSUB_HA_ENABLED", "true")
			t.Setenv("HA_ENDPOINTS", hanzodSrv.URL)
			t.Setenv("CLOUD_PUBSUB_HA_NODE_ID", "cloud-pubsub-zap-only-test")
			t.Setenv("CLOUD_PUBSUB_HA_PROBE_ADDR", fmt.Sprintf("127.0.0.1:%d", haProbePort))
			t.Setenv("CLOUD_PUBSUB_HOST", "127.0.0.1")
			t.Setenv("CLOUD_PUBSUB_PORT", strconv.Itoa(clientPort))
			t.Setenv("CLOUD_PUBSUB_STORE_DIR", t.TempDir())

			b, err := openClusterBroker(brokerParams{
				Host:       "127.0.0.1",
				Port:       clientPort,
				ServerName: "cloud-pubsub-zap-only-test",
				StoreDir:   t.TempDir(),
			}, luxlog.New("test"))
			if err != nil {
				t.Fatalf("openClusterBroker under %s=true: %v", envKey, err)
			}
			defer b.Shutdown()

			// 1. Pure-PQ TLS client port MUST be listening.
			c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", clientPort), 2*time.Second)
			if err != nil {
				t.Fatalf("expected PQ-TLS PubSub client port %d to listen: %v", clientPort, err)
			}
			_ = c.Close()

			// 2. Legacy PubSub HTTP monitor (:8222) MUST NOT listen!
			if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", httpMonPort), 300*time.Millisecond); err == nil {
				_ = c.Close()
				t.Fatalf("legacy PubSub HTTP monitor port %d was bound despite %s=true", httpMonPort, envKey)
			}

			// 3. Legacy PubSub HA plaintext HTTP probe (:8223) MUST NOT listen!
			if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", haProbePort), 300*time.Millisecond); err == nil {
				_ = c.Close()
				t.Fatalf("legacy PubSub HA HTTP probe port %d was bound despite %s=true", haProbePort, envKey)
			}
		})
	}
}
