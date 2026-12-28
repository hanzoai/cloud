// Package plugin serves two orthogonal plugin surfaces under the canonical
// Hanzo OS model (HIP-1505):
//
//  1. Org-scoped plugin registry (/v1/plugins): registers and manages canonical
//     plugin kinds (native, oauth, key, channel, mcp) per tenant org. Remote
//     kind="mcp" plugins store endpoint and KMS auth references (never raw
//     secrets in SQLite), discover tools on demand via singleflight-coalesced
//     JSON-RPC tools/list with zero polling, and project discovered tools into
//     the host's agent MCP surface.
//
//  2. SuperAdmin fleet runtime control plane (/v1/admin/plugins): reports what
//     each host is running, detects digest drift, and enables, disables, reloads,
//     or pins zip-native child-process plugins with mandatory hash-chained audit
//     recording before any change is applied.
//
//go:generate go run zap-proto.io/zip/cmd/zipdoc
package plugin
