package objects

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"hanzo.ai/cloud/internal/sqltest"
)

type repackFailure struct {
	Blobs
	prefix string
	cause  error
	calls  atomic.Int32
}

func (b *repackFailure) Put(ctx context.Context, key string, r io.Reader, n int64) error {
	if strings.HasPrefix(key, b.prefix) {
		b.calls.Add(1)
		return b.cause
	}
	return b.Blobs.Put(ctx, key, r, n)
}

func seedRepack(t *testing.T, s *Store, id string) {
	t.Helper()
	ctx := context.Background()
	if err := s.Create(ctx, id, "main"); err != nil {
		t.Fatal(err)
	}
	dir := workdir(t)
	first := commitFile(t, dir, "a", []byte("first\n"), "first")
	second := commitFile(t, dir, "b", []byte("second\n"), "second")
	if err := push(ctx, s, id, packOf(t, dir, first), first, plumbing.ZeroHash); err != nil {
		t.Fatal(err)
	}
	if err := push(ctx, s, id, packOf(t, dir, second, first), second, first); err != nil {
		t.Fatal(err)
	}
}

func TestRepackRetryAcrossOwners(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, open sqltest.Open) {
		ctx := context.Background()
		s, mem := storeWith(t, open, NewMemory())
		now := time.Now()
		s.now = func() time.Time { return now }
		seedRepack(t, s, "a")
		seedRepack(t, s, "b")
		failure := &repackFailure{Blobs: mem, prefix: s.repoPrefix("a"), cause: errors.New("failed upload")}
		s.blobs = failure
		// A pause still collects expired objects and must leave the merge due.
		if _, err := s.CollectDue(ctx); err != nil || failure.calls.Load() != 0 {
			t.Fatalf("paused collection: %v", err)
		}
		if _, err := s.db.ExecContext(ctx, `INSERT INTO doomed (key,after) VALUES ($1,$2)`, "expired.pack", now.Unix()); err != nil {
			t.Fatal(err)
		}
		n, gc, err := s.Maintain(ctx)
		if !errors.Is(err, failure.cause) || n != 0 || gc != 1 || failure.calls.Load() != 1 {
			t.Fatalf("failure pass: merges=%d gc=%d attempts=%d error=%v", n, gc, failure.calls.Load(), err)
		}
		var delay, retry int64
		if err := s.db.QueryRowContext(ctx, "SELECT delay_s, retry_at FROM repack_retry WHERE repo = $1", "a").Scan(&delay, &retry); err != nil {
			t.Fatal(err)
		}
		if delay != 1800 || retry != now.Add(30*time.Minute).Unix() {
			t.Fatalf("first retry persisted with delay=%d deadline=%d", delay, retry)
		}
		// Another owner only has the org database and bucket, not the previous
		// scheduler's process memory. Simulate an already-selected candidate.
		other := *s
		now = now.Add(11 * time.Minute)
		if n, err := other.repackDue(ctx, "a"); n != 0 || err != nil {
			t.Fatalf("stale candidate: %d %v", n, err)
		}
		if n, _, err := other.Maintain(ctx); err != nil || n != 1 || failure.calls.Load() != 1 {
			t.Fatalf("other repo: %d %v", n, err)
		}
		now = now.Add(19 * time.Minute)
		if _, _, err := other.Maintain(ctx); !errors.Is(err, failure.cause) || failure.calls.Load() != 2 {
			t.Fatalf("first retry: %v", err)
		}
		now = now.Add(time.Hour - time.Second)
		if _, _, err := s.Maintain(ctx); err != nil || failure.calls.Load() != 2 {
			t.Fatalf("premature retry: %v", err)
		}
		now = now.Add(time.Second)
		s.blobs = mem
		if n, _, err := s.Maintain(ctx); err != nil || n != 1 {
			t.Fatalf("recovery: %d %v", n, err)
		}
		var count int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM repack_retry WHERE repo = $1`, "a").Scan(&count); err != nil || count != 0 {
			t.Fatalf("retry after recovery: %d %v", count, err)
		}
	})
}

func TestRepackDelayCap(t *testing.T) {
	var d time.Duration
	for _, minutes := range []time.Duration{30, 60, 120, 240, 360, 360} {
		if d = repackDelay(d); d != minutes*time.Minute {
			t.Fatalf("got %s, want %d minutes", d, minutes)
		}
	}
}
