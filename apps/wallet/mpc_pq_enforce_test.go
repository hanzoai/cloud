// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package wallet

import (
	"context"
	"errors"
	"net/http"
	"testing"

	cloudzt "hanzo.ai/cloud/sdk/zt"
)

func TestMPCInternalZAPPromotionAndRequirePQ(t *testing.T) {
	t.Setenv(envMPCZAPAddr, "")
	t.Setenv(envMPCAddr, "http://mpc-api-svc.hanzo-mpc.svc.cluster.local:9800,http://mpc.zt:9800")

	nodes := resolveMPCNodes()
	if len(nodes) != 2 ||
		nodes[0] != "zap+pq://mpc-api-svc.hanzo-mpc.svc.cluster.local:9801" ||
		nodes[1] != "zt://mpc" {
		t.Fatalf("resolveMPCNodes = %v, want [zap+pq://mpc-api-svc.hanzo-mpc.svc.cluster.local:9801 zt://mpc]", nodes)
	}

	t.Setenv(cloudzt.RequirePQEnv, "true")
	for _, ep := range []string{"http://127.0.0.1:9800", "zap://127.0.0.1:9801"} {
		cli := newMPCClient([]string{ep}, []byte("secret-key"))
		err := cli.doOp(context.Background(), opMPCStatus, http.MethodGet, "/status", nil, nil)
		if !errors.Is(err, cloudzt.ErrPQRequired) {
			t.Fatalf("doOp(%q) under RequirePQ: err=%v, want ErrPQRequired", ep, err)
		}
	}
}
