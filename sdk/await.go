package cloud

import (
	"context"
	"errors"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	luxlog "lux.network/log"
)

// A new pod can be running before the network lets it reach the database, and a
// dial made then is refused. The composition waits for the server to answer
// before it mounts the first subsystem.
var (
	databaseEvery = 250 * time.Millisecond
	databaseWait  = 20 * time.Second
)

// errEnded is the process told to end while it waited for the database.
var errEnded = errors.New("cloud: told to end while waiting for the database")

// awaitDatabase dials address until it answers, for at most databaseWait, after
// which the subsystems mount as they would have and heal on their own. It
// returns an error only when the process is told to end.
func awaitDatabase(network, address string, logger luxlog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	start := time.Now()
	bounded, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	every := time.NewTicker(databaseEvery)
	defer every.Stop()
	var dialer net.Dialer
	for {
		conn, err := dialer.DialContext(bounded, network, address)
		if err == nil {
			_ = conn.Close()
			if took := time.Since(start); took > time.Second {
				logger.Info("waited for the database", "took_ms", took.Milliseconds())
			}
			return nil
		}
		select {
		case <-bounded.Done():
			if ctx.Err() != nil {
				return errEnded
			}
			logger.Warn("the database does not answer; mounting without it", "waited", databaseWait.String(), "err", err)
			return nil
		case <-every.C:
		}
	}
}
