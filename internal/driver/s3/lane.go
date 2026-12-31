// Copyright (c) 2026 Hanzo AI Inc.

package s3

// The connections of the native store, and how long one may say nothing.
//
// A server that vanishes leaves its connections open: nothing closes or resets
// them, and a call on one waits until the kernel gives up, a quarter of an hour.
// So a call is bounded by silence, not by its length: it fails when nothing has
// arrived on its connection, and no bulk of it has left, for as long as its kind
// allows. A body that keeps flowing is never cut. The connection that went silent
// is closed and not used again, and a read is tried once more on a new one.

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	objectwire "hanzo.ai/s3/s3/wire/object"
	"zap-proto.io/go/rpc"
	"zap-proto.io/go/transport"
)

// patience is how long a connection may be silent under a call, by kind.
type patience struct {
	read  time.Duration // looks nothing up that takes long
	write time.Duration // the server stores what it was sent before it answers
	join  time.Duration // the server works through many objects or parts
}

var defaultPatience = patience{read: 10 * time.Second, write: time.Minute, join: 5 * time.Minute}

// bulk is the size from which a write counts as the call moving. A request that
// only asks is smaller, and one sent on a connection nobody reads must not make
// it look alive. A large one can, for as long as the kernel takes it in.
const bulk = 8 << 10

var errSilent = errors.New("s3 zap: the server stopped answering")

// kind is the patience for a method, and whether sending it again does no harm: it
// only reads, or it writes a piece of an upload, which replaces the same piece.
func (p patience) kind(method uint32) (quiet time.Duration, again bool) {
	switch method {
	case objectwire.HanzoS3ObjectGetObjectOrdinal, objectwire.HanzoS3ObjectStatObjectOrdinal,
		objectwire.HanzoS3ObjectListObjectsOrdinal, objectwire.HanzoS3ObjectListBucketsOrdinal,
		objectwire.HanzoS3ObjectBucketExistsOrdinal, objectwire.HanzoS3ObjectListPartsOrdinal:
		return p.read, true
	case objectwire.HanzoS3ObjectCompleteMultipartUploadOrdinal, objectwire.HanzoS3ObjectRemoveBucketOrdinal:
		return p.join, false
	case objectwire.HanzoS3ObjectUploadPartOrdinal:
		return p.write, true
	}
	return p.write, false
}

// lane is one connection.
type lane struct {
	conn  transport.Conn
	raw   net.Conn     // closed first: it unblocks a write nobody is reading
	moved atomic.Int64 // Unix nanoseconds: when it last moved
	born  time.Time

	calls      int         // calls still waiting on it, under the store's mu
	left       bool        // out of its slot; closed when the last call leaves
	watch      *time.Timer // single shared silence check after canceled callers, under s.mu
	watchBegan time.Time
	watchQuiet time.Duration
	watchAt    time.Time
}

func (l *lane) stopWatchLocked() {
	if l.watch != nil {
		l.watch.Stop()
		l.watch = nil
	}
}

func (l *lane) close() {
	_ = l.raw.Close()
	_ = l.conn.Close()
}

// silentFor is how long the lane has said nothing to a call that began then.
func (l *lane) silentFor(began time.Time) time.Duration {
	return time.Since(time.Unix(0, max(began.UnixNano(), l.moved.Load())))
}

// slot is the place of one connection.
type slot struct {
	lane    *lane
	dialing bool
	failed  int       // dials that failed since one worked
	after   time.Time // no dial before this
}

// A slot whose dial failed waits this long before the next, twice as long for each
// further failure and never longer than pauseMost, however many calls arrive.
const (
	pauseFirst = 250 * time.Millisecond
	pauseMost  = time.Second
)

// watched notes when bytes move.
type watched struct {
	net.Conn
	moved *atomic.Int64
}

func (w watched) Read(p []byte) (int, error) {
	n, err := w.Conn.Read(p)
	if n > 0 {
		w.moved.Store(time.Now().UnixNano())
	}
	return n, err
}

func (w watched) Write(p []byte) (int, error) {
	n, err := w.Conn.Write(p)
	if n >= bulk {
		w.moved.Store(time.Now().UnixNano())
	}
	return n, err
}

// channel carries one operation's calls; the client it serves is made per
// operation, so that a call ends with the operation's context.
type channel struct {
	s   *zapStore
	ctx context.Context
}

func (c channel) NextPromiseID() uint32 { return c.s.promise.Add(1) }

