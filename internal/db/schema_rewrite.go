package db

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/sqlschema"
)

// Schema relocation. OpenRails SQL is authored in
// sqlschema.Authored and runs verbatim there. Embedded OpenRails shares the
// host's pool and cannot repoint its search_path, so any other configured schema
// is reached by rewriting each statement with sqlschema just before execution.

// schemaRewriter relocates statements to one schema. The zero value is the
// default schema (identity).
type schemaRewriter struct {
	rel *sqlschema.Relocator
}

func newSchemaRewriter(schema string) schemaRewriter {
	return schemaRewriter{rel: sqlschema.New(schema)}
}

func (r schemaRewriter) apply(sql string) (string, error) { return r.rel.SQL(sql) }

// schema is the schema this rewriter targets.
func (r schemaRewriter) schema() string { return r.rel.Schema() }

// ---- sqlc DBTX wrapper (covers every gen.Queries call site via DB.Qx) ----

// schemaDBTX wraps a gen.DBTX (pool / merchant connection / tx) and relocates
// every statement before it is executed.
type schemaDBTX struct {
	inner gen.DBTX
	rw    schemaRewriter
}

func (s schemaDBTX) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	sql, err := s.rw.apply(sql)
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	return s.inner.Exec(ctx, sql, args...)
}

func (s schemaDBTX) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	sql, err := s.rw.apply(sql)
	if err != nil {
		return nil, err
	}
	return s.inner.Query(ctx, sql, args...)
}

func (s schemaDBTX) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	sql, err := s.rw.apply(sql)
	if err != nil {
		return errRow{err}
	}
	return s.inner.QueryRow(ctx, sql, args...)
}

// wrapDBTX returns inner unchanged for the default schema.
func (r schemaRewriter) wrapDBTX(inner gen.DBTX) gen.DBTX {
	if r.rel == nil || inner == nil {
		return inner
	}
	return schemaDBTX{inner: inner, rw: r}
}

// ---- pgx.Tx wrapper (covers raw queries inside RunInTx / MerchantTx / Pool.Begin) ----

// schemaTx wraps a pgx.Tx so hand-written SQL executed on it is relocated.
// It embeds the underlying Tx, so CopyFrom/SendBatch/LargeObjects/Conn
// delegate unchanged; the SQL-carrying methods are intercepted, and Commit and
// Rollback keep its commit work. work is nil on a transaction OpenRails does
// not commit.
type schemaTx struct {
	pgx.Tx
	rw    schemaRewriter
	river *runtimeBinding
	work  *commitWork
}

func (t schemaTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return schemaDBTX{t.Tx, t.rw}.Exec(ctx, sql, args...)
}

func (t schemaTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	rows, err := schemaDBTX{t.Tx, t.rw}.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return utcRows{rows}, nil
}

func (t schemaTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return utcRow{schemaDBTX{t.Tx, t.rw}.QueryRow(ctx, sql, args...)}
}

func (t schemaTx) Prepare(ctx context.Context, name, sql string) (*pgconn.StatementDescription, error) {
	sql, err := t.rw.apply(sql)
	if err != nil {
		return nil, err
	}
	return t.Tx.Prepare(ctx, name, sql)
}

// Begin opens a savepoint with commit work of its own.
func (t schemaTx) Begin(ctx context.Context) (pgx.Tx, error) {
	inner, err := t.Tx.Begin(ctx)
	if err != nil {
		return nil, err
	}
	var work *commitWork
	if t.work != nil {
		work = newCommitWork(t.work)
	}
	return schemaTx{Tx: inner, rw: t.rw, river: t.river, work: work}, nil
}

// Commit settles a transaction's commit work before it commits, and runs its
// after-commit work once it has; a released savepoint's moves to its parent.
func (t schemaTx) Commit(ctx context.Context) error {
	if err := t.work.settle(ctx, t); err != nil {
		return err
	}
	if err := t.Tx.Commit(ctx); err != nil {
		// An ambiguous failure may have committed: undoing then is lenient.
		t.work.discard(context.WithoutCancel(ctx))
		return err
	}
	t.work.release()
	t.work.committed(context.WithoutCancel(ctx))
	return nil
}

// Rollback drops the commit work with the transaction or savepoint.
func (t schemaTx) Rollback(ctx context.Context) error {
	err := t.Tx.Rollback(ctx)
	t.work.discard(context.WithoutCancel(ctx))
	return err
}

