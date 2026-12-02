//go:build integration

package critical_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
)

// booksTx runs fn in one of alpha's transactions, over the engine's queries.
func booksTx(t *testing.T, w *world, fn func(ctx context.Context, q *gen.Queries) error) error {
	t.Helper()
	return booksRawTx(t, w, func(ctx context.Context, _ pgx.Tx, q *gen.Queries) error { return fn(ctx, q) })
}

// booksRawTx is booksTx with the transaction, for a statement no query names.
// It reports rather than fails, so a goroutine may run it.
func booksRawTx(t *testing.T, w *world, fn func(ctx context.Context, tx pgx.Tx, q *gen.Queries) error) error {
	database, err := producerDB(w.pool, w.schema)
	if err != nil {
		return err
	}
	ctx := merchant.WithID(t.Context(), w.alpha.MerchantID())
	return database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return fn(ctx, tx, database.NewWithPgxTx(tx).Gen(ctx))
	})
}

func booksTable(w *world, table string) string {
	return pgx.Identifier{w.schema, table}.Sanitize()
}
