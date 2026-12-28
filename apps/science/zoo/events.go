package zoo

// events.go — unified live Zoo event publication via sdk/bus + sdk/zapmux.
//
// ZERO per-service SSE hub, ZERO ad-hoc subscriber maps, ZERO polling loops,
// ZERO idle goroutines. Every Zoo mutation publishes once onto:
//   - Private org-authorized channel:
//       sdk/bus: bus.Phys(org, "zoo.private")
//       zapmux : (org, "zoo.private") -> /v1/zap (HTTP/2 & QUIC) + /v1/ws (binary WS)
//   - Public-safe channel (sanitized; strictly excludes Zen 8, private records,
//     agent heartbeats, and internal hostnames/IPs):
//       sdk/bus: bus.Phys(org, "zoo.public")
//       zapmux : (org, "zoo.public")  -> /v1/zap + /v1/ws (readable without auth)

import (
	"encoding/json"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/bus"
	"hanzo.ai/cloud/sdk/zapmux"
)

const (
	// ZooTopicPublic is the sanitized public-safe ZAP event topic for Zoo.
	ZooTopicPublic = zapmux.TopicZooPublic

	// ZooTopicPrivate is the org/SuperAdmin-authorized full-detail ZAP event topic for Zoo.
	ZooTopicPrivate = zapmux.TopicZooPrivate
)

// ZooRealtimeSubjects advertises the canonical sdk/bus & ZAP pubsub subjects
// for live Zoo updates so CLI, MCP, SDKs, and browser clients subscribe without
// hardcoding internal naming conventions.
type ZooRealtimeSubjects struct {
	// Public is the sanitized public-safe subject (bus.Phys(org, "zoo.public")).
	Public string `json:"public"`
	// Private is the org/SuperAdmin-authorized subject (bus.Phys(org, "zoo.private")).
	Private string `json:"private"`
}

// ZooRealtime advertises the unified binary ZAP primary endpoint (/v1/zap) and
// binary WebSocket fallback (/v1/ws) for live Zoo event subscriptions.
type ZooRealtime struct {
	// Protocol is always "zap".
	Protocol string `json:"protocol"`
	// Endpoint is the primary binary ZAP RPC/WebTransport endpoint ("/v1/zap").
	Endpoint string `json:"endpoint"`
	// WSEndpoint is the binary ZAP WebSocket fallback endpoint ("/v1/ws").
	WSEndpoint string `json:"ws_endpoint"`
	// Subjects names the canonical public and private live event subjects.
	Subjects ZooRealtimeSubjects `json:"subjects"`
}

// ZooEvent is the compact typed payload delivered over sdk/bus and inside
// zapmux MethodEventPush (0x0013) frames on /v1/zap and /v1/ws.
type ZooEvent struct {
	Event      string          `json:"event"`
	Org        string          `json:"org"`
	Family     string          `json:"family,omitempty"`
	Species    string          `json:"species,omitempty"`
	Generation string          `json:"generation,omitempty"`
	Visibility string          `json:"visibility"`
	Timestamp  string          `json:"timestamp"`
	Data       json.RawMessage `json:"data"`
}

func zooPublicSubject(org string) string {
	return bus.Phys(org, ZooTopicPublic)
}

func zooPrivateSubject(org string) string {
	return bus.Phys(org, ZooTopicPrivate)
}

func realtimeInfo(org string) ZooRealtime {
	if strings.TrimSpace(org) == "" {
		org = defaultPublicOrg()
	}
	return ZooRealtime{
		Protocol:   "zap",
		Endpoint:   zapmux.Path,
		WSEndpoint: zapmux.WSPath,
		Subjects: ZooRealtimeSubjects{
			Public:  zooPublicSubject(org),
			Private: zooPrivateSubject(org),
		},
	}
}

func (o ops) zapMux() *zapmux.Mux {
	if o.s != nil && o.s.State != nil && o.s.State.mux != nil {
		return o.s.State.mux
	}
	return zapmux.Default()
}

// publishEvent emits a compact typed ZooEvent onto the shared sdk/bus and
// zapmux (/v1/zap + /v1/ws) transport with strict public/private isolation.
func (o ops) publishEvent(ev ZooEvent) {
	if o.s == nil || o.s.State == nil {
		return
	}
	if strings.TrimSpace(ev.Org) == "" {
		ev.Org = defaultPublicOrg()
	}
	if ev.Timestamp == "" {
		ev.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	}
	mux := o.zapMux()

	// 1. Always emit full-detail event onto the org-authorized private channel.
	if privRaw, err := json.Marshal(ev); err == nil {
		_ = bus.Publish(zooPrivateSubject(ev.Org), privRaw)
		mux.Publish(ev.Org, ZooTopicPrivate, privRaw)
	}

	// 2. Emit sanitized event onto the public channel ONLY when public-safe.
	if !isPublicZooEvent(ev) {
		return
	}
	pubEv := sanitizePublicZooEvent(ev)
	pubEv.Visibility = "public"
	if pubRaw, err := json.Marshal(pubEv); err == nil {
		_ = bus.Publish(zooPublicSubject(ev.Org), pubRaw)
		mux.Publish(ev.Org, ZooTopicPublic, pubRaw)
	}
}

func isPublicZooEvent(ev ZooEvent) bool {
	if isPrivateVisibility(ev.Visibility) || ev.Event == "agent_heartbeat" || ev.Event == "agent_deregistered" {
		return false
	}
	if ev.Event != "publication_updated" {
		if strings.EqualFold(ev.Generation, "zen8") || strings.EqualFold(ev.Generation, "ttt") {
			return false
		}
		if isRedactedBaseModel(ev.Generation) || isRedactedBaseModel(ev.Family) {
			return false
		}
	}
	return true
}

func sanitizePublicZooEvent(ev ZooEvent) ZooEvent {
	switch ev.Event {
	case "generation_updated":
		var g GenerationRecord
		if json.Unmarshal(ev.Data, &g) == nil {
			g = sanitizePublicGeneration(g)
			if b, err := json.Marshal(g); err == nil {
				ev.Data = b
			}
		}
	case "status_update":
		var u StatusUpdate
		if json.Unmarshal(ev.Data, &u) == nil {
			u = sanitizePublicUpdate(u)
			if b, err := json.Marshal(u); err == nil {
				ev.Data = b
			}
		}
	case "lease_claimed", "lease_renewed", "lease_released":
		var l GenerationLease
		if json.Unmarshal(ev.Data, &l) == nil {
			l = sanitizePublicLease(l)
			if b, err := json.Marshal(l); err == nil {
				ev.Data = b
			}
		}
	case "audit_updated", "audit_confirmed":
		var a WeightAudit
		if json.Unmarshal(ev.Data, &a) == nil {
			a = sanitizePublicAudit(a)
			if b, err := json.Marshal(a); err == nil {
				ev.Data = b
			}
		}
	case "update_posted":
		var u ZooUpdateEntry
		if json.Unmarshal(ev.Data, &u) == nil {
			u.Title = sanitizePublicText(u.Title)
			u.Message = sanitizePublicText(u.Message)
			u.Actor = sanitizePublicCreator(u.Actor, "hanzo-research")
			u.ReceiptRef = sanitizePublicText(u.ReceiptRef)
			if b, err := json.Marshal(u); err == nil {
				ev.Data = b
			}
		}
	}
	return ev
}

func firstNonBlank(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
