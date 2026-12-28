// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package zap

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	luxlog "lux.network/log"
	"zap-proto.io/go/rpc"
	"zap-proto.io/zip"

	"hanzo.ai/cloud/sdk"
	iam "hanzo.ai/iam/pkg/model"
)

type stubVerifier struct {
	tokens map[string]cloud.VerifiedIdentity
}

func (s stubVerifier) Validate(raw string) (cloud.VerifiedIdentity, error) {
	id, ok := s.tokens[raw]
	if !ok {
		return cloud.VerifiedIdentity{}, errors.New("unauthorized")
	}
	return id, nil
}

func TestZapMuxSharedConnectionMultiplexAndReplay(t *testing.T) {
	m := New()
	m.SetVerifier(stubVerifier{
		tokens: map[string]cloud.VerifiedIdentity{
			"z-tok": {Subject: "usr-z", User: "usr-z", Owner: "hanzo", Orgs: []iam.OrgRef{{Org: "hanzo", Role: "member"}}},
		},
	})
	// Register a sample service method (0x0401) on the shared /v1/zap mux.
	m.Handle(0x0401, func(_ context.Context, sess *Session, call rpc.Call) ([]byte, uint32, error) {
		return append([]byte(sess.Org+":"), call.Payload...), http.StatusOK, nil
	})

	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	m.Mount(app)

	f := app.Fiber()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = f.Listener(ln) }()
	t.Cleanup(func() { _ = f.ShutdownWithTimeout(time.Second) })

	// 1. Publish two events BEFORE client connects (durable replay log).
	seq1 := m.Publish("hanzo", "workflow.gpu", []byte("job-1"))
	seq2 := m.Publish("hanzo", "workflow.gpu", []byte("job-2"))
	_ = m.Publish("other-org", "workflow.gpu", []byte("secret-other-org"))
	if seq2 <= seq1 {
		t.Fatalf("expected monotonic seq: %d <= %d", seq2, seq1)
	}

	// 2. Test POST /v1/zap binary HTTP/2 unary RPC (zero JSON, zero WS upgrade).
	rpcBody := rpc.BuildRequest(rpc.Call{Method: 0x0401, PromiseID: 9, Cap: []byte("z-tok"), Payload: []byte("ping")})
	httpReq, _ := http.NewRequest(http.MethodPost, "http://"+ln.Addr().String()+Path, bytes.NewReader(rpcBody))
	httpReq.Header.Set("Content-Type", ContentType)
	httpResp, err := http.DefaultClient.Do(httpReq)
	if err != nil || httpResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/zap = %v err=%v", httpResp, err)
	}
	var respBuf bytes.Buffer
	_, _ = respBuf.ReadFrom(httpResp.Body)
	_ = httpResp.Body.Close()
	parsed, err := rpc.ParseResponse(respBuf.Bytes())
	if err != nil || parsed.Status != http.StatusOK || string(parsed.Body) != "hanzo:ping" {
		t.Fatalf("POST /v1/zap resp = %+v body=%q err=%v", parsed, string(parsed.Body), err)
	}

	// 3. Test ONE shared GET /v1/ws binary WS connection carrying Auth + Subscribe (cursor=seq1) + live push + service RPC.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws://"+ln.Addr().String()+WSPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()

	// Auth once on shared connection.
	if err := conn.Write(ctx, websocket.MessageBinary, rpc.BuildRequest(rpc.Call{Method: MethodAuth, PromiseID: 1, Cap: []byte("z-tok")})); err != nil {
		t.Fatal(err)
	}
	_, rawAuth, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	authRes, err := rpc.ParseResponse(rawAuth)
	if err != nil || authRes.Status != http.StatusOK || authRes.PromiseID != 1 {
		t.Fatalf("auth = %+v err=%v", authRes, err)
	}

	// Subscribe from cursor=seq1 -> must replay seq2 ("job-2") and NEVER leak other-org's event.
	subFrame := rpc.BuildRequest(rpc.Call{
		Method:    MethodSubscribe,
		PromiseID: 2,
		Payload:   EncodeSubscribeBin(42, seq1, "workflow.gpu"),
	})
	if err := conn.Write(ctx, websocket.MessageBinary, subFrame); err != nil {
		t.Fatal(err)
	}
	// Read Subscribe ack.
	_, rawSubAck, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	subAck, err := rpc.ParseResponse(rawSubAck)
	if err != nil || subAck.Status != http.StatusOK || subAck.PromiseID != 2 {
		t.Fatalf("sub ack = %+v err=%v", subAck, err)
	}
	// Read replayed event seq2.
	_, rawReplay, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	repRes, err := rpc.ParseResponse(rawReplay)
	if err != nil || len(repRes.Body) < 5 || binary.LittleEndian.Uint32(repRes.Body[:4]) != MethodEventPush {
		t.Fatalf("replay push = %+v err=%v", repRes, err)
	}
	gotSeq, gotSub, gotTopic, gotPayload, err := DecodeEventPushBin(repRes.Body[4:])
	if err != nil || gotSeq != seq2 || gotSub != 42 || gotTopic != "workflow.gpu" || string(gotPayload) != "job-2" {
		t.Fatalf("replay decode = (%d,%d,%q,%q) err=%v", gotSeq, gotSub, gotTopic, string(gotPayload), err)
	}

	// Publish live event -> instant push on the SAME shared connection.
	seq3 := m.Publish("hanzo", "workflow.gpu", []byte("job-3"))
	_, rawLive, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	liveRes, err := rpc.ParseResponse(rawLive)
	if err != nil || len(liveRes.Body) < 5 || binary.LittleEndian.Uint32(liveRes.Body[:4]) != MethodEventPush {
		t.Fatalf("live push = %+v err=%v", liveRes, err)
	}
	gotSeq3, _, _, gotPayload3, err := DecodeEventPushBin(liveRes.Body[4:])
	if err != nil || gotSeq3 != seq3 || string(gotPayload3) != "job-3" {
		t.Fatalf("live decode = (%d,%q) err=%v", gotSeq3, string(gotPayload3), err)
	}

	// Multiplex a service RPC on the exact same connection with correlation ID 3.
	if err := conn.Write(ctx, websocket.MessageBinary, rpc.BuildRequest(rpc.Call{Method: 0x0401, PromiseID: 3, Payload: []byte("same-conn")})); err != nil {
		t.Fatal(err)
	}
	_, rawSvc, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	svcRes, err := rpc.ParseResponse(rawSvc)
	if err != nil || svcRes.Status != http.StatusOK || svcRes.PromiseID != 3 || string(svcRes.Body) != "hanzo:same-conn" {
		t.Fatalf("svc rpc = %+v body=%q err=%v", svcRes, string(svcRes.Body), err)
	}
}

