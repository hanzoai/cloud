// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package zt

import (
	"os"
	"strings"

	"hanzo.ai/fabric"
)

const (
	// DefaultZAPPort is the canonical Pure-PQ ZAP port (HIP-0114). Port-less
	// zap://<host> endpoints default to :9999 just as https:// defaults to :443.
	DefaultZAPPort = "9999"

	// Canonical zero-config Pure-PQ ZAP endpoints over the Hanzo Zero Trust
	// mesh (ML-KEM-1024 + FIPS 204 ML-DSA-65, NextProtos: nil, fail-closed).
	DefaultCloudEndpoint  = "zap://cloud.zt"
	DefaultS3Endpoint     = "zap://s3.zt"
	DefaultMPCEndpoint    = "zap://mpc.zt"
	DefaultMPCAPIEndpoint = "zap://mpc-api.zt"
	DefaultEgressEndpoint = "zap://egress.zt"
	DefaultPubSubEndpoint = "zap://pubsub.zt"
)

// InClusterMode reports whether this process is running inside a Kubernetes
// cluster or with an explicit Hanzo Zero Trust controller configured.
func InClusterMode() bool { return fabric.InClusterMode() }

// ResolveServiceEndpoint returns explicit when non-empty; otherwise returns
// "zap://<service>.zt" when InClusterMode is true, or "" outside cluster/ZT mode.
func ResolveServiceEndpoint(explicit, service string) string {
	if s := strings.TrimSpace(explicit); s != "" {
		return s
	}
	svc := strings.TrimSpace(service)
	if svc == "" || !InClusterMode() {
		return ""
	}
	if strings.Contains(svc, "://") {
		return svc
	}
	return "zap://" + strings.TrimSuffix(strings.ToLower(svc), Suffix) + Suffix
}

// DefaultEgressURL resolves the effective hanzo-egress endpoint from explicit
// HANZO_EGRESS_URL / EGRESS_URL overrides, falling back to zap://egress.zt in
// cluster/ZT mode.
func DefaultEgressURL() string {
	for _, k := range []string{"HANZO_EGRESS_URL", "EGRESS_URL"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ResolveServiceEndpoint("", "egress")
}
