// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

// backend.go defines the single computeBackend boundary used by every handler
// in apps/compute (compute.go, bots.go, k8s.go, computer.go, board.go).
//
// By default (COMPUTE_BACKEND=native, or whenever COMPUTE_URL/VISOR_URL are
// unset), apps/compute runs 100% natively in-process backed by Cloud's per-org
// Postgres store (store.go) and native DigitalOcean/DOKS driver (driver_do.go).
//
// During zero-downtime cutover off deploy/visor, setting COMPUTE_BACKEND=visor
// (or keeping an explicit COMPUTE_URL/VISOR_URL without COMPUTE_BACKEND=native)
// selects legacyVisorBackend (legacy_visor.go) as an explicit rollback switch.
package compute

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// upstream carries status, content type, and raw bytes for passthrough actions
// (computer.go).
type upstream struct {
	status      int
	contentType string
	body        []byte
}

// launchOutcome is the result of launching or quoting (dryRun) a machine.
type launchOutcome struct {
	Quote   any
	Machine machineRecord
}

// computeBackend is the ONE compute execution surface every handler calls.
type computeBackend interface {
	Mode() string
	Target() string

	ListMachines(ctx context.Context, c *zip.Ctx, org string) ([]machineRecord, error)
	GetMachine(ctx context.Context, c *zip.Ctx, org, name string) (machineRecord, bool, error)
	LaunchMachine(ctx context.Context, c *zip.Ctx, org string, req launchReq) (launchOutcome, error)
	DeleteMachine(ctx context.Context, c *zip.Ctx, org, name string) error

	ListRegions(ctx context.Context, c *zip.Ctx) (catalogList, error)
	ListSizes(ctx context.Context, c *zip.Ctx) (catalogList, error)

	ListNodePools(ctx context.Context, c *zip.Ctx, org string) ([]nodePoolRecord, error)
	CreateNodePool(ctx context.Context, c *zip.Ctx, org string, in *poolCreate) (nodePoolRecord, error)
	ScaleNodePool(ctx context.Context, c *zip.Ctx, org string, in *poolScale) (nodePoolRecord, error)
	DeleteNodePool(ctx context.Context, c *zip.Ctx, org string, in *poolRef) error

	ListK8sClusters(ctx context.Context, c *zip.Ctx, org string) ([]clusterRecord, error)
	GetK8sCluster(ctx context.Context, c *zip.Ctx, org, id string) (clusterDetail, bool, error)
	CreateK8sCluster(ctx context.Context, c *zip.Ctx, org string, req createClusterReq) (clusterRecord, error)
	DeleteK8sCluster(ctx context.Context, c *zip.Ctx, org, id string) error
	ListK8sNodes(ctx context.Context, c *zip.Ctx, org string) ([]machineRecord, bool, error)

	ListAgents(ctx context.Context, c *zip.Ctx, org string) ([]agentBinding, error)
	BindAgent(ctx context.Context, c *zip.Ctx, org, machineID, agentName, botVersion string) (agentBinding, error)
	GetAgent(ctx context.Context, c *zip.Ctx, org, machineID string) (agentBinding, bool, error)
	UnbindAgent(ctx context.Context, c *zip.Ctx, org, machineID string) error

	ComputerAction(ctx context.Context, c *zip.Ctx, org, machineID string, payload any, extra map[string]string) (*upstream, error)
}

// resolveBackendMode selects "native" (default) or "visor" (explicit cutover
// fallback). COMPUTE_BACKEND=native forces native mode even if legacy
// COMPUTE_URL/VISOR_URL env vars still exist during cutover.
func resolveBackendMode() (mode, legacyURL string) {
	explicit := strings.ToLower(strings.TrimSpace(env.Or("COMPUTE_BACKEND", "")))
	legacyURL = strings.TrimRight(cmp.Or(env.Or("COMPUTE_URL", ""), env.Or("VISOR_URL", "")), "/")
	switch explicit {
	case "native":
		return "native", ""
	case "visor":
		return "visor", cmp.Or(legacyURL, defaultLegacyVisorBase)
	}
	if legacyURL != "" {
		return "visor", legacyURL
	}
	return "native", ""
}

