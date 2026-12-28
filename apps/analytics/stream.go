// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package analytics

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk/zap"
	"zap-proto.io/zip"
)

const (
	// DefaultStreamTick is retained for Config compatibility; live updates ride
	// the shared sdk/bus + sdk/zap (/v1/zap + /v1/ws) bus with zero per-app tickers.
	DefaultStreamTick = 5 * time.Second
	// DefaultStreamHeartbeat is retained for Config compatibility.
	DefaultStreamHeartbeat = 25 * time.Second
)

// StreamPayload is the compact JSON payload published onto sdk/bus and sdk/zap
// (topic "analytics.events") whenever a scope's KPI overview advances.
type StreamPayload struct {
	// Version is the monotonically increasing scope revision number.
	Version uint64 `json:"version"`
	// Scope is the canonical authorized scope ("global" or "org:<slug>").
	Scope string `json:"scope"`
	// Overview holds the latest constant-cost KPI snapshot for this scope.
	Overview AnalyticsOverviewData `json:"overview"`
	// PublishedAt is the RFC3339 UTC timestamp when this revision was emitted.
	PublishedAt string `json:"publishedAt"`
}

// StreamStatus reports live stream state for /v1/analytics/health.
// Live subscriptions are served by the unified /v1/zap + /v1/ws bus (zero per-app SSE hubs).
type StreamStatus struct {
	// ActiveStreams is the count of legacy per-app SSE streams (always 0; live events ride /v1/zap and /v1/ws).
	ActiveStreams int64 `json:"activeStreams"`
	// ActiveScopes is the number of scopes that have published at least one revision onto /v1/zap.
	ActiveScopes int `json:"activeScopes"`
}

// StreamIn carries optional query parameters for GET /v1/analytics/stream.
type StreamIn struct {
	// Scope optionally requests "global" (SuperAdmin only) or "org".
	Scope string `json:"scope,omitempty"`
	// Org optionally targets one organization slug (SuperAdmin or caller's own org).
	Org string `json:"org,omitempty"`
	// SinceVersion optionally names the caller's last-seen revision to check whether it is up to date.
	SinceVersion string `json:"since_version,omitempty"`
}

// StreamDescriptor is returned by GET /v1/analytics/stream with the current
// snapshot and canonical ZAP realtime subscription metadata.
type StreamDescriptor struct {
	// Version is the monotonically increasing scope revision number.
	Version uint64 `json:"version"`
	// Scope is the canonical authorized scope ("global" or "org:<slug>").
	Scope string `json:"scope"`
	// UpToDate is true when since_version already matches the current revision.
	UpToDate bool `json:"upToDate"`
	// Overview holds the latest KPI snapshot (omitted when UpToDate is true).
	Overview *AnalyticsOverviewData `json:"overview,omitempty"`
	// PublishedAt is the RFC3339 UTC timestamp of this revision.
	PublishedAt string `json:"publishedAt"`
	// Realtime advertises the unified binary ZAP primary endpoint (/v1/zap), binary
	// WebSocket fallback (/v1/ws), and canonical tenant subject for live updates.
	Realtime zap.Realtime `json:"realtime"`
}

// StreamOut is the GET /v1/analytics/stream response envelope.
type StreamOut struct {
	// Status is "ok" on success or "error" on failure.
	Status string `json:"status"`
	// Msg carries an error message when Status is "error", empty otherwise.
	Msg string `json:"msg"`
	// Data holds the current analytics revision and ZAP realtime subscription metadata.
	Data *StreamDescriptor `json:"data,omitempty"`
}

// ScopeFetcher fetches the latest AnalyticsOverviewData for a given authorized scope.
type ScopeFetcher func(ctx context.Context, scope Scope) (AnalyticsOverviewData, error)

// Hub tracks monotonic overview revisions per scope and publishes changed
// snapshots onto the unified sdk/bus + sdk/zap (/v1/zap + /v1/ws) event bus
// with zero per-app SSE subscriber maps or background ticker goroutines.
type Hub struct {
	fetch ScopeFetcher
	mux   *zap.Mux

	mu     sync.Mutex
	scopes map[string]*scopeRevision
}

type scopeRevision struct {
	version     uint64
	lastHash    string
	lastPayload StreamPayload
}

// NewHub creates a stateless-transport analytics revision publisher backed by sdk/zap.
func NewHub(fetch ScopeFetcher, _, _ time.Duration) *Hub {
	return &Hub{
		fetch:  fetch,
		mux:    zap.Default(),
		scopes: make(map[string]*scopeRevision),
	}
}

// SetZapMux overrides the target ZAP multiplexer (primarily for isolated tests).
func (h *Hub) SetZapMux(m *zap.Mux) {
	if h == nil || m == nil {
		return
	}
	h.mu.Lock()
	h.mux = m
	h.mu.Unlock()
}

func (h *Hub) zapMux() *zap.Mux {
	if h != nil && h.mux != nil {
		return h.mux
	}
	return zap.Default()
}

