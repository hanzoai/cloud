package agents

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/coord"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/zap"
	"zap-proto.io/zip"
)

// streamUpdate is one live update fanned out to in-process waiters and published
// onto the unified sdk/bus + sdk/zap (/v1/zap + /v1/ws) event bus. Org and
// RootID are carried so subscribers scope by tenant and subagent tree; Actor is
// the owner of the session so visibility matches GET /v1/agent/sessions/{id}.
type streamUpdate struct {
	Org     string       `json:"-"`
	RootID  string       `json:"-"`
	Actor   string       `json:"-"`
	Channel string       `json:"-"`
	Type    string       `json:"-"` // "session" | "event"
	Session *sessionView `json:"session,omitempty"`
	Event   *eventView   `json:"event,omitempty"`
}

// bus coordinates in-process turn/wait wakeups while publishing every session
// and event mutation onto the unified sdk/bus + sdk/zap ("agents.events") bus
// so external live subscribers ride /v1/zap and /v1/ws with zero per-app SSE hub.
type bus struct {
	mu     sync.Mutex
	subs   map[int]*subscriber
	nextID int
	closed bool
	mux    *zap.Mux
	send   func(streamUpdate)
	leave  func()
}

type subscriber struct {
	org string
	ch  chan streamUpdate
}

const subBuffer = 256

// sandboxApp is who answers client.SandboxAttach.
const sandboxApp = "sandbox"

func newBus() *bus {
	return &bus{subs: map[int]*subscriber{}, mux: zap.Default(), send: func(streamUpdate) {}, leave: func() {}}
}

func (b *bus) zapMux() *zap.Mux {
	if b != nil && b.mux != nil {
		return b.mux
	}
	return zap.Default()
}

// subscribe registers an in-process tenant-scoped wakeup channel (used by
// sessions_wait.go and turn.go).
func (b *bus) subscribe(org string) (<-chan streamUpdate, func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		ch := make(chan streamUpdate)
		close(ch)
		return ch, func() {}
	}
	id := b.nextID
	b.nextID++
	s := &subscriber{org: org, ch: make(chan streamUpdate, subBuffer)}
	b.subs[id] = s
	var once sync.Once
	cancel := func() {
		once.Do(func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			if cur, ok := b.subs[id]; ok && cur == s {
				delete(b.subs, id)
				close(s.ch)
			}
		})
	}
	return s.ch, cancel
}

// publish delivers an update to local in-process waiters, cross-pod waiters,
// and publishes it onto sdk/bus + sdk/zap (topic "agents.events") for all live
// /v1/zap and /v1/ws clients.
func (b *bus) publish(u streamUpdate) {
	b.deliver(u)
	if u.Org != "" {
		if raw, err := json.Marshal(relayed(u)); err == nil {
			b.zapMux().PublishEvent(u.Org, zap.TopicAgentsEvents, raw)
		}
	}
	b.mu.Lock()
	send := b.send
	b.mu.Unlock()
	send(u)
}

// relayed is an update as delivered across pods and on sdk/bus + sdk/zap:
// carries the filter fields alongside the session/event payload.
type relayed struct {
	Org     string       `json:"org"`
	RootID  string       `json:"root"`
	Actor   string       `json:"actor"`
	Channel string       `json:"channel"`
	Type    string       `json:"type"`
	Session *sessionView `json:"session,omitempty"`
	Event   *eventView   `json:"event,omitempty"`
}

// link joins in-process waiters across pods on c.
func (b *bus) link(c *coord.Coord) {
	send, stop := coord.Relay(c, "agents.stream", func(r relayed) {
		b.deliver(streamUpdate(r))
	})
	b.mu.Lock()
	b.send = func(u streamUpdate) { send(relayed(u)) }
	b.leave = stop
	b.mu.Unlock()
}

