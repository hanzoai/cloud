package zapstream

import (
	"context"
	"errors"
	"time"

	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/go/rpc"
	"zap-proto.io/zip"
)

// Verify authenticates an IAM access token with Cloud's TokenValidator. Only a
// verified session may hold a worker attachment. Do not retain the raw token.
type Verify func(token string) (Viewer, time.Time, bool)

func NewAuthenticated(verify Verify) *Hub {
	h := New()
	h.verify = verify
	return h
}

// Worker owns one RPC family on a multiplexed connection. Call uses a new
// promise for each request. Run sends binary pushes on the attach promise.
// Calls may run concurrently with Run. Stream resources belong to Run, which
// starts after the ready response and must exit on context cancellation.
type Worker interface {
	Call(context.Context, uint32, []byte) ([]byte, int)
	Run(ctx context.Context, push func([]byte) error) error
}
type Attach func(context.Context, Viewer, []byte) (Worker, int)

type binding struct {
	worker  Worker
	promise uint32
}

// RegisterWorker is available only to enabled plugins at mount. The attach
// method is the base of its reserved 256-opcode family.
func (h *Hub) RegisterWorker(method uint32, attach Attach) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if (method != 0x200 && method != 0x300) || attach == nil || h.attach[method] != nil {
		panic("zapstream: invalid worker registration")
	}
	if h.attach == nil {
		h.attach = make(map[uint32]Attach)
	}
	h.attach[method] = attach
}

func (s *session) identify(cap []byte) uint32 {
	if s.hub.verify == nil || len(cap) == 0 || len(cap) > 32<<10 {
		return 401
	}
	v, expires, ok := s.hub.verify(string(cap))
	if !ok || v.User == "" || !expires.After(time.Now()) {
		return 401
	}
	if s.who.User != "" && (s.who.User != v.User || s.who.Org != v.Org) {
		return 403
	}
	if s.cancel != nil {
		if s.who != v || s.ctx.Err() != nil {
			return 403
		}
		// Repeated attach never extends the first credential's lifetime.
		return 200
	}
	if len(s.subs) != 0 {
		return 409
	}
	s.who = v
	ctx := zip.WithCaller(context.Background(), zip.Caller{User: v.User, Name: v.Name, Owner: v.Org})
	if v.Org != "" {
		ctx = principal.WithActing(ctx, v.Org)
	}
	s.ctx, s.cancel = context.WithDeadline(ctx, expires)
	return 200
}

// Called under the session lock. An uninstalled family returns 501 even
// before authentication so mixed-version clients can detect old deployments.
func (s *session) workerCall(c rpc.Call) error {
	base := c.Method &^ 255
	s.hub.mu.RLock()
	attach := s.hub.attach[base]
	s.hub.mu.RUnlock()
	reply := func(status uint32) error { return s.push(c.PromiseID, status, nil) }
	if attach == nil {
		return reply(501)
	}
	if c.Method != base {
		a := s.workers[base]
		if a == nil || s.ctx.Err() != nil {
			return reply(401)
		}
		if len(c.Cap) != 0 {
			return reply(400)
		}
		body, status := a.worker.Call(s.ctx, c.Method, c.Payload)
		if len(body) > maxFrame-rpc.ResponseHeaderSize {
			return reply(500)
		}
		return s.push(c.PromiseID, uint32(status), body)
	}
	if s.workers[base] != nil {
		return reply(409)
	}
	// Daemons may send one Auth before attaching several workers. A
	// standalone attachment can also authenticate in its own envelope.
	// A Viewer inherited from the HTTP upgrade is insufficient by itself.
	if len(c.Cap) != 0 || s.cancel == nil {
		if status := s.identify(c.Cap); status != 200 {
			return reply(status)
		}
	}
	if s.who.App || !principal.NamesOrg(s.who.Org) {
		return reply(403)
	}
	w, status := attach(s.ctx, s.who, c.Payload)
	if status != 200 {
		return reply(uint32(status))
	}
	if w == nil {
		return reply(500)
	}
	if s.ctx.Err() != nil {
		return reply(401)
	}
	if err := reply(200); err != nil {
		return err
	}
	a := &binding{w, c.PromiseID}
	s.workers[base] = a
	go s.runWorker(base, a)
	return nil
}

func (s *session) runWorker(base uint32, a *binding) {
	err := a.worker.Run(s.ctx, func(body []byte) error {
		if len(body) < 4 || len(body) > maxFrame-rpc.ResponseHeaderSize || le.Uint32(body)&^255 != base {
			return errors.New("invalid worker push")
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.workers[base] != a || s.ctx.Err() != nil {
			return context.Canceled
		}
		return s.push(a.promise, 200, body)
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.workers[base] != a {
		return
	}
	delete(s.workers, base)
	status := uint32(204)
	if s.ctx.Err() != nil {
		status = 401
	} else if err != nil {
		status = 503
	}
	_ = s.push(a.promise, status, nil)
}
