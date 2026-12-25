package leaderboard

import (
	"bytes"
	"context"
	"encoding/hex"
	"net"
	"net/url"
	"testing"
	"time"

	"github.com/fasthttp/websocket"
	"github.com/valyala/fasthttp"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/bus"
	"hanzo.ai/cloud/sdk/zapstream"
	"zap-proto.io/go/rpc"
	"zap-proto.io/zip"
)

// Exercise the real bus, mounted plugin, privacy projection and binary transport.
// Only the data sources and the network connection are local test fixtures.
func TestPublicSocketDeliversMaskedPulse(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		t.Setenv("CLOUD_PUBSUB_URL", "")
		t.Setenv("CLOUD_DATA_DIR", t.TempDir())
		world(t, []iamOrg{{"someone", "2026-10-01T00:00:00Z"}}, nil, nil, nil)
		app := zip.New(zip.Config{})
		compose(app)
		streams := zapstream.New()
		zapstream.Mount(app, streams)
		if err := Use(app, cloud.Deps{MasterKey: testMaster, Streams: streams}); err != nil {
			t.Fatal(err)
		}
		defer Shutdown(context.Background())
		srv := &fasthttp.Server{Handler: app.Fiber().Handler()}
		c, s := net.Pipe()
		defer c.Close()
		defer s.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		go func() { _ = srv.ServeConn(s) }()
		u, _ := url.Parse("ws://cloud.test/v1/ws")
		ws, _, err := websocket.NewClient(c, u, nil, 1024, 1024)
		if err != nil {
			t.Fatal(err)
		}
		defer ws.Close()
		_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
		// Real subscribe frame from the Rust daemon.
		call, err := hex.DecodeString("5a415000020000c8100000004b000000100000002a000000000000000000000000000000080000001f0000000101000000000000000000000010006c6561646572626f6172642e66656564")
		if err != nil {
			t.Fatal(err)
		}
		if err = ws.WriteMessage(websocket.BinaryMessage, call); err != nil {
			t.Fatal(err)
		}
		read := func() []byte {
			t.Helper()
			typ, msg, err := ws.ReadMessage()
			if err != nil || typ != websocket.BinaryMessage {
				t.Fatalf("read frame %d: %v", typ, err)
			}
			reply, err := rpc.ParseResponse(msg)
			if err != nil || reply.Status != 200 || reply.PromiseID != 42 {
				t.Fatalf("reply %x %v", msg, err)
			}
			return reply.Body
		}
		if len(read()) != 0 || len(read()) == 0 {
			t.Fatal("expected ready and snapshot")
		}
		// Receiving the snapshot proves the reader is attached. The hub starts
		// its broker subscription asynchronously, so wait for it to hear a pulse.
		h := hubFor(mountedStore, quiet{})
		p := bus.Pulse{Kind: "referral", Org: "alphabet", Key: "internal-key", Title: "Alice", Detail: "alice@example.com", At: "2026-12-25T00:00:00Z"}
		deadline := time.Now().Add(2 * time.Second)
		for {
			if err := bus.Announce(p); err != nil {
				t.Fatal(err)
			}
			time.Sleep(10 * time.Millisecond)
			h.mu.Lock()
			found := false
			for _, l := range h.ring {
				if l.Kind == kindReferred {
					found = true
					break
				}
			}
			h.mu.Unlock()
			if found {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("announcement did not reach the hub")
			}
		}
		for range feedKeep + 1 {
			b := read()
			for _, secret := range []string{p.Org, p.Key, p.Title, p.Detail} {
				if bytes.Contains(b, []byte(secret)) {
					t.Fatalf("exposed %q", secret)
				}
			}
			if bytes.Contains(b, []byte(kindReferred)) {
				if !bytes.Contains(b, []byte("al•••et")) || !bytes.Contains(b, []byte(p.At)) {
					t.Fatalf("unexpected public line %x", b)
				}
				return
			}
		}
		t.Fatal("no live referral after snapshot")
	})
}