func newComputeBackend(stores *cloud.OrgStore[*computeStore], drv cloudDriver) computeBackend {
	mode, legacyURL := resolveBackendMode()
	if mode == "visor" {
		return newLegacyVisorBackend(legacyURL)
	}
	if drv == nil {
		drv = newDODriver()
	}
	return &nativeBackend{stores: stores, driver: drv}
}

// nativeBackend runs compute directly in Cloud Postgres + native provider driver.
type nativeBackend struct {
	stores *cloud.OrgStore[*computeStore]
	driver cloudDriver
}

func (n *nativeBackend) Mode() string   { return "native" }
func (n *nativeBackend) Target() string { return "cloud-postgres" }

func (n *nativeBackend) storeFor(org string) (*computeStore, error) {
	if n.stores == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "compute store unavailable")
	}
	ns, err := principal.OrgNamespace(org, "")
	if err != nil {
		return nil, err
	}
	return n.stores.For(ns)
}

func (n *nativeBackend) ListMachines(ctx context.Context, _ *zip.Ctx, org string) ([]machineRecord, error) {
	st, err := n.storeFor(org)
	if err != nil {
		return nil, err
	}
	registry, err := st.listMachines(ctx, org)
	if err != nil {
		return nil, err
	}
	if n.driver == nil || !n.driver.Configured() {
		return registry, nil
	}
	live, err := n.driver.ListOrgMachines(ctx, org)
	if err != nil {
		return registry, nil
	}
	out := make([]machineRecord, 0, len(registry)+len(live))
	seen := make(map[string]struct{}, 2*(len(registry)+len(live)))
	for _, m := range registry {
		out = append(out, m)
		if m.Id != "" {
			seen["id:"+m.Id] = struct{}{}
		}
		if m.Name != "" {
			seen["name:"+m.Name] = struct{}{}
		}
	}
	for _, m := range live {
		if m.Id != "" {
			if _, ok := seen["id:"+m.Id]; ok {
				continue
			}
		}
		if m.Name != "" {
			if _, ok := seen["name:"+m.Name]; ok {
				continue
			}
		}
		out = append(out, m)
	}
	return out, nil
}

func (n *nativeBackend) GetMachine(ctx context.Context, _ *zip.Ctx, org, name string) (machineRecord, bool, error) {
	st, err := n.storeFor(org)
	if err != nil {
		return machineRecord{}, false, err
	}
	m, ok, err := st.getMachine(ctx, org, name)
	if err != nil {
		return machineRecord{}, false, err
	}
	if ok {
		return m, true, nil
	}
	if n.driver != nil && n.driver.Configured() {
		live, err := n.driver.ListOrgMachines(ctx, org)
		if err == nil {
			for _, lm := range live {
				if lm.Name == name || lm.Id == name {
					return lm, true, nil
				}
			}
		}
	}
	return machineRecord{}, false, nil
}

func (n *nativeBackend) LaunchMachine(ctx context.Context, _ *zip.Ctx, org string, req launchReq) (launchOutcome, error) {
	size := cmp.Or(strings.TrimSpace(req.Size), strings.TrimSpace(req.InstanceType))
	region := cmp.Or(strings.TrimSpace(req.Region), "nyc3")

	if req.DryRun {
		quote, err := n.quoteSize(ctx, size, region)
		if err != nil {
			return launchOutcome{}, err
		}
		return launchOutcome{Quote: quote}, nil
	}

	if n.driver == nil || !n.driver.Configured() {
		return launchOutcome{}, zip.Errorf(http.StatusServiceUnavailable,
			"compute: native machine driver is not configured")
	}
	m, err := n.driver.LaunchMachine(ctx, org, req)
	if err != nil {
		return launchOutcome{}, zip.Errorf(http.StatusBadGateway, "compute: launch failed: %v", err)
	}
	st, err := n.storeFor(org)
	if err != nil {
		return launchOutcome{}, err
	}
	if err := st.upsertMachine(ctx, m); err != nil {
		return launchOutcome{}, err
	}
	return launchOutcome{Machine: m}, nil
}

