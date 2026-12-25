package host

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"hanzo.ai/cloud/sdk/audit"
)

func TestUnwritableStore(t *testing.T) {
	for _, err := range []error{
		fmt.Errorf("open audit store: %w", io.ErrUnexpectedEOF),
		fmt.Errorf("reach hanzo-sql: %w", &net.OpError{Op: "dial", Err: errors.New("refused")}),
		fmt.Errorf("x: %w", &pgconn.PgError{Code: "25006"}),
		fmt.Errorf("x: %w", &pgconn.PgError{Code: "57P03"}),
		context.DeadlineExceeded,
	} {
		if !unwritableStore(err) {
			t.Errorf("%v is not held for", err)
		}
	}
	for _, err := range []error{
		errors.New("the database is bound to another deployment"),
		fmt.Errorf("x: %w", &pgconn.PgError{Code: "28P01"}),
		fmt.Errorf("x: %w", &pgconn.PgError{Code: "42501"}),
	} {
		if unwritableStore(err) {
			t.Errorf("%v passes with time, it says", err)
		}
	}
}

// While the trail cannot open, the port answers alive and not ready; once it
// opens the port is free for the real listener.
func TestHoldForTrail(t *testing.T) {
	prevFirst, prevMax := holdFirst, holdMax
	holdFirst, holdMax = 10*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { holdFirst, holdMax = prevFirst, prevMax })

	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.Addr().String()
	_ = probe.Close()

	writable := make(chan struct{})
	want := &audit.Recorder{}
	got := make(chan *audit.Recorder, 1)
	go func() {
		rec, err := holdForTrail(addr, nil, io.ErrUnexpectedEOF, func() (*audit.Recorder, error) {
			select {
			case <-writable:
				return want, nil
			default:
				return nil, io.ErrUnexpectedEOF
			}
		})
		if err != nil {
			t.Error(err)
		}
		got <- rec
	}()

	status := func(path string) int {
		for range 100 {
			resp, err := http.Get("http://" + addr + path)
			if err == nil {
				_ = resp.Body.Close()
				return resp.StatusCode
			}
			time.Sleep(10 * time.Millisecond)
		}
		return 0
	}
	for path, code := range map[string]int{"/healthz": 200, "/health": 200, "/v1/health": 200, "/readyz": 503, "/v1/iam/oauth/token": 503} {
		if c := status(path); c != code {
			t.Errorf("%s = %d, want %d", path, c, code)
		}
	}
	close(writable)
	if rec := <-got; rec != want {
		t.Fatal("the opened trail was not returned")
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("the port is still held: %v", err)
	}
	_ = l.Close()
}
