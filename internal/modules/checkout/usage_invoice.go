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
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// A customer's usage is billed on one invoice per currency and period
// (usage_posting.go): issued at the period's end, earlier once what it owes
// reaches its threshold or a chargeback reopens debt, at an agreement's end,
// or on an explicit close.

var (
	ErrUsageActionNotAllowed = errors.New("usage invoice action is not allowed in its current state")
	ErrPaymentExceedsDue     = errors.New("payment amount exceeds what the usage invoice has due")
)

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
// claimed, so the balance stops counting it as owed.
func (s *MoneyService) VoidUsageInvoice(ctx context.Context, id uuid.UUID) error {
	return s.destructiveUsageInvoice(ctx, id, destructive.WaiveInvoice)
}

// MarkUsageInvoiceUncollectible stops collection while retaining the debt. A
// later reopened invoice has a new admitted revision, not the old allowance.
func (s *MoneyService) MarkUsageInvoiceUncollectible(ctx context.Context, id uuid.UUID) error {
	return s.destructiveUsageInvoice(ctx, id, destructive.MarkUncollectible)
}

func (s *MoneyService) destructiveUsageInvoice(ctx context.Context, id uuid.UUID, kind destructive.Kind) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	observed, err := s.db.Gen(ctx).GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: mid.UUID(), ID: id})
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
	command, err := usageInvoiceDestructiveCommand(ctx, kind, observed)
	if err != nil {
		return err
	}
	return destructive.RunLocal(ctx, s.db, s.destructiveAdmissions, command, func(ctx context.Context, _ pgx.Tx, txDB *db.DB) (bool, error) {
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
		if (invoice.OperationID == nil) != (observed.OperationID == nil) || invoice.OperationID != nil && *invoice.OperationID != *observed.OperationID {
			return false, ErrUsageActionNotAllowed
		}
		if kind == destructive.MarkUncollectible {
			changed, err := usage.MarkUncollectible(ctx, txDB, invoice, s.now())
			if err == nil && !changed {
				err = ErrUsageActionNotAllowed
			}
			return changed, err
		}
		due := usage.Due(invoice)
		changed, err := usage.VoidInvoice(ctx, txDB, invoice, s.now())
		if err != nil {
			return false, err
		}
		if !changed {
			return false, ErrUsageActionNotAllowed
		}
		if due > 0 {
			_, err = ledger.NewBook(q, mid.UUID(), s.now).WriteOff(ctx, invoice.CustomerID, moneyutil.NormalizeCurrency(invoice.Currency), due,
				ledger.Coord{Operation: ledger.OpInvoiceVoid, Source: "invoice_void", SourceID: id.String()}, &id)
		}
		return true, err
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
// usage invoice and settles that much of what the invoice claims. created is
// false when the same remittance was already recorded.
func (s *MoneyService) RecordUsageRemittance(ctx context.Context, in UsageRemittance) (payment *models.Payment, created bool, err error) {
	if s == nil || s.db == nil {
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
	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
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
			payment, e = models.PaymentFromGen(prior)
			return e
		case !errors.Is(e, pgx.ErrNoRows):
			return e
		}
		if invoice.PaymentStatus == string(billing.PaymentIntentProcessing) ||
			invoice.Status != string(billing.InvoiceOpen) && invoice.Status != string(billing.InvoiceUncollectible) {
			return ErrUsageActionNotAllowed
		}
		if in.Amount > usage.Due(invoice) {
			return ErrPaymentExceedsDue
		}
		now := s.now()
		var paidAt time.Time
		if in.PaidAt != nil {
			paidAt = *in.PaidAt
		}
		if paidAt, e = payments.OccurredAt(paidAt, now); e != nil {
			return e
		}
		// The remittance is recorded, then pays the owed at its unique key.
		id := uuidutil.NewV7()
		if e := q.InsertInvoicePayment(ctx, gen.InsertInvoicePaymentParams{ID: id, MerchantID: mid.UUID(), CustomerID: invoice.CustomerID, InvoiceID: in.InvoiceID,
			Channel: string(models.ChannelManual), TransactionID: in.TransactionID, Amount: in.Amount, Currency: invoice.Currency, PaidAt: paidAt, Now: now}); e != nil {
			if db.IsUniqueViolation(e) {
				return billing.ErrIdempotencyKeyReused
			}
			return e
		}
		coord := ledger.Coord{Operation: ledger.OpManualInvoicePayment, Source: "manual_invoice_payment", SourceID: in.TransactionID}
		tr, e := ledger.NewBook(q, mid.UUID(), s.now).Pay(ctx, invoice.CustomerID, moneyutil.NormalizeCurrency(invoice.Currency), in.Amount, coord, &in.InvoiceID, &id)
		if e != nil {
			return e
		}
		if -tr.Owed != in.Amount || tr.InvoiceID == nil || *tr.InvoiceID != in.InvoiceID || tr.PaymentID == nil || *tr.PaymentID != id {
			return billing.ErrIdempotencyKeyReused
		}
		if e := payments.LogInserted(ctx, q, mid.UUID(), id); e != nil {
			return e
		}
		if _, e := usage.Pay(ctx, s.db.NewWithPgxTx(tx), mid.UUID(), in.InvoiceID, in.Amount, &id, nil, now); e != nil {
			return e
		}
		row, e := q.GetInvoicePayment(ctx, gen.GetInvoicePaymentParams{MerchantID: mid.UUID(), CustomerID: invoice.CustomerID, InvoiceID: in.InvoiceID, ID: id})
		if e != nil {
			return e
		}
		created = true
		payment, e = models.PaymentFromGen(row)
		return e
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
	if invoice.OperationID != nil {
		revision = invoice.OperationID.String()
	}
	return destructive.CommandFromContext(ctx, kind, invoice.ID.String(), string(kind)+":"+invoice.ID.String()+":"+revision, struct {
		Revision, Status string
		Total, Due       int64
	}{revision, invoice.Status, invoice.Total, usage.Due(invoice)})
}
