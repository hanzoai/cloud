package platform

// cd_client_test.go — in-memory /v1/cd release engine double for hermetic
// apps/platform unit tests. Records every Apply, Scale, Delete, and Ingress
// call keyed by tenant-<org>/<app> and serves Observe without touching a cluster.

import (
	"context"
	"strings"
	"sync"

	"hanzo.ai/cloud/client"
)

type fakeCDRecord struct {
	Namespace string
	Org       string
	App       string
	Project   string
	Release   int64
	Spec      *client.DeployApplyIn
	Replicas  int
	Hosts     []string
	Phase     string
	Health    string
	Endpoints []string
}

type fakeCDClient struct {
	mu   sync.Mutex
	apps map[string]*fakeCDRecord // key: tenant-<org>/<app>
}

func newFakeCD() *fakeCDClient {
	return &fakeCDClient{apps: map[string]*fakeCDRecord{}}
}

func (f *fakeCDClient) key(org, app string) string {
	return tenantNamespace(org) + "/" + app
}

func (f *fakeCDClient) get(ns, app string) (*fakeCDRecord, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.apps[ns+"/"+app]
	if !ok {
		return nil, false
	}
	cp := *r
	if r.Hosts != nil {
		cp.Hosts = append([]string{}, r.Hosts...)
	}
	if r.Endpoints != nil {
		cp.Endpoints = append([]string{}, r.Endpoints...)
	}
	return &cp, true
}

func (f *fakeCDClient) setStatus(org, app, phase, health string, endpoints ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := f.key(org, app)
	r, ok := f.apps[k]
	if !ok {
		r = &fakeCDRecord{Namespace: tenantNamespace(org), Org: org, App: app}
		f.apps[k] = r
	}
	r.Phase = phase
	r.Health = health
	if len(endpoints) > 0 {
		r.Endpoints = append([]string{}, endpoints...)
	}
}

func (f *fakeCDClient) Apply(_ context.Context, org string, in *client.DeployApplyIn) (*client.DeployApplyOut, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ns := tenantNamespace(org)
	k := ns + "/" + in.App
	r, ok := f.apps[k]
	if !ok {
		r = &fakeCDRecord{Namespace: ns, Org: org, App: in.App}
		f.apps[k] = r
	}
	r.Release++
	r.Project = in.Project
	cp := *in
	if in.Image != nil {
		ic := *in.Image
		cp.Image = &ic
		r.Replicas = ic.Replicas
		r.Hosts = append([]string{}, ic.Hosts...)
		r.Endpoints = hostsToEndpoints(ic.Hosts)
	}
	r.Spec = &cp
	return &client.DeployApplyOut{
		App:       org + "-" + in.App,
		Namespace: ns,
		Kind:      in.Kind,
		Release:   r.Release,
		State:     "pending",
		Objects:   2,
	}, nil
}

func (f *fakeCDClient) Scale(_ context.Context, org string, in *client.DeployScaleIn) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.apps[f.key(org, in.App)]
	if !ok {
		return errNotFound
	}
	r.Release++
	r.Replicas = in.Replicas
	if r.Spec != nil && r.Spec.Image != nil {
		r.Spec.Image.Replicas = in.Replicas
	}
	if in.Replicas == 0 {
		r.Phase = "Stopped"
		r.Health = "Suspended"
	}
	return nil
}

func (f *fakeCDClient) Delete(_ context.Context, org string, in *client.DeployDeleteIn) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.apps, f.key(org, in.App))
	return nil
}

func (f *fakeCDClient) Ingress(_ context.Context, org string, in *client.DeployIngressIn) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.apps[f.key(org, in.App)]
	if !ok {
		return nil
	}
	r.Release++
	r.Hosts = append([]string{}, in.Hosts...)
	r.Endpoints = hostsToEndpoints(in.Hosts)
	if r.Spec != nil && r.Spec.Image != nil {
		r.Spec.Image.Hosts = append([]string{}, in.Hosts...)
	}
	return nil
}

func (f *fakeCDClient) Observe(_ context.Context, org string, in *client.DeployObserveIn) (*client.DeployObserveOut, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.apps[f.key(org, in.App)]
	if !ok {
		return &client.DeployObserveOut{Found: false}, nil
	}
	return &client.DeployObserveOut{
		Found:     true,
		App:       org + "-" + in.App,
		Namespace: r.Namespace,
		Release:   r.Release,
		Sync:      "Synced",
		Health:    r.Health,
		Phase:     r.Phase,
		Endpoints: append([]string{}, r.Endpoints...),
	}, nil
}

func hostsToEndpoints(hosts []string) []string {
	out := make([]string, 0, len(hosts))
	for _, h := range hosts {
		if s := strings.TrimSpace(h); s != "" {
			out = append(out, "https://"+s)
		}
	}
	return out
}
