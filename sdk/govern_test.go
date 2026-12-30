// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package cloud

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/kit"
	"zap-proto.io/zip"
)

// A call a peer makes to a lazy app meets the rule and reports its outcome, once.
func TestALazyAppsPeerCallIsRuledAndReported(t *testing.T) {
	t.Setenv(zip.RuntimeDirEnv, kit.Sockets(t))
	app := zip.New(zip.Config{DisableStartupMessage: true})
	var asked, told atomic.Int64
	Govern(app, func(context.Context, zip.Op, any) (zip.Decision, error) {
		asked.Add(1)
		return zip.Decision{Effect: zip.Allow}, nil
	})
	OnOutcome(app, func(context.Context, zip.Op, error) { told.Add(1) })
	var def *zip.App
	if _, err := UseAllWithStats(app, []Plugin{{Name: "peered", Price: Free, Lazy: true, Use: func(r Router, _ Deps) error {
		def = r
		r.Group("/v1/peered").Get("/x", func(context.Context, *whoIn) (*facts, error) { return &facts{}, nil })
		r.Peer().Post("/peer/x", func(context.Context, *whoIn) (*facts, error) { return &facts{ID: "peer"}, nil }, zip.WithOperationID("peer_x"))
		return nil
	}}}, &Config{Enable: []string{"peered"}}, Deps{}); err != nil {
		t.Fatal(err)
	}
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Shutdown() })
	if err := WakeLazy(context.Background(), "peered"); err != nil {
		t.Fatal(err)
	}
	sock := zip.SocketPath("peered-test")
	go func() { _ = def.Peer().Listen(sock) }()
	t.Cleanup(func() { _ = def.Peer().Shutdown() })
	var err error
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		var conn *zip.Conn
		if conn, err = zip.Dial(sock); err != nil {
			continue
		}
		if _, err = zip.Call[whoIn, facts](context.Background(), conn, "peer_x", &whoIn{}); err == nil {
			break
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	if asked.Load() != 1 || told.Load() != 1 {
		t.Fatalf("asked %d, told %d, want 1 and 1", asked.Load(), told.Load())
	}
}
