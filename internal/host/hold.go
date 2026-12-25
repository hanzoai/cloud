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

	"github.com/jackc/pgx/v5/pgconn"

	"hanzo.ai/cloud/sdk/audit"
	luxlog "lux.network/log"
)

// A process cannot serve before its audit trail is open, and a database that is
// away for a while must not make it exit. So it holds its port, answers that it
// is alive and not ready, and opens the trail again until it can.

var holdFirst, holdMax = time.Second, 15 * time.Second

// unwritableStore reports an error that a reachable, writable database ends: it
// cannot be connected to, the connection broke, or it takes no writes. Anything
// else — a database bound to another deployment, a role it refuses — does not
// pass with time and stays fatal.
func unwritableStore(err error) bool {
	var connect *pgconn.ConnectError
	var network net.Error
	var pg *pgconn.PgError
	switch {
	case errors.As(err, &connect), errors.As(err, &network),
		errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, context.DeadlineExceeded):
		return true
	case errors.As(err, &pg):
		// read_only_sql_transaction, or the server going down or not yet up.
		return pg.Code == "25006" || strings.HasPrefix(pg.Code, "57P")
	}
	return false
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
