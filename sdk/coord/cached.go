package coord

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"time"
)

const (
	// readFor bounds one read of a source. The read is shared, so it is not ended by
	// the reader who happened to start it.
	readFor = 45 * time.Second
	// retryAfter is how long a source that failed is not asked again.
	retryAfter = 10 * time.Second
	// askFor bounds one question to the KV: a cache that is slow is a miss.
	askFor = 250 * time.Millisecond
	// held is how many keys one process keeps in its own memory.
	held = 256
)

// Cached is one named set of answers that cost more to work out than to keep. Every
// pod of the deployment shares them through its KV, so a pod that has just started
// answers from what another read; a process alone keeps its own.
//
// An answer younger than Fresh is served as it is. An older one, up to Keep, is
// served at once while one read replaces it, so no reader waits on a source that has
// already answered. Past Keep the reader waits. A read that fails leaves the last
// good answer standing until Keep.
//
// T travels as JSON: a type with unexported state is not one to keep here. The key
// names everything the answer depends on; an answer that depends on who asked must
// name them in it, or not be kept.
type Cached[T any] struct {
	Name  string
	Fresh time.Duration
	Keep  time.Duration
	// Coord optionally binds a specific Coord instead of Default(); empty uses Default().
	Coord *Coord

	mu       sync.Mutex
	keys     map[string]*keyed[T]
	watched  *Coord
	watching bool
	cancel   func()
}

// keyed is one key: the answer in hand and the read under way.
type keyed[T any] struct {
	has    bool
	kept   kept[T]
	due    bool // Expire/Invalidate asked for a new read, which the next reader waits for
	epoch  uint64
	flight *flight[T]
	failed time.Time
	err    error
}

type flight[T any] struct {
	done chan struct{}
	val  T
	err  error
}

// kept is an answer and when its source gave it.
type kept[T any] struct {
	At  time.Time `json:"at"`
	Val T         `json:"val"`
}

// Get is the answer at key, from the cache or from read. Callers share the value
// and must not write to what it points at.
func (c *Cached[T]) Get(ctx context.Context, key string, read func(context.Context) (T, error)) (T, error) {
	cur := c.coord()
	c.ensureWatch(cur)
	c.mu.Lock()
	s := c.at(key)
	age := time.Since(s.kept.At)
	if s.has && !s.due && age < c.Fresh {
		defer c.mu.Unlock()
		return s.kept.Val, nil
	}
	usable := s.has && !s.due && age < c.Keep
	if s.flight == nil && time.Since(s.failed) < retryAfter {
		defer c.mu.Unlock()
		if usable {
			return s.kept.Val, nil
		}
		var none T
		return none, s.err
	}
	f := s.flight
	if f == nil {
		f = &flight[T]{done: make(chan struct{})}
		s.flight = f
		go c.fill(context.WithoutCancel(ctx), key, s, f, read)
	}
	val := s.kept.Val
	c.mu.Unlock()
	if usable {
		return val, nil
	}
	select {
	case <-f.done:
		return f.val, f.err
	case <-ctx.Done():
		var none T
		return none, ctx.Err()
	}
}

// at is key's, made when it has none. A process at its bound lets go of a key no
// read is filling; the KV still holds its answer.
func (c *Cached[T]) at(key string) *keyed[T] {
	if s := c.keys[key]; s != nil {
		return s
	}
	if c.keys == nil {
		c.keys = map[string]*keyed[T]{}
	}
	if len(c.keys) >= held {
		for k, s := range c.keys {
			if s.flight == nil {
				delete(c.keys, k)
				break
			}
		}
	}
	s := &keyed[T]{}
	c.keys[key] = s
	return s
}

// fill answers one flight: from the KV when another pod's answer there is fresh, and
// from the source otherwise.
func (c *Cached[T]) fill(ctx context.Context, key string, s *keyed[T], f *flight[T], read func(context.Context) (T, error)) {
	ctx, cancel := context.WithTimeout(ctx, readFor)
	defer cancel()
	shared := c.coord().Values("cached:" + c.Name)
	c.mu.Lock()
	due := s.due
	startEpoch := s.epoch
	c.mu.Unlock()
	var (
		got kept[T]
		ok  bool
	)
	if !due {
		got, ok = c.ask(ctx, shared, key)
	}
	var err error
	wroteKV := false
	if !ok || due || time.Since(got.At) >= c.Fresh {
		var v T
		if v, err = guard(ctx, read); err == nil {
			got, ok = kept[T]{At: time.Now(), Val: v}, true
			c.mu.Lock()
			invalidatedDuringRead := s.epoch != startEpoch
			c.mu.Unlock()
			if !invalidatedDuringRead {
				c.tell(ctx, shared, key, got)
				wroteKV = true
			}
		}
	}
	c.mu.Lock()
	invalidated := s.epoch != startEpoch
	s.flight = nil
	s.err = err
	if err != nil {
		s.failed = time.Now()
	} else {
		s.failed = time.Time{}
	}
	if invalidated {
		s.due = true
		c.mu.Unlock()
		if wroteKV && shared != nil {
			dctx, dcancel := context.WithTimeout(context.WithoutCancel(ctx), askFor)
			_ = shared.Delete(dctx, key)
			dcancel()
		}
		if err != nil {
			f.err = err
		} else {
			f.val = got.Val
		}
		close(f.done)
		return
	}
	s.due = false
	// A failed read still leaves what another pod kept, when that is newer.
	if ok && (!s.has || got.At.After(s.kept.At)) {
		s.has, s.kept = true, got
	}
	usable := s.has && time.Since(s.kept.At) < c.Keep
	keptVal := s.kept.Val
	c.mu.Unlock()
	if usable {
		f.val = keptVal
	} else {
		f.err = err
	}
	close(f.done)
}

