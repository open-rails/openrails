package merchantarchive

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
)

// refuseNumbersPastCounter refuses restored invoices numbered at or past the
// merchant's restored invoice document sequence counter: its next invoice
// would take one of their numbers.
func refuseNumbersPastCounter(ctx context.Context, tx pgx.Tx, id billing.MerchantID) error {
	return refuseRowsAs(ctx, tx, id, "integrity", "invoices",
		"number >= COALESCE((SELECT next_number FROM billing.merchant_document_sequences WHERE merchant_id = $1 AND doc_kind = 'invoice'), 1)")
}

// refuseCreditNoteNumbersPastSequence refuses restored credit notes numbered at
// or past the merchant's restored document sequence counter: its next credit
// note would collide with an existing sequence number.
func refuseCreditNoteNumbersPastSequence(ctx context.Context, tx pgx.Tx, id billing.MerchantID) error {
	return refuseRowsAs(ctx, tx, id, "integrity", "credit_notes",
		"sequence_number >= COALESCE((SELECT next_number FROM billing.merchant_document_sequences WHERE merchant_id = $1 AND doc_kind = 'credit_note'), 1)")
}
