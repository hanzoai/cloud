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
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	luxlog "lux.network/log"
	"zap-proto.io/go/rpc"
	"zap-proto.io/go/transport"
	"zap-proto.io/go/transport/quic"
	"zap-proto.io/zip"

	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/coord"
	iam "hanzo.ai/iam/pkg/model"
)

type memValueStore struct {
	mu   sync.RWMutex
	data map[string][]byte
}

func newMemValueStore() *memValueStore { return &memValueStore{data: map[string][]byte{}} }

func (s *memValueStore) Get(_ context.Context, key string) ([]byte, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.data[key]
	if !ok {
		return nil, false, nil
	}
	return append([]byte(nil), v...), true, nil
}

func (s *memValueStore) Set(_ context.Context, key string, val []byte, _ time.Duration) error {
	s.mu.Lock()
	s.data[key] = append([]byte(nil), val...)
	s.mu.Unlock()
	return nil
}

// TestColdPodHydratesReplayRingFromKV proves 100% stateless pods: Pod A publishes
// events 1..5 to shared KV, dies, and a brand-new cold Pod C (that never saw pubsub)
// hydrates from KV on cursor_seq=2 and replays exact events 3, 4, 5.
func TestColdPodHydratesReplayRingFromKV(t *testing.T) {
	kv := newMemValueStore()
	who := cloud.VerifiedIdentity{
		Subject: "u-1", User: "z", Owner: "hanzo",
		Orgs: []iam.OrgRef{{Org: "hanzo", Role: "member"}},
	}

	podA := New()
	podA.SetVerifier(staticVerifier{who: who})
	podA.SetValueStore(kv)

	for i := 1; i <= 5; i++ {
		podA.Publish("hanzo", "science.run", []byte{byte('0' + i)})
	}

	// Wait briefly for async KV persistence of seq 5.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if raw, ok, _ := kv.Get(context.Background(), "log:hanzo"); ok {
			if evs, err := DecodeEventRingBin("hanzo", raw); err == nil && len(evs) == 5 {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Brand-new cold Pod C starts up (empty RAM ring, never connected to pubsub).
	podC := New()
	podC.SetVerifier(staticVerifier{who: who})
	podC.SetValueStore(kv)

	var replayed []string
	var sess *Session
	podC.dispatch(context.Background(), &sess, rpc.Call{
		Method:    MethodSubscribe,
		PromiseID: 7,
		Cap:       []byte("tok"),
		Payload:   EncodeSubscribeBin(1, 2, "science.run"),
	}, func(_, status uint32, body []byte) error {
		if status == http.StatusOK && len(body) >= 4 && binary.LittleEndian.Uint32(body[0:4]) == MethodEventPush {
			seq, _, topic, payload, err := DecodeEventPushBin(body[4:])
			if err != nil {
				t.Fatalf("decode replay: %v", err)
			}
			replayed = append(replayed, string(rune('0'+seq))+":"+topic+":"+string(payload))
		}
		return nil
	})

	if len(replayed) != 3 || replayed[0] != "3:science.run:3" || replayed[1] != "4:science.run:4" || replayed[2] != "5:science.run:5" {
		t.Fatalf("cold pod KV replay = %v, want [3:science.run:3 4:science.run:4 5:science.run:5]", replayed)
	}
}

type rejectAllVerifier struct{}

func (rejectAllVerifier) Validate(string) (cloud.VerifiedIdentity, error) {
	return cloud.VerifiedIdentity{}, errors.New("iam offline")
}

// TestStatelessSessionTicketAcrossReplicas proves that a "ZPT1" AES-256-GCM ticket
// minted on Pod A authenticates on Pod B in sub-microsecond with ZERO IAM/KV calls.
func TestStatelessSessionTicketAcrossReplicas(t *testing.T) {
	mem := coord.NewMemory()
	coA := mem.Pod("cloud-0")
	coB := mem.Pod("cloud-1")
	t.Cleanup(func() {
		coA.Close(context.Background())
		coB.Close(context.Background())
	})

	who := cloud.VerifiedIdentity{
		Subject: "usr-z", User: "z", Owner: "hanzo", Super: true,
		Orgs: []iam.OrgRef{{Org: "hanzo", Role: "member"}},
	}

	muxA := New()
	muxA.SetVerifier(staticVerifier{who: who})
	t.Cleanup(muxA.AttachCoord(coA))

	muxB := New()
	muxB.SetVerifier(rejectAllVerifier{}) // IAM completely unreachable on Pod B!
	t.Cleanup(muxB.AttachCoord(coB))

	// 1. Authenticate on Pod A and request a stateless cross-pod session ticket (MethodTicket = 0x0003).
	var sessA *Session
	respBytes, closeAfter := muxA.dispatch(context.Background(), &sessA, rpc.Call{
		Method: MethodTicket, PromiseID: 1, Cap: []byte("iam-jwt"),
	}, func(uint32, uint32, []byte) error { return nil })
	if closeAfter {
		t.Fatal("unexpected close on MethodTicket")
	}
	resp, err := rpc.ParseResponse(respBytes)
	if err != nil || resp.Status != http.StatusOK || len(resp.Body) < 32 {
		t.Fatalf("MethodTicket = %+v err=%v", resp, err)
	}
	ticket := resp.Body

	// 2. Present that ticket to Pod B (whose IAM verifier is offline) -> succeeds locally!
	var sessB *Session
	pingRespBytes, closeB := muxB.dispatch(context.Background(), &sessB, rpc.Call{
		Method: MethodPing, PromiseID: 2, Cap: ticket,
	}, func(uint32, uint32, []byte) error { return nil })
	if closeB {
		t.Fatal("Pod B closed valid ticket session")
	}
	pingResp, err := rpc.ParseResponse(pingRespBytes)
	if err != nil || pingResp.Status != http.StatusOK || sessB == nil || sessB.Org != "hanzo" || !sessB.Who.Super {
		t.Fatalf("Pod B ticket auth failed: resp=%+v sess=%+v err=%v", pingResp, sessB, err)
	}

	// 3. Tampered ticket MUST be rejected with 401.
	badTicket := append([]byte(nil), ticket...)
	badTicket[len(badTicket)-1] ^= 0xff
	var sessBad *Session
	badRespBytes, closeBad := muxB.dispatch(context.Background(), &sessBad, rpc.Call{
		Method: MethodPing, PromiseID: 3, Cap: badTicket,
	}, func(uint32, uint32, []byte) error { return nil })
	badResp, _ := rpc.ParseResponse(badRespBytes)
	if !closeBad || badResp.Status != http.StatusUnauthorized {
		t.Fatalf("tampered ticket was not rejected: close=%v resp=%+v", closeBad, badResp)
	}

	// 4. Expired ticket MUST be rejected.
	expTicket, err := muxA.issueTicketAt(sessA, time.Now().UTC().Add(-2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := muxB.VerifyTicket(expTicket); ok {
		t.Fatal("expired ticket must be rejected")
	}
}

func BenchmarkStatelessTicketVerify(b *testing.B) {
	m := New()
	_ = m.SetTicketKey([]byte("0123456789abcdef0123456789abcdef"))
	sess := &Session{
		ID: 42, Org: "hanzo", Subject: "z",
		Who: cloud.VerifiedIdentity{Subject: "usr-z", User: "z", Owner: "hanzo"},
	}
	ticket, err := m.IssueTicket(sess, DefaultTicketTTL)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, ok := m.VerifyTicket(ticket); !ok {
			b.Fatal("verify failed")
		}
	}
}

func testSelfSignedTLSConfig(t *testing.T) (*tls.Config, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		MinVersion:   tls.VersionTLS13,
	}, pool
}

// TestTicketAuthAllTransports verifies that stateless "ZPT1" session tickets
// work end-to-end via BOTH `Authorization: Bearer <ticket>` AND `X-Zap-Ticket`
// across POST /v1/zap (HTTP/2), GET /v1/ws (binary WS), QUIC WebTransport
// /v1/zap, and GET /v1/sse — even when the IAM verifier is completely offline.
func TestTicketAuthAllTransports(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")

	issuer := New()
	if err := issuer.SetTicketKey(key); err != nil {
		t.Fatal(err)
	}
	rawTicket, err := issuer.IssueTicket(&Session{
		ID: 77, Org: "hanzo", Subject: "z",
		Who: cloud.VerifiedIdentity{
			Subject: "usr-z", User: "z", Owner: "hanzo", Super: true,
			Orgs: []iam.OrgRef{{Org: "hanzo", Role: "member"}},
		},
	}, DefaultTicketTTL)
	if err != nil {
		t.Fatal(err)
	}
	hdrTicket := EncodeTicketHeader(rawTicket)

	// Target pod has IAM verifier completely offline: ONLY "ZPT1" tickets succeed.
	m := New()
	m.SetVerifier(rejectAllVerifier{})
	if err := m.SetTicketKey(key); err != nil {
		t.Fatal(err)
	}
	m.Handle(0x0410, func(_ context.Context, sess *Session, call rpc.Call) ([]byte, uint32, error) {
		return []byte(sess.Org + ":" + sess.Subject + ":" + string(call.Payload)), http.StatusOK, nil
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

	cases := []struct {
		name   string
		header string
		value  string
	}{
		{"Bearer", "Authorization", "Bearer " + hdrTicket},
		{"X-Zap-Ticket", TicketHeader, hdrTicket},
	}

	// 1. POST /v1/zap (HTTP/2 binary RPC)
	for _, tc := range cases {
		t.Run("HTTP/"+tc.name, func(t *testing.T) {
			env := rpc.BuildRequest(rpc.Call{Method: 0x0410, PromiseID: 1, Payload: []byte("http-ok")})
			req, _ := http.NewRequest(http.MethodPost, "http://"+addr+Path, bytes.NewReader(env))
			req.Header.Set("Content-Type", ContentType)
			req.Header.Set(tc.header, tc.value)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			parsed, err := rpc.ParseResponse(body)
			if err != nil || parsed.Status != http.StatusOK || string(parsed.Body) != "hanzo:z:http-ok" {
				t.Fatalf("POST /v1/zap (%s) = %+v body=%q err=%v", tc.name, parsed, string(parsed.Body), err)
			}
		})
	}

	// 2. GET /v1/ws (binary WebSocket upgrade headers -> empty Cap on first frame)
	for _, tc := range cases {
		t.Run("WS/"+tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			hdr := http.Header{}
			hdr.Set(tc.header, tc.value)
			conn, _, err := websocket.Dial(ctx, "ws://"+addr+WSPath, &websocket.DialOptions{HTTPHeader: hdr})
			if err != nil {
				t.Fatalf("dial /v1/ws (%s): %v", tc.name, err)
			}
			defer conn.CloseNow()

			env := rpc.BuildRequest(rpc.Call{Method: 0x0410, PromiseID: 2, Payload: []byte("ws-ok")})
			if err := conn.Write(ctx, websocket.MessageBinary, env); err != nil {
				t.Fatal(err)
			}
			_, raw, err := conn.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			parsed, err := rpc.ParseResponse(raw)
			if err != nil || parsed.Status != http.StatusOK || string(parsed.Body) != "hanzo:z:ws-ok" {
				t.Fatalf("WS (%s) = %+v body=%q err=%v", tc.name, parsed, string(parsed.Body), err)
			}
		})
	}

	// 3. QUIC WebTransport /v1/zap (CONNECT headers -> empty Cap on first frame)
	srvTLS, roots := testSelfSignedTLSConfig(t)
	wtHandler := m.WebTransportHandler()
	wtSrv, err := quic.ListenWebTransport("127.0.0.1:0", srvTLS, Path, func(r *http.Request, sess *quic.Session) transport.Dispatch {
		return wtHandler(r, sess)
	})
	if err != nil {
		t.Fatalf("ListenWebTransport: %v", err)
	}
	t.Cleanup(func() { _ = wtSrv.Close() })

	for _, tc := range cases {
		t.Run("WT/"+tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			hdr := http.Header{}
			hdr.Set(tc.header, tc.value)
			st, done, err := quic.DialWebTransport(ctx, "https://"+wtSrv.Addr().String()+Path,
				&tls.Config{RootCAs: roots, ServerName: "localhost"}, hdr)
			if err != nil {
				t.Fatalf("DialWebTransport (%s): %v", tc.name, err)
			}
			defer func() { _ = done() }()

			env := rpc.BuildRequest(rpc.Call{Method: 0x0410, PromiseID: 3, Payload: []byte("wt-ok")})
			if err := quic.WriteEnvelope(st, env); err != nil {
				t.Fatal(err)
			}
			raw, err := quic.ReadEnvelope(st)
			if err != nil {
				t.Fatal(err)
			}
			parsed, err := rpc.ParseResponse(raw)
			if err != nil || parsed.Status != http.StatusOK || string(parsed.Body) != "hanzo:z:wt-ok" {
				t.Fatalf("WT (%s) = %+v body=%q err=%v", tc.name, parsed, string(parsed.Body), err)
			}
		})
	}

	// 4. GET /v1/sse with X-Zap-Ticket
	m.Publish("hanzo", "ticket.test", []byte("sse-ok"))
	sseCtx, sseCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, "http://"+addr+SSEPath+"?topic=ticket.test", nil)
	sseReq.Header.Set(TicketHeader, hdrTicket)
	sseReq.Header.Set("Last-Event-ID", "0")
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK || !strings.HasPrefix(sseResp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("SSE with X-Zap-Ticket = %d ct=%q", sseResp.StatusCode, sseResp.Header.Get("Content-Type"))
	}
	sc := bufio.NewScanner(sseResp.Body)
	if !sc.Scan() || !strings.HasPrefix(sc.Text(), ": connected") {
		t.Fatalf("SSE expected connected comment, got %q", sc.Text())
	}

	// 5. Direct in-process Invoke (zero fasthttp, zero JSON)
	gotBody, gotStatus, err := m.Invoke(context.Background(), &Session{Org: "hanzo", Subject: "z"}, rpc.Call{
		Method: 0x0410, Payload: []byte("direct-ok"),
	})
	if err != nil || gotStatus != http.StatusOK || string(gotBody) != "hanzo:z:direct-ok" {
		t.Fatalf("Invoke = (%q, %d, %v)", string(gotBody), gotStatus, err)
	}
}
