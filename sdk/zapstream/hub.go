// Package zapstream binds Cloud event sources to the ZAP router wire.
// A deployment gets one registry. Topics are explicit projections owned by the
// publishing app, never client-supplied pubsub subjects or arbitrary HTTP paths.
package zapstream

import (
	"context"
	"encoding/binary"
	"errors"
	"sync"
	"unicode/utf8"

	"zap-proto.io/go/rpc"
)

const (
	Auth             uint32 = 1
	Ping             uint32 = 2
	Subscribe        uint32 = 0x10
	Unsubscribe      uint32 = 0x11
	EventPush        uint32 = 0x13
	maxTopic                = 256
	maxFrame                = 4 << 20
	maxSubscriptions        = 64
)

var le = binary.LittleEndian

// Viewer is a snapshot of the verified request principal, never a retained
// request context. A direct WebTransport session starts with no authority.
type Viewer struct {
	User, Org, Name string
	Super, App      bool
}

// Event.JSON is evaluated only by the compatibility adapter. Data is the
// application's native payload and can be shared across readers until emit returns.
type Event struct {
	Sequence uint64
	Data     []byte
	JSON     func() ([]byte, error)
}
type Emit func(Event) error

// Stream must respect ctx and release its subscription on return. It calls
// emit synchronously. A write error ends that reader only.
type Stream func(ctx context.Context, emit Emit) error

// Open checks object-level access and the resume cursor before returning a
// stream. Acquire resources only inside Stream, after the ready frame succeeds.
type Open func(Viewer, uint64) (Stream, int)
type Hub struct {
	mu     sync.RWMutex
	topics map[string]Open
	verify Verify
	attach map[uint32]Attach
}

func New() *Hub { return &Hub{topics: make(map[string]Open)} }

func validTopic(t string) bool {
	if len(t) == 0 || len(t) > maxTopic || !utf8.ValidString(t) {
		return false
	}
	for _, r := range t {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// Register is called by an enabled plugin during mount.
func (h *Hub) Register(topic string, open Open) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !validTopic(topic) || open == nil || h.topics[topic] != nil {
		panic("zapstream: invalid or duplicate topic " + topic)
	}
	h.topics[topic] = open
}
func (h *Hub) open(who Viewer, topic string, cursor uint64) (Stream, int) {
	if !validTopic(topic) {
		return nil, 400
	}
	h.mu.RLock()
	fn := h.topics[topic]
	h.mu.RUnlock()
	if fn == nil {
		return nil, 404
	}
	s, status := fn(who, cursor)
	if status != 200 {
		return nil, status
	}
	if s == nil {
		return nil, 500
	}
	return s, 200
}

// Match hanzod's BinWriter and decode_event_push_view. The canonical request
// uses contiguous capability and payload segments after the 44-byte header.
func parse(raw []byte) (rpc.Call, error) {
	if len(raw) < rpc.RequestHeaderSize || len(raw) > maxFrame {
		return rpc.Call{}, errors.New("invalid ZAP frame size")
	}
	c, err := rpc.ParseRequest(raw)
	if err != nil {
		return rpc.Call{}, err
	}
	var hdr [rpc.RequestHeaderSize]byte
	rpc.WriteRequestHeader(hdr[:], c)
	if string(hdr[:]) != string(raw[:len(hdr)]) || len(hdr)+len(c.Cap)+len(c.Payload) != len(raw) || c.PromiseID == 0 || c.Target != 0 {
		return rpc.Call{}, errors.New("invalid ZAP router header")
	}
	return c, nil
}

type subscription struct {
	id     uint32
	topic  string
	cursor uint64
}

func decode(b []byte) (subscription, bool) {
	if len(b) < 15 || b[0] != 1 || int(le.Uint16(b[13:])) != len(b)-15 {
		return subscription{}, false
	}
	s := subscription{le.Uint32(b[1:]), string(b[15:]), le.Uint64(b[5:])}
	return s, s.id != 0 && validTopic(s.topic)
}

// Append into one pre-sized buffer, including the response header when the
// caller owns framing. No intermediate string, JSON or base64 representation.
func (s subscription) event(dst []byte, ev Event) []byte {
	dst = le.AppendUint32(dst, EventPush)
	dst = append(dst, 1)
	dst = le.AppendUint64(dst, ev.Sequence)
	dst = le.AppendUint32(dst, s.id)
	dst = le.AppendUint16(dst, uint16(len(s.topic)))
	dst = append(dst, s.topic...)
	dst = le.AppendUint32(dst, uint32(len(ev.Data)))
	return append(dst, ev.Data...)
}

func (s subscription) size(ev Event) int { return 23 + len(s.topic) + len(ev.Data) }

// The returned slice owns its payload. Used by both framed HTTP and WSS.
func frame(promise, status uint32, sub subscription, ev *Event) []byte {
	n := 0
	if ev != nil {
		n = sub.size(*ev)
	}
	out := make([]byte, rpc.ResponseHeaderSize, rpc.ResponseHeaderSize+n)
	rpc.WriteResponseHeader(out, status, promise, n)
	if ev != nil {
		out = sub.event(out, *ev)
	}
	return out
}

type sendFunc func(promise, status uint32, sub subscription, ev *Event) error
type active struct {
	promise uint32
	cancel  context.CancelFunc
}
type session struct {
	hub     *Hub
	who     Viewer
	write   sendFunc
	mu      sync.Mutex
	subs    map[uint32]*active
	closed  bool
	ctx     context.Context
	cancel  context.CancelFunc
	workers map[uint32]*binding
	push    func(uint32, uint32, []byte) error
}

func (h *Hub) session(who Viewer, w sendFunc, push func(uint32, uint32, []byte) error) *session {
	return &session{hub: h, who: who, write: w, push: push, ctx: context.Background(), workers: make(map[uint32]*binding), subs: make(map[uint32]*active)}
}

func (s *session) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.cancel != nil {
		s.cancel()
	}
	clear(s.workers)
	for _, a := range s.subs {
		a.cancel()
	}
	clear(s.subs)
}

