package jobargs

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
)

const (
	// KindTaxCommit commits a finalized/settled invoice's tax calculation to
	// the host-supplied external TaxCalculator and records external_tax_transaction_id.
	KindTaxCommit = "openrails.tax_commit"
	// KindTaxReverse reverses tax with the host-supplied external TaxCalculator
	// for an issued credit note or settled standalone refund.
	KindTaxReverse = "openrails.tax_reverse"

	// TaxJobMaxAttempts bounds retries for external tax commit and reversal jobs.
	TaxJobMaxAttempts = 8
)

// TaxCommitArgs identifies one finalized/settled externally-taxed invoice to
// commit with TaxCalculator.Commit.
type TaxCommitArgs struct {
	MerchantID uuid.UUID `json:"merchant_id"`
	InvoiceID  uuid.UUID `json:"invoice_id"`
}

func (TaxCommitArgs) Kind() string { return KindTaxCommit }

func (TaxCommitArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:       Queue,
		MaxAttempts: TaxJobMaxAttempts,
		UniqueOpts: river.UniqueOpts{
			ByArgs:  true,
			ByState: UniqueStates,
		},
	}
}

// QueueTaxCommit enqueues an idempotent openrails.tax_commit job in q's
// transaction. A process with no River producer queues none.
func QueueTaxCommit(ctx context.Context, q *gen.Queries, merchantID, invoiceID uuid.UUID) error {
	_, err := db.InsertRiverJobWith(ctx, q, TaxCommitArgs{MerchantID: merchantID, InvoiceID: invoiceID}, nil)
	if errors.Is(err, db.ErrNoRiverProducer) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("queue tax commit for invoice %s: %w", invoiceID, err)
	}
	return nil
}

// TaxReverseArgs identifies one credit note, settled standalone refund, or
// voided open invoice to reverse with TaxCalculator.Reverse. Exactly one of
// CreditNoteID, PaymentID, or InvoiceVoid is set.
type TaxReverseArgs struct {
	MerchantID   uuid.UUID  `json:"merchant_id"`
	InvoiceID    uuid.UUID  `json:"invoice_id"`
	CreditNoteID *uuid.UUID `json:"credit_note_id,omitempty"`
	PaymentID    *uuid.UUID `json:"payment_id,omitempty"`
	InvoiceVoid  bool       `json:"invoice_void,omitempty"`
}

func (TaxReverseArgs) Kind() string { return KindTaxReverse }

func (TaxReverseArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:       Queue,
		MaxAttempts: TaxJobMaxAttempts,
		UniqueOpts: river.UniqueOpts{
			ByArgs:  true,
			ByState: UniqueStates,
		},
	}
}

// QueueTaxReverse enqueues an idempotent openrails.tax_reverse job in q's
// transaction. A process with no River producer queues none.
func QueueTaxReverse(ctx context.Context, q *gen.Queries, args TaxReverseArgs) error {
	_, err := db.InsertRiverJobWith(ctx, q, args, nil)
	if errors.Is(err, db.ErrNoRiverProducer) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("queue tax reverse for invoice %s: %w", args.InvoiceID, err)
	}
	return nil
}
