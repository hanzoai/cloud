package audit

// The chain's copy in the warehouse.
//
// THE CHAIN IS THE QUEUE. The warehouse holds a prefix of it, and audit_mirror, one
// row beside the chain, says where that prefix ends. A stretch is copied by reading
// it from the chain, sending it, and moving the row once the warehouse has confirmed
// it. Nothing waits in a process, so nothing is lost with one, and a warehouse that
// is away costs time and no records: the mirror goes on where it stopped.
//
// NO POSITION IS PASSED BY. A seq is given under the chain's write lock and that lock
// is held until the transaction is over (Dialect.BeginWrite), so records appear in the
// order of their positions: whoever sees one sees every one before it.
//
// A STRETCH IS FIXED BEFORE IT IS SENT. Its ends are written down first, so a second
// try, by this process or another, carries the same records under the same token, and
// the warehouse can tell it has them. No transaction is open while it is sent.
//
// It is still a projection. What it lacks is a gap in a query, never in the evidence.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/dialect"
	luxlog "lux.network/log"
)

// Mirror is the chain's copy in the warehouse. It is deliberately a tiny interface, so
// the Recorder does not depend on a client and a test can supply its own.
type Mirror interface {
	// Store puts b into the warehouse. It answers nil once the warehouse has written
	// every record of b, and never writes one twice.
	Store(ctx context.Context, b Batch) error
}

// Batch is one stretch of the chain on its way.
type Batch struct {
	Token string    // the same for the same stretch, always, and another for any other
	Tries int       // 1 the first time
	First time.Time // when that was
	// Records are the stretch in the chain's order. Before and After are left in the
	// chain: they carry payload, redacted as it is, and the copy is for questions
	// about the events.
	Records []Record
}

const (
	// mirrorEvery is how long new records gather. The warehouse merges what each insert
	// writes, so a few large ones cost it far less than many small ones.
	mirrorEvery = 10 * time.Second
	// mirrorBatch bounds one stretch. While a full one is waiting the next follows at once.
	mirrorBatch = 5000
	// mirrorWithin bounds one delivery; mirrorClaim is how long a stretch is its
	// sender's, so that nobody else sends it meanwhile.
	mirrorWithin = time.Minute
	mirrorClaim  = 2 * time.Minute
	// mirrorPause is the longest wait after a delivery that failed.
	mirrorPause = 5 * time.Minute
	// mirrorLate is the lag from which the mirror says so.
	mirrorLate = 10 * time.Minute
)

const mirrorTable = `CREATE TABLE IF NOT EXISTS audit_mirror (
  chain TEXT   PRIMARY KEY NOT NULL, -- the chain that is copied
  next  BIGINT NOT NULL, -- the first position the warehouse has not confirmed
  upto  BIGINT NOT NULL, -- where the stretch on its way ends; next while there is none
  tries BIGINT NOT NULL, -- how often that stretch was sent
  first BIGINT NOT NULL, -- Unix milliseconds: when it was the first time
  due   BIGINT NOT NULL, -- Unix milliseconds: until then it is its sender's, or the next one gathers
  head  TEXT   NOT NULL  -- the hash of the last record the warehouse confirmed
)`

// mark is the row of audit_mirror.
type mark struct {
	next, upto uint64
	tries      int
	first, due int64
	head       string
}

// mirrorCols are selectCols with nothing in the place of before and after.
var mirrorCols = strings.Replace(selectCols, "before, after", "'' AS before, '' AS after", 1)

// Lag is how far the warehouse is behind the chain.
type Lag struct {
	Records uint64
	Oldest  time.Duration // since the oldest record it lacks was made
}

// StartMirror copies the chain into the warehouse in the background until Close. seen,
// when not nil, is told the lag after every round. Every replica runs it and one of
// them sends at a time. It asks nothing of the caller's start: a database that takes no
// writes and a warehouse that is away are both waited out.
func (r *Recorder) StartMirror(log luxlog.Logger, seen func(Lag)) {
	if r.mirror == nil || r.owner != nil || r.mirrorStop != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	r.mirrorStop, r.mirrorDone = cancel, done
	go func() {
		defer close(done)
		var said time.Time
		for ctx.Err() == nil {
			full, err := r.copyNext(ctx)
			lag, lagErr := r.Lag(ctx)
			if seen != nil && lagErr == nil {
				seen(lag)
			}
			if err = errors.Join(err, lagErr); log != nil && ctx.Err() == nil && time.Since(said) > time.Minute {
				switch {
				case lag.Oldest > mirrorLate:
					log.Error("audit: the warehouse is behind the chain", "records", lag.Records, "oldest", lag.Oldest.Round(time.Second), "err", err)
					said = time.Now()
				case err != nil:
					log.Warn("audit: a stretch did not reach the warehouse and is sent again", "err", err)
					said = time.Now()
				}
			}
			if full && err == nil {
				continue
			}
			select {
			case <-ctx.Done():
			case <-time.After(mirrorEvery):
			}
		}
	}()
}

