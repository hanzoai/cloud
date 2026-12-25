package host

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hanzoai/pgx/v5/pgconn"

	"hanzo.ai/cloud/sdk/audit"
	luxlog "lux.network/log"
)

// A process cannot serve before its audit trail is open, and a database that is
// away for a while must not make it exit. So it holds its port, answers that it
// is alive and not ready, and opens the trail again until it can.

var holdFirst, holdMax = time.Second, 15 * time.Second

// unwritableStore reports an error that a reachable, writable database ends.
//
// What the server said decides. pgx wraps a refused sign-in in the same
// ConnectError as an unreachable address, one reply for each address tried, so
// every reply is read first: one refusal among them stops the boot. With no
// reply at all it is the connection that failed.
func unwritableStore(err error) bool {
	if codes := replies(err); len(codes) > 0 {
		for _, code := range codes {
			if !passes(code) {
				return false
			}
		}
		return true
	}
	var connect *pgconn.ConnectError
	var network net.Error
	return errors.As(err, &connect) || errors.As(err, &network) ||
		errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, context.DeadlineExceeded)
}

// passes reports a SQLSTATE that ends with time: the database takes no writes
// (25006), is going down or not yet up (57P), is out of connections or another
// resource (53), or the connection failed (08). Every other code is a refusal.
func passes(code string) bool {
	return code == "25006" || strings.HasPrefix(code, "57P") || strings.HasPrefix(code, "53") || strings.HasPrefix(code, "08")
}

// replies is the SQLSTATE of every server reply in err's tree.
func replies(err error) (codes []string) {
	switch e := err.(type) {
	case nil:
		return nil
	case interface{ SQLState() string }: // a server's reply, from either driver
		return []string{e.SQLState()}
	case interface{ Unwrap() []error }:
		for _, each := range e.Unwrap() {
			codes = append(codes, replies(each)...)
		}
		return codes
	}
	return replies(errors.Unwrap(err))
}

// holdForTrail serves addr with nothing but "alive, not ready" until open
// succeeds, fails for good, or the process is told to stop.
func holdForTrail(addr string, logger luxlog.Logger, cause error, open func() (*audit.Recorder, error)) (*audit.Recorder, error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, errors.Join(cause, err)
	}
	server := &http.Server{Handler: http.HandlerFunc(holding), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(listener) }()
	// Closed before the mount goes on, so the real listener finds the port free.
	defer func() { _ = server.Close() }()

	for wait := holdFirst; ; wait = min(2*wait, holdMax) {
		if logger != nil {
			logger.Warn("audit store unavailable — holding, unready", "retry_in", wait, "err", cause)
		}
		select {
		case <-ctx.Done():
			return nil, errors.Join(cause, ctx.Err())
		case <-time.After(wait):
		}
		rec, err := open()
		if err == nil || !unwritableStore(err) {
			return rec, err
		}
		cause = err
	}
}

func holding(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/healthz", "/health", "/v1/health": // every address the host answers liveness on
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
		return
	}
	w.Header().Set("Retry-After", strconv.Itoa(5))
	w.WriteHeader(http.StatusServiceUnavailable)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":    "unfit",
		"unhealthy": map[string]string{"audit": "the audit store cannot be written; nothing is served until it can"},
	})
}
