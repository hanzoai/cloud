package world

// stream.go — unified live World news event publication via sdk/bus + sdk/zap.
//
// ZERO per-service SSE hub, ZERO ad-hoc subscriber maps, ZERO coord.Relay
// duplication. Every news refresh publishes once onto sdk/bus
// (bus.Phys(org, "world.events")) and sdk/zap (org, "world.events") for
// delivery over /v1/zap (primary HTTP/2 & QUIC binary) and /v1/ws (binary WS).

import (
	"context"
	"encoding/json"
	"time"

	"hanzo.ai/cloud/sdk/zap"
)

// WorldNewsEvent is the compact typed payload delivered over sdk/bus and inside
// sdk/zap MethodEventPush (0x0013) frames on /v1/zap and /v1/ws.
type WorldNewsEvent struct {
	// Event is the event kind (always "news").
	Event string `json:"event"`
	// Org is the tenant organization that owns this feed.
	Org string `json:"org"`
	// Project is the org sub-scope that owns this feed.
	Project string `json:"project,omitempty"`
	// Timestamp is the RFC3339Nano UTC time this refresh was published.
	Timestamp string `json:"timestamp"`
	// Items holds the freshest merged, filtered, deduped news feed.
	Items []NewsItem `json:"items"`
}

// streamQuery is GET /v1/world/stream's input. It carries nothing: the
// authorized (org, project) scope is resolved server-side from the principal.
type streamQuery struct{}

// worldStreamOut is returned by GET /v1/world/stream with the canonical binary
// ZAP realtime subscription metadata for the caller's authorized (org, project).
type worldStreamOut struct {
	// Org is the validated tenant organization.
	Org string `json:"org"`
	// Project is the validated project sub-scope.
	Project string `json:"project"`
	// Realtime advertises the unified binary ZAP primary endpoint (/v1/zap),
	// binary WebSocket fallback (/v1/ws), and canonical tenant subject.
	Realtime zap.Realtime `json:"realtime"`
}

func (s *service) zapMux() *zap.Mux {
	if s != nil && s.mux != nil {
		return s.mux
	}
	return zap.Default()
}

// publishNews emits a compact WorldNewsEvent onto sdk/bus and sdk/zap
// (topic "world.events") so every subscribed /v1/zap and /v1/ws client in the
// caller's org receives the refresh instantaneously across pods.
func (s *service) publishNews(org, project string, items []NewsItem) {
	if org == "" {
		return
	}
	ev := WorldNewsEvent{
		Event:     "news",
		Org:       org,
		Project:   project,
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		Items:     items,
	}
	if raw, err := json.Marshal(ev); err == nil {
		s.zapMux().PublishEvent(org, zap.TopicWorldEvents, raw)
	}
}

// stream returns the canonical ZAP realtime subscription descriptor (/v1/zap +
// /v1/ws) for live news refreshes scoped to the caller's validated (org, project).
// Requires a validated principal; 401 without one, 400 on mismatched ?project.
func (s *service) stream(ctx context.Context, _ *streamQuery) (*worldStreamOut, error) {
	org, project, err := scopeOf(ctx)
	if err != nil {
		return nil, err
	}
	return &worldStreamOut{
		Org:      org,
		Project:  project,
		Realtime: zap.Descriptor(org, zap.TopicWorldEvents),
	}, nil
}