// guard is one read whose panic is its failure: it runs on no request's goroutine,
// so nothing above it would catch one.
func guard[T any](ctx context.Context, read func(context.Context) (T, error)) (v T, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = &panicked{r}
		}
	}()
	return read(ctx)
}

func (c *Cached[T]) ask(ctx context.Context, shared *Values, key string) (kept[T], bool) {
	var k kept[T]
	if shared == nil {
		return k, false
	}
	ctx, cancel := context.WithTimeout(ctx, askFor)
	defer cancel()
	raw, ok, err := shared.Get(ctx, key)
	if err != nil || !ok || json.Unmarshal(raw, &k) != nil {
		return kept[T]{}, false
	}
	return k, true
}

func (c *Cached[T]) tell(ctx context.Context, shared *Values, key string, k kept[T]) {
	if shared == nil {
		return
	}
	raw, err := json.Marshal(k)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, askFor)
	defer cancel()
	_ = shared.Set(ctx, key, raw, c.Keep)
}

// Reset forgets what this process holds and stops any cross-pod invalidation subscription.
// The KV keeps its own values.
func (c *Cached[T]) Reset() {
	c.mu.Lock()
	c.keys = nil
	c.watched = nil
	c.watching = false
	cancel := c.cancel
	c.cancel = nil
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Expire makes every answer this process holds due: the next reader waits for a new
// read, and gets the answer in hand if that fails.
func (c *Cached[T]) Expire() {
	c.mu.Lock()
	for _, s := range c.keys {
		s.due, s.failed, s.err = true, time.Time{}, nil
		s.epoch++
	}
	c.mu.Unlock()
}

// Invalidate expires keys locally, removes them from the shared KV, and broadcasts an
// event-driven invalidation over coord.Bus so peer pods evict stale answers immediately.
// Passing no keys or "*" expires every key held across peers.
func (c *Cached[T]) Invalidate(ctx context.Context, keys ...string) {
	if ctx == nil {
		ctx = context.Background()
	}
	cur := c.coord()
	all := len(keys) == 0 || slices.Contains(keys, "*")
	if all {
		c.Expire()
	} else {
		for _, k := range keys {
			if k != "" {
				c.markDueLocal(k)
			}
		}
	}
	if shared := cur.Values("cached:" + c.Name); shared != nil {
		for _, k := range keys {
			if k == "" || k == "*" {
				continue
			}
			dctx, cancel := context.WithTimeout(ctx, askFor)
			_ = shared.Delete(dctx, k)
			cancel()
		}
	}
	if cur.Shared() && c.Name != "" {
		subj := c.Name + ".cache.inv"
		if all {
			_ = cur.Publish(subj, []byte("*"))
			return
		}
		for _, k := range keys {
			if k != "" {
				_ = cur.Publish(subj, []byte(k))
			}
		}
	}
}

func (c *Cached[T]) coord() *Coord {
	if c.Coord != nil {
		return c.Coord
	}
	return Default()
}

func (c *Cached[T]) ensureWatch(cur *Coord) {
	if c.Name == "" || cur == nil || !cur.Shared() {
		return
	}
	c.mu.Lock()
	if c.watched == cur || c.watching {
		c.mu.Unlock()
		return
	}
	c.watching = true
	oldCancel := c.cancel
	c.cancel = nil
	c.watched = nil
	c.mu.Unlock()

	if oldCancel != nil {
		oldCancel()
	}
	cancel := cur.Subscribe(c.Name+".cache.inv", func(_ string, payload []byte) {
		c.markDueLocal(string(payload))
	}, func() {
		c.Expire()
	})

	c.mu.Lock()
	if c.watching {
		c.watched = cur
		c.cancel = cancel
		c.watching = false
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	cancel()
}

func (c *Cached[T]) markDueLocal(key string) {
	if key == "" || key == "*" {
		c.Expire()
		return
	}
	c.mu.Lock()
	if s := c.keys[key]; s != nil {
		s.due, s.failed, s.err = true, time.Time{}, nil
		s.epoch++
	}
	c.mu.Unlock()
}
