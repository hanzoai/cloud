package coord

import (
	"context"
	"crypto/hmac"
	"time"
)

// A mark is an id one process puts in a named set for a while, which every process
// of the deployment reads: what one pod saw that the pod acting on it must know.
// A mark lapses unless it is put again. It is signed as the live set is, so an
// entry nobody holding the deployment's master put there names nothing. A KV that
// cannot be asked answers this process's own marks.

// Mark puts id in the set named name for ttl, stamped now.
func (c *Coord) Mark(ctx context.Context, name, id string, ttl time.Duration) {
	set := c.Key("mark", name)
	r := Record{ID: id, Instance: c.instance, At: time.Now().UnixMilli()}
	r.Sig = c.sign(r)
	if _, err := c.b.Join(ctx, set, r, ttl, true); err != nil {
		c.log.warn("mark", "coord: the shared marks are not answering; marking in this process", "set", name, "err", err)
		_, _ = c.local.Join(ctx, set, r, ttl, true)
	}
}

// Marked is every id in the set named name that was marked within ttl of now,
// with when it was marked.
func (c *Coord) Marked(ctx context.Context, name string, ttl time.Duration) map[string]time.Time {
	set := c.Key("mark", name)
	rs, err := c.b.Members(ctx, set, ttl)
	if err != nil {
		c.log.warn("marked", "coord: the shared marks are not answering; reading this process's", "set", name, "err", err)
		rs, _ = c.local.Members(ctx, set, ttl)
	}
	now := time.Now()
	out := map[string]time.Time{}
	for _, r := range rs {
		at := time.UnixMilli(r.At)
		if !hmac.Equal([]byte(r.Sig), []byte(c.sign(r))) || now.Sub(at) >= ttl+c.p.Skew || at.Sub(now) > c.p.Skew {
			continue
		}
		if at.After(out[r.ID]) {
			out[r.ID] = at
		}
	}
	return out
}
