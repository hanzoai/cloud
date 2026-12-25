package zapstream

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/fasthttp/websocket"
	"github.com/valyala/fasthttp"
	"zap-proto.io/go/rpc"
	"zap-proto.io/zip"
)

// Produced by hanzod's Rust router + BinWriter, independently of Go's encoder.
var subscribe = mustHex("5a415000020000c8100000004b000000100000002a000000000000000000000000000000080000001f0000000101000000000000000000000010006c6561646572626f6172642e66656564")
var ready = mustHex("5a415000020000c81000000024000000c80000002a000000000000000000000000000000")
var pushed = mustHex("5a415000020000c8100000004f000000c80000002a00000000000000080000002b000000130000000107000000000000000100000010006c6561646572626f6172642e66656564040000000001f0ff")
var unsub = mustHex("5a415000020000c81000000031000000110000002b00000000000000000000000000000008000000050000000101000000")

func mustHex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

func testHub(text bool, wait bool) (*Hub, chan struct{}) {
	h := New()
	ended := make(chan struct{})
	h.Register("leaderboard.feed", func(_ Viewer, cursor uint64) (Stream, int) {
		if cursor != 0 {
			return nil, 409
		}
		return func(ctx context.Context, send Emit) error {
			defer close(ended)
			err := send(Event{Sequence: 7, Data: []byte{0, 1, 240, 255}, JSON: func() ([]byte, error) {
				if !text {
					panic("JSON called for a binary transport")
				}
				return []byte("{\"id\":7}"), nil
			}})
			if wait && err == nil {
				<-ctx.Done()
			}
			return err
		}, 200
	})
	return h, ended
}

func pipe(t *testing.T, h *Hub) net.Conn {
	t.Helper()
	a := zip.New(zip.Config{})
	Mount(a, h)
	srv := &fasthttp.Server{Handler: a.Fiber().Handler()}
	c, s := net.Pipe()
	t.Cleanup(func() { _ = c.Close(); _ = s.Close() })
	_ = c.SetDeadline(time.Now().Add(4 * time.Second))
	go func() { _ = srv.ServeConn(s) }()
	return c
}

func exchange(t *testing.T, h *Hub, path, media string, b []byte) (int, []byte) {
	t.Helper()
	c := pipe(t, h)
	method := "GET"
	if b != nil {
		method = "POST"
	}
	req, err := http.NewRequest(method, "http://cloud.test"+path, bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", media)
	req.Close = true
	if err = req.Write(c); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, data
}

func TestBinaryAndText(t *testing.T) {
	h, _ := testHub(false, false)
	status, b := exchange(t, h, "/v1/zap", "application/zap", subscribe)
	if status != 200 {
		t.Fatalf("%d: %s", status, b)
	}
	for _, want := range [][]byte{ready, pushed, rpc.BuildResponse(204, 42, nil)} {
		if len(b) < 4 || le.Uint32(b) != uint32(len(want)) || !bytes.HasPrefix(b[4:], want) {
			t.Fatalf("got %x want framed %x", b, want)
		}
		b = b[4+len(want):]
	}
	if len(b) > 0 {
		t.Fatalf("trailing %x", b)
	}
	h, _ = testHub(true, false)
	status, b = exchange(t, h, "/v1/sse?topic=leaderboard.feed", "", nil)
	if status != 200 || !strings.Contains(string(b), "data: {\"id\":7}\n\n") {
		t.Fatalf("%d %s", status, b)
	}
}

func TestSocketLifecycle(t *testing.T) {
	h, ended := testHub(false, true)
	c := pipe(t, h)
	u, _ := url.Parse("ws://cloud.test/v1/ws")
	ws, _, err := websocket.NewClient(c, u, nil, 1024, 1024)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	if err := ws.WriteMessage(websocket.BinaryMessage, subscribe); err != nil {
		t.Fatal(err)
	}
	for _, want := range [][]byte{ready, pushed} {
		kind, b, err := ws.ReadMessage()
		if err != nil || kind != websocket.BinaryMessage || !bytes.Equal(b, want) {
			t.Fatalf("got %x: %v", b, err)
		}
	}
	for _, item := range []struct {
		in         []byte
		status, id uint32
	}{
		{subscribe, 409, 42},
		{rpc.BuildRequest(rpc.Call{Method: Ping, PromiseID: 84}), 200, 84},
		{unsub, 204, 43},
		{unsub, 404, 43},
	} {
		if err := ws.WriteMessage(websocket.BinaryMessage, item.in); err != nil {
			t.Fatal(err)
		}
		_, b, err := ws.ReadMessage()
		if err != nil || !bytes.Equal(b, rpc.BuildResponse(item.status, item.id, nil)) {
			t.Fatalf("got %x %v", b, err)
		}
	}
	select {
	case <-ended:
	case <-time.After(time.Second):
		t.Fatal("subscriber leaked")
	}
}

func TestRefusals(t *testing.T) {
	h, _ := testHub(false, false)
	h.Register("restricted", func(_ Viewer, _ uint64) (Stream, int) { return nil, 403 })
	for _, tc := range []struct {
		path   string
		b      []byte
		media  string
		status int
	}{
		{"/v1/sse?topic=restricted", nil, "", 403},
		{"/v1/sse?topic=admin.*", nil, "", 400},
		{"/v1/sse?topic=unregistered", nil, "", 404},
		{"/v1/zap", subscribe, "application/json", 415},
		{"/v1/zap", subscribe[:21], "application/zap", 400},
		{"/v1/zap", append(bytes.Clone(subscribe), 1), "application/zap", 400},
		{"/v1/zap", rpc.BuildRequest(rpc.Call{Method: Subscribe, PromiseID: 9, Payload: []byte("x")}), "application/zap", 400},
		{"/v1/zap", rpc.BuildRequest(rpc.Call{Method: 0x0200, PromiseID: 1}), "application/zap", 501},
	} {
		if got, _ := exchange(t, h, tc.path, tc.media, tc.b); got != tc.status {
			t.Fatalf("%s: got %d want %d", tc.path, got, tc.status)
		}
	}
}
