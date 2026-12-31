// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package env

import (
	"os"
	"testing"
)

func TestZAPOnly(t *testing.T) {
	t.Setenv(CloudZAPOnlyEnv, "")
	t.Setenv(HanzoZAPOnlyEnv, "")
	if ZAPOnly() {
		t.Fatal("ZAPOnly() = true when unset, want false")
	}

	t.Setenv(CloudZAPOnlyEnv, "true")
	if !ZAPOnly() {
		t.Fatal("ZAPOnly() = false with CLOUD_ZAP_ONLY=true, want true")
	}

	t.Setenv(CloudZAPOnlyEnv, "false")
	t.Setenv(HanzoZAPOnlyEnv, "true")
	if !ZAPOnly() {
		t.Fatal("ZAPOnly() = false with HANZO_ZAP_ONLY=true, want true")
	}
}

func TestDisabledValue(t *testing.T) {
	for _, v := range []string{"", " ", "0", "off", "OFF", "false", "none", "disabled"} {
		if !DisabledValue(v) {
			t.Errorf("DisabledValue(%q) = false, want true", v)
		}
	}
	for _, v := range []string{"8222", ":8223", "127.0.0.1:8223", "zap+pq://:8223"} {
		if DisabledValue(v) {
			t.Errorf("DisabledValue(%q) = true, want false", v)
		}
	}
}

func unsetForTest(t *testing.T, key string) {
	t.Helper()
	prev, existed := os.LookupEnv(key)
	_ = os.Unsetenv(key)
	t.Cleanup(func() {
		if existed {
			_ = os.Setenv(key, prev)
		} else {
			_ = os.Unsetenv(key)
		}
	})
}

func TestResolveHTTPListen(t *testing.T) {
	t.Setenv(CloudZAPOnlyEnv, "")
	t.Setenv(HanzoZAPOnlyEnv, "")
	unsetForTest(t, "CLOUD_LISTEN")
	unsetForTest(t, HTTPAddrEnv)

	if got := ResolveHTTPListen(":8080"); got != ":8080" {
		t.Fatalf("unset ResolveHTTPListen = %q, want :8080", got)
	}

	t.Setenv(HTTPAddrEnv, "")
	if got := ResolveHTTPListen(":8080"); got != "" {
		t.Fatalf("HTTP_ADDR=\"\" ResolveHTTPListen = %q, want empty", got)
	}

	t.Setenv(HTTPAddrEnv, "127.0.0.1:8000")
	if got := ResolveHTTPListen(":8080"); got != "127.0.0.1:8000" {
		t.Fatalf("HTTP_ADDR=127.0.0.1:8000 ResolveHTTPListen = %q, want 127.0.0.1:8000", got)
	}

	t.Setenv(CloudZAPOnlyEnv, "true")
	if got := ResolveHTTPListen(":8080"); got != "" {
		t.Fatalf("CLOUD_ZAP_ONLY=true ResolveHTTPListen = %q, want empty", got)
	}
}
