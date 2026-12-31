// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package analytics

import (
	"testing"

	cloudzt "hanzo.ai/cloud/sdk/zt"
)

func TestNewHanzoKVPromotesInternalAndFailsClosedUnderRequirePQ(t *testing.T) {
	t.Setenv("KV_ZAP_URL", "")
	t.Setenv(cloudzt.RequirePQEnv, "")

	// Explicit ZAP port / scheme selects Pure-PQ ZAP only.
	hkv := NewHanzoKV("kv://kv-ha.hanzo.svc.cluster.local:9653/0")
	if hkv == nil {
		t.Fatal("NewHanzoKV(zap port) returned nil")
	}
	defer func() { _ = hkv.Close() }()
	if hkv.zap == nil || hkv.client != nil {
		t.Fatalf("NewHanzoKV(zap port): zap=%v client=%v, want Pure-PQ ZAP client only", hkv.zap != nil, hkv.client != nil)
	}

	// Live cluster RESP endpoint (:6381) stays on RESP when KV_ZAP_URL and
	// HANZO_ZAP_REQUIRE_PQ are unset (sts/kv serves RESP on :6380 / kv-ha:6381).
	respKV := NewHanzoKV("kv://kv-ha.hanzo.svc.cluster.local:6381/0")
	if respKV == nil || respKV.client == nil || respKV.zap != nil {
		t.Fatalf("NewHanzoKV(kv-ha:6381) without RequirePQ: got %+v, want RESP client", respKV)
	}
	_ = respKV.Close()

	// Plaintext loopback RESP works when HANZO_ZAP_REQUIRE_PQ is unset.
	local := NewHanzoKV("kv://127.0.0.1:6379/0")
	if local == nil || local.client == nil || local.zap != nil {
		t.Fatalf("NewHanzoKV(loopback) without RequirePQ: got %+v, want RESP client", local)
	}
	_ = local.Close()

	// Plaintext RESP (both loopback and cluster :6381) fails closed when HANZO_ZAP_REQUIRE_PQ=true.
	t.Setenv(cloudzt.RequirePQEnv, "true")
	if got := NewHanzoKV("kv://127.0.0.1:6379/0"); got != nil {
		_ = got.Close()
		t.Fatal("NewHanzoKV(loopback plaintext) succeeded with HANZO_ZAP_REQUIRE_PQ=true, want nil fail-closed")
	}
	if got := NewHanzoKV("kv://kv-ha.hanzo.svc.cluster.local:6381/0"); got != nil {
		_ = got.Close()
		t.Fatal("NewHanzoKV(kv-ha:6381 plaintext) succeeded with HANZO_ZAP_REQUIRE_PQ=true, want nil fail-closed")
	}

	// Pure-PQ binary ZAP endpoints (including embedded hanzod :9182) succeed even with HANZO_ZAP_REQUIRE_PQ=true.
	for _, raw := range []string{
		"zap+pq://127.0.0.1:9182/0",
		"zap+purepq://hanzod.zt:9182/0",
		"zap://hanzod.zt:9182/0",
		"kv://hanzod.zt:9182/0",
	} {
		got := NewHanzoKV(raw)
		if got == nil {
			t.Fatalf("NewHanzoKV(%q) returned nil, want Pure-PQ ZAP client", raw)
		}
		if got.zap == nil || got.client != nil {
			_ = got.Close()
			t.Fatalf("NewHanzoKV(%q): zap=%v client=%v, want Pure-PQ ZAP client only", raw, got.zap != nil, got.client != nil)
		}
		_ = got.Close()
	}
}
