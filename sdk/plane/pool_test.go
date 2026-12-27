// Copyright © 2026 Hanzo AI. Apache-2.0 License.

package plane

import (
	"context"
	"errors"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	luxlog "lux.network/log"
	zaphttp "zap-proto.io/http"
	"zap-proto.io/zip"
)

type trackingListener struct {
	net.Listener
	mu    sync.Mutex
	conns []net.Conn
}

func (l *trackingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	l.conns = append(l.conns, c)
	l.mu.Unlock()
	return c, nil
}

func (l *trackingListener) closeAll() {
	_ = l.Listener.Close()
	l.mu.Lock()
	conns := l.conns
	l.conns = nil
	l.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

func TestPlanePeerPoolReusesAndRecoversOnRestart(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "pp-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("ZIP_RUNTIME_DIR", dir)
	Unbind()
	t.Cleanup(Unbind)

	const appName = "pool-peer"
	startSrv := func(reply string) func() {
		srv := zip.New(zip.Config{
			AppName:               appName,
			Logger:                luxlog.NewNoOpLogger(),
			DisableStartupMessage: true,
			OpenAPI:               zip.OpenAPIConfig{Disabled: true},
			MCP:                   zip.MCPConfig{Disabled: true},
		})
		srv.Post("/ping", func(_ context.Context, _ *StartIn) (*Started, error) {
			return &Started{Addr: reply, Known: true}, nil
		}, zip.WithOperationID("pool_ping"))
		if err := srv.Build(); err != nil {
			t.Fatal(err)
		}
		sock := zip.SocketPath(appName)
		_ = os.Remove(sock)
		rawLn, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		ln := &trackingListener{Listener: rawLn}
		zsrv := &zaphttp.Server{Handler: srv.Fiber().Handler()}
		done := make(chan struct{})
		go func() { _ = zsrv.Serve(ln); close(done) }()
		for range 200 {
			if up, _ := Listening(sock); up {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		return func() {
			ln.closeAll()
			_ = zsrv.Close()
			_ = os.Remove(sock)
			<-done
		}
	}

	stop1 := startSrv("v1")
	out, err := Call[StartIn, Started](context.Background(), appName, "pool_ping", &StartIn{App: appName})
	if err != nil || out == nil || out.Addr != "v1" {
		stop1()
		t.Fatalf("first Call = (%+v, %v), want v1", out, err)
	}
	// Second call hits the warm peerPool entry.
	out, err = Call[StartIn, Started](context.Background(), appName, "pool_ping", &StartIn{App: appName})
	if err != nil || out == nil || out.Addr != "v1" {
		stop1()
		t.Fatalf("second warm Call = (%+v, %v), want v1", out, err)
	}

	// Simulate peer process exit (listener + accepted conns closed) and verify
	// pool evicts the dead conn and surfaces ErrNoPeer (no router).
	stop1()
	_, err = Call[StartIn, Started](context.Background(), appName, "pool_ping", &StartIn{App: appName})
	if !errors.Is(err, ErrNoPeer) {
		t.Fatalf("Call after stop = %v, want ErrNoPeer", err)
	}

	// Start server 2 on the same socket and verify seamless recovery.
	stop2 := startSrv("v2")
	defer stop2()
	out, err = Call[StartIn, Started](context.Background(), appName, "pool_ping", &StartIn{App: appName})
	if err != nil || out == nil || out.Addr != "v2" {
		t.Fatalf("Call after restart = (%+v, %v), want v2", out, err)
	}
}
