// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

// Package analytics implements the canonical /v1/analytics/* API, metric catalog,
// automatic query planner, IAM tenant isolation, Hanzo KV acceleration layer, and
// shared coalesced Server-Sent Events (SSE) real-time hub for Hanzo Unified Global
// Analytics.
package analytics

//go:generate go run zap-proto.io/zip/cmd/zipdoc
