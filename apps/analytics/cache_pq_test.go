// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package analytics

import (
	"testing"

	cloudzt "hanzo.ai/cloud/sdk/zt"
)

func TestNewHanzoKVPromotesInternalAndFailsClosedUnderRequirePQ(t *testing.T) {
	t.Setenv("KV_ZAP_URL", "")
	t.Setenv(cloudzt.RequirePQEnv, "")

	hkv := NewHanzoKV("kv://kv.hanzo.svc.cluster.local:6379/0")
	if hkv == nil {
		t.Fatal("NewHanzoKV(internal) returned nil")
	}
	defer func() { _ = hkv.Close() }()
	if hkv.zap == nil || hkv.client != nil {
		t.Fatalf("NewHanzoKV(internal): zap=%v client=%v, want Pure-PQ ZAP client only", hkv.zap != nil, hkv.client != nil)
	}

	// Plaintext loopback RESP works when HANZO_ZAP_REQUIRE_PQ is unset.
	local := NewHanzoKV("kv://127.0.0.1:6379/0")
	if local == nil || local.client == nil || local.zap != nil {
		t.Fatalf("NewHanzoKV(loopback) without RequirePQ: got %+v, want RESP client", local)
	}
	_ = local.Close()

	// Plaintext loopback RESP fails closed when HANZO_ZAP_REQUIRE_PQ=true.
	t.Setenv(cloudzt.RequirePQEnv, "true")
	if got := NewHanzoKV("kv://127.0.0.1:6379/0"); got != nil {
		_ = got.Close()
		t.Fatal("NewHanzoKV(loopback plaintext) succeeded with HANZO_ZAP_REQUIRE_PQ=true, want nil fail-closed")
	}
}