// Stats reports tracked scope counts for /v1/analytics/health.
func (h *Hub) Stats() StreamStatus {
	if h == nil {
		return StreamStatus{}
	}
	h.mu.Lock()
	activeScopes := len(h.scopes)
	h.mu.Unlock()
	return StreamStatus{
		ActiveStreams: 0,
		ActiveScopes:  activeScopes,
	}
}

func analyticsTargetOrg(scope Scope) string {
	if scope.IsGlobal() || strings.TrimSpace(scope.Org) == "" {
		return "global"
	}
	return scope.Org
}

func analyticsRealtime(scope Scope) zap.Realtime {
	return zap.Descriptor(analyticsTargetOrg(scope), zap.TopicAnalyticsEvents)
}

// Publish advances scope's monotonic revision when overview KPIs changed and
// emits the compact StreamPayload onto sdk/bus + sdk/zap ("analytics.events").
func (h *Hub) Publish(scope Scope, overview AnalyticsOverviewData) (StreamPayload, bool) {
	if h == nil {
		return StreamPayload{}, false
	}
	key := scope.Key()
	hash := overviewContentHash(overview)

	h.mu.Lock()
	rev, ok := h.scopes[key]
	if !ok {
		rev = &scopeRevision{}
		h.scopes[key] = rev
	}
	if rev.version > 0 && rev.lastHash == hash {
		payload := rev.lastPayload
		h.mu.Unlock()
		return payload, false
	}
	rev.version++
	payload := StreamPayload{
		Version:     rev.version,
		Scope:       key,
		Overview:    overview,
		PublishedAt: time.Now().UTC().Format(time.RFC3339),
	}
	rev.lastHash = hash
	rev.lastPayload = payload
	mux := h.mux
	h.mu.Unlock()

	if mux == nil {
		mux = zap.Default()
	}
	if raw, err := json.Marshal(payload); err == nil {
		mux.PublishEvent(analyticsTargetOrg(scope), zap.TopicAnalyticsEvents, raw)
	}
	return payload, true
}

// overviewContentHash computes a stable digest of KPI values + stale status so unchanged
// refreshes do not spuriously advance the monotonic stream version.
func overviewContentHash(ov AnalyticsOverviewData) string {
	type stableView struct {
		Scope  string       `json:"scope"`
		Org    string       `json:"org"`
		Window string       `json:"window"`
		KPIs   OverviewKPIs `json:"kpis"`
		Stale  bool         `json:"stale"`
	}
	b, _ := json.Marshal(stableView{
		Scope:  ov.Scope,
		Org:    ov.Org,
		Window: ov.Window,
		KPIs:   ov.KPIs,
		Stale:  ov.Freshness.Stale,
	})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// stream returns the current analytics KPI snapshot and canonical ZAP realtime
// subscription metadata (/v1/zap + /v1/ws) for the caller's authorized scope.
// Live updates are delivered over the unified ZAP event bus rather than a
// per-service SSE hub.
func (s *Service) stream(ctx context.Context, in *StreamIn) (*StreamOut, error) {
	baseScope, err := ResolveScope(ctx)
	if err != nil {
		return nil, err
	}
	reqScope, reqOrg, rawSince := "", "", ""
	if in != nil {
		reqScope = strings.TrimSpace(in.Scope)
		reqOrg = strings.TrimSpace(in.Org)
		rawSince = strings.TrimSpace(in.SinceVersion)
	}
	if !baseScope.Super && strings.EqualFold(reqScope, "global") {
		return nil, zip.ErrForbidden("global analytics stream requires SuperAdmin")
	}
	effScope, err := EnforceOrgParam(baseScope, reqOrg)
	if err != nil {
		return nil, PlanErrorToZip(err)
	}

	var sinceVersion uint64
	if rawSince != "" {
		v, perr := strconv.ParseUint(rawSince, 10, 64)
		if perr != nil {
			return nil, zip.ErrBadRequest("invalid since_version: must be a non-negative integer")
		}
		sinceVersion = v
	}

	cacheKey := CacheKey(effScope.Key(), "overview:30d")
	if !s.backend.Ready() && !s.cache.HasStaleSnapshot(ctx, cacheKey) {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "analytics stream unavailable: datastore not connected")
	}

	ov, err := s.fetchOverview(ctx, effScope, "30d")
	if err != nil {
		return nil, PlanErrorToZip(err)
	}
	payload, _ := s.hub.Publish(effScope, ov)
	upToDate := sinceVersion > 0 && sinceVersion == payload.Version
	desc := &StreamDescriptor{
		Version:     payload.Version,
		Scope:       payload.Scope,
		UpToDate:    upToDate,
		PublishedAt: payload.PublishedAt,
		Realtime:    analyticsRealtime(effScope),
	}
	if !upToDate {
		ovCopy := payload.Overview
		desc.Overview = &ovCopy
	}
	return &StreamOut{Status: statusOK, Data: desc}, nil
}
