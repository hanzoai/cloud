package s3

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"runtime"
	"slices"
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
	still atomic.Int64 // Unix nanoseconds: nothing is passed on before this
	deaf  atomic.Int32 // connections still to be taken and never answered
	taken atomic.Int32 // connections taken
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
		p.taken.Add(1)
		quiet := new(atomic.Bool)
		quiet.Store(p.deaf.Add(-1) >= 0)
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
					time.Sleep(time.Until(time.Unix(0, p.still.Load())))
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
	return over(t, newMemObjectStore())
}

func over(t *testing.T, mem *memObjectStore) (*zapStore, *path) {
	t.Helper()
	clearZAPEnv(t)
	dir := t.TempDir()
	caFile, cliCert, cliKey, caPool, srvCert := mintMLDSA65Files(t, dir)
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

// settle waits until every connection of the store is open.
func settle(t *testing.T, zs *zapStore) {
	t.Helper()
	for until := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		zs.mu.Lock()
		open := !slices.ContainsFunc(zs.slots, func(at slot) bool { return at.lane == nil })
		zs.mu.Unlock()
		if open {
			return
		}
		if time.Now().After(until) {
			t.Fatal("not every connection opened")
		}
	}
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
	settle(t, zs)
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
	settle(t, zs)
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
		settle(t, zs)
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
	// A server busy with a part says nothing while it is: the patience here has to
	// cover that on a loaded machine and still be shorter than a transfer.
	const quiet, part, parts = 2 * time.Second, 50 << 20, 4
	zs.patience = patience{read: quiet, write: quiet, join: quiet}
	ctx := context.Background()
	if err := zs.Ensure(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	p.rate.Store(16 << 20) // three seconds a part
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

// together starts a write and a read on the one connection of a store, and
// answers what became of each.
func together(t *testing.T, zs *zapStore, then func()) (put, get <-chan error) {
	t.Helper()
	ctx := context.Background()
	if err := zs.Ensure(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	if _, err := zs.Put(ctx, "b", "k", strings.NewReader("v"), 1, object.Put{}); err != nil {
		t.Fatal(err)
	}
	then()
	p, g := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := zs.Put(ctx, "b", "new", bytes.NewReader(make([]byte, 4<<10)), 4<<10, object.Put{})
		p <- err
	}()
	go func() {
		body, err := zs.Open(ctx, "b", "k", object.Get{})
		if err == nil {
			var got []byte
			got, err = io.ReadAll(body)
			_ = body.Close()
			if err == nil && string(got) != "v" {
				err = errors.New("read " + string(got))
			}
		}
		g <- err
	}()
	return p, g
}

// A server that stands still longer than a read's patience and then goes on keeps
// the write that was waiting on it.
func TestASlowReadDoesNotKillAWriteOnTheSameConnection(t *testing.T) {
	zs, p := behind(t)
	zs.slots = make([]slot, 1)
	const stall = 12 * time.Second
	var began time.Time
	put, get := together(t, zs, func() {
		began = time.Now()
		p.still.Store(began.Add(stall).UnixNano())
	})
	if err := <-put; err != nil {
		t.Fatalf("the write after %v: %v", time.Since(began), err)
	}
	if err := <-get; err != nil {
		t.Fatalf("the read after %v: %v", time.Since(began), err)
	}
	if n := p.taken.Load(); n != 2 {
		t.Fatalf("%d connections, want the first and one for the read's second try", n)
	}
	if st, err := zs.Stat(context.Background(), "b", "new"); err != nil || st.Size != 4<<10 {
		t.Fatalf("what was written: %+v, %v", st, err)
	}
}

// When the server is gone the write fails at the end of its own patience, the
// read is answered over a new connection, and the old one is closed.
func TestAWriteWaitsOutItsOwnPatienceOnAGoneServer(t *testing.T) {
	zs, p := behind(t)
	zs.slots = make([]slot, 1)
	zs.patience.read, zs.patience.write = time.Second, 6*time.Second
	var began time.Time
	var first *lane
	put, get := together(t, zs, func() {
		zs.mu.Lock()
		first = zs.slots[0].lane
		zs.mu.Unlock()
		p.silence()
		began = time.Now()
	})
	if err := <-get; err != nil || time.Since(began) > 5*time.Second {
		t.Fatalf("the read after %v: %v", time.Since(began), err)
	}
	if first.conn.IsClosed() {
		t.Fatal("the read closed a connection a write was waiting on")
	}
	err := <-put
	if took := time.Since(began); !errors.Is(err, errSilent) || took < 6*time.Second || took > 15*time.Second {
		t.Fatalf("the write after %v: %v", took, err)
	}
	for until := time.Now().Add(time.Second); !first.conn.IsClosed(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("the silent connection stayed open")
		}
	}
}

// One connection that is never answered does not hold up those that are.
func TestOneDeadDialDoesNotDelayTheOthers(t *testing.T) {
	zs, p := behind(t)
	zs.slots = make([]slot, 3)
	p.deaf.Store(1)
	began := time.Now()
	if _, err := zs.Has(context.Background(), "b"); err != nil {
		t.Fatal(err)
	}
	took := time.Since(began)
	t.Logf("the first call was answered after %v", took)
	if took > time.Second {
		t.Fatalf("the first call waited %v", took)
	}
}

// A server that refuses is asked again after a pause, not by every call.
func TestAFailedDialPauses(t *testing.T) {
	zs, _ := behind(t)
	zs.slots = make([]slot, 1)
	var dials atomic.Int32
	zs.ztService = "s3"
	zs.ztDial = func(context.Context, string) (net.Conn, error) {
		dials.Add(1)
		return nil, errors.New("refused")
	}
	calls := 0
	for until := time.Now().Add(time.Second); time.Now().Before(until); calls++ {
		if _, err := zs.Has(context.Background(), "b"); err == nil {
			t.Fatal("a server that refuses answered")
		}
	}
	t.Logf("%d calls, %d dials in a second", calls, dials.Load())
	if n := dials.Load(); n < 2 || n > 4 {
		t.Fatalf("%d dials in a second", n)
	}
}

// Canceled calls release l.calls immediately via CallContext and do not leak
// per-call goroutines for the lane's full patience window.
func TestCanceledCallsReleaseLaneAndDoNotLeakGoroutines(t *testing.T) {
	zs, p := behind(t)
	zs.slots = make([]slot, 1)
	zs.patience.read = 5 * time.Minute
	ctx := context.Background()
	if err := zs.Ensure(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	settle(t, zs)
	p.silence()

	before := runtime.NumGoroutine()
	const burst = 32
	for range burst {
		short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
		_, err := zs.Has(short, "b")
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("canceled Has err = %v, want DeadlineExceeded", err)
		}
	}

	zs.mu.Lock()
	var pinned int
	if l := zs.slots[0].lane; l != nil {
		pinned = l.calls
	}
	zs.mu.Unlock()
	if pinned != 0 {
		t.Fatalf("lane.calls = %d after %d canceled callers, want 0", pinned, burst)
	}
	if delta := runtime.NumGoroutine() - before; delta >= burst {
		t.Fatalf("goroutine delta = %d after %d canceled callers (leak suspected)", delta, burst)
	}
}