func (c channel) Call(envelope []byte) (rpc.Response, error) {
	req, err := rpc.ParseRequest(envelope)
	if err != nil {
		return rpc.Response{}, err
	}
	quiet, again := c.s.patience.kind(req.Method)
	var res rpc.Response
	var after time.Time // the second try wants a connection made since the first began
	for range 2 {
		var l *lane
		if l, err = c.s.lane(c.ctx, after); err != nil {
			return rpc.Response{}, err
		}
		after = time.Now()
		if res, err = c.s.ride(c.ctx, l, envelope, quiet); !again || !lost(err) || c.ctx.Err() != nil {
			break
		}
	}
	return res, err
}

// lost reports a call that failed with its connection, not with an answer.
func lost(err error) bool {
	return errors.Is(err, errSilent) || errors.Is(err, transport.ErrClosed)
}

// ride sends one call on l, which the caller took. It returns when the answer
// arrives, the lane has been silent for this call's patience, or ctx ends.
// Using CallContext on the caller goroutine releases l.calls and the pending
// promise map entry immediately when ctx ends without leaking per-call
// goroutines, while a single shared per-lane timer still retires silent lanes
// after impatient callers leave.
func (s *zapStore) ride(ctx context.Context, l *lane, envelope []byte, quiet time.Duration) (rpc.Response, error) {
	var leaveOnce sync.Once
	leave := func() { leaveOnce.Do(func() { s.leave(l) }) }
	defer leave()

	if err := ctx.Err(); err != nil {
		return rpc.Response{}, err
	}

	began := time.Now()
	callCtx, cancelCall := context.WithCancel(ctx)
	defer cancelCall()

	var (
		mu         sync.Mutex
		stopped    bool
		timedOut   bool
		retireDone chan struct{}
		timer      *time.Timer
	)
	var checkSilence func()
	checkSilence = func() {
		mu.Lock()
		if stopped {
			mu.Unlock()
			return
		}
		if silent := l.silentFor(began); silent < quiet {
			timer.Reset(quiet - silent)
			mu.Unlock()
			return
		}
		timedOut = true
		stopped = true
		done := make(chan struct{})
		retireDone = done
		mu.Unlock()
		defer close(done)

		// The call gives up here. A call on the same lane with more patience
		// keeps waiting on it: the server may only be slow. Calling leave()
		// before cancelCall() ensures that if this was the last call on l,
		// l.raw.Close() unblocks any large write stalled in CallContext.
		s.retire(l, began)
		leave()
		cancelCall()
	}
	mu.Lock()
	timer = time.AfterFunc(quiet, checkSilence)
	mu.Unlock()

	res, err := l.conn.CallContext(callCtx, envelope)

	mu.Lock()
	wasTimedOut := timedOut
	done := retireDone
	stopped = true
	timer.Stop()
	mu.Unlock()

	if wasTimedOut {
		<-done
		return rpc.Response{}, fmt.Errorf("%w for %v", errSilent, quiet)
	}
	if err != nil {
		if ctx.Err() != nil {
			s.watchSilence(l, began, quiet)
			return rpc.Response{}, ctx.Err()
		}
		return rpc.Response{}, err
	}
	return res, nil
}

// watchSilence arms at most one shared timer on l after a caller cancels early
// so a silently dead lane is still retired once quiet elapses without pinning
// l.calls or retaining per-call goroutines.
func (s *zapStore) watchSilence(l *lane, began time.Time, quiet time.Duration) {
	if quiet <= 0 {
		return
	}
	at := began.Add(quiet)
	s.mu.Lock()
	defer s.mu.Unlock()
	if l.left || l.conn.IsClosed() {
		return
	}
	inSlot := false
	for i := range s.slots {
		if s.slots[i].lane == l {
			inSlot = true
			break
		}
	}
	if !inSlot {
		return
	}
	if l.watch != nil && !at.Before(l.watchAt) {
		return
	}
	l.stopWatchLocked()
	l.watchBegan = began
	l.watchQuiet = quiet
	l.watchAt = at
	delay := time.Until(at)
	if delay < 0 {
		delay = 0
	}
	l.watch = time.AfterFunc(delay, func() { s.checkWatch(l) })
}

func (s *zapStore) checkWatch(l *lane) {
	s.mu.Lock()
	if l.left || l.conn.IsClosed() || l.watch == nil {
		l.watch = nil
		s.mu.Unlock()
		return
	}
	began, quiet := l.watchBegan, l.watchQuiet
	if l.moved.Load() > began.UnixNano() {
		l.watch = nil
		s.mu.Unlock()
		return
	}
	if silent := l.silentFor(began); silent < quiet {
		l.watchAt = time.Now().Add(quiet - silent)
		l.watch = time.AfterFunc(quiet-silent, func() { s.checkWatch(l) })
		s.mu.Unlock()
		return
	}
	l.watch = nil
	s.mu.Unlock()
	s.retire(l, began)
}

