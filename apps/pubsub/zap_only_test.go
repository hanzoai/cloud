// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package pubsub

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	natsio "github.com/nats-io/nats.go"
	luxlog "lux.network/log"
	"zap-proto.io/go/rpc"

	"hanzo.ai/cloud/apps/pubsub/mq"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/readiness"
	"hanzo.ai/cloud/sdk/zap"
	cloudzt "hanzo.ai/cloud/sdk/zt"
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
			t.Setenv("PUBSUB_HTTP_PORT", strconv.Itoa(httpMonPort))
			t.Setenv("PUBSUB_HTTP_HOST", "127.0.0.1")
			t.Setenv("PUBSUB_HA_ENABLED", "true")
			t.Setenv("HA_ENDPOINTS", hanzodSrv.URL)
			t.Setenv("PUBSUB_HA_NODE_ID", "cloud-pubsub-zap-only-test")
			t.Setenv("PUBSUB_HA_PROBE_ADDR", fmt.Sprintf("127.0.0.1:%d", haProbePort))
			t.Setenv("PUBSUB_HOST", "127.0.0.1")
			t.Setenv("PUBSUB_PORT", strconv.Itoa(clientPort))
			t.Setenv("PUBSUB_STORE_DIR", t.TempDir())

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

func TestPubSubBroker_DefaultsDisableHTTPMonitorAndExposeFoldedHealth(t *testing.T) {
	clientPort := freeTCPPort(t)
	confHTTPPort := freeTCPPort(t)
	storeDir := t.TempDir()

	confPath := filepath.Join(t.TempDir(), "server.conf")
	conf := fmt.Sprintf("server_name: test-default-off\nlisten: 127.0.0.1:%d\nhttp_port: %d\njetstream { store_dir: %q }\n", clientPort, confHTTPPort, storeDir)
	if err := os.WriteFile(confPath, []byte(conf), 0o600); err != nil {
		t.Fatalf("write server.conf: %v", err)
	}

	t.Cleanup(cloudzt.SetDefaultPQTLSPathForTest(t.TempDir()))
	t.Setenv("HANZO_ZAP_TLS_CERT", "")
	t.Setenv("HANZO_ZAP_TLS_KEY", "")
	t.Setenv("HANZO_ZAP_TLS_CA", "")
	t.Setenv("HANZO_PQ_TLS_DIR", "")
	t.Setenv(env.CloudZAPOnlyEnv, "")
	t.Setenv(env.HanzoZAPOnlyEnv, "")
	t.Setenv(PubSubZAPOnlyEnv, "")
	t.Setenv("PUBSUB_CONFIG", confPath)
	t.Setenv("PUBSUB_HTTP_PORT", "")
	t.Setenv("PUBSUB_HA_PROBE_ADDR", "")
	t.Setenv("PUBSUB_HOST", "127.0.0.1")
	t.Setenv("PUBSUB_PORT", strconv.Itoa(clientPort))
	t.Setenv("PUBSUB_STORE_DIR", storeDir)

	b, err := openClusterBroker(brokerParams{
		Host:       "127.0.0.1",
		Port:       clientPort,
		ServerName: "test-default-off",
		StoreDir:   storeDir,
	}, luxlog.New("test"))
	if err != nil {
		t.Fatalf("openClusterBroker: %v", err)
	}
	defer b.Shutdown()

	// Standalone :8222 monitor MUST default off even when server.conf sets http_port.
	if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", confHTTPPort), 300*time.Millisecond); err == nil {
		_ = c.Close()
		t.Fatalf("standalone HTTP monitor port %d was bound by default despite unset PUBSUB_HTTP_PORT", confHTTPPort)
	}

	snap := b.healthSnapshot(context.Background())
	if !snap.Ready || snap.Status != "ok" || snap.Mode != "embedded" {
		t.Fatalf("unexpected folded health snapshot: %+v", snap)
	}
	if snap.Varz == nil || snap.Varz.ServerName != "test-default-off" {
		t.Fatalf("expected folded Varz with server_name=test-default-off, got %+v", snap.Varz)
	}
	if snap.Jsz == nil {
		t.Fatalf("expected folded Jsz telemetry, got nil")
	}
	if err := b.readinessProbe(context.Background()); err != nil {
		t.Fatalf("readinessProbe returned error for healthy broker: %v", err)
	}
}

