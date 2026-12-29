package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/harness/sqltest"
	luxlog "lux.network/log"
)

// warehouse stores batches as the real one does: once per token, whole or not at all.
type warehouse struct {
	mu      sync.Mutex
	tokens  map[string][]uint64
	records []Record
	batches []Batch
	// answer decides a delivery: whether it is written, and what the sender hears.
	answer func(b Batch) (written bool, err error)
}

func (w *warehouse) Store(_ context.Context, b Batch) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.batches = append(w.batches, b)
	written, err := true, error(nil)
	if w.answer != nil {
		written, err = w.answer(b)
	}
	if !written {
		return err
	}
	seqs := make([]uint64, len(b.Records))
	for i, r := range b.Records {
		seqs[i] = r.Seq
	}
	if had, ok := w.tokens[b.Token]; ok {
		if !slices.Equal(had, seqs) {
			return fmt.Errorf("token %s carried %v and now %v", b.Token, had, seqs)
		}
		return err
	}
	if w.tokens == nil {
		w.tokens = map[string][]uint64{}
	}
	w.tokens[b.Token] = seqs
	w.records = append(w.records, b.Records...)
	return err
}

func (w *warehouse) seqs() []uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]uint64, len(w.records))
	for i, r := range w.records {
		out[i] = r.Seq
	}
	return out
}

func upTo(n int) []uint64 {
	out := make([]uint64, n)
	for i := range out {
		out[i] = uint64(i)
	}
	return out
}

func appendN(t *testing.T, r *Recorder, n int) {
	t.Helper()
	for range n {
		if _, err := r.Append(context.Background(), sampleRecord("POST /v1/admin/sync")); err != nil {
			t.Fatal(err)
		}
	}
}

// due makes whatever waits for its time due now.
func due(t *testing.T, r *Recorder) {
	t.Helper()
	if _, err := r.db.Exec(`UPDATE audit_mirror SET due = 0`); err != nil {
		t.Fatal(err)
	}
}

func copyNow(t *testing.T, r *Recorder) error {
	t.Helper()
	due(t, r)
	_, err := r.copyNext(context.Background())
	return err
}

// mirrored opens the chain on two replicas that share w, with the mirror's row made.
func mirrored(t *testing.T, w *warehouse) (a, b *Recorder) {
	t.Helper()
	a, b = replicas(t)
	a.mirror, b.mirror = w, w
	for _, r := range []*Recorder{a, b} {
		if _, err := r.copyNext(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	return a, b
}

// Two replicas append and copy at once to a warehouse that fails, and that writes and
// loses its answer. Every record is there once and in order, and no token ever carried
// two sets of records.
func TestTheWarehouseGetsEveryRecordOnce(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		n := 0
		w := &warehouse{answer: func(Batch) (bool, error) {
			n++
			switch n % 4 {
			case 1:
				return false, errors.New("away")
			case 2:
				return true, errors.New("answer lost")
			}
			return true, nil
		}}
		a, b := mirrored(t, w)
		if !a.d.Postgres() {
			// SQLite serves one process per file (`replicas` opens two CGO handles
			// on the same file solely for sequential handoff tests; concurrent
			// multi-handle WAL writes fail closed with SQLITE_BUSY).
			b = a
		}
		const each = 60
		var writers, senders sync.WaitGroup
		over := make(chan struct{})
		for i, r := range []*Recorder{a, b} {
			writers.Go(func() { appendN(t, r, each) })
			if i == 0 && a == b {
				continue // one recorder has one sender
			}
			senders.Go(func() {
				for {
					_, _ = r.db.Exec(`UPDATE audit_mirror SET due = 0 WHERE upto = next OR tries > 0 AND due < $1`, time.Now().Add(mirrorClaim/2).UnixMilli())
					_, _ = r.copyNext(context.Background())
					select {
					case <-over:
						return
					case <-time.After(time.Millisecond):
					}
				}
			})
		}
		writers.Wait()
		for deadline := time.Now().Add(20 * time.Second); len(w.seqs()) < 2*each && time.Now().Before(deadline); {
			time.Sleep(5 * time.Millisecond)
		}
		close(over)
		senders.Wait()
		if got := w.seqs(); !slices.Equal(got, upTo(2*each)) {
			t.Fatalf("the warehouse has %v, want 0 to %d once each and in order", got, 2*each-1)
		}
	})
}

