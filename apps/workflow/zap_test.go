// Copyright © 2026 Hanzo AI. MIT License.

package workflow

import (
	"context"
	"encoding/binary"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"
	luxlog "lux.network/log"
	"zap-proto.io/go/rpc"
	"zap-proto.io/zip"

	"hanzo.ai/cloud/sdk"
	iam "hanzo.ai/iam/pkg/model"
)

type stubWfVerifier struct {
	tokens map[string]cloud.VerifiedIdentity
}

func (s stubWfVerifier) Validate(raw string) (cloud.VerifiedIdentity, error) {
	id, ok := s.tokens[raw]
	if !ok {
		return cloud.VerifiedIdentity{}, context.DeadlineExceeded
	}
	return id, nil
}

func TestWorkflowZapInstantWakePush(t *testing.T) {
	prev := wfZapValHook
	wfZapValHook = stubWfVerifier{
		tokens: map[string]cloud.VerifiedIdentity{
			"worker-tok": {Subject: "usr-z", User: "usr-z", Owner: "hanzo", Orgs: []iam.OrgRef{{Org: "hanzo", Role: "member"}}},
		},
	}
	t.Cleanup(func() { wfZapValHook = prev })

	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Raw(http.MethodGet, "/v1/workflow/zap/:worker_id", wsZap)

	f := app.Fiber()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = f.Listener(ln) }()
	t.Cleanup(func() { _ = f.ShutdownWithTimeout(time.Second) })

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	wsURL := "ws://" + ln.Addr().String() + "/v1/workflow/zap/isis-hanzod"
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.CloseNow()

	// 1. Attach worker using pure binary ZAP payload (zero JSON).
	attachBody := EncodeWfAttachBin("isis-hanzod", []string{"gpu:dev_isis", "gpu-jobs"}, true)
	if err := conn.Write(ctx, websocket.MessageBinary, rpc.BuildRequest(rpc.Call{Method: MethodWfAttach, PromiseID: 1, Cap: []byte("worker-tok"), Payload: attachBody})); err != nil {
		t.Fatalf("write attach: %v", err)
	}

	_, ackRaw, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read ack: %v", err)
	}
	ack, err := rpc.ParseResponse(ackRaw)
	if err != nil || ack.Status != http.StatusOK || ack.PromiseID != 1 || len(ack.Body) == 0 || ack.Body[0] != wfZapWireVersion {
		t.Fatalf("ack = %+v err=%v", ack, err)
	}

	// Expect immediate attach.drain binary wake push.
	_, drainRaw, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read attach drain: %v", err)
	}
	drainRes, err := rpc.ParseResponse(drainRaw)
	if err != nil || len(drainRes.Body) < 5 || binary.LittleEndian.Uint32(drainRes.Body[:4]) != MethodWfWakePush {
		t.Fatalf("unexpected drain push: %+v err=%v", drainRes, err)
	}
	reason, ns, _, _, err := DecodeWfWakePushBin(drainRes.Body[4:])
	if err != nil || reason != wfReasonAttach || ns != laneNS {
		t.Fatalf("unexpected drain decode: reason=%d ns=%q err=%v", reason, ns, err)
	}

	// 2. Cross-org isolation: other-org must NEVER wake this worker.
	if n := wfHub.Notify("other-org", "gpu-jobs", "gpu:dev_isis", "wf-other"); n != 0 {
		t.Fatalf("cross-org notify leaked to %d peers", n)
	}

	// 3. Matching org + queue pushes INSTANT zero-JSON binary wake (~38 bytes).
	if n := wfHub.Notify("hanzo", "gpu-jobs", "gpu:dev_isis", "wf-zen8-v7"); n != 1 {
		t.Fatalf("Notify = %d, want 1", n)
	}
	_, wakeRaw, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read wake: %v", err)
	}
	wakeRes, err := rpc.ParseResponse(wakeRaw)
	if err != nil || len(wakeRes.Body) < 5 || binary.LittleEndian.Uint32(wakeRes.Body[:4]) != MethodWfWakePush {
		t.Fatalf("unexpected wake push: %+v err=%v", wakeRes, err)
	}
	reason, ns, queue, wfID, err := DecodeWfWakePushBin(wakeRes.Body[4:])
	if err != nil || reason != wfReasonScheduled || ns != "gpu-jobs" || queue != "gpu:dev_isis" || wfID != "wf-zen8-v7" {
		t.Fatalf("unexpected wake decode: reason=%d ns=%q queue=%q wfID=%q err=%v", reason, ns, queue, wfID, err)
	}
}
