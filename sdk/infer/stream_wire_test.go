// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package infer

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"testing"
	"testing/iotest"
)

func requestWithBill(t *testing.T) (*http.Request, *Bill) {
	t.Helper()
	ctx, bill := WithBill(t.Context())
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://ai.plane/v1/chat/completions", nil)
	if err != nil {
		t.Fatal(err)
	}
	return r, bill
}

func TestStreamMetadataNegotiation(t *testing.T) {
	for _, tc := range []struct {
		name        string
		offer       uint32
		head, trail byte
	}{
		{"old consumer", 0, 'h', 't'}, {"unrecognized offer", 0xff, 'h', 't'}, {"native", StreamFormatZAP, 'H', 'T'},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var wire bytes.Buffer
			w := NewPlaneStreamWriter(&wire, tc.offer)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(201)
			want := bytes.Repeat([]byte("abc"), 111)
			if _, err := w.Write(want); err != nil {
				t.Fatal(err)
			}
			if err := w.EndBilled(0, true, true); err != nil {
				t.Fatal(err)
			}
			// Exercise the original decoder contract, including the exact old JSON.
			frames := bytes.NewReader(wire.Bytes())
			for i, kind := range []byte{tc.head, 'b', tc.trail} {
				var f frameHeader
				got, n, err := f.read(frames)
				if err != nil || got != kind {
					t.Fatalf("frame %d got %q: %v", i, got, err)
				}
				p := make([]byte, n)
				if _, err := io.ReadFull(frames, p); err != nil {
					t.Fatal(err)
				}
				switch kind {
				case 'H', 'T':
					if !bytes.HasPrefix(p, []byte("ZAP\x00")) {
						t.Fatal("missing ZAP message")
					}
				case 'h':
					if string(p) != "{\"status\":201,\"contentType\":\"text/event-stream\"}" {
						t.Fatalf("legacy header %s", p)
					}
				case 't':
					if string(p) != "{\"billed\":0,\"cash\":true}" {
						t.Fatalf("legacy trailer %s", p)
					}
				case 'b':
					if !bytes.Equal(want, p) {
						t.Fatal("body re-encoded")
					}
				}
			}
			if frames.Len() != 0 {
				t.Fatal("extra frame")
			}
			r, bill := requestWithBill(t)
			resp, err := StreamResponse(io.NopCloser(iotest.OneByteReader(&wire)), r)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != 201 || resp.Header.Get("Content-Type") != "text/event-stream" {
				t.Fatal("head mismatch")
			}
			if n, err := resp.Body.Read(nil); n != 0 || err != nil {
				t.Fatal("zero-length read", n, err)
			}
			p := make([]byte, 23)
			if _, err := io.ReadFull(resp.Body, p); err != nil || !bytes.Equal(p, want[:len(p)]) {
				t.Fatal("fragmented read", err)
			}
			if _, told := bill.Nanos(); told {
				t.Fatal("billed early")
			}
			for range 2 {
				if err := resp.Body.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if n, told := bill.Nanos(); !told || n != 0 || !bill.Cash() || bill.Covered() {
				t.Fatal("lost cash-only zero bill")
			}
		})
	}
}

func TestNativeStreamPrice(t *testing.T) {
	for _, tc := range []struct {
		name                string
		nanos               int64
		told, covered, cash bool
	}{
		{"covered", 0, false, true, false}, {"no charge", 0, false, false, false},
		{"free", 0, true, false, false}, {"priced", 4294967297, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var wire bytes.Buffer
			w := NewPlaneStreamWriter(&wire, StreamFormatZAP)
			var err error
			if tc.covered {
				err = w.EndCovered()
			} else {
				err = w.EndBilled(tc.nanos, tc.told, tc.cash)
			}
			if err != nil {
				t.Fatal(err)
			}
			r, bill := requestWithBill(t)
			resp, err := StreamResponse(io.NopCloser(&wire), r)
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if _, err := io.ReadAll(resp.Body); err != nil {
					t.Fatal(err)
				}
			}
			_ = resp.Body.Close()
			n, told := bill.Nanos()
			if n != tc.nanos || told != tc.told || bill.Covered() != tc.covered || bill.Cash() != tc.cash {
				t.Fatal("price or flags lost")
			}
		})
	}
}

func TestStreamInvalidFramesFailBeforeBilling(t *testing.T) {
	var valid bytes.Buffer
	sw := NewPlaneStreamWriter(&valid, StreamFormatZAP)
	sw.WriteHeader(200)
	price, _ := (&streamPrice{Told: true, Nanos: 9}).MarshalZAP()
	conflicting, _ := (&streamPrice{Told: true, Nanos: 9, Covered: true}).MarshalZAP()
	raw := func(kind byte, p []byte, n uint32) []byte {
		data := make([]byte, 5)
		binary.LittleEndian.PutUint32(data, n)
		data[4] = kind
		return append(data, p...)
	}
	for _, tc := range []struct {
		name string
		tail []byte
		cut  bool
	}{
		{"no trailer", nil, true},
		{"short header", []byte{1, 0}, true},
		{"short body", raw('b', []byte("12"), 7), true},
		{"truncated price", raw('T', price[:15], uint32(1+len(price))), true},
		{"missing type", raw('b', nil, 0), false},
		{"oversize body", raw('b', nil, maxFrame+1), false},
		{"oversize trailer", raw('T', nil, 65538), false},
		{"unknown kind", raw('?', nil, 1), false},
		{"mixed codecs", raw('t', []byte("{}"), 3), false},
		{"missing price fields", raw('T', price[:16], 17), false},
		{"conflicting price", raw('T', conflicting, uint32(len(conflicting)+1)), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, bill := requestWithBill(t)
			resp, err := StreamResponse(io.NopCloser(io.MultiReader(bytes.NewReader(valid.Bytes()), bytes.NewReader(tc.tail))), r)
			if err != nil {
				t.Fatal(err)
			}
			_, err = io.ReadAll(resp.Body)
			if err == nil || tc.cut && !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("invalid stream read: %v", err)
			}
			if _, again := resp.Body.Read(make([]byte, 1)); again != err {
				t.Fatalf("terminal error changed: %v, %v", err, again)
			}
			_ = resp.Body.Close()
			if _, told := bill.Nanos(); told || bill.Covered() || bill.Cash() {
				t.Fatal("invalid frame changed billing")
			}
		})
	}
}

func TestStreamBodyDoesNotWaitForFullFrame(t *testing.T) {
	var buf bytes.Buffer
	w := NewPlaneStreamWriter(&buf, StreamFormatZAP)
	w.WriteHeader(200)
	var h frameHeader
	if err := w.frame.write(&buf, 'b', nil); err != nil {
		t.Fatal(err)
	}
	// Only one byte of the largest valid frame is available. The first read
	// must return it immediately, without allocating a frame-sized buffer.
	binary.LittleEndian.PutUint32(h[:], maxFrame)
	h[4] = 'b'
	buf.Write(h[:])
	buf.WriteByte('x')
	r, _ := requestWithBill(t)
	resp, err := StreamResponse(io.NopCloser(&buf), r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var p [8]byte
	if n, err := resp.Body.Read(p[:]); err != nil || n != 1 || p[0] != 'x' {
		t.Fatalf("got %d, %v", n, err)
	}
	if _, err := resp.Body.Read(p[:]); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncation: %v", err)
	}
}