func TestPubSubBroker_PubSubZAPOnlySkipsAllNATSPortsAndServesZAPOpcodes(t *testing.T) {
	clientPort := freeTCPPort(t)
	clusterPort := freeTCPPort(t)
	httpMonPort := freeTCPPort(t)
	haProbePort := freeTCPPort(t)
	storeDir := t.TempDir()

	srv = nil
	t.Setenv("PUBSUB_URL", "")
	t.Setenv(PubSubZAPOnlyEnv, "true")
	t.Setenv("PUBSUB_EMBED", "true")
	t.Setenv("PUBSUB_HOST", "127.0.0.1")
	t.Setenv("PUBSUB_PORT", strconv.Itoa(clientPort))
	t.Setenv("PUBSUB_CLUSTER_PORT", strconv.Itoa(clusterPort))
	t.Setenv("PUBSUB_ROUTES", fmt.Sprintf("pubsub-route://127.0.0.1:%d", clusterPort))
	t.Setenv("PUBSUB_HTTP_PORT", strconv.Itoa(httpMonPort))
	t.Setenv("PUBSUB_HA_PROBE_ADDR", fmt.Sprintf("127.0.0.1:%d", haProbePort))
	t.Setenv("PUBSUB_STORE_DIR", storeDir)

	if err := Use(testApp(), testDeps()); err != nil {
		t.Fatalf("Use under PUBSUB_ZAP_ONLY=true: %v", err)
	}
	t.Cleanup(func() { _ = Shutdown(context.Background()) })

	// None of :4222, :6222, :8222, :8223 may be bound under PUBSUB_ZAP_ONLY=true.
	for name, port := range map[string]int{
		"client":   clientPort,
		"cluster":  clusterPort,
		"monitor":  httpMonPort,
		"ha-probe": haProbePort,
	} {
		if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 250*time.Millisecond); err == nil {
			_ = c.Close()
			t.Fatalf("port %s (%d) was bound despite PUBSUB_ZAP_ONLY=true", name, port)
		}
	}

	// In-process NATS connectivity stays live despite DontListen=true.
	nc, err := natsio.Connect("", natsio.InProcessServer(srv.NATS()))
	if err != nil {
		t.Fatalf("in-process connect under PUBSUB_ZAP_ONLY=true: %v", err)
	}
	defer nc.Close()

	// Folded health provider reports zap-only mode and live varz/jsz.
	snap, ok := readiness.CheckPubSubHealth(context.Background())
	if !ok || !snap.Ready || snap.Mode != "zap-only" || snap.Varz == nil || snap.Jsz == nil {
		t.Fatalf("unexpected CheckPubSubHealth snapshot under PUBSUB_ZAP_ONLY=true: ok=%v snap=%+v", ok, snap)
	}

	// Native binary ZAP opcodes (0x0400..0x0402) dispatch cleanly on :9653 mux.
	mux := zap.New()
	registerZapHandlers(mux)
	sess := &zap.Session{
		ID:  1,
		Org: "acme",
		Who: cloud.VerifiedIdentity{Super: true},
	}

	// MethodPubSubHealth (0x0402)
	body, status, err := mux.Invoke(context.Background(), sess, rpc.Call{Method: MethodPubSubHealth})
	if err != nil || status != http.StatusOK || len(body) != 25 || body[0] != zap.WireVersion || body[1] != 1 {
		t.Fatalf("MethodPubSubHealth = (status=%d, len=%d, err=%v), want 200 ready", status, len(body), err)
	}

	// MethodPubSubPublish (0x0400)
	sub, err := nc.SubscribeSync(mq.SubjectRoot("acme") + "orders.created")
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer sub.Unsubscribe()
	_ = nc.FlushTimeout(2 * time.Second)

	pubReq := EncodePubSubPublishBin("orders.created", []byte(`{"id":"z_1"}`))
	pubAck, status, err := mux.Invoke(context.Background(), sess, rpc.Call{Method: MethodPubSubPublish, Payload: pubReq})
	if err != nil || status != http.StatusOK || len(pubAck) < 13 || pubAck[1] != 1 {
		t.Fatalf("MethodPubSubPublish = (status=%d, len=%d, err=%v), want 200 ok", status, len(pubAck), err)
	}
	msg, err := sub.NextMsg(2 * time.Second)
	if err != nil || string(msg.Data) != `{"id":"z_1"}` {
		t.Fatalf("expected published message via ZAP opcode, got msg=%v err=%v", msg, err)
	}

	// MethodPubSubRequest (0x0401)
	respSub, err := nc.Subscribe("pub.acme.echo", func(m *natsio.Msg) {
		_ = m.Respond(append([]byte("pong:"), m.Data...))
	})
	if err != nil {
		t.Fatalf("subscribe responder: %v", err)
	}
	defer respSub.Unsubscribe()
	_ = nc.FlushTimeout(2 * time.Second)

	reqFrame := EncodePubSubRequestBin(2000, "echo", []byte("hi"))
	repBody, status, err := mux.Invoke(context.Background(), sess, rpc.Call{Method: MethodPubSubRequest, Payload: reqFrame})
	if err != nil || status != http.StatusOK {
		t.Fatalf("MethodPubSubRequest = (status=%d, err=%v), want 200", status, err)
	}
	sn := int(binary.LittleEndian.Uint16(repBody[1:3]))
	dn := int(binary.LittleEndian.Uint32(repBody[3+sn : 7+sn]))
	got := string(repBody[7+sn : 7+sn+dn])
	if got != "pong:hi" {
		t.Fatalf("MethodPubSubRequest reply = %q, want pong:hi", got)
	}
}

