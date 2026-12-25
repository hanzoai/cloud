package postgres

// peer.go — how long a connection may go unanswered. A server that stops without
// closing its connections sends nothing to say so, and each of these ends the wait.

import (
	"net"
	"time"

	"github.com/hanzoai/pgx/v5"
)

// The kernel's probes of a connection that has said nothing, and how long it may
// leave bytes unacknowledged (peer_linux.go): 10 s in all. They find a host or a
// network that is gone, and leave a long statement and an idle listener alone,
// because a live server answers them whatever it is doing.
const (
	quietFor   = 4 * time.Second
	probeEvery = 2 * time.Second
	probes     = 3
	deadAfter  = quietFor + probes*probeEvery
)

// pingWithin bounds the ping of a connection taken back out of a pool. A proxy
// that is up and passes nothing on acknowledges everything, so the kernel sees a
// live peer; only an answer proves one. It is short enough that a caller with a few
// seconds discards two such connections and still dials a new one.
const pingWithin = time.Second

// boundPeer gives the connections cfg dials the limits above, and bounds a dial
// whose server accepts and then says nothing. A DSN's own connect_timeout stands.
func boundPeer(cfg *pgx.ConnConfig) {
	d := &net.Dialer{
		KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: quietFor, Interval: probeEvery, Count: probes},
		Control:         unacknowledged,
	}
	cfg.DialFunc = d.DialContext
	if cfg.ConnectTimeout == 0 {
		cfg.ConnectTimeout = opTimeout
	}
}
