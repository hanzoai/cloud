//go:build !linux

package git

import (
	"context"
	"fmt"
	"net"
)

func dialVsock(_ context.Context, cid, port uint32) (net.Conn, error) {
	return nil, fmt.Errorf("git worker: vsock dial \"vsock://%d:%d\" requires Linux AF_VSOCK or configured DialContext", cid, port)
}
