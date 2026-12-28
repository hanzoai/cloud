// Package deploy is Hanzo CD: see what each app is running, sync it, and roll
// back a bad release.
//
// An app CD keeps is a set of Kubernetes objects and a numbered history of releases, both
// in SQL (store.go). The newest live release is what the cluster is held at. A release is
// asked of any replica and rolled out by the one that leads (engine.go, roll.go): offered
// to the API server first, written a workload at a time, watched until every pod is ready
// and the app's addresses still answer, and put back if not.
//
//	POST /v1/cd/applications/{name}/adopt       — record what runs as release 1.
//	POST /v1/cd/applications/{name}/releases    — change images or objects.
//	GET  /v1/cd/applications/{name}/releases    — the history, and how each ended.
//	GET  /v1/cd                                 — every app, held at what, how it is.
//	GET  /v1/cd/live                            — what each app's pods run now.
//
// Beside them this plane shows tenants' operator App CRs and sites, at the ArgoCD
// dashboard's own addresses, because the console that consumes it is that dashboard
// (dashboard.go):
//
//	GET  /v1/cd/applications                      — the list: version, health, sync.
//	GET  /v1/cd/applications/{name}               — one, with its history.
//	GET  /v1/cd/applications/{name}/resource-tree — its objects and their health.
//	POST /v1/cd/applications/{name}/sync          — look again now, or go back to an
//	                                                earlier revision.
//
// SECURITY — the projection READS are TENANT-SCOPED and the WRITES stay SuperAdmin-
// only, all fail-closed on the SAME identity boundary the rest of cloud trusts
// (resolveScope, scope.go — validated principal + injective namespace.Sanitize
// + the principal.Super SuperAdmin predicate): a SuperAdmin sees/mutates the whole fleet,
// a validated org member sees ONLY its own org's apps (hanzo.ai/org label), and the
// sync write remains SuperAdmin-only. Secret objects are never
// surfaced (no node, no manifest) so the tree can never leak materialized env. The
// user-facing per-org PaaS is /v1/platform; this is the platform-operator console the
// admin dashboard consumes, now also serving a read-only per-org reflection.
package deploy
