// Copyright (c) 2026 Hanzo AI Inc.

package s3

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"testing"
	"testing/iotest"

	"hanzo.ai/cloud/sdk/object"
)

// counting is n bytes that differ from piece to piece, made as they are read.
type counting struct{ at, n int64 }

func (c *counting) Read(p []byte) (int, error) {
	if c.at == c.n {
		return 0, io.EOF
	}
	p = p[:min(int64(len(p)), c.n-c.at)]
	for i := range p {
		x := uint64(c.at+int64(i)) * 0x9E3779B97F4A7C15
		p[i] = byte(x >> 56)
	}
	c.at += int64(len(p))
	return len(p), nil
}

// large is a store with a bucket, and what its server holds.
func large(t *testing.T) (*zapStore, *memObjectStore) {
	t.Helper()
	mem := newMemObjectStore()
	zs, _ := over(t, mem)
	if err := zs.Ensure(context.Background(), "big"); err != nil {
		t.Fatal(err)
	}
	return zs, mem
}

func sum(t *testing.T, r io.Reader) (string, int64) {
	t.Helper()
	h := sha256.New()
	n, err := io.Copy(h, r)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return string(h.Sum(nil)), n
}

// An object larger than one message goes in and comes back whole, with its length
// known or not, and copies.
func TestAnObjectLargerThanOneMessage(t *testing.T) {
	zs, mem := large(t)
	ctx := context.Background()
	const size = 80<<20 + 12345
	want, _ := sum(t, &counting{n: size})
	for name, given := range map[string]int64{"known": size, "unknown": -1} {
		in, err := zs.Put(ctx, "big", name, &counting{n: size}, given, object.Put{ContentType: "a/b", CacheControl: "no-store", Meta: map[string]string{"who": "me"}})
		if err != nil || in.Size != size {
			t.Fatalf("%s: Put = %+v, %v", name, in, err)
		}
	}
	if _, err := zs.Copy(ctx, object.Ref{Bucket: "big", Key: "copy"}, object.Ref{Bucket: "big", Key: "known"}, object.Copy{}); err != nil {
		t.Fatalf("Copy: %v", err)
	}
	for _, name := range []string{"known", "unknown", "copy"} {
		body, err := zs.Open(ctx, "big", name, object.Get{})
		if err != nil {
			t.Fatalf("%s: Open: %v", name, err)
		}
		if got, n := sum(t, body); got != want || n != size {
			t.Fatalf("%s: came back as %d bytes, same content %v", name, n, got == want)
		}
		if i := body.Info; i.Size != size || i.ContentType != "a/b" || i.CacheControl != "no-store" || i.Meta["who"] != "me" {
			t.Fatalf("%s: Info = %+v", name, i)
		}
	}
	if len(mem.uploads) != 0 {
		t.Fatal("an upload was left open")
	}
}

// A range is the bytes asked for, wherever the pieces end.
func TestARangeAcrossPieces(t *testing.T) {
	zs, _ := large(t)
	ctx := context.Background()
	const size = 3*piece + 7
	if _, err := zs.Put(ctx, "big", "k", &counting{n: size}, size, object.Put{}); err != nil {
		t.Fatal(err)
	}
	for _, r := range [][2]int64{{0, 0}, {5, piece + 5}, {piece - 1, piece}, {piece, 2*piece - 1}, {piece, 2 * piece}, {3, size - 1}, {3, size + 100}, {size - 1, size - 1}} {
		body, err := zs.Open(ctx, "big", "k", object.Get{Ranged: true, First: r[0], Last: r[1]})
		if err != nil {
			t.Fatalf("%v: %v", r, err)
		}
		last := min(r[1], size-1)
		want, _ := sum(t, io.LimitReader(&counting{at: r[0], n: size}, last-r[0]+1))
		if got, n := sum(t, body); got != want || n != last-r[0]+1 || body.Info.Size != n {
			t.Fatalf("%v: %d bytes, Info.Size %d, same content %v", r, n, body.Info.Size, got == want)
		}
	}
	body, err := zs.Open(ctx, "big", "k", object.Get{Ranged: true, First: 9, Last: -1})
	if err != nil {
		t.Fatal(err)
	}
	if _, n := sum(t, body); n != size-9 {
		t.Fatalf("to the end: %d bytes", n)
	}
}

