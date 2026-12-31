package flow

import (
	"context"
	"encoding/json"
	"time"

	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/zap"
)

// FlowEvent is the compact typed payload published onto sdk/bus and sdk/zap
// (topic "workflow.events") whenever a durable flow or run changes state.
type FlowEvent struct {
	// Event names the lifecycle transition (e.g. "run.queued", "run.canceled", "flow.updated").
	Event string `json:"event"`
	// Org is the validated tenant organization.
	Org string `json:"org"`
	// FlowID is the saved flow identifier when applicable.
	FlowID string `json:"flow_id,omitempty"`
	// RunID is the execution run identifier when applicable.
	RunID string `json:"run_id,omitempty"`
	// Status is the current lifecycle status.
	Status string `json:"status,omitempty"`
	// Timestamp is the RFC3339Nano UTC time this event was emitted.
	Timestamp string `json:"timestamp"`
}

// flowRealtimeOut advertises the unified binary ZAP realtime subscription
// metadata (/v1/zap + /v1/ws) for durable flow and run events in the caller's org.
type flowRealtimeOut struct {
	// Org is the validated tenant organization.
	Org string `json:"org"`
	// Realtime advertises the unified binary ZAP primary endpoint (/v1/zap),
	// binary WebSocket fallback (/v1/ws), and canonical tenant subject.
	Realtime zap.Realtime `json:"realtime"`
}

// publishFlowEvent emits a compact FlowEvent onto sdk/bus and sdk/zap
// (topic "workflow.events") with zero per-app SSE hub overhead.
func publishFlowEvent(org, event, flowID, runID, status string) {
	if org == "" || event == "" {
		return
	}
	raw, err := json.Marshal(FlowEvent{
		Event:     event,
		Org:       org,
		FlowID:    flowID,
		RunID:     runID,
		Status:    status,
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
	})
	if err == nil {
		zap.PublishEvent(org, zap.TopicWorkflowEvents, raw)
	}
}

// events returns the canonical ZAP realtime subscription descriptor (/v1/zap +
// /v1/ws) for durable flow and run events in the caller's validated org.
// Fails closed with 403 when the caller lacks a validated org identity.
func (o ops) events(ctx context.Context, _ *flowNoInput) (*flowRealtimeOut, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	return &flowRealtimeOut{
		Org:      org,
		Realtime: zap.Descriptor(org, zap.TopicWorkflowEvents),
	}, nil
}

// runEvents returns the canonical ZAP realtime subscription descriptor for
// durable flow run events (canonical alias of GET /v1/flows/events).
func (o ops) runEvents(ctx context.Context, in *flowNoInput) (*flowRealtimeOut, error) {
	return o.events(ctx, in)
}
