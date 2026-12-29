// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package env

import "testing"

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
