package studio

// events.go — unified live Studio run event publication via sdk/bus + sdk/zap,
// plus replayable typed event reads on GET /v1/studio/runs/{id}/events.
//
// ZERO per-service SSE hub, ZERO in-process bell/subscriber maps, ZERO 3s
// polling tickers. Every state change persists a numbered row (run, seq) in
// the org store AND publishes a compact StudioEvent onto sdk/bus
// (bus.Phys(org, "studio.events")) and sdk/zap (org, "studio.events") for
// live delivery over /v1/zap and /v1/ws.

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"hanzo.ai/orm/tenant"
	"zap-proto.io/zip"

	"hanzo.ai/cloud/sdk/zap"
)

// StudioEvent is the compact typed payload delivered over sdk/bus and inside
// sdk/zap MethodEventPush (0x0013) frames on /v1/zap and /v1/ws.
type StudioEvent struct {
	// Org is the validated tenant organization.
	Org string `json:"org"`
	// Run is the studio run identifier.
	Run string `json:"run"`
	// Seq is the monotonic event sequence number within the run.
	Seq int64 `json:"seq"`
	// Kind is the event type ("run", "step", "asset", "log", or "done").
	Kind string `json:"kind"`
	// Data holds the structured event payload.
	Data map[string]any `json:"data,omitempty"`
	// At is the Unix millisecond timestamp when the event was recorded.
	At int64 `json:"at"`
}

// RunEventsIn carries the path and query parameters for GET /v1/studio/runs/{id}/events.
type RunEventsIn struct {
	// ID is the studio run identifier from the path.
	ID string `json:"id"`
	// After optionally returns only events with seq greater than this sequence number.
	After string `json:"after,omitempty"`
}

// RunEventItem is one replayable event entry returned by GET /v1/studio/runs/{id}/events.
type RunEventItem struct {
	// Seq is the monotonic event sequence number within the run.
	Seq int64 `json:"seq"`
	// Event is the event kind ("run", "step", "asset", "log", or "done").
	Event string `json:"event"`
	// Data carries the projected event payload as of read time.
	Data map[string]any `json:"data"`
}

// RunEventsOut is returned by GET /v1/studio/runs/{id}/events with replayable
// event history and canonical ZAP realtime subscription metadata (/v1/zap + /v1/ws).
type RunEventsOut struct {
	// Run is the studio run identifier.
	Run string `json:"run"`
	// Events holds all stored events with seq > after in ascending sequence order.
	Events []RunEventItem `json:"events"`
	// Realtime advertises the unified binary ZAP primary endpoint (/v1/zap),
	// binary WebSocket fallback (/v1/ws), and canonical tenant subject for live updates.
	Realtime zap.Realtime `json:"realtime"`
}

func (s *state) zapMux() *zap.Mux {
	if s != nil && s.mux != nil {
		return s.mux
	}
	return zap.Default()
}

// emit appends one event to a run and publishes it onto sdk/bus + sdk/zap
// (topic "studio.events"). A failed DB append is logged and dropped.
func (s *state) emit(ctx context.Context, run, kind string, data map[string]any) {
	b, _ := json.Marshal(data)
	if data == nil {
		b = []byte("{}")
	}
	var (
		seq int64
		at  = now()
	)
	err := s.db.Tx(ctx, func(tx *tenant.DB) error {
		last, ok, err := tx.Select[eventRow]("events", "seq").Where(tenant.Eq("run", run)).OrderBy("seq DESC").Limit(1).First(ctx)
		if err != nil {
			return err
		}
		seq = 1
		if ok {
			seq = last.Seq + 1
		}
		return tx.Insert(ctx, "events", eventRow{Run: run, Seq: seq, Kind: kind, Data: string(b), At: at})
	})
	if err != nil {
		s.log.Debug("studio: append an event", "run", run, "kind", kind, "err", err)
		return
	}
	if org := orgOf(ctx); org != "" {
		if raw, merr := json.Marshal(StudioEvent{
			Org:  org,
			Run:  run,
			Seq:  seq,
			Kind: kind,
			Data: data,
			At:   at,
		}); merr == nil {
			s.zapMux().PublishEvent(org, zap.TopicStudioEvents, raw)
		}
	}
	if kind == "run" || kind == "done" {
		s.track(ctx, run)
	}
}

// events returns the replayable event history for one readable run plus the
// canonical ZAP realtime subscription metadata (/v1/zap + /v1/ws) for live
// updates. Pass ?after=<seq> to fetch only events strictly after seq.
func (o ops) events(ctx context.Context, in *RunEventsIn) (*RunEventsOut, error) {
	ctx, me, err := o.who(ctx)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.ID)
	st := o.s.State
	if _, err := st.readableRun(ctx, me, id); err != nil {
		return nil, notFound(err)
	}
	after := int64(0)
	if v := strings.TrimSpace(in.After); v != "" {
		n, perr := strconv.ParseInt(v, 10, 64)
		if perr != nil || n < 0 {
			return nil, zip.ErrBadRequest("after is the sequence number of the last event received")
		}
		after = n
	}
	rows, err := st.db.Select[eventRow]("events").
		Where(tenant.And(tenant.Eq("run", id), tenant.Gt("seq", after))).
		OrderBy("seq ASC").Limit(500).All(ctx)
	if err != nil {
		return nil, err
	}
	items := make([]RunEventItem, 0, len(rows))
	for _, e := range rows {
		f, ferr := st.frame(ctx, me, id, e)
		if ferr != nil {
			return nil, ferr
		}
		items = append(items, RunEventItem{
			Seq:   e.Seq,
			Event: e.Kind,
			Data:  f,
		})
	}
	return &RunEventsOut{
		Run:      id,
		Events:   items,
		Realtime: zap.Descriptor(orgOf(ctx), zap.TopicStudioEvents),
	}, nil
}

// frame is one event as the replay payload carries it.
func (s *state) frame(ctx context.Context, me, run string, e eventRow) (map[string]any, error) {
	var data map[string]any
	_ = json.Unmarshal([]byte(e.Data), &data)
	out := map[string]any{"seq": e.Seq}
	switch e.Kind {
	case "run", "done":
		r, err := s.readableRun(ctx, me, run)
		if err != nil {
			return nil, err
		}
		v, err := s.runView(ctx, r)
		if err != nil {
			return nil, err
		}
		out["run"] = v
	case "step":
		out["run"] = run
		id, _ := data["step"].(string)
		st, ok, err := s.stepRow(ctx, run, id)
		if err != nil {
			return nil, err
		}
		if ok {
			out["step"] = st.view()
		}
	case "asset":
		out["run"], out["step"] = run, data["step"]
		id, _ := data["asset"].(string)
		if it, err := s.readable(ctx, id); err == nil {
			out["asset"] = it
		}
	default:
		out["run"], out["step"], out["text"] = run, data["step"], data["text"]
	}
	return out, nil
}
