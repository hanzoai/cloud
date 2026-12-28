// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package device

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"hanzo.ai/cloud/client"
	"zap-proto.io/zip"
)

// TestNetworkShareScopeIsolationAndBoundaries verifies that share_scope="network":
//   - is accepted on devices at registration (POST /v1/devices) and PATCH /v1/devices/:id/share
//   - is strictly forbidden on provider_accounts (POST/PATCH) and source providers in heartbeats
//   - NEVER exposes a device in another user's or another org's team/org device list
//   - NEVER leaks personal logins (Claude/OpenAI/Codex) or sets run_jobs=true (no shell access)
//   - NEVER allows teammates or cross-org callers to dispatch to the device
//   - is refused for fleet application identities (app:*)
func TestNetworkShareScopeIsolationAndBoundaries(t *testing.T) {
	sqlite(t, func(t *testing.T) {
		r := mount(t)
		mounted = r.svc
		t.Cleanup(func() { mounted = nil })

		aliceIPhone := newDevice(t)
		aliceBrowser := newDevice(t)
		aliceMac := newDevice(t)
		bobLaptop := newDevice(t)

		// 1. Register iPhone (ios-metal) and Browser (wgpu) directly with share_scope="network".
		code, body := r.as(http.MethodPost, "/v1/devices", "alice", "acme", map[string]any{
			"kind":              "mobile",
			"name":              "Alice iPhone 16 Pro",
			"os":                "ios",
			"arch":              "arm64",
			"version":           "2.2.0",
			"key":               aliceIPhone.pub,
			"share_scope":       "network",
			"execution_classes": []string{"ios-metal", "inference"},
			"accelerator":       "Apple A18 Pro",
			"memory_gb":         8,
			"gpus":              []map[string]any{{"index": 0, "name": "Apple A18 Pro GPU", "backend": "ios-metal", "memory_gb": 8}},
		})
		if code != http.StatusCreated {
			t.Fatalf("register network iPhone: %d %s", code, body)
		}
		var iphoneLinked DeviceLinked
		_ = json.Unmarshal([]byte(body), &iphoneLinked)

		code, body = r.as(http.MethodPost, "/v1/devices", "alice", "acme", map[string]any{
			"kind":              "browser",
			"name":              "Alice Chrome WebGPU",
			"os":                "darwin",
			"arch":              "arm64",
			"version":           "2.2.0",
			"key":               aliceBrowser.pub,
			"share_scope":       "network",
			"execution_classes": []string{"wgpu", "inference"},
			"accelerator":       "WebGPU WGSL",
			"memory_gb":         4,
		})
		if code != http.StatusCreated {
			t.Fatalf("register network browser: %d %s", code, body)
		}
		var browserLinked DeviceLinked
		_ = json.Unmarshal([]byte(body), &browserLinked)

		// Register Alice's Mac as default private, then opt into "network" via PATCH /v1/devices/:id/share.
		macID := r.linkNamed("alice", "acme", aliceMac, "Alice Mac Studio")
		_ = r.linkNamed("bob", "acme", bobLaptop, "Bob Laptop")

		// Verify iPhone registered with share_scope="network" and run_jobs=false.
		code, body = r.as(http.MethodGet, "/v1/devices/"+iphoneLinked.ID, "alice", "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("get iPhone: %d %s", code, body)
		}
		var gotIPhone Device
		_ = json.Unmarshal([]byte(body), &gotIPhone)
		if gotIPhone.ShareScope != "network" || gotIPhone.RunJobs || !gotIPhone.Owned {
			t.Fatalf("unexpected network iPhone: %+v", gotIPhone)
		}

		// Relink without share_scope preserves "network".
		code, body = r.as(http.MethodPost, "/v1/devices", "alice", "acme", map[string]any{
			"kind": "mobile", "name": "Alice iPhone 16 Pro", "os": "ios", "arch": "arm64", "version": "2.2.1", "key": aliceIPhone.pub,
		})
		if code != http.StatusOK {
			t.Fatalf("relink iPhone: %d %s", code, body)
		}
		code, body = r.as(http.MethodGet, "/v1/devices/"+iphoneLinked.ID, "alice", "acme", nil)
		_ = json.Unmarshal([]byte(body), &gotIPhone)
		if gotIPhone.ShareScope != "network" {
			t.Fatalf("relink dropped share_scope=network: %+v", gotIPhone)
		}

		// Heartbeat Alice's Mac with personal logins (Claude/OpenAI) and local_ai.
		if code, body := r.as(http.MethodPost, "/v1/devices/"+macID+"/heartbeat", "alice", "acme", aliceMac.beat(macID, r.now, []SourceProvider{
			{Provider: "claude", Instance: "claude-personal", Kind: "login", State: "ready", Plan: "max", Shared: true},
			{Provider: "codex", Instance: "codex-personal", Kind: "login", State: "ready", Plan: "pro", Shared: false},
			{Provider: "ollama", Instance: "ollama-local", Kind: "local_ai", State: "ready", Models: []string{"zen-4b"}},
		})); code != http.StatusOK {
			t.Fatalf("mac heartbeat: %d %s", code, body)
		}

		// Opt Alice's Mac into share_scope="network" via PATCH /v1/devices/:id/share.
		code, body = r.as(http.MethodPatch, "/v1/devices/"+macID+"/share", "alice", "acme", map[string]string{"share_scope": "network"})
		if code != http.StatusOK {
			t.Fatalf("PATCH share_scope=network: %d %s", code, body)
		}
		var gotMac Device
		_ = json.Unmarshal([]byte(body), &gotMac)
		if gotMac.ShareScope != "network" || gotMac.RunJobs {
			t.Fatalf("expected share_scope=network and run_jobs=false, got %+v", gotMac)
		}

		// 2. Provider logins on a "network" device MUST NOT inherit "network" — they stay "private"!
		code, body = r.as(http.MethodGet, "/v1/devices/accounts", "alice", "acme", nil)
		if code != http.StatusOK {
			t.Fatalf("alice accounts: %d %s", code, body)
		}
		var aliceAccts AccountList
		_ = json.Unmarshal([]byte(body), &aliceAccts)
		if len(aliceAccts.Accounts) != 3 {
			t.Fatalf("expected 3 accounts on alice's mac, got %+v", aliceAccts.Accounts)
		}
		for _, a := range aliceAccts.Accounts {
			if a.ShareScope != "private" {
				t.Fatalf("provider %s on network device inherited non-private scope %q; must fail closed to private", a.ID, a.ShareScope)
			}
		}

		// 3. provider_accounts MUST strictly reject share_scope="network" (POST and PATCH)!
		keyReq := newKey("anthropic", "alice-claude-key")
		keyReq["share_scope"] = "network"
		if code, body := r.as(http.MethodPost, "/v1/devices/accounts", "alice", "acme", keyReq); code != http.StatusBadRequest {
			t.Fatalf("POST /v1/devices/accounts with share_scope=network: want 400, got %d %s", code, body)
		}
		code, body = r.as(http.MethodPost, "/v1/devices/accounts", "alice", "acme", newKey("openai", "alice-openai-key"))
		if code != http.StatusCreated {
			t.Fatalf("create openai key: %d %s", code, body)
		}
		var openaiAcct Account
		_ = json.Unmarshal([]byte(body), &openaiAcct)
		if code, body := r.as(http.MethodPatch, "/v1/devices/accounts/"+openaiAcct.ID+"/share", "alice", "acme", map[string]string{"share_scope": "network"}); code != http.StatusBadRequest {
			t.Fatalf("PATCH /v1/devices/accounts/:id/share with network: want 400, got %d %s", code, body)
		}

		// SourceProvider in heartbeat MUST also reject share_scope="network"!
		r.now = r.now.Add(15 * 1e9)
		if code, body := r.as(http.MethodPost, "/v1/devices/"+macID+"/heartbeat", "alice", "acme", aliceMac.beat(macID, r.now, []SourceProvider{
			{Provider: "claude", Instance: "claude-personal", Kind: "login", State: "ready", ShareScope: "network"},
		})); code != http.StatusBadRequest {
			t.Fatalf("heartbeat provider share_scope=network: want 400, got %d %s", code, body)
		}

		// 4. Tenant & teammate isolation: Bob (same org) and Mallory (other org) MUST NOT see
		// Alice's "network" devices in ?scope=team, GET /:id, hostsRPC, accounts?scope=team, or dispatch!
		for _, tc := range []struct {
			user, org string
			wantTotal int
		}{
			{"bob", "acme", 1},      // only Bob's own laptop
			{"mallory", "other", 0}, // zero devices in other org
		} {
			code, body = r.as(http.MethodGet, "/v1/devices?scope=team", tc.user, tc.org, nil)
			if code != http.StatusOK {
				t.Fatalf("%s/%s list team: %d %s", tc.org, tc.user, code, body)
			}
			var dl DeviceList
			_ = json.Unmarshal([]byte(body), &dl)
			if dl.Total != tc.wantTotal {
				t.Fatalf("%s/%s saw network device in team list: want %d, got %d (%+v)", tc.org, tc.user, tc.wantTotal, dl.Total, dl.Devices)
			}
			for _, id := range []string{macID, iphoneLinked.ID, browserLinked.ID} {
				if code, _ := r.as(http.MethodGet, "/v1/devices/"+id, tc.user, tc.org, nil); code != http.StatusNotFound {
					t.Fatalf("%s/%s GET network device %s: want 404, got %d", tc.org, tc.user, id, code)
				}
				if code, _ := r.as(http.MethodPost, "/v1/devices/"+id+"/dispatch", tc.user, tc.org, map[string]string{
					"provider": "claude", "instance": "claude-personal",
				}); code != http.StatusNotFound {
					t.Fatalf("%s/%s dispatch network device %s: want 404, got %d", tc.org, tc.user, id, code)
				}
			}
			code, body = r.as(http.MethodGet, "/v1/devices/accounts?scope=team", tc.user, tc.org, nil)
			if code != http.StatusOK || body != `{"accounts":[]}` {
				t.Fatalf("%s/%s team accounts leaked from network device: %d %s", tc.org, tc.user, code, body)
			}
		}

		// hostsRPC(All=true) for Bob (same org) must NOT return Alice's network-scoped devices or open shell jobs.
		bobCtx := zip.WithCaller(context.Background(), zip.Caller{Org: "acme", User: "bob"})
		hosts, err := hostsRPC(bobCtx, &client.HostIn{All: true})
		if err != nil {
			t.Fatalf("hostsRPC(bob, All=true): %v", err)
		}
		for _, h := range hosts.Devices {
			if h.Owner == "alice" {
				t.Fatalf("Alice's network-scoped device leaked to Bob via hostsRPC: %+v", h)
			}
		}

		// 5. Fleet application token CANNOT register with share_scope="network" (403).
		fleetNode := newDevice(t).node("fleet-dgx")
		fleetNode["share_scope"] = "network"
		if code, body := r.as(http.MethodPost, "/v1/devices", grid, "acme", fleetNode); code != http.StatusForbidden {
			t.Fatalf("fleet register with share_scope=network: want 403, got %d %s", code, body)
		}

		// 6. Invalid share_scope on device registration still rejected with 400.
		badLink := newDevice(t).link("bad")
		badLink["share_scope"] = "public"
		if code, body := r.as(http.MethodPost, "/v1/devices", "alice", "acme", badLink); code != http.StatusBadRequest {
			t.Fatalf("register with share_scope=public: want 400, got %d %s", code, body)
		}

		// 7. Audit trail records share_scope="network".
		if !strings.Contains(strings.Join(r.auditRows(), "|"), "device.share "+macID+" alice") {
			t.Errorf("expected device.share audit row for %s", macID)
		}
	})
}
