package zoo

// events.go — unified live Zoo event publication via sdk/bus + sdk/zap.
//
// ZERO per-service SSE hub, ZERO ad-hoc subscriber maps, ZERO polling loops,
// ZERO idle goroutines. Every Zoo mutation publishes once onto:
//   - Private org-authorized channel:
//       sdk/bus: bus.Phys(org, "zoo.private")
//       zap : (org, "zoo.private") -> /v1/zap (HTTP/2 & QUIC) + /v1/ws (binary WS)
//   - Public-safe channel (sanitized; strictly excludes Zen 8, private records,
//     agent heartbeats, and internal hostnames/IPs):
//       sdk/bus: bus.Phys(org, "zoo.public")
//       zap : (org, "zoo.public")  -> /v1/zap + /v1/ws (readable without auth)

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/bus"
	"hanzo.ai/cloud/sdk/spec"
	"hanzo.ai/cloud/sdk/zap"
	"zap-proto.io/zip"
)

func init() {
	spec.Register("/v1/zoo/stream", http.MethodGet, nil, spec.Bytes{Type: "text/event-stream"})
	spec.Describe("/v1/zoo/stream", http.MethodGet,
		"Stream live Zoo events as Server-Sent Events",
		"Streams sanitized public Zoo events (updates, gate milestones, releases) over text/event-stream backed directly by sdk/bus. "+
			"Private research events (including Zen 8, internal hostnames, LAN IPs, and fleet heartbeats) are never emitted on the public stream. "+
			"Passing ?include_private=true requires an authenticated organization member or SuperAdmin caller (403 otherwise).")
}

const (
	// ZooTopicPublic is the sanitized public-safe ZAP event topic for Zoo.
	ZooTopicPublic = zap.TopicZooPublic

	// ZooTopicPrivate is the org/SuperAdmin-authorized full-detail ZAP event topic for Zoo.
	ZooTopicPrivate = zap.TopicZooPrivate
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
// zap MethodEventPush (0x0013) frames on /v1/zap and /v1/ws.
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
		Endpoint:   zap.Path,
		WSEndpoint: zap.WSPath,
		Subjects: ZooRealtimeSubjects{
			Public:  zooPublicSubject(org),
			Private: zooPrivateSubject(org),
		},
	}
}

func (o ops) zapMux() *zap.Mux {
	if o.s != nil && o.s.State != nil && o.s.State.mux != nil {
		return o.s.State.mux
	}
	return zap.Default()
}

// publishEvent emits a compact typed ZooEvent onto the shared sdk/bus and
// zap (/v1/zap + /v1/ws) transport with strict public/private isolation.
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

func isPublicFederatedEvolutionEvent(ev ZooEvent) bool {
	if isPrivateVisibility(ev.Visibility) {
		return false
	}
	switch ev.Event {
	case "federated_delta_submitted", "evolution_round_updated":
		return !isRedactedBaseModel(ev.Generation) && !isRedactedBaseModel(ev.Family)
	default:
		return false
	}
}

