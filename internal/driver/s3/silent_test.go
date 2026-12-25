package s3

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/object"
	s3obj "hanzo.ai/s3/s3/svc/object"
)

// path is the network between the store and its server. silence makes every
// connection that is open go quiet for good, neither closed nor reset, as when
// the machine at the far end is gone; connections made afterwards work.
type path struct {
	l     net.Listener
	to    string
	mu    sync.Mutex
	quiet []*atomic.Bool
	conns []net.Conn
	rate  atomic.Int64 // bytes a second in each direction; 0 is as fast as it goes
}

func newPath(t *testing.T, to string) *path {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &path{l: l, to: to}
	go p.serve()
	t.Cleanup(func() {
		_ = l.Close()
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, c := range p.conns {
			_ = c.Close()
		}
	})
	return p
}

func (p *path) serve() {
	for {
		in, err := p.l.Accept()
		if err != nil {
			return
		}
		out, err := net.Dial("tcp", p.to)
		if err != nil {
			_ = in.Close()
			continue
		}
		quiet := new(atomic.Bool)
		p.mu.Lock()
		p.conns = append(p.conns, in, out)
		p.quiet = append(p.quiet, quiet)
		p.mu.Unlock()
		pump := func(dst, src net.Conn) {
			buf := make([]byte, 32<<10)
			for {
				n, err := src.Read(buf)
				if quiet.Load() {
					return // and both ends stay open
				}
				if n > 0 {
					if r := p.rate.Load(); r > 0 {
						time.Sleep(time.Duration(n) * time.Second / time.Duration(r))
					}
					if _, werr := dst.Write(buf[:n]); werr != nil {
						return
					}
				}
				if err != nil {
					_ = dst.Close()
					return
				}
			}
		}
		go pump(out, in)
		go pump(in, out)
	}
}

func (p *path) silence() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, q := range p.quiet {
		q.Store(true)
	}
}

