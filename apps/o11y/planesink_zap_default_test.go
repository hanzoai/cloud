// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package o11y

import (
	"context"
	"errors"
	"testing"

	cloudzt "hanzo.ai/cloud/sdk/zt"
)

func TestDatastoreZAPDSNAutoPromotionAndRequirePQ(t *testing.T) {
	for _, k := range []string{
		"O11Y_DATASTORE_ZAP_DSN",
		"DATASTORE_ZAP_ADDR",
		"DATASTORE_ZAP_URL",
		"O11Y_DATASTORE_DSN",
		"O11Y_TELEMETRYSTORE_DATASTORE_DSN",
		"DATASTORE_URL",
		"DATASTORE_ADDR",
		cloudzt.RequirePQEnv,
	} {
		t.Setenv(k, "")
	}

	t.Setenv("O11Y_DATASTORE_DSN", "tcp://datastore.hanzo.svc.cluster.local:9010/event")
	if got := datastoreZAPDSN(); got != "zap+pq://datastore.hanzo.svc.cluster.local:9996/event" {
		t.Fatalf("datastoreZAPDSN() = %q, want zap+pq://datastore.hanzo.svc.cluster.local:9996/event", got)
	}

	t.Setenv("O11Y_DATASTORE_DSN", "")
	t.Setenv(cloudzt.RequirePQEnv, "true")
	if got := datastoreZAPDSN(); got != "zap+pq://datastore-zap.zt:9996" {
		t.Fatalf("datastoreZAPDSN() under RequirePQ = %q, want zap+pq://datastore-zap.zt:9996", got)
	}

	if _, err := newDatastoreSink(context.Background(), "tcp://127.0.0.1:9000/event"); !errors.Is(err, cloudzt.ErrPQRequired) {
		t.Fatalf("newDatastoreSink(plaintext) under RequirePQ: err=%v, want ErrPQRequired", err)
	}

	t.Setenv("O11Y_DATASTORE_DSN", "")
	t.Setenv("O11Y_TELEMETRYSTORE_DATASTORE_DSN", "")
	t.Setenv("O11Y_DATASTORE_ZAP_DSN", "zap+pq://datastore.hanzo.svc.cluster.local:9996/event")
	if got := planeSinkDSN(); got != "zap+pq://datastore.hanzo.svc.cluster.local:9996/event" {
		t.Fatalf("planeSinkDSN() = %q, want zap+pq://datastore.hanzo.svc.cluster.local:9996/event", got)
	}
}
