package team

// events.go — unified live Team event publication via sdk/bus + sdk/zap and the
// typed GET /v1/team/events realtime subscription descriptor.
//
// ZERO per-service SSE hub, ZERO text/event-stream writers. Every write in this
// subsystem (transactor socket, typed ops, agent replies, projections) publishes
// a compact TeamEvent onto sdk/bus (bus.Phys(org, "team.events")) and sdk/zap
// (org, "team.events") for live delivery over /v1/zap and /v1/ws.

import (
	"context"
	"encoding/json"
	"time"

	"zap-proto.io/zip"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/zap"
)

// Event names carried on Team live event payloads.
const (
	evMessageCreated = "message.created"
	evMessageUpdated = "message.updated"
	evMessageDeleted = "message.deleted"
	evReaction       = "reaction.changed"
	evChannel        = "channel.changed"
	evDoc            = "doc.changed"
	evInboxCreated   = "inbox.created"
	evInboxUpdated   = "inbox.updated"
)

// eventsReadmit is how stale a space membership may be before a live socket
// re-checks membership on touch (socket.go).
const eventsReadmit = time.Minute

// TeamEvent is the compact typed payload published onto sdk/bus and sdk/zap
// (topic "team.events") whenever applied transactions change a space.
type TeamEvent struct {
	// Org is the verified tenant organization owning the space.
	Org string `json:"org"`
	// Space is the space uuid whose documents changed.
	Space string `json:"space"`
	// TxCount is the number of applied transactions in this broadcast batch.
	TxCount int `json:"tx_count"`
	// Timestamp is the RFC3339Nano UTC time this batch was published.
	Timestamp string `json:"timestamp"`
}

// teamEventsIn carries optional query filters for GET /v1/team/events.
type teamEventsIn struct {
	// Space optionally narrows the subscription descriptor to one space uuid the
	// caller belongs to. Omit to cover every space the caller is a member of.
	Space string `json:"space,omitempty"`
}

// teamEventsOut is returned by GET /v1/team/events with the caller's authorized
// space IDs and canonical binary ZAP realtime subscription metadata (/v1/zap + /v1/ws).
type teamEventsOut struct {
	// Org is the verified tenant organization of the signed-in team member.
	Org string `json:"org"`
	// Spaces lists the space uuids the caller is authorized to watch.
	Spaces []string `json:"spaces"`
	// Realtime advertises the unified binary ZAP primary endpoint (/v1/zap),
	// binary WebSocket fallback (/v1/ws), and canonical tenant subject for live updates.
	Realtime zap.Realtime `json:"realtime"`
}

// publishTeamZap emits a compact TeamEvent onto sdk/bus and sdk/zap
// (topic "team.events") for every live /v1/zap and /v1/ws subscriber in org.
func publishTeamZap(org, space string, txes []json.RawMessage) {
	if org == "" || space == "" || len(txes) == 0 {
		return
	}
	raw, err := json.Marshal(TeamEvent{
		Org:       org,
		Space:     space,
		TxCount:   len(txes),
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
	})
	if err == nil {
		zap.PublishEvent(org, zap.TopicTeamEvents, raw)
	}
}

// registerEvents mounts GET /v1/team/events as a typed op returning canonical
// binary ZAP realtime subscription metadata (/v1/zap + /v1/ws).
func (b *channelBridge) registerEvents(app cloud.Router) {
	g := app.Group(teamPrefix)
	g.Get("/events", b.events)
}

// GetTeamEvents authorizes the signed-in team member for their spaces (or the
// optional named ?space=) and returns the canonical binary ZAP realtime
// subscription metadata (/v1/zap + /v1/ws) for live team updates. Fail-closed:
// 401 without a verified team credential, 404 for a named space the caller is
// not a member of, 503 when degraded.
func (b *channelBridge) events(ctx context.Context, in *teamEventsIn) (*teamEventsOut, error) {
	if checkDegraded(b.degraded, ctx) {
		return nil, unavailable()
	}
	cl, ok := teamCaller(ctx, b.ident)
	if !ok || cl.org == "" || cl.account == "" {
		return nil, zip.ErrUnauthorized("team: a signed-in team member is required")
	}
	space := ""
	if in != nil {
		space = in.Space
	}
	seats, err := seatsOf(ctx, b.ident, space)
	if err != nil {
		return nil, err
	}
	if len(seats) == 0 {
		return nil, zip.ErrNotFound("space not found")
	}
	spaces := make([]string, 0, len(seats))
	for _, s := range seats {
		spaces = append(spaces, s.ws)
	}
	return &teamEventsOut{
		Org:      cl.org,
		Spaces:   spaces,
		Realtime: zap.Descriptor(cl.org, zap.TopicTeamEvents),
	}, nil
}