func (s *session) receive(raw []byte) error {
	c, err := parse(raw)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return context.Canceled
	}
	reply := func(status uint32) error { return s.write(c.PromiseID, status, subscription{}, nil) }
	if s.ctx.Err() != nil {
		return reply(401)
	}
	for _, a := range s.workers {
		if a.promise == c.PromiseID {
			return reply(409)
		}
	}
	for _, a := range s.subs {
		if a.promise == c.PromiseID {
			return reply(409)
		}
	}
	if c.Method == Auth {
		if len(c.Payload) != 0 {
			return reply(400)
		}
		return reply(s.identify(c.Cap))
	}
	if c.Method != Ping && c.Method != Subscribe && c.Method != Unsubscribe {
		return s.workerCall(c)
	}
	if len(c.Cap) != 0 {
		return reply(400)
	}
	switch c.Method {
	case Ping:
		if len(c.Payload) != 0 {
			return reply(400)
		}
		return reply(200)
	case Unsubscribe:
		if len(c.Payload) != 5 || c.Payload[0] != 1 {
			return reply(400)
		}
		id := le.Uint32(c.Payload[1:])
		a := s.subs[id]
		if a == nil {
			return reply(404)
		}
		delete(s.subs, id)
		a.cancel()
		return reply(204)
	}
	sub, ok := decode(c.Payload)
	if !ok {
		return reply(400)
	}
	if s.subs[sub.id] != nil {
		return reply(409)
	}
	if len(s.subs) >= maxSubscriptions {
		return reply(429)
	}
	stream, status := s.hub.open(s.who, sub.topic, sub.cursor)
	if status != 200 {
		return reply(uint32(status))
	}
	if err := reply(200); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(s.ctx)
	a := &active{c.PromiseID, cancel}
	s.subs[sub.id] = a
	go func() {
		defer cancel()
		err := stream(ctx, func(e Event) error {
			if sub.size(e) > maxFrame-rpc.ResponseHeaderSize {
				return errors.New("event exceeds frame size")
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.subs[sub.id] != a || ctx.Err() != nil {
				return context.Canceled
			}
			return s.write(a.promise, 200, sub, &e)
		})
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.subs[sub.id] != a {
			return
		}
		delete(s.subs, sub.id)
		status := uint32(204)
		if err != nil {
			status = 503
		}
		_ = s.write(a.promise, status, sub, nil)
	}()
	return nil
}