func isPublicZooEvent(ev ZooEvent) bool {
	if isPrivateVisibility(ev.Visibility) || ev.Event == "agent_heartbeat" || ev.Event == "agent_deregistered" {
		return false
	}
	if isPublicFederatedEvolutionEvent(ev) {
		return true
	}
	if strings.EqualFold(ev.Generation, "ttt") ||
		isZen8Text(ev.Generation) || isZen8Text(ev.Family) || isZen8Text(ev.Species) {
		return false
	}
	if isRedactedBaseModel(ev.Generation) || isRedactedBaseModel(ev.Family) {
		return false
	}
	if len(ev.Data) > 0 && isZen8Text(string(ev.Data)) {
		return false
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
	case "federated_delta_submitted":
		var d EvolutionDeltaReceipt
		if json.Unmarshal(ev.Data, &d) == nil {
			d = sanitizePublicEvolutionDelta(d)
			if b, err := json.Marshal(d); err == nil {
				ev.Data = b
			}
		}
	case "evolution_round_updated":
		var r EvolutionRound
		if json.Unmarshal(ev.Data, &r) == nil {
			r = sanitizePublicEvolutionRound(r)
			if b, err := json.Marshal(r); err == nil {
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

// streamEvents serves GET /v1/zoo/stream as Server-Sent Events backed directly
// by sdk/bus (zero per-service hub, zero idle goroutines). Public callers
// subscribe exclusively to zoo.public with defense-in-depth Zen 8 and internal
// text redaction; ?include_private=true fails closed with 403 unless authorized.
func (o ops) streamEvents(c *zip.Ctx) error {
	reqOrg := strings.TrimSpace(c.Query("org"))
	rawPriv := strings.ToLower(strings.TrimSpace(c.Query("include_private")))
	wantPriv := rawPriv == "true" || rawPriv == "1"

	org, allowPrivate, err := authorizeScope(c.Context(), reqOrg, wantPriv)
	if err != nil {
		return err
	}
	allowPrivResearch := allowPrivate && canViewPrivateResearchCatalog(c.Context())

	subject := zooPublicSubject(org)
	if allowPrivate {
		subject = zooPrivateSubject(org)
	}
	msgs := make(chan bus.Message, 128)
	sub, err := bus.Subscribe(subject, msgs)
	if err != nil {
		return bus.Err(err)
	}

	vis := visibilityLabel(allowPrivate)
	var stopCh <-chan struct{}
	if o.s != nil && o.s.State != nil {
		stopCh = o.s.State.streamStop
	}
	reqDone := c.Context().Done()

	c.SetHeader("Content-Type", "text/event-stream; charset=utf-8")
	c.SetHeader("Cache-Control", "no-cache, no-transform")
	c.SetHeader("Connection", "keep-alive")
	c.SetHeader("X-Accel-Buffering", "no")

	return c.SendStreamWriter(func(w *bufio.Writer) {
		defer func() { _ = sub.Unsubscribe() }()

		hello, _ := json.Marshal(map[string]string{
			"visibility": vis,
			"org":        org,
			"subject":    subject,
		})
		if _, err := fmt.Fprintf(w, "event: connected\ndata: %s\n\n", hello); err != nil {
			return
		}
		if err := w.Flush(); err != nil {
			return
		}

		ticker := time.NewTicker(25 * time.Second)
		defer ticker.Stop()

		var seq uint64
		for {
			select {
			case <-reqDone:
				return
			case <-stopCh:
				return
			case msg, ok := <-msgs:
				if !ok {
					return
				}
				var ev ZooEvent
				if err := json.Unmarshal(msg.Data, &ev); err != nil {
					continue
				}
				if !allowPrivate {
					if !isPublicZooEvent(ev) {
						continue
					}
					ev = sanitizePublicZooEvent(ev)
					ev.Visibility = "public"
				} else if !allowPrivResearch && !isPublicFederatedEvolutionEvent(ev) {
					if strings.EqualFold(ev.Generation, "ttt") ||
						isZen8Text(ev.Generation) || isZen8Text(ev.Family) || isZen8Text(ev.Species) ||
						(len(ev.Data) > 0 && isZen8Text(string(ev.Data))) {
						continue
					}
				}
				payload, err := json.Marshal(ev)
				if err != nil {
					continue
				}
				if !allowPrivResearch && !isPublicFederatedEvolutionEvent(ev) && isZen8Text(string(payload)) {
					continue
				}
				seq++
				evName := strings.TrimSpace(ev.Event)
				if evName == "" {
					evName = "message"
				}
				if _, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", seq, evName, payload); err != nil {
					return
				}
				if err := w.Flush(); err != nil {
					return
				}
			case <-ticker.C:
				if _, err := w.WriteString(": ping\n\n"); err != nil {
					return
				}
				if err := w.Flush(); err != nil {
					return
				}
			}
		}
	})
}