// A record whose transaction ends late does not get passed by: the ones after it are
// not there before it is.
func TestALateCommitIsNotPassedBy(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		w := &warehouse{}
		a, b := mirrored(t, w)
		if !a.d.Postgres() {
			t.Skip("a file has one connection that writes")
		}
		ctx := context.Background()
		appendN(t, a, 1)

		tx, err := a.d.BeginWrite(ctx, a.db)
		if err != nil {
			t.Fatal(err)
		}
		seq, head, err := a.head(ctx, tx)
		if err != nil {
			t.Fatal(err)
		}
		late, err := seal(sampleRecord("the late one"), seq, head)
		if err != nil {
			t.Fatal(err)
		}
		if err := insert(ctx, tx, []Record{late}); err != nil {
			t.Fatal(err)
		}
		after := make(chan error, 1)
		go func() {
			_, err := b.Append(ctx, sampleRecord("the one after it"))
			after <- err
		}()
		select {
		case err := <-after:
			t.Fatalf("an append did not wait for the transaction before it (%v)", err)
		case <-time.After(300 * time.Millisecond):
		}
		if err := copyNow(t, b); err != nil {
			t.Fatal(err)
		}
		if got := w.seqs(); !slices.Equal(got, upTo(1)) {
			t.Fatalf("the warehouse has %v before the late transaction is over", got)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-after; err != nil {
			t.Fatal(err)
		}
		if err := copyNow(t, b); err != nil {
			t.Fatal(err)
		}
		if got := w.seqs(); !slices.Equal(got, upTo(3)) {
			t.Fatalf("the warehouse has %v, want 0 to 2", got)
		}
	})
}

// A process that ended while its stretch was on its way: another one waits until the
// claim is over, then sends the same records under the same token, and says that it is
// not the first try and when that was.
func TestAnotherProcessFinishesAStretch(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		w := &warehouse{}
		a, b := mirrored(t, w)
		appendN(t, a, 3)
		due(t, a)
		m, err := a.claim(context.Background())
		if err != nil || m == nil {
			t.Fatalf("claim = %v, %v", m, err)
		}
		appendN(t, a, 2)
		if _, err := b.copyNext(context.Background()); err != nil || len(w.batches) != 0 {
			t.Fatalf("a claimed stretch was sent by another process (%v, %v)", w.batches, err)
		}
		if err := copyNow(t, b); err != nil {
			t.Fatal(err)
		}
		got := w.batches[0]
		if got.Tries != 2 || got.First.UnixMilli() != m.first || !strings.HasPrefix(got.Token, "audit:0-3:") || !strings.HasSuffix(got.Token, got.Records[2].Hash) || len(got.Records) != 3 {
			t.Fatalf("the second try was %q, try %d of %v with %d records", got.Token, got.Tries, got.First, len(got.Records))
		}
		// The first process comes back late: what it knows is over, and it moves nothing.
		if err := a.moveMark(context.Background(), *m, mark{next: m.upto, upto: m.upto}); err == nil {
			t.Fatal("a process moved a mark that another had moved")
		}
		if err := copyNow(t, a); err != nil {
			t.Fatal(err)
		}
		if got := w.seqs(); !slices.Equal(got, upTo(5)) {
			t.Fatalf("the warehouse has %v, want 0 to 4", got)
		}
	})
}

// Records gather, a full stretch does not wait, and the lag says what is missing.
func TestRecordsGatherAndAFullStretchDoesNotWait(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		w := &warehouse{}
		a, _ := mirrored(t, w)
		ctx := context.Background()
		appendN(t, a, 1)
		if _, err := a.copyNext(ctx); err != nil || len(w.batches) != 1 {
			t.Fatalf("the first record was not sent (%d batches, %v)", len(w.batches), err)
		}
		appendN(t, a, 2)
		if _, err := a.copyNext(ctx); err != nil || len(w.batches) != 1 {
			t.Fatalf("two records did not wait for others (%d batches, %v)", len(w.batches), err)
		}
		if lag, err := a.Lag(ctx); err != nil || lag.Records != 2 || lag.Oldest <= 0 {
			t.Fatalf("lag = %+v, %v; want 2 records", lag, err)
		}
		var wg sync.WaitGroup
		for range 50 {
			wg.Go(func() { appendN(t, a, mirrorBatch/50) })
		}
		wg.Wait()
		full, err := a.copyNext(ctx)
		if err != nil || !full || len(w.batches) != 2 || len(w.batches[1].Records) != mirrorBatch {
			t.Fatalf("a full stretch was not sent at once (full %v, %d batches, %v)", full, len(w.batches), err)
		}
		if err := copyNow(t, a); err != nil {
			t.Fatal(err)
		}
		if got := w.seqs(); !slices.Equal(got, upTo(mirrorBatch+3)) {
			t.Fatalf("the warehouse has %d records, want %d in order", len(got), mirrorBatch+3)
		}
		if lag, err := a.Lag(ctx); err != nil || lag != (Lag{}) {
			t.Fatalf("lag = %+v, %v; want none", lag, err)
		}
	})
}

