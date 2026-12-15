package checkout

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/destructive"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices/usage"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// A customer's usage is billed on one invoice per currency and period
// (usage_posting.go): issued at the period's end, earlier once what it owes
// reaches its threshold or a chargeback reopens debt, at an agreement's end,
// or on an explicit close.

var ErrUsageActionNotAllowed = errors.New("usage invoice action is not allowed in its current state")

// lockUsageInvoice locks a usage invoice under its customer, in the caller's
// transaction.
func lockUsageInvoice(ctx context.Context, q *gen.Queries, merchantID, id uuid.UUID) (gen.BillingInvoice, error) {
	row, err := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: merchantID, ID: id})
	if err != nil {
		return row, err
	}
	if row.Origin != string(billing.InvoiceOriginUsage) {
		return row, ErrUsageActionNotAllowed
	}
	if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: merchantID, ID: row.CustomerID}); err != nil {
		return row, err
	}
	row, err = q.LockUsageInvoice(ctx, gen.LockUsageInvoiceParams{MerchantID: merchantID, CustomerID: row.CustomerID, ID: id})
	if err == nil && row.CollectionOwner != string(billing.InvoiceCollectionEngine) {
		return row, ErrUsageActionNotAllowed
	}
	return row, err
}

// VoidUsageInvoice voids an unpaid usage invoice and writes off what it still
// had due, so the customer no longer owes it.
func (s *Collector) VoidUsageInvoice(ctx context.Context, id uuid.UUID) error {
	return s.destructiveUsageInvoice(ctx, id, destructive.WaiveInvoice)
}

// MarkUsageInvoiceUncollectible stops collection while retaining the debt. A
// later reopened invoice has a new admitted revision, not the old allowance.
func (s *Collector) MarkUsageInvoiceUncollectible(ctx context.Context, id uuid.UUID) error {
	return s.destructiveUsageInvoice(ctx, id, destructive.MarkUncollectible)
}

func (s *Collector) destructiveUsageInvoice(ctx context.Context, id uuid.UUID, kind destructive.Kind) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	observed, err := s.deps.db.Gen(ctx).GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: mid.UUID(), ID: id})
	if err != nil {
		return err
	}
	if observed.Origin != string(billing.InvoiceOriginUsage) {
		return ErrUsageActionNotAllowed
	}
	final := string(billing.InvoiceVoid)
	if kind == destructive.MarkUncollectible {
		final = string(billing.InvoiceUncollectible)
	}
	if observed.Status == final {
		return nil
	}
	if observed.PaymentStatus == string(billing.PaymentIntentProcessing) ||
		observed.Status != string(billing.InvoiceOpen) && !(kind == destructive.WaiveInvoice && observed.Status == string(billing.InvoiceUncollectible)) {
		return ErrUsageActionNotAllowed
	}
	if kind == destructive.MarkUncollectible && usage.Due(observed) <= 0 {
		return ErrUsageActionNotAllowed
	}
	if kind == destructive.WaiveInvoice {
		if observed.CreditedAmount > 0 {
			return ErrUsageActionNotAllowed
		}
		hasCN, err := s.deps.db.Gen(ctx).HasInvoiceCreditNotes(ctx, gen.HasInvoiceCreditNotesParams{MerchantID: mid.UUID(), InvoiceID: id})
		if err != nil {
			return err
		}
		if hasCN {
			return ErrUsageActionNotAllowed
		}
	}
	command, err := usageInvoiceDestructiveCommand(ctx, kind, observed)
	if err != nil {
		return err
	}
	return destructive.RunLocal(ctx, s.deps.db, s.deps.destructiveAdmissions, command, func(ctx context.Context, _ pgx.Tx, txDB *db.DB) (bool, error) {
		q := txDB.Gen(ctx)
		invoice, err := lockUsageInvoice(ctx, q, mid.UUID(), id)
		if err != nil {
			return false, err
		}
		if invoice.Status == final {
			return false, nil
		}
		if invoice.Total != observed.Total || usage.Due(invoice) != usage.Due(observed) || invoice.Status != observed.Status || invoice.PaymentStatus != observed.PaymentStatus {
			return false, ErrUsageActionNotAllowed
		}
		if (invoice.CollectionID == nil) != (observed.CollectionID == nil) || invoice.CollectionID != nil && *invoice.CollectionID != *observed.CollectionID ||
			(invoice.CollectionActionID == nil) != (observed.CollectionActionID == nil) || invoice.CollectionActionID != nil && *invoice.CollectionActionID != *observed.CollectionActionID {
			return false, ErrUsageActionNotAllowed
		}
		if kind == destructive.MarkUncollectible {
			changed, err := usage.MarkUncollectible(ctx, txDB, invoice, s.now())
			if err == nil && !changed {
				err = ErrUsageActionNotAllowed
			}
			return changed, err
		}
		changed, err := usage.VoidInvoice(ctx, txDB, invoice, invoice, s.now())
		if err == nil && !changed {
			err = ErrUsageActionNotAllowed
		}
		return changed, err
	})
}

