// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package zap

import (
	"bytes"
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

func TestZooPublicAndPrivateTopicCapabilities(t *testing.T) {
	m := New()
	m.SetVerifier(stubVerifier{
		tokens: map[string]cloud.VerifiedIdentity{
			"super-tok": {Subject: "usr-admin", User: "admin", Owner: "admin", Super: true, Orgs: []iam.OrgRef{{Org: "admin", Role: "owner"}}},
			"hanzo-tok": {Subject: "usr-h", User: "researcher", Owner: "hanzo", Orgs: []iam.OrgRef{{Org: "hanzo", Role: "member"}}},
			"acme-tok":  {Subject: "usr-a", User: "acme-user", Owner: "acme", Orgs: []iam.OrgRef{{Org: "acme", Role: "member"}}},
		},
	})
	m.Handle(0x0455, func(_ context.Context, _ *Session, _ rpc.Call) ([]byte, uint32, error) {
		return []byte("secret-rpc"), http.StatusOK, nil
	})

	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	m.Mount(app)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = app.Fiber().Listener(ln) }()
	t.Cleanup(func() { _ = app.Fiber().ShutdownWithTimeout(time.Second) })
	addr := ln.Addr().String()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Anonymous /v1/ws client CAN subscribe to t-hanzo-zoo.public, receives live pushes,
	//    and CANNOT escalate to private topics or RPC methods.
	pubConn, _, err := websocket.Dial(ctx, "ws://"+addr+WSPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pubConn.CloseNow()

	if err := pubConn.Write(ctx, websocket.MessageBinary, rpc.BuildRequest(rpc.Call{
		Method:    MethodSubscribe,
		PromiseID: 1,
		Payload:   EncodeSubscribeBin(1, 0, "t-hanzo-zoo.public"),
	})); err != nil {
		t.Fatal(err)
	}
	_, ackRaw, err := pubConn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ack, err := rpc.ParseResponse(ackRaw)
	if err != nil || ack.Status != http.StatusOK || ack.PromiseID != 1 {
		t.Fatalf("public subscribe ack = %+v err=%v", ack, err)
	}

	// Public session attempting to subscribe to zoo.private MUST fail closed (401).
	if err := pubConn.Write(ctx, websocket.MessageBinary, rpc.BuildRequest(rpc.Call{
		Method:    MethodSubscribe,
		PromiseID: 2,
		Payload:   EncodeSubscribeBin(2, 0, "t-hanzo-zoo.private"),
	})); err != nil {
		t.Fatal(err)
	}
	_, denyPrivRaw, err := pubConn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	denyPriv, _ := rpc.ParseResponse(denyPrivRaw)
	if denyPriv.Status != http.StatusUnauthorized {
		t.Fatalf("public session subscribing to zoo.private status = %d, want 401", denyPriv.Status)
	}

	// Public session attempting arbitrary RPC MUST fail closed (403).
	if err := pubConn.Write(ctx, websocket.MessageBinary, rpc.BuildRequest(rpc.Call{
		Method:    0x0455,
		PromiseID: 3,
	})); err != nil {
		t.Fatal(err)
	}
	_, denyRPCRaw, err := pubConn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	denyRPC, _ := rpc.ParseResponse(denyRPCRaw)
	if denyRPC.Status != http.StatusForbidden {
		t.Fatalf("public session calling RPC status = %d, want 403", denyRPC.Status)
	}

	// 2. Anonymous client attempting zoo.private as first frame MUST fail closed (401).
	anonPriv, _, err := websocket.Dial(ctx, "ws://"+addr+WSPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer anonPriv.CloseNow()
	if err := anonPriv.Write(ctx, websocket.MessageBinary, rpc.BuildRequest(rpc.Call{
		Method:    MethodSubscribe,
		PromiseID: 1,
		Payload:   EncodeSubscribeBin(1, 0, "t-hanzo-zoo.private"),
	})); err != nil {
		t.Fatal(err)
	}
	_, anonDenyRaw, err := anonPriv.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	anonDeny, _ := rpc.ParseResponse(anonDenyRaw)
	if anonDeny.Status != http.StatusUnauthorized {
		t.Fatalf("anonymous private subscribe status = %d, want 401", anonDeny.Status)
	}

	// 3. Cross-org authenticated caller (acme) MUST be denied t-hanzo-zoo.private (403).
	acmeConn, _, err := websocket.Dial(ctx, "ws://"+addr+WSPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer acmeConn.CloseNow()
	if err := acmeConn.Write(ctx, websocket.MessageBinary, rpc.BuildRequest(rpc.Call{
		Method:    MethodSubscribe,
		PromiseID: 1,
		Cap:       []byte("acme-tok"),
		Payload:   EncodeSubscribeBin(1, 0, "t-hanzo-zoo.private"),
	})); err != nil {
		t.Fatal(err)
	}
	_, acmeDenyRaw, err := acmeConn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	acmeDeny, _ := rpc.ParseResponse(acmeDenyRaw)
	if acmeDeny.Status != http.StatusForbidden {
		t.Fatalf("cross-org private subscribe status = %d, want 403", acmeDeny.Status)
	}

	// 4. SuperAdmin (owner=="admin") CAN subscribe to t-hanzo-zoo.private and receive private pushes.
	superConn, _, err := websocket.Dial(ctx, "ws://"+addr+WSPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer superConn.CloseNow()
	if err := superConn.Write(ctx, websocket.MessageBinary, rpc.BuildRequest(rpc.Call{
		Method:    MethodSubscribe,
		PromiseID: 1,
		Cap:       []byte("super-tok"),
		Payload:   EncodeSubscribeBin(9, 0, "t-hanzo-zoo.private"),
	})); err != nil {
		t.Fatal(err)
	}
	_, superAckRaw, err := superConn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	superAck, _ := rpc.ParseResponse(superAckRaw)
	if superAck.Status != http.StatusOK {
		t.Fatalf("superadmin private subscribe status = %d, want 200", superAck.Status)
	}

	// Publish private Zen 8 event + public Zen 6 event -> verify strict channel separation!
	seqPriv := m.Publish("hanzo", TopicZooPrivate, []byte(`{"event":"status_update","generation":"zen8"}`))
	seqPub := m.Publish("hanzo", TopicZooPublic, []byte(`{"event":"status_update","generation":"zen6"}`))

	_, superPushRaw, err := superConn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	superPush, _ := rpc.ParseResponse(superPushRaw)
	gotSeq, gotSub, gotTopic, gotPay, err := DecodeEventPushBin(superPush.Body[4:])
	if err != nil || gotSeq != seqPriv || gotSub != 9 || gotTopic != TopicZooPrivate || !bytes.Contains(gotPay, []byte("zen8")) {
		t.Fatalf("superadmin push = (%d,%d,%q,%q) err=%v", gotSeq, gotSub, gotTopic, string(gotPay), err)
	}

	_, pubPushRaw, err := pubConn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pubPush, _ := rpc.ParseResponse(pubPushRaw)
	if len(pubPush.Body) < 5 || binary.LittleEndian.Uint32(pubPush.Body[:4]) != MethodEventPush {
		t.Fatalf("unexpected pub push frame: %+v", pubPush)
	}
	gotPubSeq, gotPubSub, gotPubTopic, gotPubPay, err := DecodeEventPushBin(pubPush.Body[4:])
	if err != nil || gotPubSeq != seqPub || gotPubSub != 1 || gotPubTopic != TopicZooPublic || !bytes.Contains(gotPubPay, []byte("zen6")) || bytes.Contains(gotPubPay, []byte("zen8")) {
		t.Fatalf("public push = (%d,%d,%q,%q) err=%v", gotPubSeq, gotPubSub, gotPubTopic, string(gotPubPay), err)
	}

	// 5. POST /v1/zap binary HTTP/2 unary replay for public topic without auth.
	reqEnv := rpc.BuildRequest(rpc.Call{
		Method:    MethodSubscribe,
		PromiseID: 11,
		Payload:   EncodeSubscribeBin(11, seqPriv, "t-hanzo-zoo.public"),
	})
	httpReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+Path, bytes.NewReader(reqEnv))
	httpReq.Header.Set("Content-Type", ContentType)
	httpResp, err := http.DefaultClient.Do(httpReq)
	if err != nil || httpResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/zap public replay = %v err=%v", httpResp, err)
	}
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(httpResp.Body)
	_ = httpResp.Body.Close()
	raw := buf.Bytes()
	var frames [][]byte
	for len(raw) >= 4 {
		n := int(binary.LittleEndian.Uint32(raw[:4]))
		raw = raw[4:]
		if n > len(raw) {
			t.Fatalf("truncated length-prefixed frame")
		}
		frames = append(frames, raw[:n])
		raw = raw[n:]
	}
	if len(frames) < 2 {
		t.Fatalf("expected subscribe ack + replayed event push on POST /v1/zap, got %d frames", len(frames))
	}
	repResp, err := rpc.ParseResponse(frames[1])
	if err != nil || len(repResp.Body) < 5 || binary.LittleEndian.Uint32(repResp.Body[:4]) != MethodEventPush {
		t.Fatalf("unexpected POST /v1/zap replay frame: %+v err=%v", repResp, err)
	}
	_, _, repTopic, repPay, err := DecodeEventPushBin(repResp.Body[4:])
	if err != nil || repTopic != TopicZooPublic || !bytes.Contains(repPay, []byte("zen6")) {
		t.Fatalf("POST /v1/zap replay = (%q,%q) err=%v", repTopic, string(repPay), err)
	}
}

func TestCanonicalInternalAppTopicsAndOrgIsolation(t *testing.T) {
	m := New()
	m.SetVerifier(stubVerifier{
		tokens: map[string]cloud.VerifiedIdentity{
			"super-tok":  {Subject: "usr-admin", User: "admin", Owner: "admin", Super: true, Orgs: []iam.OrgRef{{Org: "admin", Role: "owner"}}},
			"acme-tok":   {Subject: "usr-a", User: "alice", Owner: "my-acme", Orgs: []iam.OrgRef{{Org: "my-acme", Role: "member"}}},
			"globex-tok": {Subject: "usr-g", User: "bob", Owner: "globex", Orgs: []iam.OrgRef{{Org: "globex", Role: "member"}}},
		},
	})

	allTopics := []string{
		TopicAnalyticsEvents,
		TopicWorldEvents,
		TopicTeamEvents,
		TopicWorkflowEvents,
		TopicWorkflowGPU,
		TopicDeployEvents,
		TopicAgentsEvents,
		TopicStudioEvents,
		TopicPubsubEvents,
	}

	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	m.Mount(app)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = app.Fiber().Listener(ln) }()
	t.Cleanup(func() { _ = app.Fiber().ShutdownWithTimeout(time.Second) })
	addr := ln.Addr().String()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Verify Descriptor shape + parsePhysicalTopic + org isolation for every canonical topic.
	for _, topic := range allTopics {
		rt := Descriptor("my-acme", topic)
		if rt.Protocol != "zap" || rt.Endpoint != Path || rt.WSEndpoint != WSPath || rt.Subject != "t-my-acme-"+topic {
			t.Fatalf("Descriptor(my-acme, %s) = %+v", topic, rt)
		}
		gotOrg, gotTopic, ok := parsePhysicalTopic(rt.Subject)
		if !ok || gotOrg != "my-acme" || gotTopic != topic {
			t.Fatalf("parsePhysicalTopic(%q) = (%q,%q,%v)", rt.Subject, gotOrg, gotTopic, ok)
		}

		// Anonymous session MUST be denied with 401.
		_, _, code, _ := resolveSubscribeTarget(nil, rt.Subject)
		if code != http.StatusUnauthorized {
			t.Fatalf("anon subscribe %s = %d, want 401", rt.Subject, code)
		}
		// Cross-org session MUST be denied with 403.
		globexSess := &Session{Org: "globex", Who: cloud.VerifiedIdentity{Owner: "globex"}}
		_, _, code, _ = resolveSubscribeTarget(globexSess, rt.Subject)
		if code != http.StatusForbidden {
			t.Fatalf("cross-org subscribe %s = %d, want 403", rt.Subject, code)
		}
		// Own-org session MUST be allowed with 200.
		acmeSess := &Session{Org: "my-acme", Who: cloud.VerifiedIdentity{Owner: "my-acme"}}
		tOrg, tTopic, code, _ := resolveSubscribeTarget(acmeSess, rt.Subject)
		if code != http.StatusOK || tOrg != "my-acme" || tTopic != topic {
			t.Fatalf("same-org subscribe %s = (%q,%q,%d)", rt.Subject, tOrg, tTopic, code)
		}
		// SuperAdmin session MUST be allowed for any org (including "global").
		superSess := &Session{Org: "admin", Who: cloud.VerifiedIdentity{Owner: "admin", Super: true}}
		tOrg, tTopic, code, _ = resolveSubscribeTarget(superSess, "t-global-"+topic)
		if code != http.StatusOK || tOrg != "global" || tTopic != topic {
			t.Fatalf("super subscribe t-global-%s = (%q,%q,%d)", topic, tOrg, tTopic, code)
		}
	}

	// End-to-end /v1/ws delivery for a hyphenated org physical subject via PublishEvent.
	conn, _, err := websocket.Dial(ctx, "ws://"+addr+WSPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()

	subj := Descriptor("my-acme", TopicAnalyticsEvents).Subject
	if err := conn.Write(ctx, websocket.MessageBinary, rpc.BuildRequest(rpc.Call{
		Method:    MethodSubscribe,
		PromiseID: 1,
		Cap:       []byte("acme-tok"),
		Payload:   EncodeSubscribeBin(1, 0, subj),
	})); err != nil {
		t.Fatal(err)
	}
	_, ackRaw, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ack, _ := rpc.ParseResponse(ackRaw)
	if ack.Status != http.StatusOK {
		t.Fatalf("subscribe %s status = %d", subj, ack.Status)
	}

	// Cross-org subscription on the same live socket MUST be rejected with 403.
	if err := conn.Write(ctx, websocket.MessageBinary, rpc.BuildRequest(rpc.Call{
		Method:    MethodSubscribe,
		PromiseID: 2,
		Payload:   EncodeSubscribeBin(2, 0, Descriptor("globex", TopicTeamEvents).Subject),
	})); err != nil {
		t.Fatal(err)
	}
	_, denyRaw, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	deny, _ := rpc.ParseResponse(denyRaw)
	if deny.Status != http.StatusForbidden {
		t.Fatalf("cross-org live subscribe status = %d, want 403", deny.Status)
	}

	seq := m.PublishEvent("my-acme", TopicAnalyticsEvents, []byte(`{"version":7}`))
	_, pushRaw, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	push, _ := rpc.ParseResponse(pushRaw)
	gotSeq, _, gotTopic, gotPay, err := DecodeEventPushBin(push.Body[4:])
	if err != nil || gotSeq != seq || gotTopic != TopicAnalyticsEvents || string(gotPay) != `{"version":7}` {
		t.Fatalf("PublishEvent push = (%d,%q,%q) err=%v", gotSeq, gotTopic, string(gotPay), err)
	}

	// Shared /v1/sse compat adapter MUST ALSO enforce cross-org 403.
	sseReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+SSEPath+"?topic="+Descriptor("globex", TopicTeamEvents).Subject, nil)
	sseReq.Header.Set("Authorization", "Bearer acme-tok")
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusForbidden {
		t.Fatalf("GET /v1/sse cross-org status = %d, want 403", sseResp.StatusCode)
	}
}