// ownedTx wraps a transaction this package began and commits.
func (r schemaRewriter) ownedTx(tx pgx.Tx, river *runtimeBinding) schemaTx {
	return schemaTx{Tx: tx, rw: r, river: river, work: newCommitWork(nil)}
}

// wrapTx retains the configured schema even when it is the default and needs
// no SQL rewrite. NewWithPgxTx must distinguish that transaction from a raw host
// transaction, whose schema defaults to billing. Commit/Rollback still delegate.
func (r schemaRewriter) wrapTx(tx pgx.Tx) pgx.Tx {
	if tx == nil {
		return tx
	}
	if existing, ok := tx.(schemaTx); ok {
		return schemaTx{Tx: tx, rw: r, river: existing.river, work: existing.work}
	}
	return schemaTx{Tx: tx, rw: r}
}

// ---- pgx pool wrapper (covers hand-written queries on the control-plane pool) ----

// Pool wraps a *pgxpool.Pool and relocates the SQL of hand-written queries
// run directly against it (the control-plane / tenancy / platform code paths,
// which don't go through the sqlc Querier). It mirrors the subset of
// *pgxpool.Pool that those call sites use; reach for Raw() when a raw pool is
// required (River, AuthKit, health pings).
type Pool struct {
	raw    *pgxpool.Pool
	rw     schemaRewriter
	schema string
	river  *runtimeBinding
}

// WrapPool wraps a raw pool for the configured schema; it is a pass-through for
// the default schema. Returns nil when raw is nil so `pool == nil` guards at
// call sites keep working.
func WrapPool(raw *pgxpool.Pool, schema string) *Pool {
	if raw == nil {
		return nil
	}
	if schema == "" {
		schema = sqlschema.Authored
	}
	return &Pool{raw: raw, rw: newSchemaRewriter(schema), schema: schema}
}

// Raw returns the underlying pool for APIs that need it verbatim (River, AuthKit,
// connectivity checks). SQL run on the raw pool is NOT relocated.
func (p *Pool) Raw() *pgxpool.Pool {
	if p == nil {
		return nil
	}
	return p.raw
}

// Schema returns the configured OpenRails schema of this pool.
func (p *Pool) Schema() string {
	if p == nil || p.schema == "" {
		return sqlschema.Authored
	}
	return p.schema
}

// Pool statements reuse the request's pinned connection when it is idle, and
// otherwise wait a bounded time for a pooled one.
func (p *Pool) handle() pooledDBTX {
	return pooledDBTX{pool: p.raw, schema: p.rw.schema()}
}

func (p *Pool) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return schemaDBTX{p.handle(), p.rw}.Exec(ctx, sql, args...)
}

func (p *Pool) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return schemaDBTX{p.handle(), p.rw}.Query(ctx, sql, args...)
}

func (p *Pool) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return schemaDBTX{p.handle(), p.rw}.QueryRow(ctx, sql, args...)
}

func (p *Pool) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := p.handle().Begin(ctx)
	if err != nil {
		return nil, err
	}
	return p.rw.ownedTx(tx, p.river), nil
}

// BeginTx opens a schema-aware transaction with opts.
func (p *Pool) BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	tx, err := p.handle().BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return p.rw.ownedTx(tx, p.river), nil
}

// ReadOnlySnapshot runs fn in a read-only REPEATABLE READ transaction so every
// query in fn reads one consistent PostgreSQL snapshot.
func (p *Pool) ReadOnlySnapshot(ctx context.Context, fn func(ctx context.Context, tx pgx.Tx) error) error {
	if p == nil {
		return errors.New("db: ReadOnlySnapshot on nil Pool")
	}
	tx, err := p.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err := fn(transactionContext(ctx), tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// MerchantTx runs hand-written pool queries inside a transaction scoped in ctx
// to the target merchant. Use this for direct Pool stores that touch
// merchant-owned tables but do not have a *DB.
func (p *Pool) MerchantTx(ctx context.Context, id billing.MerchantID, fn func(context.Context, pgx.Tx) error) error {
	if p == nil {
		return errors.New("db: MerchantTx on nil Pool")
	}
	if id.IsZero() {
		return errors.New("db: MerchantTx requires a non-zero merchant id")
	}
	tx, err := p.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	ctx = merchant.WithID(ctx, id)
	if err := fn(transactionContext(ctx), tx); err != nil {
		return err
	}
	return commit(ctx, tx)
}

func (p *Pool) Ping(ctx context.Context) error { return p.raw.Ping(ctx) }

func (p *Pool) Stat() *pgxpool.Stat { return p.raw.Stat() }

func (p *Pool) Close() { p.raw.Close() }