// behind is a native store whose server is reached over a path.
func behind(t *testing.T) (*zapStore, *path) {
	t.Helper()
	clearZAPEnv(t)
	dir := t.TempDir()
	caFile, cliCert, cliKey, caPool, srvCert := mintMLDSA65Files(t, dir)
	mem := newMemObjectStore()
	srv, err := s3obj.ServePurePQ("tcp", "127.0.0.1:0", mem, &tls.Config{
		Certificates: []tls.Certificate{srvCert},
		ClientCAs:    caPool,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	p := newPath(t, srv.Addr().String())
	t.Setenv("S3_ADMIN_ENDPOINT", "zap+pq://"+p.l.Addr().String())
	t.Setenv("S3_ADMIN_ACCESS_KEY", "AKIATEST")
	t.Setenv("S3_ADMIN_SECRET_KEY", "secrettest")
	t.Setenv(envS3ZAPTLSCA, caFile)
	t.Setenv(envS3ZAPTLSCert, cliCert)
	t.Setenv(envS3ZAPTLSKey, cliKey)
	st, err := Open(New())
	if err != nil {
		t.Fatal(err)
	}
	zs := st.(*zapStore)
	t.Cleanup(func() { _ = zs.Close() })
	return zs, p
}

// A server that vanishes leaves its connections open. A read notices and is
// answered over a new one.
func TestAReadOutlivesAServerThatWentSilent(t *testing.T) {
	zs, p := behind(t)
	ctx := context.Background()
	if err := zs.Ensure(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	if _, err := zs.Put(ctx, "b", "k", strings.NewReader("v"), 1, object.Put{}); err != nil {
		t.Fatal(err)
	}
	for range 2 * zs.Lanes() { // every connection is open
		if _, err := zs.Stat(ctx, "b", "k"); err != nil {
			t.Fatal(err)
		}
	}
	p.silence()
	for i := range 4 * zs.Lanes() {
		done := make(chan error, 1)
		began := time.Now()
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			body, err := zs.Open(ctx, "b", "k", object.Get{})
			if err == nil {
				_, err = io.ReadAll(body)
				_ = body.Close()
			}
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("read %d after %v: %v", i, time.Since(began), err)
			}
			// The first finds out; the rest do not pay for it again.
			if took := time.Since(began); i == 0 {
				t.Logf("first read answered after %v", took)
			} else if took > 5*time.Second {
				t.Fatalf("read %d waited %v", i, took)
			}
		case <-time.After(45 * time.Second):
			t.Fatalf("read %d still waits after %v, and its context ended at 30s", i, time.Since(began))
		}
	}
}

// Callers who give up sooner than the store does must not keep a dead connection
// in use: the next patient one finds it gone.
func TestImpatientCallersDoNotKeepASilentConnection(t *testing.T) {
	zs, p := behind(t)
	zs.patience.read = time.Second
	ctx := context.Background()
	if err := zs.Ensure(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	p.silence()
	for range zs.Lanes() {
		short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		began := time.Now()
		_, err := zs.Has(short, "b")
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(began) > 500*time.Millisecond {
			t.Fatalf("err = %v after %v, want the caller's own deadline", err, time.Since(began))
		}
	}
	time.Sleep(1500 * time.Millisecond)
	began := time.Now()
	if ok, err := zs.Has(ctx, "b"); err != nil || !ok {
		t.Fatalf("Has = %v, %v", ok, err)
	}
	if took := time.Since(began); took >= time.Second {
		t.Fatalf("the next caller waited %v on a connection already known silent", took)
	}
}

// A write is not repeated: the server may have done it. It fails when the
// connection is silent, also while its body is still being sent.
func TestAWriteIntoSilenceFailsAndIsNotRepeated(t *testing.T) {
	zs, p := behind(t)
	zs.patience.write = time.Second
	ctx := context.Background()
	if err := zs.Ensure(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{1, 32 << 20} {
		p.silence()
		done := make(chan error, 1)
		go func() {
			_, err := zs.Put(ctx, "b", "k", bytes.NewReader(make([]byte, size)), int64(size), object.Put{})
			done <- err
		}()
		select {
		case err := <-done:
			if !errors.Is(err, errSilent) {
				t.Fatalf("put of %d bytes: %v, want %v", size, err, errSilent)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("put of %d bytes still waits", size)
		}
		if _, err := zs.Stat(ctx, "b", "k"); !object.NoKey(err) {
			t.Fatalf("after a put of %d bytes: %v", size, err)
		}
	}
}

// What keeps flowing is not cut, however long it takes: 200 MB up and down, each
// request lasting several times the silence it is allowed.
func TestASlowBodyThatFlowsIsNotCut(t *testing.T) {
	zs, p := behind(t)
	const quiet, part, parts = time.Second, 50 << 20, 4
	zs.patience = patience{read: quiet, write: quiet, join: quiet}
	ctx := context.Background()
	if err := zs.Ensure(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	p.rate.Store(25 << 20) // two seconds a part
	body := make([]byte, part)
	for i := range parts {
		key := string(rune('a' + i))
		began := time.Now()
		if _, err := zs.Put(ctx, "b", key, bytes.NewReader(body), part, object.Put{}); err != nil {
			t.Fatalf("put after %v: %v", time.Since(began), err)
		}
		up := time.Since(began)
		began = time.Now()
		got, err := zs.Open(ctx, "b", key, object.Get{})
		if err != nil {
			t.Fatalf("read after %v: %v", time.Since(began), err)
		}
		n, err := io.Copy(io.Discard, got)
		_ = got.Close()
		if err != nil || n != part {
			t.Fatalf("read %d bytes: %v", n, err)
		}
		if down := time.Since(began); up < quiet || down < quiet {
			t.Fatalf("up %v and down %v: too fast to show anything", up, down)
		} else {
			t.Logf("part %d: up %v, down %v", i, up, down)
		}
	}
}
