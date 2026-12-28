package zoo

// stream.go — 100% event-driven Server-Sent Events (GET /v1/zoo/stream).
//
// ZERO polling loops, ZERO background tickers, ZERO idle goroutines.
// On connect, emits one initial `event: snapshot` frame, then blocks purely
// reactively on the subscriber's channel + optional multi-replica bus channel
// until a write arrives, the client disconnects, or the plugin shuts down.
//
// Strictly enforces public vs private visibility per subscriber so private
// events (e.g. Zen 8 or visibility=="private" updates) NEVER reach public tabs.

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hanzo.ai/cloud/sdk/bus"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/spec"
	"zap-proto.io/zip"
)

const (
	zooMaxStreamsPerOrg = 128
	zooStreamBufSize    = 64
)

func init() {
	spec.Register("/v1/zoo/stream", http.MethodGet, nil, spec.Bytes{Type: "text/event-stream"})
	spec.Describe("/v1/zoo/stream", http.MethodGet,
		"Stream live Zoo species, generation, lease, audit, and status updates as Server-Sent Events",
		"100% event-driven Server-Sent Events stream with zero polling loops. Emits an initial `event: snapshot` "+
			"frame on connect, followed immediately by `event: generation_updated`, `event: status_update`, "+
			"`event: lease_claimed`, `event: lease_renewed`, `event: lease_released`, `event: audit_updated`, "+
			"and `event: audit_confirmed` frames whenever authorized writes land. Strictly enforces public vs private visibility per subscriber.")
}

// streamEvent is the internal broadcast envelope shared across local subscribers
// and the cross-replica sdk/bus bridge.
type streamEvent struct {
	Seq        int64           `json:"seq"`
	Event      string          `json:"event"`
	Org        string          `json:"org"`
	Family     string          `json:"family"`
	Species    string          `json:"species"`
	Generation string          `json:"generation"`
	Visibility string          `json:"visibility"`
	Origin     string          `json:"origin,omitempty"`
	Timestamp  string          `json:"timestamp"`
	Data       json.RawMessage `json:"data"`
}

type subscriber struct {
	org          string
	allowPrivate bool
	familyFilter string
	ch           chan streamEvent
}

// eventHub fans out write events in-process and bridges multi-replica pods via sdk/bus.
type eventHub struct {
	origin string
	seq    atomic.Int64

	mu     sync.RWMutex
	subs   map[*subscriber]struct{}
	closed bool
	done   chan struct{}
}

func newEventHub() *eventHub {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return &eventHub{
		origin: hex.EncodeToString(b[:]),
		subs:   map[*subscriber]struct{}{},
		done:   make(chan struct{}),
	}
}

func (h *eventHub) close() {
	if h == nil {
		return
	}
	h.mu.Lock()
	if !h.closed {
		h.closed = true
		close(h.done)
	}
	h.mu.Unlock()
}

func (h *eventHub) subscribe(org string, allowPrivate bool, familyFilter string) (*subscriber, func(), bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, nil, false
	}
	count := 0
	for s := range h.subs {
		if strings.EqualFold(s.org, org) {
			count++
		}
	}
	if count >= zooMaxStreamsPerOrg {
		return nil, nil, false
	}
	sub := &subscriber{
		org:          org,
		allowPrivate: allowPrivate,
		familyFilter: strings.ToLower(strings.TrimSpace(familyFilter)),
		ch:           make(chan streamEvent, zooStreamBufSize),
	}
	h.subs[sub] = struct{}{}
	return sub, func() {
		h.mu.Lock()
		delete(h.subs, sub)
		h.mu.Unlock()
	}, true
}

func (h *eventHub) publish(ev streamEvent) {
	if h == nil {
		return
	}
	ev.Seq = h.seq.Add(1)
	ev.Origin = h.origin
	if ev.Timestamp == "" {
		ev.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	}

	// 1. Deliver immediately to local in-process subscribers.
	h.mu.RLock()
	for sub := range h.subs {
		if !subAllowsEvent(sub, ev) {
			continue
		}
		filtered := sanitizeEventForSubscriber(sub, ev)
		select {
		case sub.ch <- filtered:
		default:
			// Drop if a slow consumer's buffer is full; never block writers.
		}
	}
	h.mu.RUnlock()

	// 2. Bridge to multi-replica pods via sdk/bus (best-effort; never fails a write).
	if raw, err := json.Marshal(ev); err == nil {
		_ = bus.Publish(zooBusSubject(ev.Org), raw)
	}
}

func zooBusSubject(org string) string {
	return bus.Phys(org, "zoo.updates")
}

