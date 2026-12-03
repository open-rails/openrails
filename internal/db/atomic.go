package db

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db/gen"
)

// Atomic runs fn so that every statement it issues through its queries
// commits together: in q's transaction when q runs in one, else in a
// transaction begun on q's handle and committed (with its commit work) after
// fn returns.
func Atomic(ctx context.Context, q *gen.Queries, fn func(q *gen.Queries) error) error {
	if q == nil {
		return fmt.Errorf("db: Atomic on nil queries")
	}
	h, rw := q.DBTX(), schemaRewriter{}
	if s, ok := h.(schemaDBTX); ok {
		h, rw = s.inner, s.rw
	}
	if _, ok := h.(pgx.Tx); ok {
		return fn(q)
	}
	b, ok := h.(interface {
		Begin(context.Context) (pgx.Tx, error)
	})
	if !ok {
		return fmt.Errorf("db: %T cannot begin a transaction", h)
	}
	raw, err := b.Begin(ctx)
	if err != nil {
		return err
	}
	tx, ok := raw.(schemaTx)
	if !ok {
		var river *runtimeBinding
		if p, pooled := h.(pooledDBTX); pooled {
			river = p.river
		}
		tx = rw.ownedTx(raw, river)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err := fn(gen.New(tx)); err != nil {
		return err
	}
	return commit(ctx, tx)
}
