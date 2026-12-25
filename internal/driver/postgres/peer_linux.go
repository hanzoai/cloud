package postgres

import (
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// unacknowledged sets TCP_USER_TIMEOUT, which ends a connection whose sent bytes go
// unacknowledged for deadAfter. Without it Linux retransmits for some 15 minutes.
func unacknowledged(network, _ string, c syscall.RawConn) error {
	if !strings.HasPrefix(network, "tcp") {
		return nil
	}
	var set error
	if err := c.Control(func(fd uintptr) {
		set = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, int(deadAfter.Milliseconds()))
	}); err != nil {
		return err
	}
	return set
}
