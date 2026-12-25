package workflow

import (
	"context"
	"encoding/binary"
	"strings"
	"sync"
	"unicode/utf8"

	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/zapstream"
	tasks "hanzo.ai/tasks/pkg/tasks"
)

const (
	workflowAttach = 0x0300
	workflowReady  = 0x0301
	workflowWake   = 0x0302
)

// A wake is just a hint to claim. Only the existing guarded claim path can
// return work. Never copy a workflow ID, queue name or job input into a hint.
type workerWakes struct {
	mu    sync.Mutex
	byOrg map[string]map[*workflowWorker]struct{}
}

func newWorkerWakes() *workerWakes {
	return &workerWakes{byOrg: make(map[string]map[*workflowWorker]struct{})}
}

type workflowWorker struct {
	hub     *workerWakes
	caller  who
	device  string
	pending chan struct{}
	grant   *wakeGrant // protected by hub.mu, immutable after publication
}

type wakeGrant struct {
	idle   bool
	queues map[string]bool
	lane   bool
	device string
}

// hanzod wire v1: flags, optional worker label, queue list. All counts and
// string byte lengths are u16 LE. Only keep owned, bounded names.
func decodeWakeGrant(b []byte, attach bool, device string) (*wakeGrant, int) {
	if len(b) < 2 || b[0] != 1 || b[1] > 1 {
		return nil, 400
	}
	g := &wakeGrant{idle: b[1] == 1, device: device}
	b = b[2:]
	name := func() string {
		if len(b) < 2 {
			return ""
		}
		n := int(binary.LittleEndian.Uint16(b))
		b = b[2:]
		if n < 1 || n > 256 || n > len(b) || !utf8.Valid(b[:n]) {
			return ""
		}
		s := string(b[:n])
		b = b[n:]
		return s
	}
	if attach {
		// Some workers identify themselves by hostname. Never resolve a name
		// as a device or grant privileges on the strength of this label.
		id := name()
		if strings.TrimSpace(id) == "" {
			return nil, 400
		}
		if deviceID.MatchString(id) {
			g.device = id
		}
	}
	if len(b) < 2 {
		return nil, 400
	}
	count := int(binary.LittleEndian.Uint16(b))
	b = b[2:]
	if count < 1 || count > 32 {
		return nil, 400
	}
	g.queues = make(map[string]bool, count)
	for range count {
		s := name()
		if s == "" || g.queues[s] {
			return nil, 400
		}
		q, ok := classify(s)
		if !ok || q.shape == shapeOpen {
			return nil, 403
		}
		if q.shape == shapeLane {
			g.lane = true
		} else {
			if g.device != "" && q.device != g.device {
				return nil, 403
			}
			g.device = q.device
		}
		g.queues[s] = true
	}
	if len(b) != 0 {
		return nil, 400
	}
	return g, 200
}

// Different priorities and aliases of one host have the same owner. Check
// each distinct authorization once, including any explicit device binding.
func (g *wakeGrant) check(ctx context.Context, w who) *refusal {
	if g.device != "" {
		if ref := mayServe(ctx, w, queue{shape: shapeHost, device: g.device}); ref != nil {
			return ref
		}
	}
	if g.lane {
		return mayServe(ctx, w, queue{shape: shapeLane})
	}
	return nil
}

func (h *workerWakes) attach(ctx context.Context, v zapstream.Viewer, b []byte) (zapstream.Worker, int) {
	if v.App || !principal.NamesOrg(v.Org) || strings.TrimSpace(v.User) == "" || strings.HasPrefix(v.User, "app:") {
		return nil, 403
	}
	g, status := decodeWakeGrant(b, true, "")
	if status != 200 {
		return nil, status
	}
	caller := who{org: v.Org, user: v.User}
	if ref := g.check(ctx, caller); ref != nil {
		return nil, ref.status
	}
	return &workflowWorker{hub: h, caller: caller, device: g.device, pending: make(chan struct{}, 1), grant: g}, 200
}

func (w *workflowWorker) Call(ctx context.Context, method uint32, b []byte) ([]byte, int) {
	if method != workflowReady {
		return nil, 404
	}
	g, status := decodeWakeGrant(b, false, w.device)
	if status != 200 {
		return nil, status
	}
	if g.device != w.device {
		return nil, 403
	} // linking a different device requires reattachment
	if ref := g.check(ctx, w.caller); ref != nil {
		return nil, ref.status
	}
	w.hub.mu.Lock()
	w.grant = g
	w.signal()
	w.hub.mu.Unlock()
	return []byte{1, 1}, 200
}

// Called under hub.mu. Coalesce bursts without blocking the durable relay.
func (w *workflowWorker) signal() {
	if !w.grant.idle {
		return
	}
	select {
	case w.pending <- struct{}{}:
	default:
	}
}

func (w *workflowWorker) Run(ctx context.Context, push func([]byte) error) error {
	h, org := w.hub, w.caller.org
	h.mu.Lock()
	if h.byOrg[org] == nil {
		h.byOrg[org] = make(map[*workflowWorker]struct{})
	}
	h.byOrg[org][w] = struct{}{}
	w.signal() // include work committed before subscription
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.byOrg[org], w)
		if len(h.byOrg[org]) == 0 {
			delete(h.byOrg, org)
		}
		h.mu.Unlock()
	}()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-w.pending:
			h.mu.Lock()
			g := w.grant
			h.mu.Unlock()
			if !g.idle {
				continue
			}
			if ref := g.check(ctx, w.caller); ref != nil {
				return ref
			}
			// opcode, version, reason=check queues, three empty strings
			body := make([]byte, 12)
			binary.LittleEndian.PutUint32(body, workflowWake)
			body[4], body[5] = 1, 1
			if err := push(body); err != nil {
				return err
			}
		}
	}
}

func (h *workerWakes) notify(e tasks.Event) {
	if e.OrgID == "" || !isLaneNS(e.Namespace) {
		return
	}
	switch e.Kind {
	case "activity.scheduled", "activity.retried", "activity.retrying", "activity.resumed", "activity.deferred", "workflow.started":
	default:
		return
	}
	var name string
	switch a := e.Data.(type) {
	case *tasks.StandaloneActivity:
		if a != nil {
			name = a.TaskQueue
		}
	case tasks.WorkflowExecution:
		name = a.TaskQueue
	case map[string]any: // already decoded by the inter-replica relay
		name, _ = a["taskQueue"].(string)
	}
	if name == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for w := range h.byOrg[e.OrgID] {
		if w.grant.queues[name] {
			w.signal()
		}
	}
}
