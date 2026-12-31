// Package edge implements /v1/edge: CDN and cache control (zones, analytics,
// purge, cache rules, tiered caching), ingress routing and TLS, gateway policy,
// DNS (/v1/edge/dns) and domains (/v1/edge/domains).
//
// Multi-provider by design: every operation dispatches through the pluggable
// Provider interface. Credentials are loaded per-org from Hanzo KMS via
// provider.TokenFor (fail-closed, strictly tenant-isolated). Callers select an
// edge provider explicitly via ?provider=<slug> or X-Edge-Provider, or omit it
// to use the org's default connected edge provider.
package edge
