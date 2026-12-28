// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package dns

import (
	"context"
	"errors"
	"net/http"
	"testing"

	cloudzt "hanzo.ai/cloud/sdk/zt"
)

func TestDNSInternalZAPPromotionAndRequirePQ(t *testing.T) {
	t.Setenv("HANZO_DNS_ZAP_ADDR", "")
	t.Setenv(cloudzt.RequirePQEnv, "")

	for _, tc := range []struct {
		urlEnv   string
		wantAddr string
	}{
		{"http://dns.zt:8443", "dns.zt:9654"},
		{"https://hanzo-dns.kube-system.svc:8443", "hanzo-dns-zap.kube-system.svc:9654"},
		{"http://dns.hanzo.svc.cluster.local:8443", "hanzo-dns-zap.kube-system.svc:9654"},
	} {
		t.Setenv("HANZO_DNS_URL", tc.urlEnv)
		p := newHanzoPlane()
		if p.zap == nil || p.base != "" {
			t.Fatalf("newHanzoPlane(%q): zap=%v base=%q, want Pure-PQ ZAP with empty HTTP base", tc.urlEnv, p.zap != nil, p.base)
		}
		if len(p.zap.addrs) != 1 || p.zap.addrs[0] != tc.wantAddr {
			t.Fatalf("newHanzoPlane(%q): addrs=%v, want [%s]", tc.urlEnv, p.zap.addrs, tc.wantAddr)
		}
	}

	t.Setenv("HANZO_DNS_URL", "http://127.0.0.1:18053")
	t.Setenv(cloudzt.RequirePQEnv, "true")
	p := newHanzoPlane()
	if _, err := p.send(context.Background(), Call{Method: http.MethodGet, Path: "/v1/dns/health"}); !errors.Is(err, cloudzt.ErrPQRequired) {
		t.Fatalf("send(plaintext http) under RequirePQ: err=%v, want ErrPQRequired", err)
	}
}
