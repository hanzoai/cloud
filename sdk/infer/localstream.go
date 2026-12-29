// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package infer

import (
	"context"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// A LocalStream is a single reply slot on an ai_chat_stream call. Only
// zip.Here preserves this context value. A remote peer always sees the
// unmodified request and returns a socket as before.
type LocalStream struct {
	mu     sync.Mutex
	opened bool
	ctx    context.Context
	serve  func(context.Context, *StreamWriter) error
}

type localStreamKey struct{}

// WithLocalStream offers a direct return path to a co-resident AI app.
func WithLocalStream(ctx context.Context) (context.Context, *LocalStream) {
	slot := new(LocalStream)
	return context.WithValue(ctx, localStreamKey{}, slot), slot
}

// OfferLocalStream attaches the producer during synchronous plane dispatch.
// It runs only when the caller opens the successful reply, just as the socket
// producer starts only on accept. Never start inference on a rejected call.
func OfferLocalStream(ctx context.Context, serve func(context.Context, *StreamWriter) error) bool {
	slot, _ := ctx.Value(localStreamKey{}).(*LocalStream)
	if slot == nil || serve == nil {
		return false
	}
	slot.mu.Lock()
	defer slot.mu.Unlock()
	if slot.opened || slot.serve != nil {
		return false
	}
	slot.ctx, slot.serve = ctx, serve
	return true
}

// Open starts this call's producer once. A nil response and nil error mean
// that the handler uses the socket protocol.
func (s *LocalStream) Open(r *http.Request) (*http.Response, error) {
	s.mu.Lock()
	ctx, serve := s.ctx, s.serve
	s.opened = true
	s.ctx, s.serve = nil, nil
	s.mu.Unlock()
	if serve == nil {
		return nil, nil
	}
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	pr, pw := io.Pipe()
	// The op's context ends before the response body is read. Keep its
	// authenticated caller and cancel on a pre-header disconnect or a
	// timed-out drain, while allowing short reads to reach the price.
	producer, cancel := context.WithCancel(context.WithoutCancel(ctx))
	body := &localBody{reader: pr, bill: BillOf(r.Context()), head: make(chan streamHead, 1), cancel: cancel}
	sw := NewStreamWriter(pw)
	sw.local = body
	go func() {
		defer cancel()
		err := serve(producer, sw)
		if (err == nil || err == io.EOF) && body.trail == nil {
			err = io.ErrUnexpectedEOF
		}
		// The pipe close publishes the typed trailer to the reader at EOF.
		_ = pw.CloseWithError(err)
		close(body.head)
	}()
	select {
	case h, ok := <-body.head:
		if !ok {
			_, err := pr.Read(nil)
			_ = pr.Close()
			return nil, err
		}
		return streamHTTPResponse(r, h, body), nil
	case <-r.Context().Done():
		cancel()
		_ = pr.CloseWithError(r.Context().Err())
		return nil, r.Context().Err()
	}
}

// The pipe copies each delta straight into the consumer's read buffer.
// It applies backpressure without retaining a queue of tokens. Metadata
// stays typed throughout and never passes through a frame or JSON codec.
type localBody struct {
	reader *io.PipeReader
	head   chan streamHead
	trail  *streamTrail
	bill   *Bill
	settle sync.Once
	cancel context.CancelFunc
	done   atomic.Bool
	close  sync.Once
}

func (b *localBody) Read(p []byte) (int, error) {
	n, err := b.reader.Read(p)
	if err == io.EOF {
		b.settle.Do(func() { b.trail.apply(b.bill) })
	}
	if err != nil {
		b.done.Store(true)
	}
	return n, err
}

func (b *localBody) Close() error {
	// The client may stop at [DONE] before the provider reports its price.
	// Keep reading until the trailer arrives, with the same bound as the socket.
	var err error
	b.close.Do(func() {
		if !b.done.Load() {
			timer := time.AfterFunc(drainFor, func() {
				b.cancel()
				_ = b.reader.CloseWithError(context.DeadlineExceeded)
			})
			_, _ = io.Copy(io.Discard, b)
			timer.Stop()
		}
		err = b.reader.Close()
	})
	return err
}

func (t *streamTrail) apply(b *Bill) {
	if t.Covered {
		b.Cover()
	} else if t.Billed != nil {
		b.Tell(*t.Billed)
		if t.Cash {
			b.SetCash()
		}
	}
}

// Interrupt unblocks a producer when its request is cancelled.
func (s *StreamWriter) Interrupt() {
	switch w := s.w.(type) {
	case *io.PipeWriter:
		_ = w.CloseWithError(context.Canceled)
	case interface{ SetWriteDeadline(time.Time) error }:
		_ = w.SetWriteDeadline(time.Now())
	}
}
