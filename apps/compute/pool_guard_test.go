// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package compute

import (
	"bytes"
	"context"
	"database/sql"
	"net/http"
	"testing"
)

// Use the real in-process routes and local store. No provider network access.
type poolSpy struct {
	stubCloudDriver
	enabled               bool
	create, scale, remove int
}

func (s *poolSpy) Configured() bool { return s.enabled }
func (s *poolSpy) CreateNodePool(ctx context.Context, org, cluster string, in *poolCreate) (nodePoolRecord, error) {
	s.create++
	return s.stubCloudDriver.CreateNodePool(ctx, org, cluster, in)
}
func (s *poolSpy) ScaleNodePool(ctx context.Context, org, cluster, id string, count int) (nodePoolRecord, error) {
	s.scale++
	return s.stubCloudDriver.ScaleNodePool(ctx, org, cluster, id, count)
}
func (s *poolSpy) DeleteNodePool(ctx context.Context, org, cluster, id string) error {
	s.remove++
	return s.stubCloudDriver.DeleteNodePool(ctx, org, cluster, id)
}

const testPools = "/v1/compute/clusters/c1/pools"

func TestNativePoolRejectsUnavailableTargets(t *testing.T) {
	for _, tc := range []struct {
		name, provider, registered string
		configured                 bool
		want                       int
	}{
		{"no credentials", "digitalocean", "", false, 503},
		{"unsupported kind", "aws", "", true, 422},
		{"named account", "team-prod", "team-prod", true, 422},
		{"ambiguous house account", "digitalocean", "DigitalOcean", true, 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spy := &poolSpy{enabled: tc.configured}
			app := mountNative(t, spy)
			if tc.registered != "" {
				status, raw := nativeReq(t, app, http.MethodPost, "/v1/compute/providers", "acme", true, map[string]any{"name": tc.registered, "type": "DigitalOcean", "credentialsRef": "kms://acme/compute/test"})
				if status != 201 {
					t.Fatalf("account setup %d: %s", status, raw)
				}
			}
			code, raw := nativeReq(t, app, http.MethodPost, testPools, "acme", true, map[string]any{"provider": tc.provider, "name": "workers", "size": "s-2vcpu-4gb", "count": 1})
			if code != tc.want || spy.create != 0 {
				t.Errorf("create status=%d calls=%d, want %d without provider I/O: %s", code, spy.create, tc.want, raw)
			}
			code, raw = nativeReq(t, app, http.MethodGet, "/v1/compute/clusters", "acme", true, nil)
			if code != 200 || bytes.Contains(raw, []byte("workers")) {
				t.Errorf("unexpected inventory %d: %s", code, raw)
			}
		})
	}
}

func TestNativePoolMutationsRequireBoundDriver(t *testing.T) {
	for _, tc := range []struct {
		name, base, provider, org string
		enabled                   bool
		want                      int
	}{
		{"different tenant", testPools, "digitalocean", "other", true, 404},
		{"different cluster", "/v1/compute/clusters/c2/pools", "digitalocean", "acme", true, 404},
		{"different provider", testPools, "aws", "acme", true, 409},
		{"credentials lost", testPools, "digitalocean", "acme", false, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spy := &poolSpy{enabled: true}
			app := mountNative(t, spy)
			code, raw := nativeReq(t, app, http.MethodPost, testPools, "acme", true, map[string]any{"provider": "DigitalOcean", "name": "workers", "size": "s-2vcpu-4gb", "count": 1})
			if code != 201 || spy.create != 1 {
				t.Fatalf("create status=%d calls=%d: %s", code, spy.create, raw)
			}

			spy.enabled = tc.enabled
			id := tc.base + "/dp-workers"
			code, raw = nativeReq(t, app, http.MethodPost, id+"/scale", tc.org, true, map[string]any{"provider": tc.provider, "count": 9})
			if code != tc.want || spy.scale != 0 {
				t.Errorf("scale status=%d calls=%d: %s", code, spy.scale, raw)
			}
			code, raw = nativeReq(t, app, http.MethodDelete, id+"?provider="+tc.provider, tc.org, true, nil)
			if code != tc.want || spy.remove != 0 {
				t.Errorf("delete status=%d calls=%d: %s", code, spy.remove, raw)
			}
			code, raw = nativeReq(t, app, http.MethodGet, "/v1/compute/clusters", "acme", true, nil)
			if code != 200 || !bytes.Contains(raw, []byte(`"count":1`)) {
				t.Errorf("inventory changed %d: %s", code, raw)
			}
		})
	}
}

func TestNativePoolBoundLifecycle(t *testing.T) {
	spy := &poolSpy{enabled: true}
	app := mountNative(t, spy)
	req := map[string]any{"provider": "digitalocean", "name": "workers", "count": 1, "size": "s-2vcpu-4gb"}
	for i, want := range []int{201, 409} {
		got, body := nativeReq(t, app, http.MethodPost, testPools, "acme", true, req)
		if got != want || spy.create != 1 {
			t.Fatalf("create %d: %d calls=%d %s", i, got, spy.create, body)
		}
	}
	got, body := nativeReq(t, app, http.MethodPost, testPools+"/dp-workers/scale", "acme", true, map[string]any{"provider": "digitalocean", "count": 3})
	if got != 200 || spy.scale != 1 || !bytes.Contains(body, []byte(`"count":3`)) {
		t.Fatalf("scale: %d calls=%d %s", got, spy.scale, body)
	}
	got, body = nativeReq(t, app, http.MethodDelete, testPools+"/workers", "acme", true, nil)
	if got != 204 || spy.remove != 1 {
		t.Fatalf("delete: %d calls=%d %s", got, spy.remove, body)
	}
	got, body = nativeReq(t, app, http.MethodGet, "/v1/compute/clusters", "acme", true, nil)
	if got != 200 || bytes.Contains(body, []byte("workers")) {
		t.Fatalf("inventory: %d %s", got, body)
	}
}