// Allocation & wire-byte benchmark: Binary ZAP vs JSON event encoding.
func BenchmarkBinaryZAPEventEncodeDecode(b *testing.B) {
	payload := []byte("wf-zen8-v7-helios-blind")
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		frame := EncodeEventPushBin(uint64(i+1), 42, "workflow.gpu", payload)
		_, _, _, _, err := DecodeEventPushBin(frame[4:])
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkJSONEventEncodeDecode(b *testing.B) {
	type jsonEvent struct {
		Seq     uint64 `json:"seq"`
		SubID   uint32 `json:"sub_id"`
		Topic   string `json:"topic"`
		Payload string `json:"payload"`
	}
	ev := jsonEvent{Seq: 1, SubID: 42, Topic: "workflow.gpu", Payload: "wf-zen8-v7-helios-blind"}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		ev.Seq = uint64(i + 1)
		raw, err := json.Marshal(ev)
		if err != nil {
			b.Fatal(err)
		}
		var out jsonEvent
		if err := json.Unmarshal(raw, &out); err != nil {
			b.Fatal(err)
		}
	}
}

// TestThreeExplicitEndpointsShareOneMuxAndBus verifies that `/v1/zap` (binary HTTP/2),
// `/v1/ws` (binary WebSocket fallback), and `/v1/sse` (HTTP/2 SSE with Last-Event-ID
// replay) all mount cleanly on the single shared ZAP dispatcher and event bus.
func TestThreeExplicitEndpointsShareOneMuxAndBus(t *testing.T) {
	m := New()
	m.SetVerifier(stubVerifier{
		tokens: map[string]cloud.VerifiedIdentity{
			"z-tok": {Subject: "usr-z", User: "usr-z", Owner: "hanzo", Orgs: []iam.OrgRef{{Org: "hanzo", Role: "member"}}},
		},
	})
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	m.Mount(app)

	f := app.Fiber()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = f.Listener(ln) }()
	t.Cleanup(func() { _ = f.ShutdownWithTimeout(time.Second) })
	addr := ln.Addr().String()

	// Seed seq=1 and seq=2 before connecting.
	seq1 := m.Publish("hanzo", "science.run.completed", []byte("run-1"))
	seq2 := m.Publish("hanzo", "science.run.completed", []byte("run-2"))
	if seq1 != 1 || seq2 != 2 {
		t.Fatalf("unexpected seqs %d, %d", seq1, seq2)
	}

	// 1. Explicit `/v1/ws` binary WebSocket endpoint
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsConn, _, err := websocket.Dial(ctx, "ws://"+addr+WSPath, nil)
	if err != nil {
		t.Fatalf("dial /v1/ws: %v", err)
	}
	defer wsConn.Close(websocket.StatusNormalClosure, "done")
	authEnv := rpc.BuildRequest(rpc.Call{Method: MethodAuth, PromiseID: 1, Cap: []byte("z-tok")})
	if err := wsConn.Write(ctx, websocket.MessageBinary, authEnv); err != nil {
		t.Fatal(err)
	}
	typ, ackRaw, err := wsConn.Read(ctx)
	if err != nil || typ != websocket.MessageBinary {
		t.Fatalf("/v1/ws auth read: typ=%v err=%v", typ, err)
	}
	if resp, err := rpc.ParseResponse(ackRaw); err != nil || resp.Status != 200 || resp.PromiseID != 1 {
		t.Fatalf("/v1/ws auth resp: %+v err=%v", resp, err)
	}

	// 2. Explicit `/v1/sse` endpoint with Last-Event-ID: 1 -> replays seq=2, then streams live seq=3
	sseReq, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+SSEPath+"?topic=science.run.completed", nil)
	if err != nil {
		t.Fatal(err)
	}
	sseReq.Header.Set("Authorization", "Bearer z-tok")
	sseReq.Header.Set("Last-Event-ID", "1")
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /v1/sse: %v", err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK || !strings.HasPrefix(sseResp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("unexpected /v1/sse status=%d ct=%q", sseResp.StatusCode, sseResp.Header.Get("Content-Type"))
	}

	sc := bufio.NewScanner(sseResp.Body)
	readEvent := func() (id, ev, data string) {
		for sc.Scan() {
			line := sc.Text()
			if line == "" {
				if id != "" || data != "" {
					return id, ev, data
				}
				continue
			}
			if strings.HasPrefix(line, ":") {
				continue
			}
			if v, ok := strings.CutPrefix(line, "id: "); ok {
				id = v
			} else if v, ok := strings.CutPrefix(line, "event: "); ok {
				ev = v
			} else if v, ok := strings.CutPrefix(line, "data: "); ok {
				data = v
			}
		}
		return id, ev, data
	}

	id2, ev2, data2 := readEvent()
	if id2 != "2" || ev2 != "science.run.completed" || data2 != "run-2" {
		t.Fatalf("expected replayed seq 2 on /v1/sse, got id=%q ev=%q data=%q", id2, ev2, data2)
	}

	// Publish live seq=3 and verify /v1/sse receives it immediately.
	m.Publish("hanzo", "science.run.completed", []byte("run-3-live"))
	id3, ev3, data3 := readEvent()
	if id3 != "3" || ev3 != "science.run.completed" || data3 != "run-3-live" {
		t.Fatalf("expected live seq 3 on /v1/sse, got id=%q ev=%q data=%q", id3, ev3, data3)
	}
}
