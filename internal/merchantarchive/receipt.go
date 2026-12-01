package merchantarchive

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	delivery "github.com/open-rails/user-intelligence/delivery/postgres"
)

// freshTables are the merchant tables a restore destination holds before any
// book: its directory identity and state of its own deployment. Every other
// owned table with merchant_id must be empty for a restore to begin.
var freshTables = map[string]string{
	"merchant_slug_aliases":        "former names are directory identity",
	"provisioning_tokens":          "the destination mints its own credentials",
	"eventlog_streams":             "created when the merchant is registered",
	"merchant_controls":            "checked apart: armed or surveyed is not empty",
	"merchant_config_changes":      "the destination's own control changes",
	"notification_issue_revisions": "account-notification ordering, transferred explicitly",
}

// beginRestore starts this transaction's restore of id under its merchant row
// lock: the completed receipt when a restore already landed (done), else a new
// running receipt on a destination that holds no book.
func beginRestore(ctx context.Context, tx pgx.Tx, q *gen.Queries, id billing.MerchantID) (receipt uuid.UUID, done *gen.GetCompletedBillingRestoreRow, err error) {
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
	if err := requireEmpty(ctx, tx, id); err != nil {
		return uuid.Nil, nil, err
	}
	receipt, err = q.InsertBillingRestoreReceipt(ctx, id.UUID())
	return receipt, nil, err
}

// requireEmpty refuses a destination that holds rows of any owned merchant
// table but freshTables, derived from the schema as it is.
func requireEmpty(ctx context.Context, tx pgx.Tx, id billing.MerchantID) error {
	rows, err := tx.Query(ctx, `SELECT c.relname FROM pg_class c
		JOIN pg_attribute a ON a.attrelid=c.oid AND a.attname='merchant_id' AND NOT a.attisdropped
		WHERE c.relnamespace=(SELECT relnamespace FROM pg_class WHERE oid='billing.merchants'::regclass) AND c.relkind IN ('r','p')
		  AND c.relname=ANY($1) ORDER BY c.relname`, ownedTables)
	if err != nil {
		return err
	}
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, t := range tables {
		if _, fresh := freshTables[t]; fresh {
			continue
		}
		var occupied bool
		// t is one of ownedTables, a reviewed constant.
		if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM billing."+t+" WHERE merchant_id=$1)", id.UUID()).Scan(&occupied); err != nil { // #nosec G202 -- t is from ownedTables
			return fmt.Errorf("billing restore: read %s: %w", t, err)
		}
		if occupied {
			return &Error{Code: "not_empty", Table: t}
		}
	}
	receipts, err := db.MessageReceipts(gen.New(tx)).CountScope(ctx, tx, id.UUID())
	if err != nil {
		return fmt.Errorf("billing restore: count delivery receipts: %w", err)
	}
	if receipts != 0 {
		return &Error{Code: "not_empty", Table: delivery.Table}
	}
	var held bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM billing.merchant_controls WHERE merchant_id=$1
		AND (destructive_armed OR first_pull_completed_at IS NOT NULL))`, id.UUID()).Scan(&held); err != nil {
		return err
	}
	if held {
		return &Error{Code: "not_empty", Table: "merchant_controls"}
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
