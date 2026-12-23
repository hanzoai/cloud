// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package compute

import "context"

// CatalogRegion is one resellable compute region.
type CatalogRegion struct {
	Slug      string   `json:"slug"`
	Name      string   `json:"name"`
	Available bool     `json:"available"`
	Features  []string `json:"features"`
	Sizes     []string `json:"sizes"`
}

// CatalogGPU describes GPU hardware attached to a compute size.
type CatalogGPU struct {
	Count    int    `json:"count"`
	Model    string `json:"model"`
	Vram     int    `json:"vram"`
	VramUnit string `json:"vramUnit"`
}

// CatalogSize is one resellable compute size with Hanzo's resale pricing.
type CatalogSize struct {
	Slug         string      `json:"slug"`
	Vcpus        int         `json:"vcpus"`
	MemoryMB     int         `json:"memoryMb"`
	DiskGB       int         `json:"diskGb"`
	Available    bool        `json:"available"`
	Regions      []string    `json:"regions"`
	GPU          *CatalogGPU `json:"gpu,omitempty"`
	Currency     string      `json:"currency"`
	PriceHourly  float64     `json:"priceHourly"`
	PriceMonthly float64     `json:"priceMonthly"`
}

// PriceQuote is the dryRun launch price response.
type PriceQuote struct {
	Size         string  `json:"size"`
	Region       string  `json:"region"`
	PriceHourly  float64 `json:"priceHourly"`
	PriceMonthly float64 `json:"priceMonthly"`
	Currency     string  `json:"currency"`
}

// cloudDriver is the current native backend contract. Keep each operation
// group independent so a caller can require only the capability it uses.
type cloudDriver interface {
	Configured() bool
	machineDriver
	catalogDriver
	clusterDriver
	nodePoolDriver
}

type machineDriver interface {
	ListOrgMachines(ctx context.Context, org string) ([]machineRecord, error)
	LaunchMachine(ctx context.Context, org string, req launchReq) (machineRecord, error)
	DeleteOrgMachine(ctx context.Context, org, nameOrID string) error
}

type catalogDriver interface {
	ListRegions(ctx context.Context) ([]CatalogRegion, error)
	ListSizes(ctx context.Context) ([]CatalogSize, error)
}

type clusterDriver interface {
	ListClusters(ctx context.Context, org string) ([]clusterRecord, error)
	GetClusterDetail(ctx context.Context, org, id string) (clusterDetail, bool, error)
	CreateCluster(ctx context.Context, org string, req createClusterReq) (clusterRecord, error)
	DeleteCluster(ctx context.Context, org, id string) error
	ListClusterNodes(ctx context.Context, org string) ([]machineRecord, error)
}

type nodePoolDriver interface {
	CreateNodePool(ctx context.Context, org, clusterID string, in *poolCreate) (nodePoolRecord, error)
	ScaleNodePool(ctx context.Context, org, clusterID, poolID string, count int) (nodePoolRecord, error)
	DeleteNodePool(ctx context.Context, org, clusterID, poolID string) error
}