func (n *nativeBackend) quoteSize(ctx context.Context, size, region string) (PriceQuote, error) {
	if n.driver == nil || !n.driver.Configured() {
		return PriceQuote{}, zip.Errorf(http.StatusServiceUnavailable,
			"compute: pricing catalog unavailable (no cloud provider configured)")
	}
	sizes, err := n.driver.ListSizes(ctx)
	if err != nil {
		return PriceQuote{}, zip.Errorf(http.StatusBadGateway, "compute: list sizes: %v", err)
	}
	for _, s := range sizes {
		if strings.EqualFold(s.Slug, size) {
			return PriceQuote{
				Size:         s.Slug,
				Region:       region,
				PriceHourly:  s.PriceHourly,
				PriceMonthly: s.PriceMonthly,
				Currency:     cmp.Or(s.Currency, "USD"),
			}, nil
		}
	}
	return PriceQuote{}, zip.ErrBadRequest(fmt.Sprintf("unknown compute size %q", size))
}

func (n *nativeBackend) DeleteMachine(ctx context.Context, _ *zip.Ctx, org, name string) error {
	if n.driver != nil && n.driver.Configured() {
		if err := n.driver.DeleteOrgMachine(ctx, org, name); err != nil {
			return zip.Errorf(http.StatusBadGateway, "compute: delete droplet: %v", err)
		}
	}
	st, err := n.storeFor(org)
	if err != nil {
		return err
	}
	_, err = st.deleteMachine(ctx, org, name)
	return err
}

func (n *nativeBackend) ListRegions(ctx context.Context, _ *zip.Ctx) (catalogList, error) {
	if n.driver == nil || !n.driver.Configured() {
		return catalogList("[]"), nil
	}
	regions, err := n.driver.ListRegions(ctx)
	if err != nil {
		return nil, zip.Errorf(http.StatusBadGateway, "compute: list regions: %v", err)
	}
	if regions == nil {
		regions = []CatalogRegion{}
	}
	b, err := json.Marshal(regions)
	if err != nil {
		return nil, err
	}
	return catalogList(b), nil
}

func (n *nativeBackend) ListSizes(ctx context.Context, _ *zip.Ctx) (catalogList, error) {
	if n.driver == nil || !n.driver.Configured() {
		return catalogList("[]"), nil
	}
	sizes, err := n.driver.ListSizes(ctx)
	if err != nil {
		return nil, zip.Errorf(http.StatusBadGateway, "compute: list sizes: %v", err)
	}
	if sizes == nil {
		sizes = []CatalogSize{}
	}
	b, err := json.Marshal(sizes)
	if err != nil {
		return nil, err
	}
	return catalogList(b), nil
}

func (n *nativeBackend) ListNodePools(ctx context.Context, _ *zip.Ctx, org string) ([]nodePoolRecord, error) {
	st, err := n.storeFor(org)
	if err != nil {
		return nil, err
	}
	rows, err := st.listNodePools(ctx, org)
	if err != nil {
		return nil, err
	}
	out := make([]nodePoolRecord, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.nodePoolRecord)
	}
	return out, nil
}

// The v1 provider field may denote a driver kind or a registered account.
// Only the platform DigitalOcean driver is wired here. Never send a named
// account's request to the platform token, even if the names coincide.
type providerKind string
type providerAccountName string

const digitalOcean providerKind = "digitalocean"

