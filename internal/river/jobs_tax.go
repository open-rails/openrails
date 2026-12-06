package riverjobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

const (
	taxReadOnlyHold       = 30 * time.Second
	taxCommitWaitSnooze   = 5 * time.Second
	taxExternalJobTimeout = 15 * time.Second
)

// TaxCommitWorker commits finalized/settled externally-taxed invoices with
// Deps.TaxCalculator.Commit and records external_tax_transaction_id.
// It honors the merchant's ReadOnly write posture by snoozing.
type TaxCommitWorker struct {
	WorkerDefaults[jobargs.TaxCommitArgs]
	DB         *db.DB
	Clock      clockwork.Clock
	Calculator billing.TaxCalculator
	Log        *slog.Logger
}

func (w *TaxCommitWorker) Work(ctx context.Context, job *river.Job[jobargs.TaxCommitArgs]) error {
	if w.DB == nil {
		return fmt.Errorf("tax commit worker is not wired")
	}
	if job == nil || job.Args.MerchantID == uuid.Nil || job.Args.InvoiceID == uuid.Nil {
		return river.JobCancel(errors.New("tax commit: merchant_id and invoice_id are required"))
	}
	mid := billing.MerchantID(job.Args.MerchantID)
	ctx = merchant.WithID(ctx, mid)
	now := timeutil.FirstClock(w.Clock).Now().UTC()

	var (
		inv      gen.BillingInvoice
		taxLines []gen.BillingInvoiceTaxLine
		readonly bool
		missing  bool
	)
	if err := w.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
		q := w.DB.Gen(ctx)
		ro, err := readOnlyWrites(ctx, q, mid.UUID())
		if err != nil {
			return err
		}
		if ro {
			readonly = true
			return nil
		}
		row, err := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: mid.UUID(), ID: job.Args.InvoiceID})
		if errors.Is(err, pgx.ErrNoRows) {
			missing = true
			return nil
		}
		if err != nil {
			return err
		}
		inv = row
		if inv.TaxProvider != string(billing.TaxProviderExternal) || inv.ExternalTaxTransactionID != nil || inv.Number == nil ||
			inv.Status == string(billing.InvoiceVoid) || inv.Status == string(billing.InvoiceDraft) {
			return nil
		}
		lines, err := q.ListInvoiceTaxLines(ctx, gen.ListInvoiceTaxLinesParams{MerchantID: mid.UUID(), InvoiceIds: []uuid.UUID{inv.ID}})
		if err != nil {
			return err
		}
		taxLines = lines
		return nil
	}); err != nil {
		return err
	}
	if readonly {
		return river.JobSnooze(taxReadOnlyHold)
	}
	if missing || inv.TaxProvider != string(billing.TaxProviderExternal) || inv.ExternalTaxTransactionID != nil || inv.Number == nil ||
		inv.Status == string(billing.InvoiceVoid) || inv.Status == string(billing.InvoiceDraft) {
		return nil
	}
	if w.Calculator == nil {
		return errors.New("tax commit: external TaxCalculator is not wired")
	}

	money := moneyutil.Wire{}
	wireLines := tax.WireInvoiceTaxLines(&money, inv.Currency, taxLines)
	committedAt := now
	if inv.FinalizedAt != nil {
		committedAt = inv.FinalizedAt.UTC()
	}
	req := billing.TaxCommitRequest{
		MerchantID:         mid,
		InvoiceID:          billing.InvoiceID(inv.ID),
		InvoiceNumber:      *inv.Number,
		CustomerID:         billing.CustomerID(inv.CustomerID),
		Currency:           catalog.Currency(inv.Currency),
		Subtotal:           money.Amount(inv.Subtotal, inv.Currency),
		DiscountAmount:     money.Amount(inv.DiscountAmount, inv.Currency),
		TaxAmount:          money.Amount(inv.TaxAmount, inv.Currency),
		TaxInclusiveAmount: money.Amount(inv.TaxInclusiveAmount, inv.Currency),
		Total:              money.Amount(inv.Total, inv.Currency),
		Address:            tax.ParseStoredAddress(inv.TaxAddress),
		CustomerTaxID:      tax.ParseStoredTaxID(inv.CustomerTaxID),
		TaxExempt:          billing.TaxExempt(inv.TaxExempt),
		TaxLines:           wireLines,
		CommittedAt:        committedAt,
	}
	if inv.TaxCalculationID != nil {
		req.CalculationID = *inv.TaxCalculationID
	}
	if money.Err != nil {
		return river.JobCancel(fmt.Errorf("tax commit: format money: %w", money.Err))
	}

	callCtx, cancel := context.WithTimeout(ctx, taxExternalJobTimeout)
	defer cancel()
	res, err := w.Calculator.Commit(callCtx, req)
	if err != nil {
		return fmt.Errorf("tax commit: external calculator: %w", err)
	}
	txnID := strings.TrimSpace(res.TransactionID)
	if txnID == "" {
		return errors.New("tax commit: external calculator returned empty transaction_id")
	}

	return w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		locked, err := q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: mid.UUID(), ID: inv.ID})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := q.SetInvoiceExternalTaxTransactionID(ctx, gen.SetInvoiceExternalTaxTransactionIDParams{
			MerchantID:               mid.UUID(),
			ID:                       inv.ID,
			ExternalTaxTransactionID: txnID,
			Now:                      now,
		}); err != nil {
			return err
		}
		// If the invoice was voided while TaxCalculator.Commit was in flight,
		// immediately enqueue a void reversal so the external tax ledger stays
		// balanced with zero race window.
		if locked.Status == string(billing.InvoiceVoid) && locked.ExternalTaxVoidReversalID == nil {
			return jobargs.QueueTaxReverse(ctx, q, jobargs.TaxReverseArgs{
				MerchantID:  mid.UUID(),
				InvoiceID:   inv.ID,
				InvoiceVoid: true,
			})
		}
		return nil
	})
}

