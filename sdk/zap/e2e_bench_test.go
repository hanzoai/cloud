// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package zap

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	luxlog "lux.network/log"
	"zap-proto.io/go/rpc"
	"zap-proto.io/go/transport/quic"
	"zap-proto.io/zip"

	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	iam "hanzo.ai/iam/pkg/model"
)

// TestE2EFullCoverageAllPaths exercises every transport adapter, auth boundary,
// error path, codec edge case, ring eviction, and SSE boundary encoding.
func TestE2EFullCoverageAllPaths(t *testing.T) {
	m := New()
	m.logCap = 4 // exercise ring eviction
	m.SetVerifier(stubVerifier{
		tokens: map[string]cloud.VerifiedIdentity{
			"z-tok":   {Subject: "usr-z", User: "usr-z", Owner: "hanzo", Orgs: []iam.OrgRef{{Org: "hanzo", Role: "member"}}},
			"app-tok": {Subject: "app-1", User: "app-1", Owner: "hanzo", Kind: principal.App, Orgs: []iam.OrgRef{{Org: "hanzo", Role: "member"}}},
		},
	})
	m.Handle(0x0500, func(_ context.Context, sess *Session, call rpc.Call) ([]byte, uint32, error) {
		sess.Set("k", "v")
		if v, ok := sess.Get("k"); !ok || v != "v" {
			t.Fatalf("session state miss")
		}
		if len(call.Payload) == 0 {
			return nil, 0, errors.New("empty payload")
		}
		if call.Payload[0] == 0xff {
			return nil, http.StatusTeapot, errors.New("teapot")
		}
		return call.Payload, http.StatusOK, nil
	})
	m.HandleRange(0x0600, 0x0605, func(_ context.Context, _ *Session, call rpc.Call) ([]byte, uint32, error) {
		return []byte("ranged"), http.StatusOK, nil
	})

	// Nil-safety checks
	m.Mount(nil)
	m.BindHostAdapters(nil)
	m.AttachCoord(nil)()
	if seq := m.Publish("", "t", nil); seq != 0 {
		t.Fatalf("expected 0 seq for empty org")
	}
	m.DeliverReplicaEvent("", "t", 1, nil)

	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Raw(http.MethodPost, GraphQLPath, func(c *zip.Ctx) error {
		return c.JSON(http.StatusOK, map[string]any{"ok": true, "body": string(c.Fiber().Body())})
	})
	app.Raw(http.MethodPost, MCPPath, func(c *zip.Ctx) error {
		return c.JSON(http.StatusOK, map[string]any{"jsonrpc": "2.0", "ok": true})
	})
	m.Mount(app)
	m.BindHostAdapters(app)

	f := app.Fiber()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = f.Listener(ln) }()
	t.Cleanup(func() { _ = f.ShutdownWithTimeout(time.Second) })
	base := "http://" + ln.Addr().String()

	// 1. Verify NO competing GET /v1/zap WS route exists (must NOT upgrade to 101).
	getZapResp, err := http.Get(base + Path)
	if err != nil {
		t.Fatal(err)
	}
	_ = getZapResp.Body.Close()
	if getZapResp.StatusCode == http.StatusSwitchingProtocols || getZapResp.StatusCode == http.StatusOK {
		t.Fatalf("GET /v1/zap must not serve a competing route; got %d", getZapResp.StatusCode)
	}

	// 2. POST /v1/zap error & edge cases
	postRaw := func(body []byte, auth string) (int, []byte) {
		req, _ := http.NewRequest(http.MethodPost, base+Path, bytes.NewReader(body))
		req.Header.Set("Content-Type", ContentType)
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, b
	}

	if st, _ := postRaw(nil, ""); st != http.StatusBadRequest {
		t.Fatalf("empty POST /v1/zap = %d, want 400", st)
	}
	if st, _ := postRaw([]byte("not-zap"), ""); st != http.StatusBadRequest {
		t.Fatalf("malformed POST /v1/zap = %d, want 400", st)
	}

	// Missing cap & header -> 401 inside ZAP response
	_, b := postRaw(rpc.BuildRequest(rpc.Call{Method: MethodPing, PromiseID: 1}), "")
	if r, _ := rpc.ParseResponse(b); r.Status != http.StatusUnauthorized {
		t.Fatalf("no auth = %+v, want 401", r)
	}
	// Invalid token -> 401
	_, b = postRaw(rpc.BuildRequest(rpc.Call{Method: MethodPing, PromiseID: 2, Cap: []byte("bad")}), "")
	if r, _ := rpc.ParseResponse(b); r.Status != http.StatusUnauthorized {
		t.Fatalf("bad auth = %+v, want 401", r)
	}
	// App token -> 403
	_, b = postRaw(rpc.BuildRequest(rpc.Call{Method: MethodPing, PromiseID: 3, Cap: []byte("app-tok")}), "")
	if r, _ := rpc.ParseResponse(b); r.Status != http.StatusForbidden {
		t.Fatalf("app token = %+v, want 403", r)
	}
	// Authorization: Bearer header fallback + MethodPing
	_, b = postRaw(rpc.BuildRequest(rpc.Call{Method: MethodPing, PromiseID: 4}), "z-tok")
	if r, _ := rpc.ParseResponse(b); r.Status != http.StatusOK || len(r.Body) != 9 || r.Body[0] != WireVersion {
		t.Fatalf("ping via header = %+v", r)
	}
	// Unknown method -> 404
	_, b = postRaw(rpc.BuildRequest(rpc.Call{Method: 0x9999, PromiseID: 5, Cap: []byte("z-tok")}), "")
	if r, _ := rpc.ParseResponse(b); r.Status != http.StatusNotFound {
		t.Fatalf("unknown method = %+v, want 404", r)
	}
	// Handler range + error statuses
	_, b = postRaw(rpc.BuildRequest(rpc.Call{Method: 0x0603, PromiseID: 6, Cap: []byte("z-tok")}), "")
	if r, _ := rpc.ParseResponse(b); r.Status != http.StatusOK || string(r.Body) != "ranged" {
		t.Fatalf("ranged = %+v", r)
	}
	_, b = postRaw(rpc.BuildRequest(rpc.Call{Method: 0x0500, PromiseID: 7, Cap: []byte("z-tok")}), "")
	if r, _ := rpc.ParseResponse(b); r.Status != http.StatusBadRequest {
		t.Fatalf("handler err default 400 = %+v", r)
	}
	_, b = postRaw(rpc.BuildRequest(rpc.Call{Method: 0x0500, PromiseID: 8, Cap: []byte("z-tok"), Payload: []byte{0xff}}), "")
	if r, _ := rpc.ParseResponse(b); r.Status != http.StatusTeapot {
		t.Fatalf("handler err 418 = %+v", r)
	}
	// MethodAck, MethodUnsubscribe, MethodSubscribe malformed & valid
	_, b = postRaw(rpc.BuildRequest(rpc.Call{Method: MethodAck, PromiseID: 9, Cap: []byte("z-tok"), Payload: []byte{0}}), "")
	if r, _ := rpc.ParseResponse(b); r.Status != http.StatusBadRequest {
		t.Fatalf("bad ack = %+v", r)
	}
	ackPay := make([]byte, 9)
	ackPay[0] = WireVersion
	binary.LittleEndian.PutUint64(ackPay[1:9], 42)
	_, b = postRaw(rpc.BuildRequest(rpc.Call{Method: MethodAck, PromiseID: 10, Cap: []byte("z-tok"), Payload: ackPay}), "")
	if r, _ := rpc.ParseResponse(b); r.Status != http.StatusOK {
		t.Fatalf("good ack = %+v", r)
	}
	_, b = postRaw(rpc.BuildRequest(rpc.Call{Method: MethodUnsubscribe, PromiseID: 11, Cap: []byte("z-tok"), Payload: []byte{0}}), "")
	if r, _ := rpc.ParseResponse(b); r.Status != http.StatusBadRequest {
		t.Fatalf("bad unsub = %+v", r)
	}
	_, b = postRaw(rpc.BuildRequest(rpc.Call{Method: MethodSubscribe, PromiseID: 12, Cap: []byte("z-tok"), Payload: []byte{0}}), "")
	if r, _ := rpc.ParseResponse(b); r.Status != http.StatusBadRequest {
		t.Fatalf("bad sub = %+v", r)
	}
	// MethodGraphQL (with operationName + vars, bad vars, bad frame) & MethodMCP (bad frame)
	_, b = postRaw(rpc.BuildRequest(rpc.Call{
		Method: MethodGraphQL, PromiseID: 13, Cap: []byte("z-tok"),
		Payload: EncodeGraphQLReqBin("query Q { zap { wireVersion } }", "Q", []byte(`{"a":1}`)),
	}), "")
	if r, _ := rpc.ParseResponse(b); r.Status != http.StatusOK || !strings.Contains(string(r.Body), `operationName`) {
		t.Fatalf("graphql with vars = %+v body=%s", r, r.Body)
	}
	_, b = postRaw(rpc.BuildRequest(rpc.Call{
		Method: MethodGraphQL, PromiseID: 14, Cap: []byte("z-tok"),
		Payload: EncodeGraphQLReqBin("{ zap }", "", []byte("{bad-json")),
	}), "")
	if r, _ := rpc.ParseResponse(b); r.Status != http.StatusBadRequest {
		t.Fatalf("bad gql vars = %+v", r)
	}
	_, b = postRaw(rpc.BuildRequest(rpc.Call{Method: MethodGraphQL, PromiseID: 15, Cap: []byte("z-tok"), Payload: []byte{0}}), "")
	if r, _ := rpc.ParseResponse(b); r.Status != http.StatusBadRequest {
		t.Fatalf("bad gql frame = %+v", r)
	}
	_, b = postRaw(rpc.BuildRequest(rpc.Call{Method: MethodMCP, PromiseID: 16, Cap: []byte("z-tok"), Payload: []byte{0}}), "")
	if r, _ := rpc.ParseResponse(b); r.Status != http.StatusBadRequest {
		t.Fatalf("bad mcp frame = %+v", r)
	}

	// 3. Ring eviction + DeliverReplicaEvent dedupe + Decode error paths
	for i := 0; i < 6; i++ {
		m.Publish("hanzo", "ring.test", []byte(fmt.Sprintf("ev-%d", i)))
	}
	m.DeliverReplicaEvent("hanzo", "ring.test", 6, []byte("dup"))  // deduped
	m.DeliverReplicaEvent("hanzo", "ring.test", 7, []byte("peer")) // appended
	if _, _, _, err := DecodeSubscribeBin([]byte{1}); err == nil {
		t.Fatal("expected DecodeSubscribeBin error")
	}
	if _, _, _, _, err := DecodeEventPushBin([]byte{1}); err == nil {
		t.Fatal("expected DecodeEventPushBin error")
	}
	if _, _, _, _, err := DecodeReplicaEventBin([]byte{1}); err == nil {
		t.Fatal("expected DecodeReplicaEventBin error")
	}
	if _, _, _, err := DecodeGraphQLReqBin([]byte{1}); err == nil {
		t.Fatal("expected DecodeGraphQLReqBin error")
	}
	if _, _, err := DecodeMCPReqBin([]byte{1}); err == nil {
		t.Fatal("expected DecodeMCPReqBin error")
	}

	// 4. GET /v1/ws full session: invalid frame -> auth -> double auth -> subscribe -> unsub -> close
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsConn, _, err := websocket.Dial(ctx, "ws://"+ln.Addr().String()+WSPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Bad envelope returns 400 without dropping session
	_ = wsConn.Write(ctx, websocket.MessageBinary, []byte("junk"))
	_, rawBad, _ := wsConn.Read(ctx)
	if r, _ := rpc.ParseResponse(rawBad); r.Status != http.StatusBadRequest {
		t.Fatalf("ws bad envelope = %+v", r)
	}
	// Auth twice
	_ = wsConn.Write(ctx, websocket.MessageBinary, rpc.BuildRequest(rpc.Call{Method: MethodAuth, PromiseID: 1, Cap: []byte("z-tok")}))
	_, _, _ = wsConn.Read(ctx)
	_ = wsConn.Write(ctx, websocket.MessageBinary, rpc.BuildRequest(rpc.Call{Method: MethodAuth, PromiseID: 2}))
	_, rawAuth2, _ := wsConn.Read(ctx)
	if r, _ := rpc.ParseResponse(rawAuth2); r.Status != http.StatusOK || r.PromiseID != 2 {
		t.Fatalf("ws re-auth = %+v", r)
	}
	// Subscribe & Unsubscribe
	_ = wsConn.Write(ctx, websocket.MessageBinary, rpc.BuildRequest(rpc.Call{Method: MethodSubscribe, PromiseID: 3, Payload: EncodeSubscribeBin(55, 0, "*")}))
	_, _, _ = wsConn.Read(ctx)
	unsubPay := make([]byte, 5)
	unsubPay[0] = WireVersion
	binary.LittleEndian.PutUint32(unsubPay[1:5], 55)
	_ = wsConn.Write(ctx, websocket.MessageBinary, rpc.BuildRequest(rpc.Call{Method: MethodUnsubscribe, PromiseID: 4, Payload: unsubPay}))
	_, rawUnsub, _ := wsConn.Read(ctx)
	if r, _ := rpc.ParseResponse(rawUnsub); r.Status != http.StatusOK || len(r.Body) != 2 || r.Body[1] != 1 {
		t.Fatalf("ws unsub = %+v", r)
	}
	_ = wsConn.Close(websocket.StatusNormalClosure, "done")

	// 5. GET /v1/sse: 401 unauth + ?access_token= + ?cursor= + binary/multiline base64 boundary framing
	unauthSSE, err := http.Get(base + SSEPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = unauthSSE.Body.Close()
	if unauthSSE.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth /v1/sse = %d, want 401", unauthSSE.StatusCode)
	}

	sseResp, err := http.Get(base + SSEPath + "?access_token=z-tok&cursor=6")
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()
	sc := bufio.NewScanner(sseResp.Body)
	readSSEData := func() string {
		for sc.Scan() {
			if d, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				return d
			}
		}
		return ""
	}
	if d := readSSEData(); d != "peer" {
		t.Fatalf("expected cursor=6 replay 'peer', got %q", d)
	}
	// Publish multiline/binary payload -> SSE boundary emits {"encoding":"base64",...}
	m.Publish("hanzo", "bin.ev", []byte("line1\nline2"))
	if d := readSSEData(); !strings.Contains(d, `"encoding":"base64"`) {
		t.Fatalf("expected base64 SSE framing for multiline payload, got %q", d)
	}

	// Verify Describe() lists all 5 adapters and core+registered methods
	desc := m.Describe()
	if desc.Endpoints.Zap != "/v1/zap" || desc.Endpoints.WS != "/v1/ws" || desc.Endpoints.SSE != "/v1/sse" ||
		desc.Endpoints.GraphQL != "/v1/graphql" || desc.Endpoints.MCP != "/v1/mcp" || len(desc.Methods) < 9 {
		t.Fatalf("unexpected Describe(): %+v", desc)
	}
}

