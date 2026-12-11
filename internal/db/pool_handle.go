package db

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// Connection discipline: a statement outside a transaction holds a pooled
// connection only while it runs, and every pool wait is bounded: a saturated
// pool answers ErrPoolExhausted (503), never a hang.

// poolAcquireTimeout bounds one wait for a pooled connection.
const poolAcquireTimeout = 5 * time.Second

// ErrPoolExhausted is a request that could not get a database connection in
// time. It is retryable.
var ErrPoolExhausted = apperr.New(http.StatusServiceUnavailable, billing.CodeDatabaseBusy, "no database connection is available; retry shortly")

// acquire takes a pooled connection, waiting at most poolAcquireTimeout.
func acquire(ctx context.Context, pool *pgxpool.Pool) (*pgxpool.Conn, error) {
	actx, cancel := context.WithTimeout(ctx, poolAcquireTimeout)
	defer cancel()
	conn, err := pool.Acquire(actx)
	if err == nil {
		return conn, nil
	}
	if ctx.Err() == nil && errors.Is(actx.Err(), context.DeadlineExceeded) {
		return nil, fmt.Errorf("%w: %v", ErrPoolExhausted, err)
	}
	return nil, err
}

// pooledDBTX runs each statement on a pooled connection acquired with a bound
// and released as soon as the statement or transaction finishes.
type pooledDBTX struct {
	pool   *pgxpool.Pool
	schema string
	// river is the DB's producer: a transaction Atomic begins on the pool
	// queues its jobs through it.
	river *runtimeBinding
}

func (p pooledDBTX) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	conn, err := acquire(ctx, p.pool)
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	defer conn.Release()
	return conn.Exec(ctx, sql, args...)
}

func (p pooledDBTX) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	conn, err := acquire(ctx, p.pool)
	if err != nil {
		return nil, err
	}
	rows, err := conn.Query(ctx, sql, args...)
	if err != nil {
		conn.Release()
		return nil, err
	}
	return &releasingRows{Rows: rows, conn: conn}, nil
}

func (p pooledDBTX) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	conn, err := acquire(ctx, p.pool)
	if err != nil {
		return errRow{err}
	}
	return releasingRow{row: conn.QueryRow(ctx, sql, args...), conn: conn}
}

// Begin opens a transaction on a connection of its own.
func (p pooledDBTX) Begin(ctx context.Context) (pgx.Tx, error) {
	return p.BeginTx(ctx, pgx.TxOptions{})
}

// BeginTx opens a transaction with opts on a connection of its own.
func (p pooledDBTX) BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	conn, err := acquire(ctx, p.pool)
	if err != nil {
		return nil, err
	}
	tx, err := conn.BeginTx(ctx, opts)
	if err != nil {
		conn.Release()
		return nil, err
	}
	return &releasingTx{Tx: tx, conn: conn}, nil
}

// releasingRows returns its connection once the rows are done.
type releasingRows struct {
	pgx.Rows
	conn *pgxpool.Conn
	once sync.Once
}

func (r *releasingRows) Next() bool {
	if r.Rows.Next() {
		return true
	}
	r.release()
	return false
}

func (r *releasingRows) Close() { r.release() }

func (r *releasingRows) Scan(dest ...any) error { return utcScanned(r.Rows.Scan(dest...), dest) }

func (r *releasingRows) release() {
	r.once.Do(func() {
		r.Rows.Close()
		r.conn.Release()
	})
}

type releasingRow struct {
	row  pgx.Row
	conn *pgxpool.Conn
}

func (r releasingRow) Scan(dest ...any) error {
	defer r.conn.Release()
	return utcScanned(r.row.Scan(dest...), dest)
}

// releasingTx returns its connection when the transaction ends.
type releasingTx struct {
	pgx.Tx
	conn *pgxpool.Conn
	once sync.Once
}

func (t *releasingTx) Commit(ctx context.Context) error {
	err := t.Tx.Commit(ctx)
	t.release()
	return err
}

func (t *releasingTx) Rollback(ctx context.Context) error {
	err := t.Tx.Rollback(ctx)
	t.release()
	return err
}

func (t *releasingTx) release() { t.once.Do(t.conn.Release) }