// The payload of a record stays in the chain.
func TestTheCopyCarriesNoPayload(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		w := &warehouse{}
		a, _ := mirrored(t, w)
		rec := sampleRecord("POST /v1/admin/sync")
		rec.Before, rec.After = json.RawMessage(`{"plan":"free"}`), json.RawMessage(`{"plan":"team"}`)
		sealed, err := a.Append(context.Background(), rec)
		if err != nil {
			t.Fatal(err)
		}
		if err := copyNow(t, a); err != nil {
			t.Fatal(err)
		}
		got := w.records[0]
		if len(got.Before)+len(got.After) != 0 {
			t.Fatalf("the copy carries %s and %s", got.Before, got.After)
		}
		if got.Hash != sealed.Hash || got.PrevHash != sealed.PrevHash || got.Actor != sealed.Actor || !got.Time.Equal(sealed.Time) {
			t.Fatalf("the copy is %+v, want %+v", got, sealed)
		}
	})
}

// Two chains of one name, in two databases, copy into one warehouse. Their positions are
// the same and their tokens are not, so neither is taken for the other.
func TestTwoChainsOfOneNameShareAWarehouse(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		w := &warehouse{}
		one, _ := mirrored(t, w)
		two, _ := mirrored(t, w)
		if one.d.Postgres() {
			t.Skip("both recorders are replicas of one chain there")
		}
		for i, r := range []*Recorder{one, two} {
			for range 3 {
				if _, err := r.Append(context.Background(), sampleRecord([]string{"kv.write", "kv.delete"}[i])); err != nil {
					t.Fatal(err)
				}
			}
			if err := copyNow(t, r); err != nil {
				t.Fatal(err)
			}
		}
		if got := w.seqs(); !slices.Equal(got, append(upTo(3), upTo(3)...)) {
			t.Fatalf("the warehouse has %v, want 0 to 2 of both", got)
		}
	})
}

// A chain that lost its tail is not copied further: at the positions it lost, it would
// hold other records than the warehouse.
func TestAChainThatLostItsTailIsNotCopied(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		w := &warehouse{}
		a, _ := mirrored(t, w)
		appendN(t, a, 4)
		if err := copyNow(t, a); err != nil {
			t.Fatal(err)
		}
		if _, err := a.db.Exec(`DELETE FROM audit_log WHERE seq >= 2`); err != nil {
			t.Fatal(err)
		}
		if err := copyNow(t, a); err == nil || !strings.Contains(err.Error(), "removed or replaced") {
			t.Fatalf("a shorter chain: %v", err)
		}
		for range 5 {
			if _, err := a.Append(context.Background(), sampleRecord("DELETE /v1/admin/org")); err != nil {
				t.Fatal(err)
			}
		}
		if err := copyNow(t, a); err == nil || !strings.Contains(err.Error(), "removed or replaced") {
			t.Fatalf("a chain with other records in their place: %v", err)
		}
		if got := w.seqs(); !slices.Equal(got, upTo(4)) {
			t.Fatalf("the warehouse has %v", got)
		}
	})
}

// A database that takes no writes and a warehouse that is away hold nobody up. What was
// appended before and meanwhile arrives when both are back.
func TestTheMirrorWaitsForWhatIsAway(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		var mu sync.Mutex
		away := true
		w := &warehouse{answer: func(Batch) (bool, error) {
			mu.Lock()
			defer mu.Unlock()
			if away {
				return false, errors.New("away")
			}
			return true, nil
		}}
		a, _ := replicas(t)
		a.mirror = w
		if a.d.Postgres() {
			t.Skip("a file is what a test can close to writes")
		}
		if _, err := a.db.Exec(`PRAGMA query_only = 1`); err != nil {
			t.Fatal(err)
		}
		lags := make(chan Lag, 100)
		began := time.Now()
		a.StartMirror(luxlog.NewNoOpLogger(), func(l Lag) { lags <- l })
		if took := time.Since(began); took > time.Second {
			t.Fatalf("the start waited %s for the mirror", took)
		}
		time.Sleep(50 * time.Millisecond)
		a.stopMirror()
		if _, err := a.db.Exec(`PRAGMA query_only = 0`); err != nil {
			t.Fatal(err)
		}
		if _, err := a.copyNext(context.Background()); err != nil {
			t.Fatal(err)
		}
		appendN(t, a, 3)
		if err := copyNow(t, a); err == nil {
			t.Fatal("a warehouse that is away took a stretch")
		}
		appendN(t, a, 2)
		mu.Lock()
		away = false
		mu.Unlock()
		for range 2 {
			if err := copyNow(t, a); err != nil {
				t.Fatal(err)
			}
		}
		if got := w.seqs(); !slices.Equal(got, upTo(5)) {
			t.Fatalf("the warehouse has %v, want 0 to 4", got)
		}
	})
}