func (n *nativeBackend) platformClusterDriver(ctx context.Context, st *computeStore, org, clusterID, selector string) (cloudDriver, error) {
	kind := providerKind(strings.ToLower(strings.TrimSpace(selector)))
	if kind != digitalOcean {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "compute: no native cluster driver for this provider or account")
	}
	collision, err := st.providerBindingConflict(ctx, org, clusterID, providerAccountName(kind))
	if err != nil {
		return nil, err
	}
	if collision {
		return nil, zip.Errorf(http.StatusConflict, "compute: provider or cluster conflicts with a registered cloud account")
	}
	if n.driver == nil || !n.driver.Configured() {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "compute: cluster driver is not configured")
	}
	return n.driver, nil
}

func (n *nativeBackend) CreateNodePool(ctx context.Context, _ *zip.Ctx, org string, in *poolCreate) (nodePoolRecord, error) {
	clusterID := strings.TrimSpace(in.ClusterID)
	name := strings.TrimSpace(in.Name)
	if clusterID == "" || name == "" {
		return nodePoolRecord{}, zip.ErrBadRequest("clusterId and pool name are required")
	}
	st, err := n.storeFor(org)
	if err != nil {
		return nodePoolRecord{}, err
	}
	drv, err := n.platformClusterDriver(ctx, st, org, clusterID, in.Provider)
	if err != nil {
		return nodePoolRecord{}, err
	}
	// Until the storage key includes the cluster, a reused name would replace
	// another cluster's record. Refuse a known collision before provisioning.
	if _, ok, err := st.getNodePool(ctx, org, name); err != nil {
		return nodePoolRecord{}, err
	} else if ok {
		return nodePoolRecord{}, zip.Errorf(http.StatusConflict, "compute: pool name already in use")
	}
	created, err := drv.CreateNodePool(ctx, org, clusterID, in)
	if err != nil {
		return nodePoolRecord{}, zip.Errorf(http.StatusBadGateway, "compute: create node pool: %v", err)
	}
	if created.ClusterID != clusterID || created.Name != name || strings.TrimSpace(created.PoolID) == "" || created.PoolID == created.Name {
		return nodePoolRecord{}, zip.Errorf(http.StatusBadGateway, "compute: incomplete or mismatched provider response, reconcile before retry")
	}
	if err := st.insertNodePool(ctx, storedNodePool{Owner: org, Provider: string(digitalOcean), nodePoolRecord: created}); err != nil {
		return nodePoolRecord{}, err
	}
	return created, nil
}

func (n *nativeBackend) existingPool(ctx context.Context, st *computeStore, org, clusterID, poolID, provider string) (storedNodePool, nodePoolDriver, error) {
	row, ok, err := st.getNodePool(ctx, org, strings.TrimSpace(poolID))
	if err != nil {
		return storedNodePool{}, nil, err
	}
	if !ok || row.ClusterID == "" || row.ClusterID != strings.TrimSpace(clusterID) {
		return storedNodePool{}, nil, zip.ErrNotFound("node pool not found")
	}
	if strings.TrimSpace(row.PoolID) == "" || row.PoolID == row.Name {
		return storedNodePool{}, nil, zip.Errorf(http.StatusConflict, "compute: verify provider pool ID before mutation")
	}
	if wanted := strings.TrimSpace(provider); wanted != "" && !strings.EqualFold(wanted, row.Provider) {
		return storedNodePool{}, nil, zip.Errorf(http.StatusConflict, "compute: provider does not match pool")
	}
	drv, err := n.platformClusterDriver(ctx, st, org, row.ClusterID, row.Provider)
	return row, drv, err
}

