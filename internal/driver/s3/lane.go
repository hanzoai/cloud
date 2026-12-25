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
// it look alive.
const bulk = 8 << 10

var errSilent = errors.New("s3 zap: the server stopped answering")

// kind is the patience for a method, and whether it only reads.
func (p patience) kind(method uint32) (quiet time.Duration, reads bool) {
	switch method {
	case objectwire.HanzoS3ObjectGetObjectOrdinal, objectwire.HanzoS3ObjectStatObjectOrdinal,
		objectwire.HanzoS3ObjectListObjectsOrdinal, objectwire.HanzoS3ObjectListBucketsOrdinal,
		objectwire.HanzoS3ObjectBucketExistsOrdinal, objectwire.HanzoS3ObjectListPartsOrdinal:
		return p.read, true
	case objectwire.HanzoS3ObjectCompleteMultipartUploadOrdinal, objectwire.HanzoS3ObjectRemoveBucketOrdinal:
		return p.join, false
	}
	return p.write, false
}

// lane is one connection.
type lane struct {
	conn  transport.Conn
	raw   net.Conn     // closed first: it unblocks a write nobody is reading
	moved atomic.Int64 // Unix nanoseconds: when it last moved
	calls atomic.Int32
	born  time.Time
}

func (l *lane) close() {
	_ = l.raw.Close()
	_ = l.conn.Close()
}

// silentFor is how long the lane has said nothing to a call that began then.
func (l *lane) silentFor(began time.Time) time.Duration {
	return time.Since(time.Unix(0, max(began.UnixNano(), l.moved.Load())))
}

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
	quiet, reads := c.s.patience.kind(req.Method)
	var res rpc.Response
	var after time.Time // the second try wants a connection made since the first began
	for range 2 {
		var l *lane
		if l, err = c.s.lane(c.ctx, after); err != nil {
			return rpc.Response{}, err
		}
		after = time.Now()
		if res, err = c.s.ride(c.ctx, l, envelope, quiet); !reads || !lost(err) || c.ctx.Err() != nil {
			break
		}
	}
	return res, err
}

// lost reports a call that failed with its connection, not with an answer.
func lost(err error) bool {
	return errors.Is(err, errSilent) || errors.Is(err, transport.ErrClosed)
}

// ride sends one call on l. It returns when the answer arrives or ctx ends; the
// watch on l goes on past a caller who left, so that a silent connection is
// found and dropped however short the callers' patience is.
func (s *zapStore) ride(ctx context.Context, l *lane, envelope []byte, quiet time.Duration) (rpc.Response, error) {
	type answer struct {
		res rpc.Response
		err error
	}
	sent, done := make(chan answer, 1), make(chan answer, 1)
	l.calls.Add(1)
	began := time.Now()
	go func() {
		res, err := l.conn.Call(envelope)
		sent <- answer{res, err}
	}()
	go func() {
		defer l.calls.Add(-1)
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
				s.retire(l, began)
				a := <-sent
				if a.err != nil {
					a.err = fmt.Errorf("%w for %v", errSilent, quiet)
				}
				done <- a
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

// lane is a live connection made no earlier than after. While one is at hand the
// missing ones are dialed behind the call; only a call with none waits.
func (s *zapStore) lane(ctx context.Context, after time.Time) (*lane, error) {
	if l, missing := s.pick(after); l != nil {
		if missing && s.dialing.TryLock() {
			go func() {
				defer s.dialing.Unlock()
				_ = s.fill() // the next call asks again
			}()
		}
		return l, nil
	}
	s.dialing.Lock()
	defer s.dialing.Unlock()
	if l, _ := s.pick(after); l != nil {
		return l, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	err := s.fill()
	if l, _ := s.pick(after); l != nil {
		return l, nil
	}
	if l, _ := s.pick(time.Time{}); l != nil {
		return l, nil
	}
	return nil, err
}

// pick takes the next live connection made no earlier than after, in turn, and
// reports whether any is missing.
func (s *zapStore) pick(after time.Time) (l *lane, missing bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, have := range s.slots {
		if have != nil && have.conn.IsClosed() {
			s.slots[i] = nil
		}
		missing = missing || s.slots[i] == nil
	}
	for range s.slots {
		s.turn++
		if have := s.slots[s.turn%len(s.slots)]; have != nil && !have.born.Before(after) {
			return have, missing
		}
	}
	return nil, missing
}

// fill dials every missing connection. The caller holds dialing.
func (s *zapStore) fill() error {
	s.mu.Lock()
	var missing []int
	for i, l := range s.slots {
		if l == nil {
			missing = append(missing, i)
		}
	}
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), zapDialTimeout)
	defer cancel()
	made, errs := make([]*lane, len(missing)), make([]error, len(missing))
	var wg sync.WaitGroup
	for i := range missing {
		wg.Go(func() { made[i], errs[i] = s.dial(ctx) })
	}
	wg.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, slot := range missing {
		s.slots[slot] = made[i]
	}
	return errors.Join(errs...)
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

// retire closes a connection that went silent under a call that began then, and
// with it every idle one that has said nothing since: whatever took the first
// most likely took them.
func (s *zapStore) retire(silent *lane, began time.Time) {
	var gone []*lane
	s.mu.Lock()
	for i, l := range s.slots {
		if l == silent || l != nil && l.calls.Load() == 0 && l.moved.Load() < began.UnixNano() {
			s.slots[i] = nil
			gone = append(gone, l)
		}
	}
	s.mu.Unlock()
	silent.close()
	for _, l := range gone {
		l.close()
	}
}
