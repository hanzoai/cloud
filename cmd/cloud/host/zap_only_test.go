// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package host

import (
	"reflect"
	"strings"
	"testing"

	"hanzo.ai/cloud/sdk/env"
)

func TestHostListenAddrs_ZAPOnlyKillSwitch(t *testing.T) {
	t.Run("default binds ZAP and HTTP", func(t *testing.T) {
		t.Setenv(env.CloudZAPOnlyEnv, "")
		t.Setenv(env.HanzoZAPOnlyEnv, "")
		addrs, waitAddr, err := hostListenAddrs(":8080", "127.0.0.1:9653", []string{"peer://:9654"})
		if err != nil {
			t.Fatalf("hostListenAddrs: %v", err)
		}
		want := []string{"127.0.0.1:9653", "http://:8080", "peer://:9654"}
		if !reflect.DeepEqual(addrs, want) || waitAddr != ":8080" {
			t.Fatalf("got (%v, %q), want (%v, :8080)", addrs, waitAddr, want)
		}
	})

	for _, envKey := range []string{env.CloudZAPOnlyEnv, env.HanzoZAPOnlyEnv} {
		t.Run(envKey+"=true disables HTTP :8080 and :8000", func(t *testing.T) {
			t.Setenv(env.CloudZAPOnlyEnv, "")
			t.Setenv(env.HanzoZAPOnlyEnv, "")
			t.Setenv(envKey, "true")

			for _, httpAddr := range []string{":8080", ":8000"} {
				addrs, waitAddr, err := hostListenAddrs(httpAddr, ":9653", []string{"peer://:9654"})
				if err != nil {
					t.Fatalf("hostListenAddrs(%s): %v", httpAddr, err)
				}
				want := []string{":9653", "peer://:9654"}
				if !reflect.DeepEqual(addrs, want) {
					t.Fatalf("addrs = %v, want %v (HTTP %s must be disabled)", addrs, want, httpAddr)
				}
				if waitAddr != ":9653" {
					t.Fatalf("waitAddr = %q, want :9653", waitAddr)
				}
				for _, a := range addrs {
					if strings.HasPrefix(a, "http://") {
						t.Fatalf("plaintext HTTP listener %q remained under %s=true", a, envKey)
					}
				}
			}
		})
	}

	t.Run("ZAP-only fails closed without ZAP listen address", func(t *testing.T) {
		t.Setenv(env.CloudZAPOnlyEnv, "true")
		if _, _, err := hostListenAddrs(":8080", "", nil); err == nil {
			t.Fatal("expected error when CLOUD_ZAP_ONLY=true with empty zapAddr")
		}
	})

	t.Run("empty HTTP_ADDR binds ONLY :9653 with zero side listeners", func(t *testing.T) {
		t.Setenv(env.CloudZAPOnlyEnv, "")
		t.Setenv(env.HanzoZAPOnlyEnv, "")
		t.Setenv("CLOUD_LISTEN", "")
		t.Setenv(env.HTTPAddrEnv, "")

		httpAddr := env.ResolveHTTPListen(":8080")
		addrs, waitAddr, err := hostListenAddrs(httpAddr, ":9653", nil)
		if err != nil {
			t.Fatalf("hostListenAddrs: %v", err)
		}
		want := []string{":9653"}
		if !reflect.DeepEqual(addrs, want) || waitAddr != ":9653" {
			t.Fatalf("got (%v, %q), want (%v, :9653)", addrs, waitAddr, want)
		}
	})

	t.Run("loopback HTTP_ADDR=127.0.0.1:8000 confines HTTP to loopback beside :9653", func(t *testing.T) {
		t.Setenv(env.CloudZAPOnlyEnv, "")
		t.Setenv(env.HanzoZAPOnlyEnv, "")
		t.Setenv("CLOUD_LISTEN", "127.0.0.1:8000")

		httpAddr := env.ResolveHTTPListen(":8080")
		addrs, waitAddr, err := hostListenAddrs(httpAddr, ":9653", nil)
		if err != nil {
			t.Fatalf("hostListenAddrs: %v", err)
		}
		want := []string{":9653", "http://127.0.0.1:8000"}
		if !reflect.DeepEqual(addrs, want) || waitAddr != "127.0.0.1:8000" {
			t.Fatalf("got (%v, %q), want (%v, 127.0.0.1:8000)", addrs, waitAddr, want)
		}
	})
}
