package zoo

import (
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
	"zap-proto.io/go/rpc"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/bus"
	"hanzo.ai/cloud/sdk/zap"
	iam "hanzo.ai/iam/pkg/model"
)

type stubZapVerifier struct {
	tokens map[string]cloud.VerifiedIdentity
}

func (s stubZapVerifier) Validate(raw string) (cloud.VerifiedIdentity, error) {
	id, ok := s.tokens[raw]
	if !ok {
		return cloud.VerifiedIdentity{}, errors.New("unauthorized")
	}
	return id, nil
}

func newTestZooZapMux() *zap.Mux {
	m := zap.New()
	m.SetVerifier(stubZapVerifier{
		tokens: map[string]cloud.VerifiedIdentity{
			"super-tok": {Subject: "admin-1", User: "admin-1", Owner: "admin", Super: true, Orgs: []iam.OrgRef{{Org: "admin", Role: "owner"}}},
			"hanzo-tok": {Subject: "researcher-1", User: "researcher-1", Owner: "hanzo", Orgs: []iam.OrgRef{{Org: "hanzo", Role: "member"}}},
			"acme-tok":  {Subject: "acme-user-1", User: "acme-user-1", Owner: "acme", Orgs: []iam.OrgRef{{Org: "acme", Role: "member"}}},
		},
	})
	return m
}

