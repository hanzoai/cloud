// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package zapclient

import (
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
		{"kv://kv.hanzo.svc:6379", "zap+pq://kv.hanzo.svc:9653", true},
		{"kv://user:pass@kv.hanzo.svc.cluster.local:6379/2", "zap+pq://user:pass@kv.hanzo.svc.cluster.local:9653/2", true},
		{"redis://:secret@valkey.hanzo.svc:6379/0", "zap+pq://:secret@valkey.hanzo.svc:9653/0", true},
		{"kv://:secret@kv.zt:6381", "zap+pq://:secret@kv.zt:9653", true},
		{"zt://:secret@kv", "zap+pq://:secret@kv.zt:9653", true},
		{"kv+zt://:secret@kv", "zap+pq://:secret@kv.zt:9653", true},
		{"kvs://:secret@kv.zt:6381", "zap+pq://:secret@kv.zt:9653", true},
		{"kv://127.0.0.1:9653/0", "zap+pq://127.0.0.1:9653/0", true},
		{"zap+pq://127.0.0.1:19653/0", "zap+pq://127.0.0.1:19653/0", true},
		// Loopback & external BYO stay RESP.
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
		eff, ok := ResolveEndpoint("kv://127.0.0.1:6379/0")
		if !ok || eff != "zap+pq://kv.zt:9653" {
			t.Fatalf("ResolveEndpoint with KV_ZAP_URL = (%q, %v), want (zap+pq://kv.zt:9653, true)", eff, ok)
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
					eff, ok := ResolveEndpoint("kv://kv.hanzo.svc.cluster.local:6379/0")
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