func (n *nativeBackend) ScaleNodePool(ctx context.Context, _ *zip.Ctx, org string, in *poolScale) (nodePoolRecord, error) {
	st, err := n.storeFor(org)
	if err != nil {
		return nodePoolRecord{}, err
	}
	row, drv, err := n.existingPool(ctx, st, org, in.ClusterID, in.PoolID, in.Provider)
	if err != nil {
		return nodePoolRecord{}, err
	}
	scaled, err := drv.ScaleNodePool(ctx, org, row.ClusterID, row.PoolID, in.Count)
	if err != nil {
		return nodePoolRecord{}, zip.Errorf(http.StatusBadGateway, "compute: scale node pool: %v", err)
	}
	if scaled.ClusterID != row.ClusterID || scaled.PoolID != row.PoolID {
		return nodePoolRecord{}, zip.Errorf(http.StatusBadGateway, "compute: unexpected pool identity, reconcile before retry")
	}
	row.Count, row.State = scaled.Count, scaled.State
	if err := st.updatePoolCapacity(ctx, row); err != nil {
		return nodePoolRecord{}, err
	}
	return row.nodePoolRecord, nil
}

func (n *nativeBackend) DeleteNodePool(ctx context.Context, _ *zip.Ctx, org string, in *poolRef) error {
	st, err := n.storeFor(org)
	if err != nil {
		return err
	}
	row, drv, err := n.existingPool(ctx, st, org, in.ClusterID, in.PoolID, in.Provider)
	if err != nil {
		return err
	}
	if err := drv.DeleteNodePool(ctx, org, row.ClusterID, row.PoolID); err != nil {
		return zip.Errorf(http.StatusBadGateway, "compute: delete node pool: %v", err)
	}
	return st.deleteNodePool(ctx, row)
}

func (n *nativeBackend) ListK8sClusters(ctx context.Context, _ *zip.Ctx, org string) ([]clusterRecord, error) {
	st, err := n.storeFor(org)
	if err != nil {
		return nil, err
	}
	stored, err := st.listClusters(ctx, org)
	if err != nil {
		return nil, err
	}
	if n.driver == nil || !n.driver.Configured() {
		return stored, nil
	}
	live, err := n.driver.ListClusters(ctx, org)
	if err != nil {
		return stored, err
	}
	out := make([]clusterRecord, 0, len(stored)+len(live))
	seen := make(map[string]struct{}, len(stored)+len(live))
	for _, c := range live {
		out = append(out, c)
		seen[c.ID] = struct{}{}
	}
	for _, c := range stored {
		if _, ok := seen[c.ID]; ok {
			continue
		}
		out = append(out, c)
	}
	return out, nil
}

func (n *nativeBackend) GetK8sCluster(ctx context.Context, _ *zip.Ctx, org, id string) (clusterDetail, bool, error) {
	if n.driver != nil && n.driver.Configured() {
		d, ok, err := n.driver.GetClusterDetail(ctx, org, id)
		if err != nil {
			return clusterDetail{}, false, zip.Errorf(http.StatusBadGateway, "compute: get cluster: %v", err)
		}
		if ok {
			return d, true, nil
		}
	}
	st, err := n.storeFor(org)
	if err != nil {
		return clusterDetail{}, false, err
	}
	kc, ok, err := st.getCluster(ctx, org, id)
	if err != nil || !ok {
		return clusterDetail{}, ok, err
	}
	pools, _ := st.listNodePools(ctx, org)
	detail := clusterDetail{clusterRecord: kc}
	for _, p := range pools {
		if p.ClusterID == kc.ID || p.ClusterID == kc.Name {
			detail.NodePools = append(detail.NodePools, clusterPool{
				ID:        cmp.Or(p.PoolID, p.Name),
				Name:      p.Name,
				Size:      p.Size,
				Count:     p.Count,
				MinNodes:  p.MinNodes,
				MaxNodes:  p.MaxNodes,
				AutoScale: p.AutoScale,
			})
		}
	}
	return detail, true, nil
}

