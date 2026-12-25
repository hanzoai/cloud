package datastore

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"hanzo.ai/cloud/internal/driver/pq"
	"hanzo.ai/cloud/sdk/audit"
)

// stretch is n records from position from, the first of them made at at.
func stretch(from uint64, n int, at time.Time) audit.Batch {
	b := audit.Batch{Token: fmt.Sprintf("audit:%d-%d", from, from+uint64(n)), Tries: 1, First: time.Now()}
	for i := range n {
		seq := from + uint64(i)
		r := audit.Record{Seq: seq, Time: at.Add(time.Duration(i)*time.Millisecond + 123456), Action: "kv.write", Hash: fmt.Sprintf("%064x", seq)}
		// Two people's records, so the table's order is not the chain's.
		r.Actor.Org = []string{"zoo", "acme"}[i%2]
		b.Records = append(b.Records, r)
	}
	return b
}

func onServer(w *warehouse) *mirror { return &mirror{conn: w.conn, table: "hanzo.audit_log"} }

// replicatedLog makes the audit table on every server as production has it, a copy of
// one table on each.
func replicatedLog(t *testing.T, servers []*warehouse) {
	t.Helper()
	ctx := context.Background()
	for _, w := range servers {
		if err := w.conn.Exec(ctx, "CREATE DATABASE hanzo"); err != nil {
			t.Fatal(err)
		}
		plain := &mirror{conn: w.conn, table: "hanzo.plain"}
		if err := plain.ensureTable(ctx); err != nil {
			t.Fatal(err)
		}
		if err := w.conn.Exec(ctx, "CREATE TABLE hanzo.audit_log AS hanzo.plain ENGINE = ReplicatedMergeTree('/t/audit_log', '{replica}') PARTITION BY toYYYYMM(ts) ORDER BY (actor_org, ts, seq)"); err != nil {
			t.Fatal(err)
		}
	}
}

// holds asks one server how many rows its copy has and how many positions.
func holds(t *testing.T, w *warehouse, table string) (rows, seqs uint64) {
	t.Helper()
	if err := w.conn.QueryRow(context.Background(), "SELECT count(), uniqExact(seq) FROM "+table).Scan(&rows, &seqs); err != nil {
		t.Fatal(err)
	}
	return rows, seqs
}

func want(t *testing.T, w *warehouse, table string, n uint64) {
	t.Helper()
	if rows, seqs := holds(t, w, table); rows != n || seqs != n {
		t.Fatalf("%s holds %d rows of %d positions, want %d", table, rows, seqs, n)
	}
}

