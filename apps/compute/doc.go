// Package compute exposes tenant-scoped machines, GPUs and Kubernetes clusters
// under /v1/compute in Hanzo Cloud. Use registers the operations.
//
// The native backend uses Cloud's per-organization store and a provider driver.
// Its current driver manages DigitalOcean droplets and DOKS clusters. The
// provider registry stores account metadata and KMS references. Registering an
// account alone does not enable its driver.
//
// The legacy HTTP backend supports rollback. COMPUTE_BACKEND=native selects
// the in-process implementation even when COMPUTE_URL or VISOR_URL is set.
// The value visor selects the legacy backend. With no explicit selection,
// a configured legacy URL enables HTTP, otherwise the backend is native.
//
// Fleet combines managed resources with workers and clusters attached by the
// tenant. The sandbox runtime used by a workload is independent of its cloud
// provider. Legacy source labels and JSON field names remain part of the v1 API.
package compute