func subAllowsEvent(sub *subscriber, ev streamEvent) bool {
	if !strings.EqualFold(sub.org, ev.Org) {
		return false
	}
	if !sub.allowPrivate {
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
	}
	if sub.familyFilter != "" {
		if !strings.EqualFold(ev.Family, sub.familyFilter) && !strings.EqualFold(ev.Species, sub.familyFilter) {
			return false
		}
	}
	return true
}

func sanitizeEventForSubscriber(sub *subscriber, ev streamEvent) streamEvent {
	if sub.allowPrivate {
		return ev
	}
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
	}
	return ev
}

// stream serves GET /v1/zoo/stream as a purely event-driven SSE feed.
func (o ops) stream(c *zip.Ctx) error {
	ctx := principal.WithSubject(principal.WithValidated(principal.WithOrg(c.Forward(), c), c), c)

	reqOrg := strings.Clone(strings.TrimSpace(c.Query("org")))
	includePrivate := parseBoolQuery(c.Query("include_private"))
	familyFilter := strings.Clone(strings.TrimSpace(firstNonBlank(c.Query("species"), c.Query("family"))))

	org, allowPrivate, err := authorizeScope(ctx, reqOrg, includePrivate)
	if err != nil {
		return err
	}

	// Build initial snapshot BEFORE entering SendStreamWriter (request ctx is recycled after return).
	fams, err := o.buildFamiliesResponse(ctx, org, allowPrivate, familyFilter, "")
	if err != nil {
		return err
	}
	updates, err := o.buildUpdatesResponse(ctx, org, allowPrivate, familyFilter, "", "", 25)
	if err != nil {
		return err
	}
	snapPayload, err := json.Marshal(map[string]any{
		"visibility": visibilityLabel(allowPrivate),
		"timestamp":  time.Now().UTC().Format(time.RFC3339),
		"families":   fams.Data,
		"summary":    fams.Summary,
		"updates":    updates.Data,
	})
	if err != nil {
		return err
	}

	hub := o.s.State.hub
	sub, unsub, ok := hub.subscribe(org, allowPrivate, familyFilter)
	if !ok {
		return zip.Errorf(http.StatusTooManyRequests, "too many open zoo streams")
	}

	// Optional cross-replica bus subscription (only delivers remote-origin frames).
	var busCh chan bus.Message
	var busSub bus.Subscription
	if ch := make(chan bus.Message, zooStreamBufSize); true {
		if s, err := bus.Subscribe(zooBusSubject(org), ch); err == nil {
			busCh = ch
			busSub = s
		}
	}

	c.SetHeader("Content-Type", "text/event-stream")
	c.SetHeader("Cache-Control", "no-cache")
	c.SetHeader("Connection", "keep-alive")
	c.SetHeader("X-Accel-Buffering", "no")

	hubDone := hub.done
	origin := hub.origin
	err = c.SendStreamWriter(func(w *bufio.Writer) {
		defer unsub()
		if busSub != nil {
			defer func() { _ = busSub.Unsubscribe() }()
		}
		if !writeSSEFrame(w, 0, "snapshot", snapPayload) {
			return
		}
		for {
			select {
			case <-hubDone:
				return
			case ev, live := <-sub.ch:
				if !live {
					return
				}
				if !writeSSEFrame(w, ev.Seq, ev.Event, ev.Data) {
					return
				}
			case msg, live := <-busCh:
				if !live {
					busCh = nil
					continue
				}
				var ev streamEvent
				if json.Unmarshal(msg.Data, &ev) != nil || ev.Origin == origin {
					continue
				}
				if !subAllowsEvent(sub, ev) {
					continue
				}
				ev = sanitizeEventForSubscriber(sub, ev)
				if !writeSSEFrame(w, ev.Seq, ev.Event, ev.Data) {
					return
				}
			}
		}
	})
	if err != nil {
		unsub()
		if busSub != nil {
			_ = busSub.Unsubscribe()
		}
	}
	return err
}

func writeSSEFrame(w *bufio.Writer, seq int64, event string, data []byte) bool {
	if seq > 0 {
		if _, err := w.WriteString("id: " + strconv.FormatInt(seq, 10) + "\n"); err != nil {
			return false
		}
	}
	if _, err := w.WriteString("event: " + event + "\ndata: "); err != nil {
		return false
	}
	if _, err := w.Write(data); err != nil {
		return false
	}
	if _, err := w.WriteString("\n\n"); err != nil {
		return false
	}
	return w.Flush() == nil
}

func parseBoolQuery(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func firstNonBlank(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
