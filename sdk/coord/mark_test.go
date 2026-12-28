package coord

import (
	"context"
	"testing"
	"time"
)

// A point lookup must never ask a capable backend for every mark.
type pointMarks struct{ *mem }

func (pointMarks) Members(context.Context, string, time.Duration) ([]Record, error) {
	panic("unexpected set read")
}

func TestHasMark(t *testing.T) {
	m := NewMemory()
	a, b := m.Pod("a"), m.Pod("b")
	b.b = pointMarks{m.b}
	ctx := t.Context()
	a.Mark(ctx, "done", "linux/1", time.Minute)
	for _, tc := range []struct {
		id   string
		ttl  time.Duration
		want bool
	}{{"linux/1", time.Minute, true}, {"linux/2", time.Minute, false}, {"linux/1", time.Second, false}} {
		if ok, err := b.HasMark(ctx, "done", tc.id, tc.ttl); ok != tc.want || err != nil {
			t.Fatalf("mark %s at %s: %v, %v", tc.id, tc.ttl, ok, err)
		}
	}
	set := a.Key("mark", "done")
	for _, tc := range []struct {
		id string
		at time.Time
	}{
		{"old", time.Now().Add(-time.Minute - b.Skew())},
		{"future", time.Now().Add(b.Skew() + time.Minute)},
		{"wrong-set", time.Now()},
	} {
		r := Record{ID: tc.id, At: tc.at.UnixMilli(), Instance: a.instance}
		sign := set
		if tc.id == "wrong-set" {
			sign = a.Key("mark", "other")
		}
		r.Sig = a.seal(sign, r)
		_, _ = m.b.Join(ctx, set, r, time.Minute, true)
		if ok, err := b.HasMark(ctx, "done", tc.id, time.Minute); ok || err != nil {
			t.Errorf("accepted %s mark", tc.id)
		}
	}
}

func TestPointMarksReclaimExpiredIDs(t *testing.T) {
	m := NewMemory()
	a := m.Pod("a")
	ctx := t.Context()
	a.Mark(ctx, "done", "keep", time.Minute)
	a.Mark(ctx, "done", "gone", -time.Second)
	a.Mark(ctx, "done", "keep", time.Hour)
	if len(m.b.expiry) != 1 || len(m.b.live[a.Key("mark", "done")]) != 1 {
		t.Fatal("expired or renewed mark retained an extra entry")
	}
	a.Mark(ctx, "done", "keep", -time.Second)
	if ok, err := a.HasMark(ctx, "done", "keep", time.Minute); ok || err != nil || len(m.b.expiry) != 0 || len(m.b.live) != 0 {
		t.Fatal("expired mark survived point lookup")
	}
}

// A mark one pod puts is read on every pod, stamped when it was put, and lapses
// with its ttl; an entry nobody holding the master signed names nothing.
func TestAMarkIsReadOnEveryPod(t *testing.T) {
	m := NewMemory()
	a, b := m.Pod("cloud-0"), m.Pod("cloud-1")
	ctx := context.Background()
	before := time.Now().Add(-time.Millisecond)
	a.Mark(ctx, "waiting", "amd64/lux", time.Minute)
	got := b.Marked(ctx, "waiting", time.Minute)
	if at, ok := got["amd64/lux"]; !ok || at.Before(before) {
		t.Fatalf("cloud-1 reads %v, want amd64/lux marked just now", got)
	}
	_, _ = m.b.Join(ctx, a.Key("mark", "waiting"), Record{ID: "amd64/planted", At: time.Now().UnixMilli(), Sig: "forged"}, time.Minute, true)
	a.Mark(ctx, "waiting", "arm64/zoo", 50*time.Millisecond)
	time.Sleep(80 * time.Millisecond)
	got = b.Marked(ctx, "waiting", time.Minute)
	if len(got) != 1 || got["amd64/lux"].IsZero() {
		t.Fatalf("after one mark lapsed and one was planted: %v, want amd64/lux alone", got)
	}
}

