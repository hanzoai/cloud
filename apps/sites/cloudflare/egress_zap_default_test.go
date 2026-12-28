// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package cloudflare

import (
	"errors"
	"net/http"
	"testing"

	cloudzt "hanzo.ai/cloud/sdk/zt"
)

func TestEgressInternalZAPPromotionAndRequirePQ(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"http://egress.zt:8080", "zap+pq://egress.zt:9653"},
		{"http://egress.hanzo.svc:8080", "zap+pq://egress.hanzo.svc:9653"},
		{"https://egress.hanzo.svc.cluster.local:9653", "zap+pq://egress.hanzo.svc.cluster.local:9653"},
		{"http://hanzo-egress.hanzo.svc.cluster.local", "zap+pq://hanzo-egress.hanzo.svc.cluster.local:9653"},
		{"http://127.0.0.1:18080", "http://127.0.0.1:18080"},
	} {
		u, err := parseEgressBaseURL(tc.in)
		if err != nil {
			t.Fatalf("parseEgressBaseURL(%q): %v", tc.in, err)
		}
		if u.String() != tc.want {
			t.Errorf("parseEgressBaseURL(%q) = %q, want %q", tc.in, u.String(), tc.want)
		}
	}

	t.Setenv(cloudzt.RequirePQEnv, "true")
	rt := newEgressRoundTripper(http.DefaultTransport)
	req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:18080/v1/route/cloudflare/client/v4/zones", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.RoundTrip(req); !errors.Is(err, cloudzt.ErrPQRequired) {
		t.Fatalf("RoundTrip(plaintext http) under RequirePQ: err=%v, want ErrPQRequired", err)
	}
}
