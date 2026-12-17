// Package egresstest stands in for a session in tests and benchmarks: it opens a
// stream to a serving function over a unix socket, one connection per stream,
// which is the cost a real session's multiplexing is meant to beat and the
// fidelity a test needs (a kernel socket with half-close, not an in-memory pipe).
package egresstest

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"hanzo.ai/cloud/sdk/egress"
)

// Session serves each stream with serve and returns the opener a child uses.
// The listener closes with the test. Opened reports how many streams were opened.
type Session struct {
	Open   egress.Open
	mu     sync.Mutex
	opened int
}

// Opened is the number of streams opened so far.
func (s *Session) Opened() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.opened
}

// New starts the serving side. serve owns the stream and must close it.
func New(tb testing.TB, serve func(egress.Stream)) *Session {
	tb.Helper()
	dir, err := os.MkdirTemp("", "eg")
	if err != nil {
		tb.Fatal(err)
	}
	path := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", path)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = ln.Close(); _ = os.RemoveAll(dir) })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serve(c.(*net.UnixConn))
		}
	}()
	s := &Session{}
	s.Open = func(ctx context.Context) (egress.Stream, error) {
		var d net.Dialer
		c, err := d.DialContext(ctx, "unix", path)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		s.opened++
		s.mu.Unlock()
		return c.(*net.UnixConn), nil
	}
	return s
}
