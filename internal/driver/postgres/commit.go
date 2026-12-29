package postgres

// commit.go — a COMMIT is waited for a bounded time, and one that gets no answer
// is reported as what it is: not known.

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"time"

	"github.com/hanzoai/pgx/v5"
	"github.com/hanzoai/pgx/v5/pgconn"

	"hanzo.ai/cloud/internal/driver/sqlzap"
)

// commitWithin bounds the wait for a COMMIT's answer. A synchronous standby that
// is away holds that answer for as long as it is away. A variable so this
// package's own tests can shorten it.
var commitWithin = 30 * time.Second

// unconfirmed is a COMMIT that was sent and not answered. The transaction may
// have happened or not: with synchronous replication a commit that is given up on
// is already durable on the primary. So it is never reported as failed, and
// nothing here repeats it.
type unconfirmed struct{ cause error }

func (e unconfirmed) Error() string {
	return fmt.Sprintf("postgres: the commit was not confirmed, so the transaction may or may not have happened: %v", e.cause)
}

// SQLState is transaction_resolution_unknown. It also carries the fact through
// the host's broker to a child.
func (unconfirmed) SQLState() string { return "08007" }

// outcome tells a commit the server refused, or one that never left, from one
// whose result is not known. A FATAL reply is not a refusal: a server going away
// sends it with the commit already written.
func outcome(err error) error {
	var reply *pgconn.PgError
	var zapErr *sqlzap.ZAPError
	switch {
	case err == nil,
		errors.Is(err, pgx.ErrTxCommitRollback),
		errors.As(err, &reply) && reply.SeverityUnlocalized == "ERROR",
		errors.As(err, &zapErr) && zapErr.Status != 0,
		pgconn.SafeToRetry(err):
		return err
	}
	return unconfirmed{err}
}

// BeginTx starts a transaction whose Commit is bounded. The underlying driver
// connection commits under the context it began with, so that is the one the bound ends.
func (c *slotConn) BeginTx(ctx context.Context, o driver.TxOptions) (driver.Tx, error) {
	ctx, cancel := context.WithCancel(ctx)
	var (
		tx  driver.Tx
		err error
	)
	if bt, ok := c.inner.(driver.ConnBeginTx); ok {
		tx, err = bt.BeginTx(ctx, o)
	} else {
		tx, err = c.inner.Begin()
	}
	if err != nil {
		cancel()
		return nil, err
	}
	return boundTx{Tx: tx, cancel: cancel}, nil
}

type boundTx struct {
	driver.Tx
	cancel context.CancelFunc
}

func (t boundTx) Commit() error {
	defer t.cancel()
	defer time.AfterFunc(commitWithin, t.cancel).Stop()
	return outcome(t.Tx.Commit())
}

func (t boundTx) Rollback() error {
	defer t.cancel()
	return t.Tx.Rollback()
}