// openZooZAPSub opens a real binary WebSocket connection to /v1/ws, sends a
// canonical ZAP MethodSubscribe (0x0010) frame, verifies HTTP 200 SubscribeAck,
// and streams decoded ZooEvent payloads delivered via MethodEventPush (0x0013).
func openZooZAPSub(t *testing.T, ctx context.Context, addr, topic, bearer string) (<-chan ZooEvent, func()) {
	t.Helper()
	conn, _, err := websocket.Dial(ctx, "ws://"+addr+zap.WSPath, nil)
	if err != nil {
		t.Fatalf("dial /v1/ws (%s): %v", topic, err)
	}
	var capBytes []byte
	if bearer != "" {
		capBytes = []byte(bearer)
	}
	subFrame := rpc.BuildRequest(rpc.Call{
		Method:    zap.MethodSubscribe,
		PromiseID: 1,
		Cap:       capBytes,
		Payload:   zap.EncodeSubscribeBin(1, 0, topic),
	})
	if err := conn.Write(ctx, websocket.MessageBinary, subFrame); err != nil {
		_ = conn.CloseNow()
		t.Fatalf("write ZAP subscribe (%s): %v", topic, err)
	}
	_, ackRaw, err := conn.Read(ctx)
	if err != nil {
		_ = conn.CloseNow()
		t.Fatalf("read ZAP subscribe ack (%s): %v", topic, err)
	}
	ack, err := rpc.ParseResponse(ackRaw)
	if err != nil || ack.Status != http.StatusOK || ack.PromiseID != 1 {
		_ = conn.CloseNow()
		t.Fatalf("ZAP subscribe (%s) ack = %+v err=%v", topic, ack, err)
	}

	ch := make(chan ZooEvent, 32)
	go func() {
		defer close(ch)
		defer conn.CloseNow()
		for {
			_, raw, rerr := conn.Read(ctx)
			if rerr != nil {
				return
			}
			resp, perr := rpc.ParseResponse(raw)
			if perr != nil || resp.Status != http.StatusOK || len(resp.Body) < 5 {
				continue
			}
			if binary.LittleEndian.Uint32(resp.Body[:4]) != zap.MethodEventPush {
				continue
			}
			_, _, _, payload, derr := zap.DecodeEventPushBin(resp.Body[4:])
			if derr != nil {
				continue
			}
			var ev ZooEvent
			if json.Unmarshal(payload, &ev) == nil {
				select {
				case ch <- ev:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return ch, func() { _ = conn.CloseNow() }
}

func TestZooRealtimeMetadataAndNoLegacySSEEndpoint(t *testing.T) {
	mux := newTestZooZapMux()
	app := mountTestApp(t, Options{
		Research:   stubResearch{data: fixtureResearch()},
		Models:     stubModels{rows: fixtureCatalog()},
		Chain:      stubChain{snap: fixtureChain()},
		MemoryOnly: true,
		ZapMux:     mux,
	})
	mux.Mount(app)
	defer func() { _ = Shutdown() }()

	// 1. Canonical SSE stream GET /v1/zoo/stream fails closed (403) when unauthenticated ?include_private=true is requested.
	st, _, _ := doRequest(t, app, http.MethodGet, "/v1/zoo/stream?include_private=true", nil, nil)
	if st != http.StatusForbidden {
		t.Fatalf("GET /v1/zoo/stream?include_private=true status = %d, want 403", st)
	}

	// 2. GET /v1/zoo and GET /v1/zoo/overview expose canonical ZAP realtime discovery metadata.
	wantPub := bus.Phys("hanzo", ZooTopicPublic)
	wantPriv := bus.Phys("hanzo", ZooTopicPrivate)

	st, _, rawHome := doRequest(t, app, http.MethodGet, "/v1/zoo", nil, map[string]string{"Accept": "application/json"})
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo status = %d: %s", st, rawHome)
	}
	var home ZooHomeOut
	if err := json.Unmarshal(rawHome, &home); err != nil {
		t.Fatalf("unmarshal home: %v", err)
	}
	if home.Realtime.Protocol != "zap" || home.Realtime.Endpoint != "/v1/zap" || home.Realtime.WSEndpoint != "/v1/ws" ||
		home.Realtime.Subjects.Public != wantPub || home.Realtime.Subjects.Private != wantPriv {
		t.Fatalf("unexpected /v1/zoo realtime = %+v", home.Realtime)
	}

	st, _, rawOv := doRequest(t, app, http.MethodGet, "/v1/zoo/overview", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /v1/zoo/overview status = %d: %s", st, rawOv)
	}
	var ov OverviewOut
	if err := json.Unmarshal(rawOv, &ov); err != nil {
		t.Fatalf("unmarshal overview: %v", err)
	}
	if ov.Realtime != home.Realtime {
		t.Fatalf("/v1/zoo/overview realtime = %+v, want %+v", ov.Realtime, home.Realtime)
	}

	// 3. POST /v1/zap binary HTTP/2 replay delivers Zoo events with zero SSE hub.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	if err := app.Build(); err != nil {
		t.Fatalf("app.Build: %v", err)
	}
	go func() { _ = app.Fiber().Listener(ln) }()
	defer func() {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer shutCancel()
		_ = app.ShutdownWithContext(shutCtx)
	}()

	// Emit one private Zen 8 update and one public Zen 6 update.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, _, rawUp := doRequest(t, app, http.MethodPost, "/v1/zoo/families/zen/generations/zen8/updates", map[string]any{
		"kind": "training", "title": "Zen 8 private HTTP2 replay check", "visibility": "private",
	}, superAdminHeaders())
	if st != http.StatusOK {
		t.Fatalf("POST zen8 update status = %d: %s", st, rawUp)
	}
	st, _, rawUp = doRequest(t, app, http.MethodPost, "/v1/zoo/families/zen/generations/zen6/updates", map[string]any{
		"kind": "release", "title": "Zen 6 public HTTP2 replay check", "visibility": "public",
	}, hanzoMemberHeaders())
	if st != http.StatusOK {
		t.Fatalf("POST zen6 update status = %d: %s", st, rawUp)
	}

	// Replay from cursor=1 over POST /v1/zap on public subject -> MUST contain Zen 6 and NEVER Zen 8!
	reqEnv := rpc.BuildRequest(rpc.Call{
		Method:    zap.MethodSubscribe,
		PromiseID: 7,
		Payload:   zap.EncodeSubscribeBin(7, 1, wantPub),
	})
	httpReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+ln.Addr().String()+zap.Path, bytes.NewReader(reqEnv))
	httpReq.Header.Set("Content-Type", zap.ContentType)
	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/zap status = %v err=%v", resp, err)
	}
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	_ = resp.Body.Close()

	raw := buf.Bytes()
	var events []ZooEvent
	for len(raw) >= 4 {
		n := int(binary.LittleEndian.Uint32(raw[:4]))
		raw = raw[4:]
		if n > len(raw) {
			t.Fatalf("truncated /v1/zap frame")
		}
		frame := raw[:n]
		raw = raw[n:]
		parsed, perr := rpc.ParseResponse(frame)
		if perr != nil || len(parsed.Body) < 5 || binary.LittleEndian.Uint32(parsed.Body[:4]) != zap.MethodEventPush {
			continue
		}
		_, _, _, payload, derr := zap.DecodeEventPushBin(parsed.Body[4:])
		if derr != nil {
			continue
		}
		var ev ZooEvent
		if json.Unmarshal(payload, &ev) == nil {
			events = append(events, ev)
		}
	}
	if len(events) != 1 || events[0].Event != "status_update" || !strings.Contains(string(events[0].Data), "Zen 6 public HTTP2 replay check") {
		t.Fatalf("POST /v1/zap public replay got %+v", events)
	}
	if strings.Contains(string(events[0].Data), "zen8") || strings.Contains(string(events[0].Data), "Zen 8") {
		t.Fatalf("SECURITY VIOLATION: public /v1/zap replay leaked Zen 8: %s", events[0].Data)
	}
}