// A mark is signed with a key of its own over its set: a pod's live record
// copied into a mark set, or a mark copied into another set, names nothing.
func TestAMarkNamesNothingOutsideItsSet(t *testing.T) {
	m := NewMemory()
	a, b := m.Pod("cloud-0"), m.Pod("cloud-1")
	ctx := context.Background()
	a.Mark(ctx, "waiting", "amd64/lux", time.Minute)
	rs, err := m.b.Members(ctx, a.Key("mark", "waiting"), time.Minute)
	if err != nil || len(rs) != 1 {
		t.Fatalf("mark set: %v %v", rs, err)
	}
	if _, err := m.b.Join(ctx, a.Key("mark", "other"), rs[0], time.Minute, true); err != nil {
		t.Fatal(err)
	}
	if _, err := m.b.Join(ctx, a.Key("mark", "waiting"), a.record(), time.Minute, true); err != nil {
		t.Fatal(err)
	}
	if got := b.Marked(ctx, "other", time.Minute); len(got) != 0 {
		t.Fatalf("a mark copied into another set: %v, want nothing", got)
	}
	if got := b.Marked(ctx, "waiting", time.Minute); len(got) != 1 || got["amd64/lux"].IsZero() {
		t.Fatalf("a live record copied into a mark set: %v, want amd64/lux alone", got)
	}
}

// A KV that cannot be asked leaves a pod its own marks.
func TestMarksFallBackToThePodsOwn(t *testing.T) {
	c := over(down{ErrUnavailable}, newMem(), true, Config{Periods: fast, Self: Member{ID: "cloud-0"}, Secret: secret})
	ctx := context.Background()
	c.Mark(ctx, "waiting", "/acme", time.Minute)
	if ok, err := c.HasMark(ctx, "waiting", "/acme", time.Minute); !ok || err != nil {
		t.Fatal("missing local mark during shared outage")
	}
	if ok, err := c.HasMark(ctx, "waiting", "/other", time.Minute); ok || err != ErrUnavailable {
		t.Fatal("an unavailable shared mark cannot be assumed absent")
	}
	if got := c.Marked(ctx, "waiting", time.Minute); got["/acme"].IsZero() {
		t.Fatalf("with the KV down: %v, want this pod's /acme", got)
	}
}

// A fenced loop runs only on the holder of its lease. A deployment that declares
// no writers, whose store then fails, runs it nowhere: neither process takes the
// store's silence for proof it is the only one. A loop not fenced runs there as
// it always has, alone on each.
func TestAFencedLoopNeverRunsAlone(t *testing.T) {
	Fence("fenced")
	st := newCAS()
	a := podOf(t, newMem(), "cloud-dgx", true, st, 0)
	b := podOf(t, newMem(), "cloud-evo", true, st, 0)
	ctx := context.Background()
	held := func(name string) (bool, bool) {
		return a.Lead(name).Hold(ctx) == nil, b.Lead(name).Hold(ctx) == nil
	}
	eventually(t, 2*time.Second, "nobody held either loop", func() bool {
		x, y := held("fenced")
		u, v := held("plain")
		return (x || y) && (u || v)
	})
	st.fail(true)
	time.Sleep(term + 2*staleAfter())
	if x, y := held("fenced"); x || y {
		t.Fatalf("store down %v: the fenced loop is held on cloud-dgx=%v cloud-evo=%v, want neither", term+2*staleAfter(), x, y)
	}
	if u, v := held("plain"); !u || !v {
		t.Fatalf("store down: the loop not fenced is held on cloud-dgx=%v cloud-evo=%v, want both (the one-writer formality)", u, v)
	}
	st.fail(false)
	eventually(t, 2*staleAfter()+time.Second, "the fenced loop never came back with the store", func() bool {
		x, y := held("fenced")
		return x != y
	})
}
