package merchantarchive

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
)

// freshTables are the merchant tables a restore destination holds before any
// book: its directory identity and state of its own deployment. Every other
// merchant-scoped table must be empty for a restore to begin.
var freshTables = map[string]string{
	"eventlog_streams":        "created when the merchant is registered",
	"merchant_config_changes": "the destination's own control changes",
}

// beginRestore starts this transaction's restore of id under its merchant row
// lock: the completed receipt when a restore already landed (done), else a new
// running receipt on a destination that holds no book.
func beginRestore(ctx context.Context, tx pgx.Tx, q *gen.Queries, id billing.MerchantID, allMerchantTables []string) (receipt uuid.UUID, done *gen.GetCompletedBillingRestoreRow, err error) {
	if _, err := q.LockBillingRestoreTarget(ctx, id.UUID()); errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, nil, &Error{Code: "merchant_mismatch", Err: errors.New("billing restore merchant missing or inactive")}
	} else if err != nil {
		return uuid.Nil, nil, err
	}
	completed, err := q.GetCompletedBillingRestore(ctx, id.UUID())
	switch {
	case err == nil:
		return completed.ID, &completed, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return uuid.Nil, nil, err
	}
	if err := requireEmpty(ctx, tx, id, allMerchantTables); err != nil {
		return uuid.Nil, nil, err
	}
	receipt, err = q.InsertBillingRestoreReceipt(ctx, id.UUID())
	return receipt, nil, err
}

// requireEmpty refuses a destination that holds rows of any discovered merchant
// table but freshTables.
func requireEmpty(ctx context.Context, tx pgx.Tx, id billing.MerchantID, allMerchantTables []string) error {
	for _, t := range allMerchantTables {
		if _, fresh := freshTables[t]; fresh {
			continue
		}
		var occupied bool
		// t is discovered from pg_catalog for the active billing schema.
		if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM billing."+t+" WHERE merchant_id=$1)", id.UUID()).Scan(&occupied); err != nil { // #nosec G202 -- t is from pg_catalog introspection of the billing schema
			return fmt.Errorf("billing restore: read %s: %w", t, err)
		}
		if occupied {
			return &Error{Code: "not_empty", Table: t}
		}
	}
	var held bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM billing.merchants WHERE id=$1
		AND (destructive_armed OR first_pull_completed_at IS NOT NULL))`, id.UUID()).Scan(&held); err != nil {
		return err
	}
	if held {
		return &Error{Code: "not_empty", Table: "merchants"}
	}
	return nil
}

// finishRestore completes the running receipt with what was restored.
func finishRestore(ctx context.Context, q *gen.Queries, id billing.MerchantID, receipt uuid.UUID, digest string, rows int64) error {
	n, err := q.FinishBillingRestoreReceipt(ctx, gen.FinishBillingRestoreReceiptParams{MerchantID: id.UUID(), ID: receipt, Digest: digest, Rows: rows})
	if err != nil {
		return err
	}
	if n != 1 {
		return &Error{Code: "integrity", Err: errors.New("billing restore receipt is not running")}
	}
	return nil
}