// lane takes a live connection, dialing those that are missing. It waits for the
// first that is ready, not for all of them. A second try passes the time of the
// first as after, and gets a connection made since or one the server has spoken
// on since.
func (s *zapStore) lane(ctx context.Context, after time.Time) (*lane, error) {
	for {
		s.mu.Lock()
		s.dialMissing()
		l := s.take(after)
		dialing := slices.ContainsFunc(s.slots, func(at slot) bool { return at.dialing })
		if l == nil && !dialing {
			l = s.take(time.Time{}) // nothing newer is coming
		}
		changed, failure := s.changed, s.failure
		s.mu.Unlock()
		switch {
		case l != nil:
			return l, nil
		case !dialing:
			return nil, failure
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// take is the next live connection good for after, in turn, counted as carrying
// one more call. The caller holds mu.
func (s *zapStore) take(after time.Time) *lane {
	for range s.slots {
		s.turn++
		if l := s.slots[s.turn%len(s.slots)].lane; l != nil && !l.conn.IsClosed() && (!l.born.Before(after) || l.moved.Load() > after.UnixNano()) {
			l.calls++
			return l
		}
	}
	return nil
}

// leave is a call done with a lane it took.
func (s *zapStore) leave(l *lane) {
	s.mu.Lock()
	l.calls--
	last := l.left && l.calls == 0
	if last {
		delete(s.left, l)
	}
	s.mu.Unlock()
	if last {
		l.close()
	}
}

// dialMissing starts a dial for every slot that has no live connection, none
// under way and no pause left. The caller holds mu.
func (s *zapStore) dialMissing() {
	for i := range s.slots {
		at := &s.slots[i]
		if at.lane != nil && at.lane.conn.IsClosed() {
			at.lane = nil
		}
		if at.lane != nil || at.dialing || time.Now().Before(at.after) {
			continue
		}
		at.dialing = true
		go s.connect(i, s.closes)
	}
}

// connect dials for slot i and fills it, unless the store was closed meanwhile.
func (s *zapStore) connect(i, closes int) {
	ctx, cancel := context.WithTimeout(context.Background(), zapDialTimeout)
	defer cancel()
	l, err := s.dial(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if closes != s.closes {
		if l != nil {
			go l.close()
		}
		return
	}
	at := &s.slots[i]
	at.dialing = false
	if err != nil {
		at.after = time.Now().Add(min(pauseFirst<<min(at.failed, 10), pauseMost))
		at.failed++
		s.failure = err
	} else {
		at.lane, at.failed, at.after = l, 0, time.Time{}
	}
	close(s.changed)
	s.changed = make(chan struct{})
}

// dial makes one Pure-PQ connection, over the fabric or TCP.
func (s *zapStore) dial(ctx context.Context) (*lane, error) {
	var raw net.Conn
	var err error
	if s.ztService != "" {
		raw, err = s.dialZT(ctx, s.ztService)
	} else {
		raw, err = (&net.Dialer{KeepAlive: 30 * time.Second}).DialContext(ctx, "tcp", s.addr)
	}
	if err != nil {
		return nil, fmt.Errorf("s3 zap dial %s: %w", s.addr, err)
	}
	if tc, ok := raw.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	l := &lane{raw: raw}
	tc := tls.Client(watched{raw, &l.moved}, s.tlsCfg)
	if err := tc.HandshakeContext(ctx); err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("s3 zap pure-pq handshake %s: %w", s.addr, err)
	}
	state := tc.ConnectionState()
	if err := transport.VerifyPurePQTLSState(&state); err != nil {
		_ = tc.Close()
		return nil, fmt.Errorf("s3 zap pure-pq verify %s: %w", s.addr, err)
	}
	l.conn, l.born = transport.NewConn(tc, nil), time.Now()
	return l, nil
}

// retire takes out of use a connection that was silent under a call that began
// then, and closes every idle one that has said nothing since: whatever took the
// first most likely took them. A connection still carrying calls is closed by the
// last of them to leave.
func (s *zapStore) retire(silent *lane, began time.Time) {
	var gone []*lane
	s.mu.Lock()
	for i := range s.slots {
		l := s.slots[i].lane
		switch {
		case l == nil:
		case l.calls == 0 && l.moved.Load() < began.UnixNano():
			l.stopWatchLocked()
			s.slots[i].lane = nil
			gone = append(gone, l)
		case l == silent:
			l.stopWatchLocked()
			s.slots[i].lane = nil
			if l.calls == 0 {
				gone = append(gone, l)
			} else {
				l.left = true
				s.left[l] = struct{}{}
			}
		}
	}
	s.mu.Unlock()
	for _, l := range gone {
		l.close()
	}
}
