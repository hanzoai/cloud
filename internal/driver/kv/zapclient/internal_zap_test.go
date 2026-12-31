// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package zapclient

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestInternalZAPEndpointAndResolve(t *testing.T) {
	t.Setenv(envKVZAPURL, "")

	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		// Explicit ZAP endpoints (scheme, :9653 port, or kv-zap service) select Pure-PQ ZAP.
		{"kv://kv.hanzo.svc:9653", "zap+pq://kv.hanzo.svc:9653", true},
		{"kv://user:pass@kv-ha.hanzo.svc.cluster.local:9653/2", "zap+pq://user:pass@kv-ha.hanzo.svc.cluster.local:9653/2", true},
		{"kv://:secret@kv-zap.zt:6381", "zap+pq://:secret@kv-zap.zt:9653", true},
		{"zt://:secret@kv-zap", "zap+pq://:secret@kv-zap.zt:9653", true},
		{"kv://kv-zap.hanzo.svc.cluster.local:6380/0", "zap+pq://kv-zap.hanzo.svc.cluster.local:9653/0", true},
		{"kv://127.0.0.1:9653/0", "zap+pq://127.0.0.1:9653/0", true},
		{"zap+pq://127.0.0.1:19653/0", "zap+pq://127.0.0.1:19653/0", true},
		// Embedded hanzod Quasar ZapDB KV (:9182, ZAP_MSG_KV_BIN=302).
		{"zap+pq://127.0.0.1:9182/0", "zap+pq://127.0.0.1:9182/0", true},
		{"zap+purepq://hanzod.zt:9182/0", "zap+purepq://hanzod.zt:9182/0", true},
		{"zap://hanzod.zt:9182/0", "zap://hanzod.zt:9182/0", true},
		{"kv://127.0.0.1:9182/0", "zap+pq://127.0.0.1:9182/0", true},
		{"kv://hanzod.zt:9182/0", "zap+pq://hanzod.zt:9182/0", true},
		{"zt://hanzod", "zap+pq://hanzod.zt:9182", true},
		{"hanzod.zt", "zap+pq://hanzod.zt:9182", true},
		{"hanzod.zt:9182", "zap+pq://hanzod.zt:9182", true},
		// Live RESP ports (:6380/:6381/:6379) stay on RESP (sts/kv has no :9653 ZAP listener yet).
		{"kv://:secret@kv-ha.hanzo.svc.cluster.local:6381", "", false},
		{"kv://kv.hanzo.svc.cluster.local:6380/0", "", false},
		{"kv://:secret@kv.zt:6381", "", false},
		{"kv://127.0.0.1:6379/0", "", false},
		{"redis://localhost:6379", "", false},
		{"rediss://external.redis.example:6379/0", "", false},
		{"", "", false},
	}

	for _, tc := range cases {
		got, ok := InternalZAPEndpoint(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Errorf("InternalZAPEndpoint(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}

	t.Run("KV_ZAP_URL override takes precedence", func(t *testing.T) {
		t.Setenv(envKVZAPURL, "kv.zt:9653")
		eff, ok := ResolveEndpoint("kv://:secret@kv-ha.hanzo.svc.cluster.local:6381")
		if !ok || eff != "zap+pq://kv.zt:9653" {
			t.Fatalf("ResolveEndpoint with KV_ZAP_URL = (%q, %v), want (zap+pq://kv.zt:9653, true)", eff, ok)
		}
		t.Setenv(envKVZAPURL, "zap+purepq://hanzod.zt:9182/0")
		eff, ok = ResolveEndpoint("kv://:secret@kv.zt:6381")
		if !ok || eff != "zap+purepq://hanzod.zt:9182/0" {
			t.Fatalf("ResolveEndpoint with embedded KV_ZAP_URL = (%q, %v), want (zap+purepq://hanzod.zt:9182/0, true)", eff, ok)
		}
	})

	t.Run("ParseZAPURL accepts embedded hanzod Pure-PQ URLs", func(t *testing.T) {
		cases := []struct {
			raw      string
			wantAddr string
			wantDB   int
		}{
			{"zap+pq://127.0.0.1:9182/0", "127.0.0.1:9182", 0},
			{"zap+purepq://hanzod.zt:9182/0", "hanzod.zt:9182", 0},
			{"zap://hanzod.zt:9182/5", "hanzod.zt:9182", 5},
			{"zap+pq://hanzod.zt/0", "hanzod.zt:9182", 0},
			{"zap+pq+zt://hanzod/1", "hanzod.zt:9182", 1},
		}
		for _, tc := range cases {
			opts, err := ParseZAPURL(tc.raw)
			if err != nil {
				t.Fatalf("ParseZAPURL(%q): %v", tc.raw, err)
			}
			if opts.Addr != tc.wantAddr || opts.DB != tc.wantDB {
				t.Errorf("ParseZAPURL(%q) = (addr=%q, db=%d), want (addr=%q, db=%d)", tc.raw, opts.Addr, opts.DB, tc.wantAddr, tc.wantDB)
			}
		}
	})

	t.Run("resolveKVZAPTLSEnv honors HA_QUASAR_TLS_DIR", func(t *testing.T) {
		dir := t.TempDir()
		for _, name := range []string{"ca.crt", "tls.crt", "tls.key"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("stub"), 0o600); err != nil {
				t.Fatalf("write %s: %v", name, err)
			}
		}
		t.Setenv(envKVZAPTLSCert, "")
		t.Setenv(envKVZAPTLSKey, "")
		t.Setenv(envKVZAPTLSCA, "")
		t.Setenv(envHanzoZAPTLSCert, "")
		t.Setenv(envHanzoZAPTLSKey, "")
		t.Setenv(envHanzoZAPTLSCA, "")
		t.Setenv(envHanzoPQTLSDIR, "")
		t.Setenv(envHAQuasarTLSDir, dir)

		var opts ZAPOptions
		if err := resolveKVZAPTLSEnv(&opts); err != nil {
			t.Fatalf("resolveKVZAPTLSEnv(HA_QUASAR_TLS_DIR): %v", err)
		}
		if opts.CAFile != filepath.Join(dir, "ca.crt") ||
			opts.CertFile != filepath.Join(dir, "tls.crt") ||
			opts.KeyFile != filepath.Join(dir, "tls.key") {
			t.Fatalf("HA_QUASAR_TLS_DIR not applied: got %+v", opts)
		}
	})

	t.Run("concurrent resolution is race-free", func(t *testing.T) {
		t.Setenv(envKVZAPURL, "")
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 50 {
					eff, ok := ResolveEndpoint("kv://kv.hanzo.svc.cluster.local:9653/0")
					if !ok || eff != "zap+pq://kv.hanzo.svc.cluster.local:9653/0" {
						t.Errorf("unexpected ResolveEndpoint = (%q, %v)", eff, ok)
						return
					}
				}
			}()
		}
		wg.Wait()
	})
}