func (n *nativeBackend) CreateK8sCluster(ctx context.Context, _ *zip.Ctx, org string, req createClusterReq) (clusterRecord, error) {
	if n.driver == nil || !n.driver.Configured() {
		return clusterRecord{}, zip.Errorf(http.StatusServiceUnavailable,
			"compute: no cloud provider configured for managed Kubernetes provisioning")
	}
	kc, err := n.driver.CreateCluster(ctx, org, req)
	if err != nil {
		return clusterRecord{}, zip.Errorf(http.StatusBadGateway, "compute: create cluster: %v", err)
	}
	st, err := n.storeFor(org)
	if err != nil {
		return clusterRecord{}, err
	}
	if err := st.upsertCluster(ctx, org, "digitalocean", req.Version, kc); err != nil {
		return clusterRecord{}, err
	}
	return kc, nil
}

func (n *nativeBackend) DeleteK8sCluster(ctx context.Context, _ *zip.Ctx, org, id string) error {
	st, err := n.storeFor(org)
	if err != nil {
		return err
	}
	drv, err := n.platformClusterDriver(ctx, st, org, id, string(digitalOcean))
	if err != nil {
		return err
	}
	if err := drv.DeleteCluster(ctx, org, id); err != nil {
		return zip.Errorf(http.StatusBadGateway, "compute: delete cluster: %v", err)
	}
	_, err = st.deleteCluster(ctx, org, id)
	return err
}

func (n *nativeBackend) ListK8sNodes(ctx context.Context, _ *zip.Ctx, org string) ([]machineRecord, bool, error) {
	if n.driver == nil || !n.driver.Configured() {
		return []machineRecord{}, true, nil
	}
	nodes, err := n.driver.ListClusterNodes(ctx, org)
	if err != nil {
		return nil, false, zip.Errorf(http.StatusBadGateway, "compute: list k8s nodes: %v", err)
	}
	if nodes == nil {
		nodes = []machineRecord{}
	}
	return nodes, true, nil
}

func (n *nativeBackend) ListAgents(ctx context.Context, _ *zip.Ctx, org string) ([]agentBinding, error) {
	st, err := n.storeFor(org)
	if err != nil {
		return nil, err
	}
	list, err := st.listAgentBindings(ctx, org)
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []agentBinding{}
	}
	return list, nil
}

func (n *nativeBackend) BindAgent(ctx context.Context, c *zip.Ctx, org, machineID, agentName, botVersion string) (agentBinding, error) {
	st, err := n.storeFor(org)
	if err != nil {
		return agentBinding{}, err
	}
	provider := ""
	publicIP := ""
	if m, ok, err := n.GetMachine(ctx, c, org, machineID); err == nil && ok {
		provider = m.Provider
		publicIP = m.PublicIp
	}
	return st.upsertAgentBinding(ctx, agentBinding{
		Owner:      org,
		Name:       machineID,
		MachineId:  org + "/" + machineID,
		Org:        org,
		AgentName:  strings.TrimSpace(agentName),
		Provider:   provider,
		PublicIp:   publicIP,
		BotVersion: strings.TrimSpace(botVersion),
		Status:     "Pending",
		Message:    "agent bound in cloud compute store",
	})
}

func (n *nativeBackend) GetAgent(ctx context.Context, _ *zip.Ctx, org, machineID string) (agentBinding, bool, error) {
	st, err := n.storeFor(org)
	if err != nil {
		return agentBinding{}, false, err
	}
	return st.getAgentBinding(ctx, org, machineID)
}

func (n *nativeBackend) UnbindAgent(ctx context.Context, _ *zip.Ctx, org, machineID string) error {
	st, err := n.storeFor(org)
	if err != nil {
		return err
	}
	return st.deleteAgentBinding(ctx, org, machineID)
}

func (n *nativeBackend) ComputerAction(_ context.Context, _ *zip.Ctx, _, _ string, _ any, _ map[string]string) (*upstream, error) {
	return nil, zip.Errorf(http.StatusServiceUnavailable,
		"compute: machine computer relay requires a connected hanzod fabric tunnel; not yet attached for this machine")
}
