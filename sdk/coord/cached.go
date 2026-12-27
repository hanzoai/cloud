package coord

import (
	"context"
	"encoding/json"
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

	mu   sync.Mutex
	keys map[string]*keyed[T]
}

// keyed is one key: the answer in hand and the read under way.
type keyed[T any] struct {
	has    bool
	kept   kept[T]
	due    bool // Expire asked for a new read, which the next reader waits for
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
	shared := Default().Values("cached:" + c.Name)
	got, ok := c.ask(ctx, shared, key)
	c.mu.Lock()
	due := s.due
	c.mu.Unlock()
	var err error
	if !ok || due || time.Since(got.At) >= c.Fresh {
		var v T
		if v, err = guard(ctx, read); err == nil {
			got, ok = kept[T]{At: time.Now(), Val: v}, true
			c.tell(ctx, shared, key, got)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	defer close(f.done)
	s.flight, s.due, s.err, s.failed = nil, false, err, time.Time{}
	if err != nil {
		s.failed = time.Now()
	}
	// A failed read still leaves what another pod kept, when that is newer.
	if ok && (!s.has || got.At.After(s.kept.At)) {
		s.has, s.kept = true, got
	}
	if s.has && time.Since(s.kept.At) < c.Keep {
		f.val = s.kept.Val
		return
	}
	f.err = err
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

// Reset forgets what this process holds. The KV keeps its own.
func (c *Cached[T]) Reset() {
	c.mu.Lock()
	c.keys = nil
	c.mu.Unlock()
}

// Expire makes every answer this process holds due: the next reader waits for a new
// read, and gets the answer in hand if that fails.
func (c *Cached[T]) Expire() {
	c.mu.Lock()
	for _, s := range c.keys {
		s.due, s.failed, s.err = true, time.Time{}, nil
	}
	c.mu.Unlock()
}
