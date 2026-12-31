//go:build linux

package git

import (
	"context"
	"fmt"
	"net"
	"os"
	"syscall"

	sysunix "golang.org/x/sys/unix"
)

// dialVsock opens a stream connection to an AF_VSOCK worker (cid, port)
// directly via Linux sockets without shelling out or requiring a host UDS proxy.
func dialVsock(ctx context.Context, cid, port uint32) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fd, err := sysunix.Socket(sysunix.AF_VSOCK, sysunix.SOCK_STREAM|sysunix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("git worker: af_vsock socket (%d:%d): %w", cid, port, err)
	}
	sa := &sysunix.SockaddrVM{CID: cid, Port: port}
	type res struct{ err error }
	done := make(chan res, 1)
	go func() {
		var cerr error
		for {
			cerr = sysunix.Connect(fd, sa)
			if !errorsIsEINTR(cerr) {
				break
			}
		}
		done <- res{err: cerr}
	}()

	select {
	case <-ctx.Done():
		_ = sysunix.Close(fd)
		<-done
		return nil, fmt.Errorf("git worker: af_vsock dial vsock://%d:%d: %w", cid, port, ctx.Err())
	case r := <-done:
		if r.err != nil {
			_ = sysunix.Close(fd)
			return nil, fmt.Errorf("git worker: af_vsock connect vsock://%d:%d: %w", cid, port, r.err)
		}
	}

	if err := sysunix.SetNonblock(fd, true); err != nil {
		_ = sysunix.Close(fd)
		return nil, fmt.Errorf("git worker: af_vsock nonblock vsock://%d:%d: %w", cid, port, err)
	}
	f := os.NewFile(uintptr(fd), fmt.Sprintf("vsock://%d:%d", cid, port))
	if f == nil {
		_ = sysunix.Close(fd)
		return nil, fmt.Errorf("git worker: af_vsock file wrap failed for vsock://%d:%d", cid, port)
	}
	conn, err := net.FileConn(f)
	_ = f.Close()
	if err != nil {
		return nil, fmt.Errorf("git worker: af_vsock FileConn vsock://%d:%d: %w", cid, port, err)
	}
	return conn, nil
}

func errorsIsEINTR(err error) bool { return err == syscall.EINTR }
