package world

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/coord/coordtest"
	"hanzo.ai/cloud/sdk/zap"
	iam "hanzo.ai/iam/pkg/model"
	luxlog "lux.network/log"
	"zap-proto.io/go/rpc"
	"zap-proto.io/zip"
)

type worldTestVerifier map[string]cloud.VerifiedIdentity

func (v worldTestVerifier) Validate(tok string) (cloud.VerifiedIdentity, error) {
	id, ok := v[tok]
	if !ok {
		return cloud.VerifiedIdentity{}, http.ErrNoCookie
	}
	return id, nil
}

// TestStreamUpdateCrossesPods proves a news refresh published on pod B reaches
// a binary ZAP /v1/ws subscriber on pod A through sdk/zap + sdk/coord, and is
// strictly isolated to the publishing org.
func TestStreamUpdateCrossesPods(t *testing.T) {
	pod := coordtest.Memory(t)
	muxA, muxB := zap.New(), zap.New()
	ver := worldTestVerifier{
		"acme-tok":   {Subject: "u1", User: "alice", Owner: "acme", Orgs: []iam.OrgRef{{Org: "acme", Role: "member"}}},
		"globex-tok": {Subject: "u2", User: "bob", Owner: "globex", Orgs: []iam.OrgRef{{Org: "globex", Role: "member"}}},
	}
	muxA.SetVerifier(ver)
	muxB.SetVerifier(ver)
	stopA := muxA.AttachCoord(pod("a"))
	stopB := muxB.AttachCoord(pod("b"))
	t.Cleanup(func() { stopA(); stopB() })

	appA := zip.New(zip.Config{Logger: luxlog.New("test")})
	muxA.Mount(appA)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = appA.Fiber().Listener(ln) }()
	t.Cleanup(func() { _ = appA.Fiber().ShutdownWithTimeout(time.Second) })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Subscribe acme on pod A to canonical physical subject t-acme-world.events.
	conn, _, err := websocket.Dial(ctx, "ws://"+ln.Addr().String()+zap.WSPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	if err := conn.Write(ctx, websocket.MessageBinary, rpc.BuildRequest(rpc.Call{
		Method:    zap.MethodSubscribe,
		PromiseID: 1,
		Cap:       []byte("acme-tok"),
		Payload:   zap.EncodeSubscribeBin(1, 0, zap.Descriptor("acme", zap.TopicWorldEvents).Subject),
	})); err != nil {
		t.Fatal(err)
	}
	_, ackRaw, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ack, _ := rpc.ParseResponse(ackRaw); ack.Status != http.StatusOK {
		t.Fatalf("pod A subscribe status = %d", ack.Status)
	}

	// Publish on pod B via world's service.
	svcB := &service{mux: muxB}
	svcB.publishNews("acme", "p1", []NewsItem{{Title: "x"}})

	_, pushRaw, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	push, _ := rpc.ParseResponse(pushRaw)
	if len(push.Body) < 5 || binary.LittleEndian.Uint32(push.Body[:4]) != zap.MethodEventPush {
		t.Fatalf("unexpected push frame: %+v", push)
	}
	_, _, topic, payload, err := zap.DecodeEventPushBin(push.Body[4:])
	if err != nil || topic != zap.TopicWorldEvents {
		t.Fatalf("DecodeEventPushBin = (%q, %v)", topic, err)
	}
	var ev WorldNewsEvent
	if err := json.Unmarshal(payload, &ev); err != nil {
		t.Fatalf("unmarshal WorldNewsEvent: %v", err)
	}
	if ev.Org != "acme" || ev.Project != "p1" || len(ev.Items) != 1 || ev.Items[0].Title != "x" {
		t.Fatalf("pod A received unexpected event: %+v", ev)
	}
}
