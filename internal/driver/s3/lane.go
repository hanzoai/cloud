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

	calls int  // calls still waiting on it, under the store's mu
	left  bool // out of its slot; closed when the last call leaves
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
// arrives, the lane has been silent for this call's patience, or ctx ends. The
// watch on l goes on past a caller who left, so that a silent connection is found
// however short the callers' patience is.
func (s *zapStore) ride(ctx context.Context, l *lane, envelope []byte, quiet time.Duration) (rpc.Response, error) {
	type answer struct {
		res rpc.Response
		err error
	}
	sent, done := make(chan answer, 1), make(chan answer, 1)
	began := time.Now()
	go func() {
		res, err := l.conn.Call(envelope)
		sent <- answer{res, err}
	}()
	go func() {
		defer s.leave(l)
		wait := time.NewTimer(quiet)
		defer wait.Stop()
		for {
			select {
			case a := <-sent:
				done <- a
				return
			case <-wait.C:
				if silent := l.silentFor(began); silent < quiet {
					wait.Reset(quiet - silent)
					continue
				}
				// The call gives up here. A call on the same lane with more
				// patience keeps waiting on it: the server may only be slow.
				s.retire(l, began)
				done <- answer{err: fmt.Errorf("%w for %v", errSilent, quiet)}
				return
			}
		}
	}()
	select {
	case a := <-done:
		return a.res, a.err
	case <-ctx.Done():
		return rpc.Response{}, ctx.Err()
	}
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
		raw, err = (&net.Dialer{}).DialContext(ctx, "tcp", s.addr)
	}
	if err != nil {
		return nil, fmt.Errorf("s3 zap dial %s: %w", s.addr, err)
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
			s.slots[i].lane = nil
			gone = append(gone, l)
		case l == silent:
			s.slots[i].lane = nil
			l.left = true
			s.left[l] = struct{}{}
		}
	}
	s.mu.Unlock()
	for _, l := range gone {
		l.close()
	}
}