func (r *Recorder) stopMirror() {
	if r.mirrorStop != nil {
		r.mirrorStop()
		<-r.mirrorDone
		r.mirrorStop = nil
	}
}

// copyNext sends the stretch that is due, if one is. full says that it was a whole
// one, so another is likely waiting.
func (r *Recorder) copyNext(ctx context.Context) (full bool, err error) {
	m, err := r.claim(ctx)
	if err != nil || m == nil {
		return false, err
	}
	recs, err := r.stretch(ctx, m.next, m.upto)
	if err == nil {
		// The last hash tells apart two chains of one name that share a warehouse: it
		// covers every record before it, positions alone do not.
		token := fmt.Sprintf("%s:%d-%d:%s", r.name, m.next, m.upto, recs[len(recs)-1].Hash)
		b := Batch{Token: token, Tries: m.tries, First: time.UnixMilli(m.first), Records: recs}
		sctx, cancel := context.WithTimeout(ctx, mirrorWithin)
		err = r.mirror.Store(sctx, b)
		cancel()
	}
	// What became of it is written down even when the process is told to stop meanwhile.
	nctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), commitWithin)
	defer cancel()
	if err != nil {
		wait := min(time.Second<<min(m.tries-1, 16), mirrorPause)
		if ctx.Err() != nil {
			wait = 0 // another replica takes it at once
		}
		again := *m
		again.due = time.Now().Add(wait).UnixMilli()
		return false, errors.Join(fmt.Errorf("records %d to %d, try %d: %w", m.next, m.upto-1, m.tries, err), r.moveMark(nctx, *m, again))
	}
	return len(recs) == mirrorBatch, r.moveMark(nctx, *m,
		mark{next: m.upto, upto: m.upto, due: time.Now().Add(mirrorEvery).UnixMilli(), head: recs[len(recs)-1].Hash})
}

