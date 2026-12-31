// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package env

import (
	"os"
	"strings"
)

const (
	// CloudZAPOnlyEnv disables legacy plaintext internal HTTP listeners
	// (:8080/:8000, :9090 ops HTTP, PubSub :8222 monitor, PubSub HA :8223 probe)
	// so Cloud serves exclusively over Pure-PQ ZAP (:9653) and PQ-TLS PubSub.
	CloudZAPOnlyEnv = "CLOUD_ZAP_ONLY"

	// HanzoZAPOnlyEnv is the fleet-wide kill switch equivalent to CLOUD_ZAP_ONLY.
	HanzoZAPOnlyEnv = "HANZO_ZAP_ONLY"

	// HTTPAddrEnv is the explicit HTTP listen override. Setting HTTP_ADDR=""
	// (or "off"/"disabled") disables the HTTP listener so only :9653 ZAP binds;
	// setting HTTP_ADDR="127.0.0.1:8000" confines HTTP to loopback.
	HTTPAddrEnv = "HTTP_ADDR"
)

// ZAPOnly reports whether legacy internal plaintext HTTP listeners are disabled
// via CLOUD_ZAP_ONLY=true or HANZO_ZAP_ONLY=true.
func ZAPOnly() bool {
	return Bool(CloudZAPOnlyEnv, false) || Bool(HanzoZAPOnlyEnv, false)
}

// DisabledValue reports whether a listener/port setting explicitly opts out
// ("", "off", "false", "0", "none", "disabled").
func DisabledValue(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "0", "off", "false", "none", "disabled":
		return true
	default:
		return false
	}
}

// ResolveHTTPListen returns the effective HTTP listen address:
//   - "" when CLOUD_ZAP_ONLY=true or HANZO_ZAP_ONLY=true;
//   - trimmed CLOUD_LISTEN (or "" if explicitly set empty/disabled);
//   - trimmed HTTP_ADDR (or "" if explicitly set empty/disabled);
//   - def when neither variable is present in the environment.
func ResolveHTTPListen(def string) string {
	if ZAPOnly() {
		return ""
	}
	for _, key := range []string{"CLOUD_LISTEN", HTTPAddrEnv} {
		if v, ok := os.LookupEnv(key); ok {
			v = strings.TrimSpace(v)
			if DisabledValue(v) {
				return ""
			}
			return v
		}
	}
	return def
}