func TestNativePoolRejectsAmbiguousKeysAndStaleWrites(t *testing.T) {
	db, err := sql.Open("sqlite", t.TempDir()+"/pool.db")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	st, err := openComputeStore(db)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	a := storedNodePool{Owner: "acme", Provider: "digitalocean", nodePoolRecord: nodePoolRecord{ClusterID: "c1", Name: "workers", PoolID: "dp-workers", Count: 1}}
	if err := st.upsertNodePool(ctx, a); err != nil {
		t.Fatal(err)
	}
	b := a
	b.Name, b.PoolID = "dp-workers", "dp-other"
	if err := st.upsertNodePool(ctx, b); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.getNodePool(ctx, "acme", "dp-workers"); err == nil {
		t.Fatal("accepted a name that also identifies a different pool")
	}
	replacement := a
	replacement.PoolID = "replacement"
	if err := st.upsertNodePool(ctx, replacement); err != nil {
		t.Fatal(err)
	}
	a.Count = 99
	if err := st.updatePoolCapacity(ctx, a); err == nil {
		t.Fatal("accepted stale resize")
	}
	if err := st.deleteNodePool(ctx, a); err == nil {
		t.Fatal("accepted stale deletion")
	}
	row, ok, err := st.getNodePool(ctx, "acme", "workers")
	if err != nil || !ok || row.PoolID != "replacement" || row.Count != 1 {
		t.Fatalf("replacement changed: %#v, %v", row, err)
	}
}

func TestNativePoolWritesRequireClusterAdmin(t *testing.T) {
	spy := &poolSpy{enabled: true}
	app := mountNative(t, spy)
	for _, op := range []struct{ method, path string }{
		{http.MethodPost, testPools},
		{http.MethodPost, testPools + "/workers/scale"},
		{http.MethodDelete, testPools + "/workers"},
	} {
		code, raw := nativeReq(t, app, op.method, op.path, "acme", false, map[string]any{"provider": "digitalocean", "name": "workers", "count": 2})
		if code != 403 {
			t.Errorf("%s %s = %d, want 403: %s", op.method, op.path, code, raw)
		}
	}
	if spy.create+spy.scale+spy.remove != 0 {
		t.Fatal("unauthorized provider call")
	}
}

func TestNativePoolRejectsClusterRebinding(t *testing.T) {
	for _, tc := range []struct {
		name, accountState string
		want               int
	}{
		{"new binding", "active", 409},
		{"disabled binding", "disabled", 409},
		{"missing platform token", "", 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spy := &poolSpy{enabled: true}
			app := mountNative(t, spy)
			account := map[string]any{"name": "customer-prod", "type": "DigitalOcean", "clusterId": "c1", "state": tc.accountState}
			if code, raw := nativeReq(t, app, http.MethodPost, "/v1/compute/providers", "other", true, account); code != 201 {
				t.Fatalf("other org fixture %d %s", code, raw)
			}
			spec := map[string]any{"provider": "digitalocean", "name": "workers", "size": "s-2vcpu-4gb", "count": 1}
			if code, raw := nativeReq(t, app, http.MethodPost, testPools, "acme", true, spec); code != 201 {
				t.Fatalf("create %d %s", code, raw)
			}
			if tc.accountState != "" {
				if code, raw := nativeReq(t, app, http.MethodPost, "/v1/compute/providers", "acme", true, account); code != 201 {
					t.Fatalf("bind %d %s", code, raw)
				}
			} else {
				spy.enabled = false
			}
			spec["name"] = "extra"
			for _, op := range []struct {
				method, path string
				body         any
			}{
				{http.MethodPost, testPools, spec},
				{http.MethodPost, testPools + "/workers/scale", map[string]any{"count": 3}},
				{http.MethodDelete, testPools + "/workers", nil},
				{http.MethodDelete, "/v1/compute/k8s/clusters/c1", nil},
			} {
				code, raw := nativeReq(t, app, op.method, op.path, "acme", true, op.body)
				if code != tc.want {
					t.Errorf("%s %s = %d want %d: %s", op.method, op.path, code, tc.want, raw)
				}
			}
			if spy.create != 1 || spy.scale+spy.remove+len(spy.deletedC) != 0 {
				t.Fatal("write reached platform credentials")
			}
			code, raw := nativeReq(t, app, http.MethodGet, "/v1/compute/clusters", "acme", true, nil)
			if code != 200 || !bytes.Contains(raw, []byte(`"count":1`)) || bytes.Contains(raw, []byte("extra")) {
				t.Errorf("inventory changed: %d %s", code, raw)
			}
		})
	}
}

func TestNativeClusterDeletePreservesOtherClusterWithSameName(t *testing.T) {
	db, err := sql.Open("sqlite", t.TempDir()+"/cluster.db")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	st, err := openComputeStore(db)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, item := range []clusterRecord{{ID: "c1", Name: "old"}, {ID: "c2", Name: "c1"}} {
		if err := st.upsertCluster(ctx, "acme", "digitalocean", "", item); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := st.deleteCluster(ctx, "acme", "c1"); err != nil || !ok {
		t.Fatalf("delete cluster: %v, %v", ok, err)
	}
	rows, err := st.listClusters(ctx, "acme")
	if err != nil || len(rows) != 1 || rows[0].ID != "c2" {
		t.Fatalf("wrong cluster removed: %+v %v", rows, err)
	}
}
