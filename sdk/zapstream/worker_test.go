package zapstream

import (
	"bytes"
	"context"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/go/rpc"
	"zap-proto.io/zip"
)

type echoWorker struct {
	base uint32
}

func (w *echoWorker) Call(ctx context.Context, method uint32, payload []byte) ([]byte, int) {
	if method != w.base+1 {
		return nil, 501
	}
	return payload, 200
}

func (w *echoWorker) Run(ctx context.Context, push func([]byte) error) error {
	if err := push(le.AppendUint32(nil, w.base+2)); err != nil {
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}

func TestWorkerSession(t *testing.T) {
	h := NewAuthenticated(func(token string) (Viewer, time.Time, bool) {
		v := Viewer{User: token, Org: "local", Name: "test"}
		exp := time.Now().Add(time.Minute)
		switch token {
		case "bad":
			return Viewer{}, time.Time{}, false
		case "expired":
			exp = time.Now().Add(-time.Minute)
		case "app":
			v.App = true
		}
		return v, exp, true
	})
	for _, base := range []uint32{0x200, 0x300} {
		h.RegisterWorker(base, func(ctx context.Context, v Viewer, payload []byte) (Worker, int) {
			org, err := principal.Acting(ctx)
			if err != nil || org != "local" || zip.CallerOf(ctx).User != "alice" || v.User != "alice" {
				t.Error("worker identity missing")
				return nil, 403
			}
			if !bytes.Equal(payload, []byte{1, 0xfe}) {
				return nil, 400
			}
			return &echoWorker{base: base}, 200
		})
	}
	incoming := make(chan []byte, 16)
	send := func(p, status uint32, body []byte) error { incoming <- rpc.BuildResponse(status, p, body); return nil }
	s := h.session(Viewer{}, func(p, status uint32, sub subscription, e *Event) error {
		incoming <- frame(p, status, sub, e)
		return nil
	}, send)
	defer s.close()
	want := func(status, p uint32, body []byte) {
		t.Helper()
		select {
		case got := <-incoming:
			if !bytes.Equal(got, rpc.BuildResponse(status, p, body)) {
				t.Fatalf("expected status %d, promise %d, body %x, got %x", status, p, body, got)
			}
		case <-time.After(time.Second):
			t.Fatal("missing response")
		}
	}
	call := func(method, p uint32, cap string, data []byte) {
		t.Helper()
		err := s.receive(rpc.BuildRequest(rpc.Call{PromiseID: p, Method: method, Cap: []byte(cap), Payload: data}))
		if err != nil {
			t.Fatal(err)
		}
	}
	b := []byte{1, 0xfe}
	call(0x300, 14, "", b)
	want(401, 14, nil)
	call(0x301, 1, "", nil)
	want(401, 1, nil)
	call(0x300, 2, "bad", b)
	want(401, 2, nil)
	call(0x300, 3, "expired", b)
	want(401, 3, nil)
	call(Auth, 4, "alice", nil)
	want(200, 4, nil)
	call(0x300, 5, "bob", b)
	want(403, 5, nil)
	call(0x300, 6, "", b)
	want(200, 6, nil)
	want(200, 6, le.AppendUint32(nil, 0x302))
	call(0x300, 7, "alice", b)
	want(409, 7, nil)
	call(0x200, 8, "alice", b)
	want(200, 8, nil)
	want(200, 8, le.AppendUint32(nil, 0x202))
	call(0x201, 9, "", b)
	want(200, 9, b)
	call(0x301, 10, "", b)
	want(200, 10, b)
	call(0x301, 6, "", b)
	want(409, 6, nil)
	call(0x301, 11, "alice", b)
	want(400, 11, nil)
	call(0x301, 12, "", b)
	want(200, 12, b)
	s.close()
	if s.ctx.Err() == nil {
		t.Fatal("disconnect did not stop worker session")
	}
	if len(s.workers) != 0 {
		t.Fatal("bindings retained")
	}
}

func TestWorkerExpiry(t *testing.T) {
	h := NewAuthenticated(func(string) (Viewer, time.Time, bool) {
		return Viewer{User: "user", Org: "tenant"}, time.Now().Add(150 * time.Millisecond), true
	})
	h.RegisterWorker(0x300, func(context.Context, Viewer, []byte) (Worker, int) {
		return &echoWorker{base: 0x300}, 200
	})
	statusC := make(chan uint32, 4)
	s := h.session(Viewer{}, nil, func(_, status uint32, _ []byte) error { statusC <- status; return nil })
	defer s.close()
	if err := s.receive(rpc.BuildRequest(rpc.Call{Method: 0x300, PromiseID: 1, Cap: []byte("test")})); err != nil {
		t.Fatal(err)
	}
	for _, want := range []uint32{200, 200, 401} {
		select {
		case got := <-statusC:
			if want != got {
				t.Fatalf("expected %d, got %d", want, got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("session outlived credential")
		}
	}
}