func selfSignedBenchCert(t testing.TB) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// TestProductionStackLatencyBenchmark measures real end-to-end RTT percentiles
// (p50/p95/p99), throughput, and wire payload sizes across all transports:
//   - Binary ZAP over ML-KEM-1024 QUIC WebTransport (`/v1/zap`)
//   - Binary ZAP over WebSocket (`GET /v1/ws`, compression disabled)
//   - Binary ZAP over HTTP (`POST /v1/zap`, `application/x-zap`)
//   - Legacy HTTP + JSON baseline
func TestProductionStackLatencyBenchmark(t *testing.T) {
	const N = 300
	m := New()
	m.SetVerifier(stubVerifier{
		tokens: map[string]cloud.VerifiedIdentity{
			"bench-tok": {Subject: "usr-z", User: "usr-z", Owner: "hanzo", Orgs: []iam.OrgRef{{Org: "hanzo", Role: "member"}}},
		},
	})
	m.Handle(0x0700, func(_ context.Context, _ *Session, call rpc.Call) ([]byte, uint32, error) {
		return call.Payload, http.StatusOK, nil
	})

	app := zip.New(zip.Config{Logger: luxlog.New("bench"), DisableStartupMessage: true})
	m.Mount(app)
	app.Raw(http.MethodPost, "/bench/json", func(c *zip.Ctx) error {
		var in map[string]any
		_ = json.Unmarshal(c.Fiber().Body(), &in)
		return c.JSON(http.StatusOK, in)
	})

	f := app.Fiber()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = f.Listener(ln) }()
	t.Cleanup(func() { _ = f.ShutdownWithTimeout(time.Second) })
	httpBase := "http://" + ln.Addr().String()

	// Real ML-KEM-1024 QUIC WebTransport server on `/v1/zap`
	wtSrv, err := quic.ListenWebTransport("127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{selfSignedBenchCert(t)},
	}, Path, m.WebTransportHandler())
	if err != nil {
		t.Fatalf("ListenWebTransport: %v", err)
	}
	t.Cleanup(func() { _ = wtSrv.Close() })

	stats := func(name string, durs []time.Duration, reqBytes, respBytes int) {
		slices.Sort(durs)
		p50 := durs[len(durs)*50/100]
		p95 := durs[len(durs)*95/100]
		p99 := durs[len(durs)*99/100]
		var sum time.Duration
		for _, d := range durs {
			sum += d
		}
		rps := float64(len(durs)) / sum.Seconds()
		t.Logf("BENCH %-30s | wire=%3d/%3d B | p50=%7s p95=%7s p99=%7s | %8.0f rpc/s",
			name, reqBytes, respBytes, p50, p95, p99, rps)
	}

	payload := EncodeSubscribeBin(42, 1024, "science.run.completed")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 1. QUIC WebTransport ML-KEM-1024 `/v1/zap`
	st, closeWT, err := quic.DialWebTransport(ctx, "https://"+wtSrv.Addr().String()+Path,
		&tls.Config{InsecureSkipVerify: true}, nil)
	if err != nil {
		t.Fatalf("DialWebTransport: %v", err)
	}
	defer func() { _ = closeWT() }()
	_ = quic.WriteEnvelope(st, rpc.BuildRequest(rpc.Call{Method: MethodAuth, PromiseID: 1, Cap: []byte("bench-tok")}))
	_, _ = quic.ReadEnvelope(st)

	wtDurs := make([]time.Duration, 0, N)
	var wtReqB, wtRespB int
	for i := 0; i < N; i++ {
		env := rpc.BuildRequest(rpc.Call{Method: 0x0700, PromiseID: uint32(i + 2), Payload: payload})
		wtReqB = len(env)
		t0 := time.Now()
		if err := quic.WriteEnvelope(st, env); err != nil {
			t.Fatal(err)
		}
		resp, err := quic.ReadEnvelope(st)
		if err != nil {
			t.Fatal(err)
		}
		wtDurs = append(wtDurs, time.Since(t0))
		wtRespB = len(resp)
	}
	stats("QUIC WebTransport /v1/zap", wtDurs, wtReqB, wtRespB)

	// 2. Binary WebSocket `/v1/ws` (permessage-deflate disabled)
	wsConn, _, err := websocket.Dial(ctx, "ws://"+ln.Addr().String()+WSPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer wsConn.CloseNow()
	_ = wsConn.Write(ctx, websocket.MessageBinary, rpc.BuildRequest(rpc.Call{Method: MethodAuth, PromiseID: 1, Cap: []byte("bench-tok")}))
	_, _, _ = wsConn.Read(ctx)

	wsDurs := make([]time.Duration, 0, N)
	var wsReqB, wsRespB int
	for i := 0; i < N; i++ {
		env := rpc.BuildRequest(rpc.Call{Method: 0x0700, PromiseID: uint32(i + 2), Payload: payload})
		wsReqB = len(env)
		t0 := time.Now()
		if err := wsConn.Write(ctx, websocket.MessageBinary, env); err != nil {
			t.Fatal(err)
		}
		_, resp, err := wsConn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		wsDurs = append(wsDurs, time.Since(t0))
		wsRespB = len(resp)
	}
	stats("Binary WebSocket /v1/ws", wsDurs, wsReqB, wsRespB)

	// 3. Binary HTTP `POST /v1/zap` (`application/x-zap`)
	httpClient := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 16}}
	zapHTTPDurs := make([]time.Duration, 0, N)
	var zhReqB, zhRespB int
	for i := 0; i < N; i++ {
		env := rpc.BuildRequest(rpc.Call{Method: 0x0700, PromiseID: uint32(i + 1), Cap: []byte("bench-tok"), Payload: payload})
		zhReqB = len(env)
		t0 := time.Now()
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, httpBase+Path, bytes.NewReader(env))
		req.Header.Set("Content-Type", ContentType)
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		zapHTTPDurs = append(zapHTTPDurs, time.Since(t0))
		zhRespB = len(raw)
	}
	stats("Binary HTTP POST /v1/zap", zapHTTPDurs, zhReqB, zhRespB)

	// 4. Legacy HTTP + JSON baseline
	jsonPayload, _ := json.Marshal(map[string]any{
		"version": 1, "sub_id": 42, "cursor_seq": 1024, "topic": "science.run.completed", "authorization": "bench-tok",
	})
	jsonDurs := make([]time.Duration, 0, N)
	var jRespB int
	for i := 0; i < N; i++ {
		t0 := time.Now()
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, httpBase+"/bench/json", bytes.NewReader(jsonPayload))
		req.Header.Set("Content-Type", "application/json")
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		jsonDurs = append(jsonDurs, time.Since(t0))
		jRespB = len(raw)
	}
	stats("Legacy HTTP+JSON baseline", jsonDurs, len(jsonPayload), jRespB)

	// 5. Real TypeScript/Node `HanzoZapClient` (Web / Desktop / CLI SDK) -> Live Go `zap` E2E Benchmark
	if nodeBin, err := exec.LookPath("node"); err == nil {
		tsPath, _ := filepath.Abs(filepath.Join("ts", "zap.ts"))
		script := fmt.Sprintf(`
import { HanzoZapClient, Method, encodeSubscribeReq, WIRE_VERSION } from %q;
const base = %q;
const N = 200;
const client = new HanzoZapClient({ apiBase: base, getToken: () => "bench-tok", preferWebTransport: false });
const pay = encodeSubscribeReq({ version: WIRE_VERSION, subId: 42, cursorSeq: 1024n, topic: "science.run.completed" });

function report(name, arr, reqB, respB) {
  arr.sort((a, b) => a - b);
  const p50 = arr[Math.floor(arr.length * 0.50)].toFixed(0);
  const p95 = arr[Math.floor(arr.length * 0.95)].toFixed(0);
  const p99 = arr[Math.floor(arr.length * 0.99)].toFixed(0);
  const sum = arr.reduce((a, b) => a + b, 0);
  const rps = Math.round(arr.length / (sum / 1e6));
  console.log("BENCH_TS " + name.padEnd(32) + " | wire=" + String(reqB).padStart(3) + "/" + String(respB).padStart(3) + " B | p50=" + String(p50).padStart(5) + "µs p95=" + String(p95).padStart(5) + "µs p99=" + String(p99).padStart(5) + "µs | " + String(rps).padStart(6) + " rpc/s");
}

await client.connect();
// Warmup
for (let i = 0; i < 10; i++) await client.call(0x0700, pay);

// A. Binary WebSocket /v1/ws (Web/Desktop/CLI duplex)
const wsDurs = [];
let wsRespB = 0;
for (let i = 0; i < N; i++) {
  const t0 = process.hrtime.bigint();
  const r = await client.call(0x0700, pay);
  wsDurs.push(Number(process.hrtime.bigint() - t0) / 1000);
  wsRespB = r.body.byteLength + 36;
}
report("TS HanzoZapClient WS /v1/ws", wsDurs, pay.byteLength + 44, wsRespB);

// B. Binary HTTP POST /v1/zap (Web/CLI unary)
const httpDurs = [];
let httpRespB = 0;
for (let i = 0; i < N; i++) {
  const t0 = process.hrtime.bigint();
  const r = await client.callHttp(0x0700, pay);
  httpDurs.push(Number(process.hrtime.bigint() - t0) / 1000);
  httpRespB = r.body.byteLength + 36;
}
report("TS HanzoZapClient HTTP /v1/zap", httpDurs, pay.byteLength + 53, httpRespB);

// C. Legacy JS fetch + JSON.stringify/JSON.parse baseline
const obj = { version: 1, sub_id: 42, cursor_seq: 1024, topic: "science.run.completed", authorization: "bench-tok" };
const jsonDurs = [];
let jReqB = 0, jRespB = 0;
for (let i = 0; i < N; i++) {
  const t0 = process.hrtime.bigint();
  const body = JSON.stringify(obj);
  jReqB = body.length;
  const res = await fetch(base + "/bench/json", { method: "POST", headers: { "Content-Type": "application/json" }, body });
  const parsed = await res.json();
  jsonDurs.push(Number(process.hrtime.bigint() - t0) / 1000);
  jRespB = JSON.stringify(parsed).length;
}
report("TS Legacy fetch+JSON baseline", jsonDurs, jReqB, jRespB);

client.close();
`, tsPath, httpBase)
		cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("TS E2E benchmark failed: %v\n%s", err, string(out))
		}
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			t.Log(line)
		}
	}
}