// TaxReverseWorker reverses external tax transactions with
// Deps.TaxCalculator.Reverse for credit notes, settled standalone refunds, and
// voided open invoices. It honors ReadOnly write posture and snoozes until
// commit records external_tax_transaction_id.
type TaxReverseWorker struct {
	WorkerDefaults[jobargs.TaxReverseArgs]
	DB         *db.DB
	Clock      clockwork.Clock
	Calculator billing.TaxCalculator
	Log        *slog.Logger
}

func (w *TaxReverseWorker) Work(ctx context.Context, job *river.Job[jobargs.TaxReverseArgs]) error {
	if w.DB == nil {
		return fmt.Errorf("tax reverse worker is not wired")
	}
	if job == nil || job.Args.MerchantID == uuid.Nil || job.Args.InvoiceID == uuid.Nil ||
		(job.Args.CreditNoteID == nil && job.Args.PaymentID == nil && !job.Args.InvoiceVoid) {
		return river.JobCancel(errors.New("tax reverse: merchant_id, invoice_id, and credit_note_id, payment_id, or invoice_void are required"))
	}
	mid := billing.MerchantID(job.Args.MerchantID)
	ctx = merchant.WithID(ctx, mid)
	now := timeutil.FirstClock(w.Clock).Now().UTC()

	var (
		inv        gen.BillingInvoice
		cn         *gen.BillingCreditNote
		pmt        *gen.BillingPayment
		voidInv    bool
		readonly   bool
		missing    bool
		waitCommit bool
		alreadySet bool
	)
	if err := w.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
		q := w.DB.Gen(ctx)
		ro, err := readOnlyWrites(ctx, q, mid.UUID())
		if err != nil {
			return err
		}
		if ro {
			readonly = true
			return nil
		}
		row, err := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: mid.UUID(), ID: job.Args.InvoiceID})
		if errors.Is(err, pgx.ErrNoRows) {
			missing = true
			return nil
		}
		if err != nil {
			return err
		}
		inv = row
		if inv.TaxProvider != string(billing.TaxProviderExternal) {
			alreadySet = true
			return nil
		}
		if inv.ExternalTaxTransactionID == nil {
			if job.Args.InvoiceVoid && inv.Status == string(billing.InvoiceVoid) {
				// Never committed to external engine; nothing to reverse.
				alreadySet = true
				return nil
			}
			waitCommit = true
			return nil
		}
		if job.Args.InvoiceVoid {
			if inv.Status != string(billing.InvoiceVoid) || inv.ExternalTaxVoidReversalID != nil {
				alreadySet = true
				return nil
			}
			voidInv = true
			return nil
		}
		if job.Args.CreditNoteID != nil {
			c, err := q.GetCreditNote(ctx, gen.GetCreditNoteParams{MerchantID: mid.UUID(), ID: *job.Args.CreditNoteID})
			if errors.Is(err, pgx.ErrNoRows) {
				missing = true
				return nil
			}
			if err != nil {
				return err
			}
			if c.ExternalTaxReversalID != nil {
				alreadySet = true
				return nil
			}
			cn = &c
			return nil
		}
		p, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: mid.UUID(), ID: *job.Args.PaymentID})
		if errors.Is(err, pgx.ErrNoRows) {
			missing = true
			return nil
		}
		if err != nil {
			return err
		}
		if p.ExternalTaxReversalID != nil || p.Status == nil || *p.Status != string(billing.PaymentSucceeded) {
			alreadySet = true
			return nil
		}
		pmt = &p
		return nil
	}); err != nil {
		return err
	}
	if readonly {
		return river.JobSnooze(taxReadOnlyHold)
	}
	if missing || alreadySet {
		return nil
	}
	if waitCommit {
		return river.JobSnooze(taxCommitWaitSnooze)
	}
	if w.Calculator == nil {
		return errors.New("tax reverse: external TaxCalculator is not wired")
	}

	money := moneyutil.Wire{}
	req := billing.TaxReversalRequest{
		MerchantID:            mid,
		InvoiceID:             billing.InvoiceID(inv.ID),
		ExternalTransactionID: *inv.ExternalTaxTransactionID,
		Currency:              catalog.Currency(inv.Currency),
		ReversedAt:            now,
	}
	if voidInv {
		if inv.Number != nil {
			req.Reference = fmt.Sprintf("void:%d", *inv.Number)
		} else {
			req.Reference = "void:" + inv.ID.String()
		}
		req.Reason = "invoice_void"
		req.Amount = money.Amount(inv.Total, inv.Currency)
		req.TaxAmount = money.Amount(inv.TaxAmount+inv.TaxInclusiveAmount, inv.Currency)
		if inv.VoidedAt != nil {
			req.ReversedAt = inv.VoidedAt.UTC()
		}
	} else if cn != nil {
		id := billing.CreditNoteID(cn.ID)
		req.CreditNoteID = &id
		req.Reference = cn.Number
		req.Reason = cn.Reason
		req.Amount = money.Amount(cn.Total, inv.Currency)
		req.TaxAmount = money.Amount(cn.TaxAmount+cn.TaxInclusiveAmount, inv.Currency)
		req.ReversedAt = cn.IssuedAt.UTC()
	} else if pmt != nil {
		id := billing.PaymentID(pmt.ID)
		req.PaymentID = &id
		req.Reference = id.String()
		if pmt.RefundReason != nil {
			req.Reason = *pmt.RefundReason
		}
		gross := -pmt.Amount
		if gross < 0 {
			gross = 0
		}
		var taxAmt int64
		if pmt.TaxReversedAmount != nil {
			taxAmt = *pmt.TaxReversedAmount
		}
		req.Amount = money.Amount(gross, inv.Currency)
		req.TaxAmount = money.Amount(taxAmt, inv.Currency)
		req.ReversedAt = pmt.OccurredAt.UTC()
	}
	if money.Err != nil {
		return river.JobCancel(fmt.Errorf("tax reverse: format money: %w", money.Err))
	}

	callCtx, cancel := context.WithTimeout(ctx, taxExternalJobTimeout)
	defer cancel()
	res, err := w.Calculator.Reverse(callCtx, req)
	if err != nil {
		return fmt.Errorf("tax reverse: external calculator: %w", err)
	}
	revID := strings.TrimSpace(res.ReversalID)
	if revID == "" {
		return errors.New("tax reverse: external calculator returned empty reversal_id")
	}

	return w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if voidInv {
			_, err := q.SetInvoiceExternalTaxVoidReversalID(ctx, gen.SetInvoiceExternalTaxVoidReversalIDParams{
				MerchantID:                mid.UUID(),
				ID:                        inv.ID,
				ExternalTaxVoidReversalID: revID,
				Now:                       now,
			})
			return err
		}
		if cn != nil {
			_, err := q.SetCreditNoteExternalTaxReversalID(ctx, gen.SetCreditNoteExternalTaxReversalIDParams{
				MerchantID:            mid.UUID(),
				ID:                    cn.ID,
				ExternalTaxReversalID: revID,
			})
			return err
		}
		_, err := q.SetPaymentExternalTaxReversalID(ctx, gen.SetPaymentExternalTaxReversalIDParams{
			MerchantID:            mid.UUID(),
			ID:                    pmt.ID,
			ExternalTaxReversalID: revID,
		})
		return err
	})
}
