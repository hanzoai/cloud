//go:build !linux

package postgres

import "syscall"

// unacknowledged is Linux's TCP_USER_TIMEOUT; elsewhere the keepalive probes are
// the whole limit.
func unacknowledged(string, string, syscall.RawConn) error { return nil }
