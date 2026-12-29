// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package infer

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"
)

func localRequest(tb testing.TB, serve func(*StreamWriter) error) (*http.Response, *Bill, error) {
	tb.Helper()
	ctx, bill := WithBill(tb.Context())
	ctx, slot := WithLocalStream(ctx)
	produce := func(_ context.Context, w *StreamWriter) error { return serve(w) }
	if !OfferLocalStream(ctx, produce) || OfferLocalStream(ctx, produce) {
		tb.Fatal("expected one local producer")
	}
	r, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://ai.plane/v1/chat/completions", nil)
	resp, err := slot.Open(r)
	if again, e := slot.Open(r); again != nil || e != nil || OfferLocalStream(ctx, produce) {
		tb.Fatal("reply slot reused")
	}
	return resp, bill, err
}

func TestLocalStreamEarlyClose(t *testing.T) {
	first := make(chan struct{})
	after := make(chan struct{})
	resp, bill, err := localRequest(t, func(sw *StreamWriter) error {
		sw.Header().Set("Content-Type", "text/event-stream")
		sw.WriteHeader(http.StatusCreated)
		if _, err := sw.Write([]byte("first")); err != nil {
			return err
		}
		<-first
		if _, err := sw.Write([]byte("last")); err != nil {
			return err
		}
		close(after)
		return sw.EndBilled(91, true, true)
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 201 || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatal("wrong response metadata")
	}
	var b [5]byte
	if _, err := io.ReadFull(resp.Body, b[:]); err != nil || string(b[:]) != "first" {
		t.Fatal("missing first delta", err)
	}
	if _, told := bill.Nanos(); told {
		t.Fatal("billed before end")
	}
	close(first)
	for range 2 {
		if err := resp.Body.Close(); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-after:
	default:
		t.Fatal("left writer blocked")
	}
	if n, told := bill.Nanos(); n != 91 || !told || !bill.Cash() || bill.Covered() {
		t.Fatal("incorrect settlement")
	}
}

func TestLocalStreamTerminalStates(t *testing.T) {
	for _, tc := range []struct {
		name          string
		end           func(*StreamWriter) error
		status        int
		covered, told bool
		wantErr       error
	}{
		{"covered", func(w *StreamWriter) error { return w.EndCovered() }, 200, true, false, nil},
		{"free", func(w *StreamWriter) error { return w.End(0, true) }, 200, false, true, nil},
		{"refused", func(w *StreamWriter) error { return w.End(0, false) }, 402, false, false, nil},
		{"missing-trailer", func(*StreamWriter) error { return nil }, 200, false, false, io.ErrUnexpectedEOF},
		{"abrupt-eof", func(*StreamWriter) error { return io.EOF }, 200, false, false, io.ErrUnexpectedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, bill, err := localRequest(t, func(w *StreamWriter) error {
				w.WriteHeader(tc.status)
				if _, e := w.Write([]byte("answer")); e != nil {
					return e
				}
				return tc.end(w)
			})
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(resp.Body)
			if resp.StatusCode != tc.status || string(body) != "answer" || !errors.Is(err, tc.wantErr) {
				t.Fatalf("status %d, body %q, error %v", resp.StatusCode, body, err)
			}
			_ = resp.Body.Close()
			if n, told := bill.Nanos(); n != 0 || told != tc.told || bill.Covered() != tc.covered || bill.Cash() {
				t.Fatal("billing flags changed")
			}
		})
	}
}

func TestLocalStreamFailureBeforeHeader(t *testing.T) {
	refused := errors.New("not admitted")
	r, _, err := localRequest(t, func(*StreamWriter) error { return refused })
	if r != nil || !errors.Is(err, refused) {
		t.Fatalf("response %v, error %v", r, err)
	}
	if OfferLocalStream(context.Background(), func(context.Context, *StreamWriter) error { return nil }) {
		t.Fatal("accepted an unsolicited direct reply")
	}
}

func TestLocalStreamBlockedWriteInterrupted(t *testing.T) {
	done := make(chan error, 1)
	resp, _, err := localRequest(t, func(w *StreamWriter) error {
		w.WriteHeader(200)
		go w.Interrupt()
		_, err := w.Write([]byte("x"))
		done <- err
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-done:
		if e == nil {
			t.Fatal("blocked write succeeded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("producer stuck")
	}
	_ = resp.Body.Close()
}

// Compare the same payload, same reader and billing trailer. Unix includes
// the single-use listener and dial made by ai_chat_stream for a remote peer.
func BenchmarkPlaneStream(b *testing.B) {
	delta := bytes.Repeat([]byte("x"), 256)
	serve := func(w *StreamWriter) error {
		w.Header().Set("Content-Type", "text/event-stream")
		for range 128 {
			if _, err := w.Write(delta); err != nil {
				return err
			}
		}
		return w.EndBilled(17, true, true)
	}
	for _, mode := range []string{"Unix", "UnixZAP", "Direct"} {
		b.Run(mode, func(b *testing.B) {
			path := filepath.Join(b.TempDir(), "s")
			b.ReportAllocs()
			b.SetBytes(int64(128 * len(delta)))
			for b.Loop() {
				ctx, bill := WithBill(b.Context())
				r, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://ai.plane/v1/chat/completions", nil)
				var resp *http.Response
				var err error
				if mode == "Direct" {
					c, slot := WithLocalStream(ctx)
					if !OfferLocalStream(c, func(_ context.Context, w *StreamWriter) error { return serve(w) }) {
						b.Fatal("no local consumer")
					}
					resp, err = slot.Open(r)
				} else {
					ln, e := net.Listen("unix", path)
					if e != nil {
						b.Fatal(e)
					}
					go func() {
						conn, e := ln.Accept()
						_ = ln.Close()
						if e != nil {
							return
						}
						defer conn.Close()
						var format uint32
						if mode == "UnixZAP" {
							format = StreamFormatZAP
						}
						_ = serve(NewPlaneStreamWriter(conn, format))
					}()
					c, e := net.Dial("unix", path)
					if e != nil {
						_ = ln.Close()
						b.Fatal(e)
					}
					resp, err = StreamResponse(c, r)
				}
				if err != nil {
					b.Fatal(err)
				}
				n, err := io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				paid, told := bill.Nanos()
				if err != nil || n != 128*256 || !told || paid != 17 || !bill.Cash() {
					b.Fatalf("read %d bytes, paid %d, error %v", n, paid, err)
				}
			}
		})
	}
}

func TestLocalStreamCancelBeforeHeader(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://ai.plane/v1/chat/completions", nil)
	c, slot := WithLocalStream(ctx)
	stopped := make(chan struct{})
	if !OfferLocalStream(c, func(producer context.Context, _ *StreamWriter) error {
		defer close(stopped)
		cancel()
		<-producer.Done()
		return producer.Err()
	}) {
		t.Fatal("no producer")
	}
	if resp, err := slot.Open(r); resp != nil || !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled request returned", resp, err)
	}
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("producer outlived cancelled open")
	}
}

func TestLocalStreamAlreadyCancelledDoesNotBuy(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c, slot := WithLocalStream(ctx)
	if !OfferLocalStream(c, func(context.Context, *StreamWriter) error {
		t.Error("started cancelled request")
		return nil
	}) {
		t.Fatal("no producer")
	}
	r, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://ai.plane/v1/chat/completions", nil)
	if resp, err := slot.Open(r); resp != nil || !errors.Is(err, context.Canceled) {
		t.Fatal(resp, err)
	}
}