// Bodies around the size of a piece, and an empty one.
func TestTheEdgesOfAPiece(t *testing.T) {
	zs, _ := large(t)
	ctx := context.Background()
	for _, size := range []int64{0, 1, piece - 1, piece, piece + 1, 2 * piece, 2*piece + 1} {
		for _, given := range []int64{size, -1} {
			if _, err := zs.Put(ctx, "big", "k", iotest.DataErrReader(&counting{n: size}), given, object.Put{}); err != nil {
				t.Fatalf("%d (%d): Put: %v", size, given, err)
			}
			body, err := zs.Open(ctx, "big", "k", object.Get{})
			if err != nil {
				t.Fatalf("%d (%d): Open: %v", size, given, err)
			}
			want, _ := sum(t, &counting{n: size})
			if got, n := sum(t, body); got != want || n != size {
				t.Fatalf("%d (%d): came back as %d bytes", size, given, n)
			}
		}
	}
}

// A body that breaks off is an error, and what was stored before stays.
func TestABodyThatBreaksOffStoresNothing(t *testing.T) {
	zs, mem := large(t)
	ctx := context.Background()
	if _, err := zs.Put(ctx, "big", "k", bytes.NewReader([]byte("before")), 6, object.Put{}); err != nil {
		t.Fatal(err)
	}
	broken := func(n int64) io.Reader { return io.MultiReader(&counting{n: n}, iotest.ErrReader(io.ErrUnexpectedEOF)) }
	for name, c := range map[string]struct {
		body io.Reader
		size int64
	}{
		"small, cut":              {broken(10), 100},
		"small, short":            {&counting{n: 10}, 100},
		"small, cut, unknown":     {broken(10), -1},
		"large, cut":              {broken(piece + 10), 3 * piece},
		"large, short":            {&counting{n: piece + 10}, 3 * piece},
		"large, cut, unknown":     {broken(2*piece + 10), -1},
		"large, declared, little": {&counting{n: 10}, 3 * piece},
	} {
		if _, err := zs.Put(ctx, "big", "k", c.body, c.size, object.Put{}); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("%s: Put = %v, want an unexpected end", name, err)
		}
	}
	body, err := zs.Open(ctx, "big", "k", object.Get{})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := io.ReadAll(body); string(got) != "before" {
		t.Fatalf("the object is now %d bytes", len(got))
	}
	if len(mem.uploads) != 0 {
		t.Fatalf("%d uploads left open", len(mem.uploads))
	}
}

// A conditional write is one message. One that does not fit is refused before
// anything is sent.
func TestAConditionalWriteTooLargeIsRefused(t *testing.T) {
	zs, _ := large(t)
	ctx := context.Background()
	if _, err := zs.Put(ctx, "big", "k", &counting{n: 2 * piece}, 2*piece, object.Put{IfAbsent: true}); err != nil {
		t.Fatalf("one that fits: %v", err)
	}
	if _, err := zs.Put(ctx, "big", "l", &counting{n: most + 1}, most+1, object.Put{IfAbsent: true}); !object.Refused(err) {
		t.Fatalf("Put = %v, want a refusal", err)
	}
	if _, err := zs.Stat(ctx, "big", "l"); !object.Absent(err) {
		t.Fatalf("Stat = %v, want none", err)
	}
}

// The pieces of one read are of one object: replaced in between, the read fails.
func TestAnObjectReplacedWhileItIsRead(t *testing.T) {
	zs, _ := large(t)
	ctx := context.Background()
	if _, err := zs.Put(ctx, "big", "k", &counting{n: 2 * piece}, 2*piece, object.Put{}); err != nil {
		t.Fatal(err)
	}
	body, err := zs.Open(ctx, "big", "k", object.Get{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zs.Put(ctx, "big", "k", &counting{at: 1, n: 2*piece + 1}, 2*piece, object.Put{}); err != nil {
		t.Fatal(err)
	}
	if n, err := io.Copy(io.Discard, body); !errors.Is(err, object.ErrConflict) || n != piece {
		t.Fatalf("read %d bytes, %v; want one piece and a conflict", n, err)
	}
}