// A batch sent again is stored once: by its token while the table remembers it, by
// asking the copies after that, and on the other server as well as on the first.
func TestMirrorStoresABatchOnce(t *testing.T) {
	servers := warehouses(t, 2)
	replicatedLog(t, servers)
	one, other := onServer(servers[0]), onServer(servers[1])
	ctx := context.Background()
	now := time.Now()

	b := stretch(0, 100, now)
	if err := one.Store(ctx, b); err != nil {
		t.Fatal(err)
	}
	want(t, servers[0], "hanzo.audit_log", 100)
	b.Tries = 2
	for _, m := range []*mirror{one, other} {
		if err := m.Store(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	want(t, servers[0], "hanzo.audit_log", 100)

	// The table no longer knows the token.
	b.Tries, b.First, b.Token = 3, now.Add(-2*time.Hour), "forgotten"
	for _, m := range []*mirror{one, other} {
		if err := m.Store(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	want(t, servers[0], "hanzo.audit_log", 100)

	// Half of a stretch is there: only the other half is sent.
	half := stretch(100, 50, now)
	half.Token = "half"
	if err := one.Store(ctx, half); err != nil {
		t.Fatal(err)
	}
	whole := stretch(100, 100, now)
	whole.Tries, whole.First = 2, now.Add(-2*time.Hour)
	if err := one.Store(ctx, whole); err != nil {
		t.Fatal(err)
	}
	want(t, servers[0], "hanzo.audit_log", 200)
}

// Two chains of one name write the same positions into one table. Both are kept, on a
// first try as on a late one: what tells them apart is the hash.
func TestMirrorKeepsTwoChainsOfOneName(t *testing.T) {
	servers := warehouses(t, 1)
	replicatedLog(t, servers)
	w, ctx, now := servers[0], context.Background(), time.Now()
	send := func(b audit.Batch) {
		t.Helper()
		if err := onServer(w).Store(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	one, two := stretch(0, 10, now), stretch(0, 10, now)
	for i := range two.Records {
		two.Records[i].Hash = fmt.Sprintf("%064x", 1000+i)
	}
	one.Token += ":" + one.Records[9].Hash
	two.Token += ":" + two.Records[9].Hash
	send(one)
	two.Tries, two.First = 2, now.Add(-2*time.Hour)
	send(two)
	send(two)
	one.Tries = 2
	send(one)
	if rows, seqs := holds(t, w, "hanzo.audit_log"); rows != 20 || seqs != 10 {
		t.Fatalf("the table holds %d rows of %d positions, want 20 of 10", rows, seqs)
	}
}

// What one copy wrote and the other has not fetched yet counts as stored, and a copy
// that does not answer is not taken for one that has nothing.
func TestMirrorAsksEveryCopy(t *testing.T) {
	servers := warehouses(t, 2)
	replicatedLog(t, servers)
	ctx := context.Background()
	if err := servers[1].conn.Exec(ctx, "SYSTEM STOP FETCHES hanzo.audit_log"); err != nil {
		t.Fatal(err)
	}
	b := stretch(0, 10, time.Now())
	if err := onServer(servers[0]).Store(ctx, b); err != nil {
		t.Fatal(err)
	}
	want(t, servers[1], "hanzo.audit_log", 0)
	b.Tries, b.First, b.Token = 2, time.Now().Add(-2*time.Hour), "forgotten"
	if err := onServer(servers[1]).Store(ctx, b); err != nil {
		t.Fatal(err)
	}
	want(t, servers[1], "hanzo.audit_log", 0)

	servers[1].stop()
	within, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := onServer(servers[0]).Store(within, b); err == nil {
		t.Fatal("a copy that does not answer was taken for one without the records")
	}
	// The token still settles it, so a copy that is away holds nothing up.
	b.First = time.Now()
	b.Token = stretch(0, 10, time.Now()).Token
	if err := onServer(servers[0]).Store(within, b); err != nil {
		t.Fatal(err)
	}
	want(t, servers[0], "hanzo.audit_log", 10)
}

// A table without copies forgets tokens at once, so a second try always asks it.
func TestMirrorOnATableOfItsOwn(t *testing.T) {
	w := warehouses(t, 1)[0]
	ctx := context.Background()
	if err := w.conn.Exec(ctx, "CREATE DATABASE hanzo"); err != nil {
		t.Fatal(err)
	}
	m := onServer(w)
	b := stretch(0, 10, time.Now())
	for try := range 3 {
		b.Tries = try + 1
		if err := m.Store(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	want(t, w, "hanzo.audit_log", 10)
}

// A datastore that is away when the process starts is no reason to go without a mirror.
func TestMirrorOutlivesADatastoreThatIsAway(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	t.Setenv("CLOUD_AUDIT_DATASTORE_ADDR", addr)
	m, err := New(nil)
	if err != nil || m == nil {
		t.Fatalf("New() = %v, %v, want a mirror that waits", m, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := m.Store(ctx, stretch(0, 1, time.Now())); err == nil {
		t.Fatal("a datastore that is away confirmed a batch")
	}
}

func TestMirrorNewFailsClosedWhenRequirePQWithoutTLS(t *testing.T) {
	t.Setenv("CLOUD_AUDIT_DATASTORE_ADDR", "127.0.0.1:9000")
	t.Setenv("CLOUD_AUDIT_DATASTORE_TLS", "")
	t.Setenv(pq.RequirePQEnv, "true")
	if _, err := New(nil); !errors.Is(err, pq.ErrPQRequired) {
		t.Fatalf("New() without TLS when RequirePQ=true: err=%v, want pq.ErrPQRequired", err)
	}
}