func TestPubSubBroker_PQTLSEnabledUnconditionallyDisablesHTTPMonitor(t *testing.T) {
	tlsDir := generatePurePQTLSBundle(t)
	clientPort := freeTCPPort(t)
	httpMonPort := freeTCPPort(t)

	t.Setenv(env.CloudZAPOnlyEnv, "")
	t.Setenv(env.HanzoZAPOnlyEnv, "")
	t.Setenv(PubSubZAPOnlyEnv, "")
	t.Setenv("HANZO_PQ_TLS_DIR", tlsDir)
	// Leave PUBSUB_PQ_TLS unset so it defaults to true from the Pure-PQ cert bundle.
	t.Setenv("PUBSUB_PQ_TLS", "")
	t.Setenv("CLOUD_PUBSUB_PQ_TLS", "")
	t.Setenv("PUBSUB_HTTP_PORT", strconv.Itoa(httpMonPort))
	t.Setenv("PUBSUB_HTTP_HOST", "127.0.0.1")
	t.Setenv("PUBSUB_HOST", "127.0.0.1")
	t.Setenv("PUBSUB_PORT", strconv.Itoa(clientPort))
	t.Setenv("PUBSUB_STORE_DIR", t.TempDir())

	b, err := openClusterBroker(brokerParams{
		Host:       "127.0.0.1",
		Port:       clientPort,
		ServerName: "cloud-pubsub-pqtls-no-http",
		StoreDir:   t.TempDir(),
	}, luxlog.New("test"))
	if err != nil {
		t.Fatalf("openClusterBroker: %v", err)
	}
	defer b.Shutdown()

	// Pure-PQ mTLS 1.3 client port MUST be listening.
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", clientPort), 2*time.Second)
	if err != nil {
		t.Fatalf("expected Pure-PQ TLS client port %d to listen: %v", clientPort, err)
	}
	_ = c.Close()

	// Plaintext JSON HTTP monitor (:8222) MUST NOT bind when Pure-PQ TLS is active.
	if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", httpMonPort), 300*time.Millisecond); err == nil {
		_ = c.Close()
		t.Fatalf("plaintext HTTP monitor port %d was bound despite Pure-PQ TLS active", httpMonPort)
	}
}
