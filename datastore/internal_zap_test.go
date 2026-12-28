// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package datastore

import (
	"context"
	"errors"
	"testing"

	"hanzo.ai/cloud/internal/driver/pq"
	ormds "hanzo.ai/orm/datastore"
)

func TestOpenForConfigPromotesInternalToPurePQZAPAndFailsClosed(t *testing.T) {
	t.Run("internal cluster addr promotes to Pure-PQ ZAP", func(t *testing.T) {
		t.Setenv(pq.RequirePQEnv, "")
		w := openForConfig(ormds.Config{
			Addr:     "datastore.hanzo.svc.cluster.local:9010",
			Database: "hanzo",
		})
		zw, ok := w.(*zapWarehouse)
		if !ok {
			t.Fatalf("openForConfig(internal) returned %T, want *zapWarehouse", w)
		}
		defer func() { _ = zw.Close() }()
		if zw.disabled {
			t.Fatal("expected enabled zapWarehouse")
		}
		if zw.opts.Addr != "datastore.hanzo.svc.cluster.local:9996" {
			t.Fatalf("zapWarehouse addr = %q, want datastore.hanzo.svc.cluster.local:9996", zw.opts.Addr)
		}
	})

	t.Run("plaintext loopback fails closed when HANZO_ZAP_REQUIRE_PQ=true", func(t *testing.T) {
		t.Setenv(pq.RequirePQEnv, "true")
		w := openForConfig(ormds.Config{
			Addr:     "127.0.0.1:9000",
			Database: "hanzo",
		})
		zw, ok := w.(*zapWarehouse)
		if !ok || !zw.disabled {
			t.Fatalf("expected disabled zapWarehouse under RequirePQ=true, got %T (disabled=%v)", w, ok && zw.disabled)
		}
		if err := zw.Wait(context.Background()); !errors.Is(err, ormds.ErrUnavailable) {
			t.Fatalf("Wait() = %v, want ormds.ErrUnavailable", err)
		}
	})

	t.Run("Configured detects DATASTORE_ZAP_ADDR without DATASTORE_ADDR", func(t *testing.T) {
		t.Setenv("DATASTORE_ADDR", "")
		t.Setenv("DATASTORE_URL", "")
		t.Setenv("DATASTORE_ZAP_ADDR", "")
		t.Setenv("DATASTORE_ZAP_URL", "")
		if Configured() {
			t.Fatal("Configured() = true when all datastore env vars are empty")
		}
		t.Setenv("DATASTORE_ZAP_ADDR", "zap+pq://datastore.hanzo.svc.cluster.local:9996")
		if !Configured() {
			t.Fatal("Configured() = false when DATASTORE_ZAP_ADDR is set")
		}
	})
}