// UsageRemittance is money the merchant received for a usage invoice outside
// OpenRails. TransactionID is its identity: recording it again with the same
// terms answers the first payment.
type UsageRemittance struct {
	InvoiceID     uuid.UUID
	Amount        int64
	TransactionID string
	// PaidAt defaults to now; a replay that omits it does not compare it.
	PaidAt *time.Time
}

// RecordUsageRemittance records a remittance as a manual payment on its
// usage invoice and settles that much of what the invoice has due; what it
// brings beyond is the payer's, which no rail can refund: a charge.unexpected
// item for staff to refund it, never credit.
// created is false when the same remittance was already recorded.
func (s *Collector) RecordUsageRemittance(ctx context.Context, in UsageRemittance) (payment *gen.BillingPayment, created bool, err error) {
	if s == nil || s.deps == nil || s.deps.db == nil {
		return nil, false, fmt.Errorf("money service not initialized")
	}
	in.TransactionID = strings.TrimSpace(in.TransactionID)
	if in.InvoiceID == uuid.Nil || in.Amount <= 0 || in.TransactionID == "" {
		return nil, false, fmt.Errorf("invoice, positive amount and transaction id are required")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, false, err
	}
	err = s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		invoice, e := lockUsageInvoice(ctx, q, mid.UUID(), in.InvoiceID)
		if e != nil {
			return e
		}
		// A recorded remittance answers its replay before a paid status, a
		// reduced due amount or a later collection could refuse it.
		prior, e := q.GetPaymentByPSPTransactionID(ctx, gen.GetPaymentByPSPTransactionIDParams{MerchantID: mid.UUID(), Channel: string(models.ChannelManual), TransactionID: in.TransactionID})
		switch {
		case e == nil:
			if prior.InvoiceID == nil || *prior.InvoiceID != in.InvoiceID || prior.Amount != in.Amount || in.PaidAt != nil && !prior.OccurredAt.Equal(in.PaidAt.UTC().Truncate(time.Microsecond)) {
				return billing.ErrIdempotencyKeyReused
			}
			payment = &prior
			return nil
		case !errors.Is(e, pgx.ErrNoRows):
			return e
		}
		if invoice.PaymentStatus == string(billing.PaymentIntentProcessing) ||
			invoice.Status != string(billing.InvoiceOpen) && invoice.Status != string(billing.InvoiceUncollectible) {
			return ErrUsageActionNotAllowed
		}
		now := s.now()
		var paidAt time.Time
		if in.PaidAt != nil {
			paidAt = *in.PaidAt
		}
		if paidAt, e = payments.OccurredAt(paidAt, now); e != nil {
			return e
		}
		// The remittance is recorded at its unique key, then pays what is due;
		// the rest is the payer's, for staff to refund.
		id := uuidutil.NewV7()
		settled := min(in.Amount, usage.Due(invoice))
		if e := q.InsertInvoicePayment(ctx, gen.InsertInvoicePaymentParams{ID: id, MerchantID: mid.UUID(), CustomerID: invoice.CustomerID, InvoiceID: in.InvoiceID,
			Channel: string(models.ChannelManual), TransactionID: in.TransactionID, Amount: in.Amount, Currency: invoice.Currency, PaidAt: paidAt, Now: now, Settled: settled}); e != nil {
			if db.IsUniqueViolation(e) {
				return billing.ErrIdempotencyKeyReused
			}
			return e
		}
		if e := payments.LogInserted(ctx, q, mid.UUID(), id); e != nil {
			return e
		}
		if settled > 0 {
			if _, e := usage.Pay(ctx, s.deps.db.NewWithPgxTx(tx), mid.UUID(), in.InvoiceID, settled, &id, nil, now); e != nil {
				return e
			}
		}
		if e := refundOverpaid(ctx, s.deps.db.NewWithPgxTx(tx), id, in.Amount-settled, s.deps.clock); e != nil {
			return e
		}
		// A chargeback's reopened debt whose dispute was won meanwhile: the
		// customer paid it twice.
		if e := ledger.ResolveWonReopened(ctx, s.deps.db.NewWithPgxTx(tx), mid.UUID(), in.InvoiceID, s.deps.clock); e != nil {
			return e
		}
		row, e := q.GetInvoicePayment(ctx, gen.GetInvoicePaymentParams{MerchantID: mid.UUID(), CustomerID: invoice.CustomerID, InvoiceID: in.InvoiceID, ID: id})
		if e != nil {
			return e
		}
		created = true
		payment = &row
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return payment, created, nil
}

// A collection is the only transition that reopens an uncollectible invoice.
// Its immutable attempt ID distinguishes that new episode even with a frozen
// clock; incidental updates must never stand in for operation identity.
func usageInvoiceDestructiveCommand(ctx context.Context, kind destructive.Kind, invoice gen.BillingInvoice) (destructive.Command, error) {
	revision := "initial"
	if invoice.CollectionID != nil {
		revision = invoice.CollectionID.String()
	} else if invoice.CollectionActionID != nil {
		revision = invoice.CollectionActionID.String()
	}
	return destructive.CommandFromContext(ctx, kind, invoice.ID.String(), string(kind)+":"+invoice.ID.String()+":"+revision, struct {
		Revision, Status string
		Total, Due       int64
	}{revision, invoice.Status, invoice.Total, usage.Due(invoice)})
}