// claim takes the stretch that is due, or cuts the next one, and answers nil when there
// is none for this process now. The lock is the mirror's own, so no append waits for it,
// and lasts for these few statements.
func (r *Recorder) claim(ctx context.Context) (*mark, error) {
	ctx, cancel := context.WithTimeout(ctx, commitWithin)
	defer cancel()
	db, d := r.writer()
	if r.mirrorIn != db { // the chain may have moved to another database (move.go)
		if _, err := db.ExecContext(ctx, mirrorTable); err != nil {
			return nil, fmt.Errorf("make audit_mirror: %w", err)
		}
		r.mirrorIn = db
	}
	tx, err := d.Serialize(ctx, db, "audit_mirror")
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	end, head, err := r.head(ctx, tx)
	if err != nil {
		return nil, err
	}
	m, err := r.readMark(ctx, tx)
	if errors.Is(err, sql.ErrNoRows) {
		// The first start: what came before is not this mirror's. A chain that moved is
		// where this process left it.
		m = mark{next: end, upto: end, head: head}
		if r.marked != nil {
			m = *r.marked
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO audit_mirror (chain, next, upto, tries, first, due, head) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			r.name, int64(m.next), int64(m.upto), m.tries, m.first, m.due, m.head); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	if err := follows(ctx, tx, m); err != nil {
		return nil, err
	}
	now, was := time.Now(), m
	switch {
	case m.due > now.UnixMilli() && (m.upto > m.next || end-m.next < mirrorBatch):
		return nil, nil // on its way, waiting for its next try, or not enough yet
	case m.upto == m.next:
		m.upto, m.first = min(m.next+mirrorBatch, end), now.UnixMilli()
	}
	if m.upto > m.next {
		m.tries++
		m.due = now.Add(mirrorClaim).UnixMilli()
		if err := r.setMark(ctx, tx, was, m); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	r.marked = &m
	if m.upto == m.next {
		return nil, nil
	}
	return &m, nil
}

// follows refuses to go on when the chain no longer holds the record the warehouse
// confirmed last: records were removed or replaced, and which is for a person to find
// out. The copy then has what the chain lost.
func follows(ctx context.Context, q dialect.Querier, m mark) error {
	if m.next == 0 || m.head == "" {
		return nil
	}
	var hash string
	err := q.QueryRowContext(ctx, `SELECT hash FROM audit_log WHERE seq = $1`, int64(m.next-1)).Scan(&hash)
	if err == nil && hash == m.head {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return fmt.Errorf("the chain does not hold record %d as the warehouse confirmed it: records were removed or replaced", m.next-1)
}

func (r *Recorder) readMark(ctx context.Context, q dialect.Querier) (mark, error) {
	var (
		m          mark
		next, upto int64
	)
	err := q.QueryRowContext(ctx, `SELECT next, upto, tries, first, due, head FROM audit_mirror WHERE chain = $1`, r.name).
		Scan(&next, &upto, &m.tries, &m.first, &m.due, &m.head)
	m.next, m.upto = uint64(next), uint64(upto)
	return m, err
}

// setMark moves the row from was to m, or fails: another process moved it since was
// was read.
func (r *Recorder) setMark(ctx context.Context, q dialect.Executor, was, m mark) error {
	res, err := q.ExecContext(ctx, `UPDATE audit_mirror SET next = $1, upto = $2, tries = $3, first = $4, due = $5, head = $6
WHERE chain = $7 AND next = $8 AND upto = $9 AND tries = $10`,
		int64(m.next), int64(m.upto), m.tries, m.first, m.due, m.head, r.name, int64(was.next), int64(was.upto), was.tries)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 1 {
		return err
	}
	return fmt.Errorf("another process took records %d to %d over", was.next, was.upto-1)
}

func (r *Recorder) moveMark(ctx context.Context, was, m mark) error {
	db, _ := r.writer()
	if err := r.setMark(ctx, db, was, m); err != nil {
		return err
	}
	r.marked = &m
	return nil
}

// stretch reads the records from next up to but not including upto. One that is not
// there was removed, since positions are gapless, and the copy does not pass it by in
// silence.
func (r *Recorder) stretch(ctx context.Context, next, upto uint64) ([]Record, error) {
	ctx, cancel := context.WithTimeout(ctx, commitWithin)
	defer cancel()
	read, _ := r.view()
	rows, err := read.QueryContext(ctx, `SELECT `+mirrorCols+` FROM audit_log WHERE seq >= $1 AND seq < $2 ORDER BY seq`, int64(next), int64(upto))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	recs := make([]Record, 0, upto-next)
	for rows.Next() {
		rec, err := scanRecord(rows)
		if err != nil {
			return nil, err
		}
		if want := next + uint64(len(recs)); rec.Seq != want {
			return nil, fmt.Errorf("the chain has no record %d", want)
		}
		recs = append(recs, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if want := next + uint64(len(recs)); want != upto {
		return nil, fmt.Errorf("the chain has no record %d", want)
	}
	return recs, nil
}

// Lag reports how far the warehouse is behind.
func (r *Recorder) Lag(ctx context.Context) (Lag, error) {
	ctx, cancel := context.WithTimeout(ctx, commitWithin)
	defer cancel()
	read, _ := r.view()
	m, err := r.readMark(ctx, read)
	if err != nil {
		return Lag{}, err
	}
	end, _, err := r.head(ctx, read)
	if err != nil || end <= m.next {
		return Lag{}, err
	}
	var ts string
	if err := read.QueryRowContext(ctx, `SELECT ts FROM audit_log WHERE seq = $1`, int64(m.next)).Scan(&ts); err != nil {
		return Lag{}, err
	}
	at, err := time.Parse(time.RFC3339Nano, ts)
	return Lag{Records: end - m.next, Oldest: max(time.Since(at), 0)}, err
}

// writer is the handle the chain is written through and the dialect it speaks, as they
// are now (view says the same of reads).
func (r *Recorder) writer() (*sql.DB, dialect.Dialect) {
	r.sm.RLock()
	defer r.sm.RUnlock()
	return r.db, r.d
}