func (b *bus) deliver(u streamUpdate) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	for id, s := range b.subs {
		if s.org != u.Org {
			continue
		}
		select {
		case s.ch <- u:
		default:
			delete(b.subs, id)
			close(s.ch)
		}
	}
}

func (b *bus) close() {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	for id, s := range b.subs {
		delete(b.subs, id)
		close(s.ch)
	}
	leave := b.leave
	b.mu.Unlock()
	leave()
}

// sessionsStreamIn carries optional query filters for GET /v1/agent/sessions/stream.
type sessionsStreamIn struct {
	// Root optionally scopes replayed events to one subagent tree root session ID.
	Root string `json:"root,omitempty"`
	// After optionally replays only stored events with seq strictly greater than this integer.
	After string `json:"after,omitempty"`
}

// sessionsStreamOut is returned by GET /v1/agent/sessions/stream with optional
// visibility-filtered replayed events and canonical binary ZAP realtime metadata.
type sessionsStreamOut struct {
	// Org is the validated tenant organization.
	Org string `json:"org"`
	// Root is the optional subagent tree root filter echoed back when set.
	Root string `json:"root,omitempty"`
	// Events holds visible stored events strictly after the requested cursor (when ?after or Last-Event-ID is given).
	Events []eventView `json:"events"`
	// Realtime advertises the unified binary ZAP primary endpoint (/v1/zap),
	// binary WebSocket fallback (/v1/ws), and canonical tenant subject for live updates.
	Realtime zap.Realtime `json:"realtime"`
}

// stream returns visibility-filtered session event replay (when ?after or
// Last-Event-ID is provided) plus the canonical binary ZAP realtime subscription
// metadata (/v1/zap + /v1/ws) for live session and event updates in the caller's
// validated org. Fail-closed: 401 without a principal, 403 without an org, 400
// for an invalid cursor.
func (o sessionOps) stream(ctx context.Context, in *sessionsStreamIn) (*sessionsStreamOut, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	root := ""
	rawAfter := ""
	if in != nil {
		root = trimField(in.Root)
		rawAfter = strings.TrimSpace(in.After)
	}
	if rawAfter == "" {
		rawAfter = strings.TrimSpace(zip.Header(ctx, "Last-Event-ID"))
	}
	// Bridge has already bound the minted subject. Keep its stable-ID
	// decision when filtering replay for this reader.
	who := readerOf(ctx, org)

	var (
		after    int64
		hasAfter bool
	)
	if rawAfter != "" {
		parsed, perr := strconv.ParseInt(rawAfter, 10, 64)
		if perr != nil || parsed < 0 {
			return nil, zip.ErrBadRequest("after must be a non-negative integer event seq")
		}
		after, hasAfter = parsed, true
	}

	events := []eventView{}
	if hasAfter {
		if sto, serr := o.s.State.storeFor(org); serr == nil && sto != nil {
			replayCtx, done := context.WithTimeout(ctx, 10*time.Second)
			missed, rerr := sto.ReplayEvents(replayCtx, org, root, after, 2000)
			done()
			if rerr == nil {
				for _, r := range missed {
					if !who.sees(Session{Actor: r.SessionActor, Channel: r.Channel}) {
						continue
					}
					events = append(events, toEventView(r.Event))
				}
			}
		}
	}

	return &sessionsStreamOut{
		Org:      org,
		Root:     root,
		Events:   events,
		Realtime: zap.Descriptor(org, zap.TopicAgentsEvents),
	}, nil
}

// watcherOf is who a stream's presence beat states to the sandbox: the viewer's
// subject and their two admin bits, in the org the stream is for.
func watcherOf(ctx context.Context, org string) (zip.Caller, bool) {
	sub, keyed := principal.SubjectFrom(ctx)
	if !keyed {
		return zip.Caller{}, false
	}
	v := cloud.Who(ctx)
	return zip.Caller{Org: org, User: strings.Clone(sub), Admin: v.Admin, OrgAdmin: v.OrgAdmin}, true
}