// event is one projected domain event for a seat.
type event struct {
	name string
	data map[string]any
}

// project turns one broadcast into the events this caller may see. Every
// event re-reads what it names from the store, so it carries the state AFTER
// the write — counts moved, reactions folded — and is gated by the same access
// rule the ops apply.
func (b *channelBridge) project(s seat, bt batch) []event {
	var out []event
	seen := map[string]bool{}
	lazy := func() extras {
		if bt.share == nil {
			return b.extras(s.org, s.ws)
		}
		bt.share.once.Do(func() { bt.share.x = b.extras(s.org, s.ws) })
		return bt.share.x
	}
	add := func(name, key string, data map[string]any) {
		if seen[name+"|"+key] {
			return
		}
		seen[name+"|"+key] = true
		data["space"] = s.ws
		out = append(out, event{name: name, data: data})
	}
	for _, raw := range bt.txes {
		var t map[string]any
		if json.Unmarshal(raw, &t) != nil {
			continue
		}
		kind, id, cls := str(t["_class"]), str(t["objectId"]), str(t["objectClass"])
		removed := kind == clTxRemove
		switch {
		case b.trans.hier.isDerived(cls, clChatMessage):
			if removed {
				if gone, ok := b.goneMessage(s, t); ok {
					add(evMessageDeleted, id, gone)
				}
				continue
			}
			msg, _, err := b.message(s, id)
			if err != nil {
				continue
			}
			name := evMessageUpdated
			if kind == clTxCreate {
				name = evMessageCreated
			}
			add(name, id, map[string]any{"message": messageOf(msg, lazy())})
		case cls == clReaction:
			on := str(t["attachedTo"])
			msg, _, err := b.message(s, on)
			if err != nil {
				continue
			}
			add(evReaction, on, map[string]any{"message": messageOf(msg, lazy())})
		case isChannel(cls):
			if removed {
				continue
			}
			doc, _ := b.trans.store.get(s.org, s.ws, id)
			if doc != nil && s.canSee(doc) {
				add(evChannel, id, map[string]any{"channel": channelOf(s.ws, doc)})
			}
		case cls == clDocument:
			if removed {
				if _, err := b.teamspace(s, str(t["objectSpace"])); err == nil {
					add(evDoc, id, map[string]any{"id": id, "removed": true})
				}
				continue
			}
			if doc, err := b.doc(s, id); err == nil {
				add(evDoc, id, map[string]any{"doc": docOf(s.ws, doc)})
			}
		case b.trans.hier.isDerived(cls, clInboxNotification):
			if removed {
				continue
			}
			n, err := b.note(s, id)
			if err != nil {
				continue
			}
			name := evInboxUpdated
			if kind == clTxCreate {
				name = evInboxCreated
			}
			add(name, id, map[string]any{"item": b.itemOf(s, n, lazy())})
		}
	}
	return out
}

// goneMessage is the deleted-message event, when the caller could see where
// the message was.
func (b *channelBridge) goneMessage(s seat, t map[string]any) (map[string]any, bool) {
	home := str(t["objectSpace"])
	where, _ := b.trans.store.get(s.org, s.ws, home)
	if where == nil {
		return nil, false
	}
	data := map[string]any{"id": str(t["objectId"])}
	switch cls := str(where["_class"]); {
	case isChannel(cls):
		if !s.canSee(where) {
			return nil, false
		}
		data["channel"] = home
	case cls == clTeamspace:
		if !s.inTeamspace(where) {
			return nil, false
		}
		if str(t["attachedToClass"]) == clDocument {
			data["doc"] = str(t["attachedTo"])
		}
	default:
		return nil, false
	}
	if str(t["objectClass"]) == clThreadMessage {
		data["thread"] = str(t["attachedTo"])
	}
	return data, true
}
