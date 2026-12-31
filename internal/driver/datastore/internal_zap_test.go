// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package datastore

import (
	"sync"
	"testing"
)

func TestInternalZAPEndpointPromotion(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"tcps://datastore:9440", "zap+pq://datastore:9996", true},
		{"datastore:9440", "zap+pq://datastore:9996", true},
		{"datastore-headless:9010", "zap+pq://datastore-headless:9996", true},
		{"datastore.hanzo.svc.cluster.local:9010", "zap+pq://datastore.hanzo.svc.cluster.local:9996", true},
		{"datastore.hanzo.svc:9000", "zap+pq://datastore.hanzo.svc:9996", true},
		{"tcp://hanzo:secret@datastore.hanzo.svc.cluster.local:9010/event", "zap+pq://hanzo:secret@datastore.hanzo.svc.cluster.local:9996/event", true},
		{"http://datastore.hanzo.svc.cluster.local:8123/hanzo", "zap+pq://datastore.hanzo.svc.cluster.local:9996/hanzo", true},
		{"https://datastore.hanzo.svc.cluster.local:8443/hanzo?secure=true&username=o11y", "zap+pq://datastore.hanzo.svc.cluster.local:9996/hanzo?username=o11y", true},
		{"datastore.zt", "zap+pq://datastore-zap.zt:9996", true},
		{"datastore.zt:9010", "zap+pq://datastore-zap.zt:9996", true},
		{"datastore-zap.zt:9996", "zap+pq://datastore-zap.zt:9996", true},
		{"zt://datastore", "zap+pq://datastore-zap.zt:9996", true},
		{"zt://datastore-zap", "zap+pq://datastore-zap.zt:9996", true},
		{"tcp+zt://datastore/event", "zap+pq://datastore-zap.zt:9996/event", true},
		{"http://datastore-http.zt:8123", "zap+pq://datastore-zap.zt:9996", true},
		{"datastore-0.datastore-headless.hanzo.svc.cluster.local:9010", "zap+pq://datastore-0.datastore-headless.hanzo.svc.cluster.local:9996", true},
		{"127.0.0.1:9996", "zap+pq://127.0.0.1:9996", true},
		{"zap+pq://127.0.0.1:19996/hanzo", "zap+pq://127.0.0.1:19996/hanzo", true},
		// Loopback / local dev / external BYO stay non-ZAP.
		{"127.0.0.1:9000", "", false},
		{"http://127.0.0.1:8123", "", false},
		{"localhost:9000", "", false},
		{"ch.external.example:9440", "", false},
		{"", "", false},
	}

	for _, tc := range cases {
		got, ok := InternalZAPEndpoint(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Errorf("InternalZAPEndpoint(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestMirrorNewPromotesInternalDatastoreToPurePQZAP(t *testing.T) {
	t.Setenv(envHanzoPQTLSDIR, t.TempDir())
	t.Setenv(envAuditZAPAddr, "")
	t.Setenv("CLOUD_AUDIT_DATASTORE_DB", "hanzo")
	t.Setenv("CLOUD_AUDIT_DATASTORE_TABLE", "audit_log")

	for _, tc := range []struct {
		envAddr  string
		wantAddr string
	}{
		{"tcps://datastore:9440", "datastore:9996"},
		{"datastore.hanzo.svc.cluster.local:9010", "datastore.hanzo.svc.cluster.local:9996"},
		{"datastore.zt:9010", "datastore-zap.zt:9996"},
		{"datastore-zap.zt:9996", "datastore-zap.zt:9996"},
		{"zt://datastore", "datastore-zap.zt:9996"},
	} {
		t.Run(tc.envAddr, func(t *testing.T) {
			t.Setenv("CLOUD_AUDIT_DATASTORE_ADDR", tc.envAddr)
			raw, err := New(nil)
			if err != nil {
				t.Fatalf("New(%q): %v", tc.envAddr, err)
			}
			m, ok := raw.(*mirror)
			if !ok || m == nil {
				t.Fatalf("New(%q) did not return *mirror", tc.envAddr)
			}
			defer func() { _ = m.Close() }()
			if m.zap == nil {
				t.Fatalf("New(%q): m.zap == nil, want Pure-PQ ZAP client", tc.envAddr)
			}
			if m.zap.addr != tc.wantAddr {
				t.Fatalf("New(%q): m.zap.addr = %q, want %q", tc.envAddr, m.zap.addr, tc.wantAddr)
			}
		})
	}

	t.Run("CLOUD_AUDIT_DATASTORE_ZAP_ADDR override wins", func(t *testing.T) {
		t.Setenv("CLOUD_AUDIT_DATASTORE_ADDR", "127.0.0.1:9000")
		t.Setenv(envAuditZAPAddr, "datastore-zap.zt:9996")
		raw, err := New(nil)
		if err != nil {
			t.Fatalf("New with override: %v", err)
		}
		m := raw.(*mirror)
		defer func() { _ = m.Close() }()
		if m.zap == nil || m.zap.addr != "datastore-zap.zt:9996" {
			t.Fatalf("override m.zap = %+v, want addr datastore-zap.zt:9996", m.zap)
		}
	})

	t.Run("concurrent resolution is race-free", func(t *testing.T) {
		t.Setenv(envAuditZAPAddr, "")
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 50 {
					eff, ok := ResolveAuditEndpoint("datastore.hanzo.svc.cluster.local:9010")
					if !ok || eff != "zap+pq://datastore.hanzo.svc.cluster.local:9996" {
						t.Errorf("unexpected ResolveAuditEndpoint = (%q, %v)", eff, ok)
						return
					}
				}
			}()
		}
		wg.Wait()
	})
}

func TestIsQueryIDEmptyErr(t *testing.T) {
	if !IsQueryIDEmptyErr(errMsg("datastore zap: e.what() = Query id cannot be empty")) {
		t.Fatal("expected IsQueryIDEmptyErr to match Code 49 query_id message")
	}
	if IsQueryIDEmptyErr(errMsg("connection refused")) {
		t.Fatal("unexpected match on unrelated error")
	}
	if IsQueryIDEmptyErr(nil) {
		t.Fatal("unexpected match on nil error")
	}
}

type errMsg string

func (e errMsg) Error() string { return string(e) }
