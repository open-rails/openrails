package usage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/invoices/invoiceevent"
	"github.com/open-rails/openrails/internal/notificationinbox"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// Usage is billed on an invoice (origin usage) per customer, currency and
// period: a draft while its period runs, its lines growing as postings take
// usage and running charges, then issued and numbered: open with what its
// postings left owed, due after the customer's net terms, or paid when the
// wallet paid it all. Payments, remittances and funding pay what it has
// due; it is complete once paid. What a customer owes in a currency, its
// receivable's amount_due, is what its draft, open and uncollectible usage
// invoices leave due: every write here that changes what one has due moves
// it in the same transaction, so nothing else moves it.

// Changed runs in the transaction of every change to what an issued usage
// invoice has due or whether it is open, with the invoice before (zero for a
// newly issued one) and as it now stands, d bound to that transaction:
// delinquency announces the transition it made there. The delinquency
// module installs it.
var Changed func(ctx context.Context, d *db.DB, before, after gen.BillingInvoice, now time.Time) error

// OnPaid runs in the transaction when an issued usage invoice reaches paid
// status (either immediately at Issue when wallet credits cover all lines or
// later via Pay / ApplyCreditNote / WriteDownIssued). Modules that attach
// consolidated lines (such as postpaid commit true-ups) install it.
var OnPaid func(ctx context.Context, d *db.DB, invoice gen.BillingInvoice, now time.Time) error

func onPaid(ctx context.Context, d *db.DB, invoice gen.BillingInvoice, now time.Time) error {
	if OnPaid == nil || invoice.Origin != string(billing.InvoiceOriginUsage) || invoice.Status != string(billing.InvoicePaid) {
		return nil
	}
	return OnPaid(ctx, d, invoice, now)
}

// changed runs Changed for a usage invoice; the collection functions here
// also run a merchant invoice's automatic collection, which no delinquency
// counts.
func changed(ctx context.Context, d *db.DB, before, after gen.BillingInvoice, now time.Time) error {
	if Changed == nil || after.Origin != string(billing.InvoiceOriginUsage) || after.Status == string(billing.InvoiceDraft) {
		return nil
	}
	return Changed(ctx, d, before, after, now)
}

// CreateDraft opens the customer's draft usage invoice in currency for the
// period [start, end).
func CreateDraft(ctx context.Context, d *db.DB, merchantID, customerID uuid.UUID, currency string, start, end time.Time, method string, now time.Time) (gen.BillingInvoice, error) {
	return createDraft(ctx, d, merchantID, customerID, currency, start, end, method, nil, now)
}

// CreateReopened is a chargeback's reopened debt's own usage invoice, a
// draft its caller issues at once, over the instant now.
func CreateReopened(ctx context.Context, d *db.DB, merchantID, customerID uuid.UUID, currency string, chargeback uuid.UUID, method string, now time.Time) (gen.BillingInvoice, error) {
	return createDraft(ctx, d, merchantID, customerID, currency, now, now.Add(time.Microsecond), method, &chargeback, now)
}

func createDraft(ctx context.Context, d *db.DB, merchantID, customerID uuid.UUID, currency string, start, end time.Time, method string, reopens *uuid.UUID, now time.Time) (gen.BillingInvoice, error) {
	q := d.Gen(ctx)
	if customerID == uuid.Nil || !end.After(start) {
		return gen.BillingInvoice{}, errors.New("a usage invoice needs its customer and period")
	}
	if err := db.EnsureCustomerRowQ(ctx, q, merchantID, customerID); err != nil {
		return gen.BillingInvoice{}, err
	}
	id := uuidutil.NewV7()
	if err := q.CreateUsageDraft(ctx, gen.CreateUsageDraftParams{MerchantID: merchantID, ID: id, CustomerID: customerID, Currency: currency,
		PeriodStartsAt: start.UTC(), PeriodEndsAt: end.UTC(), CollectionMethod: method, ReopensPaymentID: reopens, Now: now}); err != nil {
		return gen.BillingInvoice{}, err
	}
	draft, err := q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: merchantID, ID: id})
	if err != nil {
		return draft, err
	}
	if err := invoiceevent.Enqueue(ctx, q, &draft, string(billing.HostEventInvoiceCreated), now, hostevents.Invoice{}); err != nil {
		return draft, err
	}
	return draft, nil
}

// Tax is the tax lines added to a draft carry: Amount is part of their total,
// Inclusive is inside their amounts.
type Tax struct {
	Amount    int64
	Inclusive int64
}

// AddDraftAmounts adds a posting's or a reopened debt's lines' total to the
// customer's draft and due of it what the wallet did not pay, moving what the
// customer owes by due (negative: a fall took back what it billed).
func AddDraftAmounts(ctx context.Context, d *db.DB, merchantID, invoiceID uuid.UUID, total, due int64, tax Tax, now time.Time) (gen.BillingInvoice, error) {
	q := d.Gen(ctx)
	draft, err := q.AddUsageDraftAmounts(ctx, gen.AddUsageDraftAmountsParams{MerchantID: merchantID, ID: invoiceID, Total: total,
		TaxAmount: tax.Amount, TaxInclusiveAmount: tax.Inclusive, Due: due, Now: now})
	if err != nil {
		return draft, err
	}
	return draft, moveDue(ctx, q, draft, due, now)
}

// ErrOwedNegative is a settlement of more than a customer owes: what is
// owed never goes below zero.
var ErrOwedNegative = errors.New("usage: a settlement exceeds what the customer owes")

// moveDue moves what the customer owes in the invoice's currency by amount,
// opening its receivable at its first amount due, and has the customer's
// money checked at commit (the amount-due alert). Nothing is ever owed in a
// merchant's unit: its invoices' due is always zero.
func moveDue(ctx context.Context, q *gen.Queries, invoice gen.BillingInvoice, amount int64, now time.Time) error {
	if amount == 0 {
		return nil
	}
	_, err := q.MoveReceivable(ctx, gen.MoveReceivableParams{MerchantID: invoice.MerchantID, CustomerID: invoice.CustomerID, Currency: invoice.Currency, Amount: amount, Now: now})
	switch {
	case errors.Is(err, pgx.ErrNoRows) && amount > 0:
		_, err = q.AddReceivable(ctx, gen.AddReceivableParams{MerchantID: invoice.MerchantID, CustomerID: invoice.CustomerID, Currency: invoice.Currency, Amount: amount, Now: now})
	case errors.Is(err, pgx.ErrNoRows), db.IsCheckViolation(err):
		err = fmt.Errorf("%w: usage invoice %s moves %d", ErrOwedNegative, invoice.ID, amount)
	}
	if err != nil {
		return err
	}
	return db.MarkBalanceChanged(ctx, q, invoice.MerchantID, invoice.CustomerID, invoice.Currency)
}

// Terms are what an issued usage invoice states: where its period ends, when
// it is due, how it is collected and the document fields it carries.
type Terms struct {
	PeriodEnd        time.Time
	DueAt            time.Time
	CollectionMethod string
	PONumber         *string
	Memo             *string
	Tax              map[string]any
	BillingContacts  any
}

// Issue issues a draft on terms, assigning its invoice number: open with what
// it has due, or paid when nothing is.
func Issue(ctx context.Context, d *db.DB, draft gen.BillingInvoice, t Terms, now time.Time) (gen.BillingInvoice, error) {
	q := d.Gen(ctx)
	tax, err := json.Marshal(nonNilMap(t.Tax))
	if err != nil {
		return draft, err
	}
	contacts := []byte("[]")
	if t.BillingContacts != nil {
		if contacts, err = json.Marshal(t.BillingContacts); err != nil {
			return draft, err
		}
		if string(contacts) == "null" {
			contacts = []byte("[]")
		}
	}
	number, err := q.NextInvoiceNumber(ctx, draft.MerchantID)
	if err != nil {
		return draft, err
	}
	paid := Due(draft) == 0
	invoice, err := q.IssueUsageInvoice(ctx, gen.IssueUsageInvoiceParams{MerchantID: draft.MerchantID, ID: draft.ID, Number: number, Paid: paid,
		PeriodEndsAt: t.PeriodEnd.UTC(), DueAt: t.DueAt.UTC(), CollectionMethod: t.CollectionMethod, PoNumber: t.PONumber, Memo: t.Memo,
		Tax: tax, BillingContacts: contacts, Now: now})
	if err != nil {
		return invoice, err
	}
	if err := invoiceevent.Enqueue(ctx, q, &invoice, string(billing.HostEventInvoiceFinalized), now, hostevents.Invoice{Number: invoice.Number}); err != nil {
		return invoice, err
	}
	if invoice.TaxProvider == string(billing.TaxProviderExternal) {
		if err := jobargs.QueueTaxCommit(ctx, q, invoice.MerchantID, invoice.ID); err != nil {
			return invoice, err
		}
	}
	if !paid {
		return invoice, changed(ctx, d, gen.BillingInvoice{}, invoice, now)
	}
	if err := onPaid(ctx, d, invoice, now); err != nil {
		return invoice, err
	}
	return invoice, invoiceevent.Enqueue(ctx, q, &invoice, "invoice.paid", now, hostevents.Invoice{Number: invoice.Number})
}

func nonNilMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

// Pay applies amount to a usage invoice, completing it when that pays it
// in full: preserving the number assigned at issue, with payment (nil for a
// balance repayment) and invoice.paid. attempt is the live collection that
// paid it, nil for any other payment, which a live collection's claim refuses.
func Pay(ctx context.Context, d *db.DB, merchantID, invoiceID uuid.UUID, amount int64, payment, attempt *uuid.UUID, now time.Time) (gen.BillingInvoice, error) {
	q := d.Gen(ctx)
	invoice, err := q.PayUsageInvoice(ctx, gen.PayUsageInvoiceParams{MerchantID: merchantID, ID: invoiceID, Amount: amount, OperationID: attempt, Now: now})
	if err != nil {
		return invoice, err
	}
	if err := moveDue(ctx, q, invoice, -amount, now); err != nil {
		return invoice, err
	}
	before := invoice
	if invoice.AmountPaid != nil {
		paid := *invoice.AmountPaid - amount
		before.AmountPaid = &paid
	}
	return complete(ctx, d, before, invoice, payment, now)
}

// ApplyCreditNote applies a credit note's applied_to_invoice_amount to an open
// usage invoice via credited_amount (not amount_paid), reduces the receivable,
// and completes the invoice with notification and delinquency cleanup when
// nothing remains due.
func ApplyCreditNote(ctx context.Context, d *db.DB, before gen.BillingInvoice, amount int64, now time.Time) (gen.BillingInvoice, error) {
	q := d.Gen(ctx)
	after, err := q.ApplyCreditNoteToInvoice(ctx, gen.ApplyCreditNoteToInvoiceParams{
		MerchantID: before.MerchantID,
		ID:         before.ID,
		Amount:     amount,
		Now:        now,
	})
	if err != nil {
		return before, err
	}
	if err := moveDue(ctx, q, after, -amount, now); err != nil {
		return after, err
	}
	return complete(ctx, d, before, after, nil, now)
}

// complete completes an issued usage invoice its payment, credit note, or
// write-down left nothing due: preserving the number assigned at issue, with
// payment (nil for none) and invoice.paid. Any other it leaves, reporting the
// change. A draft completes when it is issued.
func complete(ctx context.Context, d *db.DB, before, invoice gen.BillingInvoice, payment *uuid.UUID, now time.Time) (gen.BillingInvoice, error) {
	if invoice.Status == string(billing.InvoiceDraft) || invoice.AmountPaid == nil || *invoice.AmountPaid+invoice.CreditedAmount != invoice.Total {
		return invoice, changed(ctx, d, before, invoice, now)
	}
	if invoice.Number == nil {
		return invoice, fmt.Errorf("usage invoice %s has no number", invoice.ID)
	}
	q := d.Gen(ctx)
	if c, err := q.CompleteUsageInvoice(ctx, gen.CompleteUsageInvoiceParams{MerchantID: invoice.MerchantID, ID: invoice.ID, PaymentID: payment, Now: now}); err != nil || c != 1 {
		return invoice, errors.Join(err, fmt.Errorf("usage invoice %s did not complete", invoice.ID))
	}
	invoice.Status, invoice.PaymentStatus = string(billing.InvoicePaid), string(billing.PaymentIntentSucceeded)
	data := hostevents.Invoice{Number: invoice.Number}
	if payment != nil {
		data.PaymentID = (*billing.PaymentID)(payment)
	}
	if err := invoiceevent.Enqueue(ctx, q, &invoice, "invoice.paid", now, data); err != nil {
		return invoice, err
	}
	if err := notificationinbox.ResolveInvoice(ctx, d, before); err != nil {
		return invoice, err
	}
	if err := onPaid(ctx, d, invoice, now); err != nil {
		return invoice, err
	}
	return invoice, changed(ctx, d, before, invoice, now)
}

// StartCollection makes the operation the collection of an open (or
// uncollectible) usage invoice, live until the operation ends.
func StartCollection(ctx context.Context, d *db.DB, invoice gen.BillingInvoice, operation, psp uuid.UUID, method uuid.UUID, amount int64, now time.Time) error {
	q := d.Gen(ctx)
	bound, err := q.BindActionCollection(ctx, gen.BindActionCollectionParams{MerchantID: invoice.MerchantID, ID: operation, CustomerID: invoice.CustomerID, InvoiceID: &invoice.ID,
		Amount: amount, Currency: invoice.Currency, Now: now})
	if err != nil || bound != 1 {
		return errors.Join(err, fmt.Errorf("usage invoice %s took no collection", invoice.ID))
	}
	n, err := q.StartUsageCollection(ctx, gen.StartUsageCollectionParams{MerchantID: invoice.MerchantID, ID: invoice.ID, OperationID: operation, PaymentMethodID: method, PspID: psp, Now: now})
	if err != nil || n != 1 {
		return errors.Join(err, fmt.Errorf("usage invoice %s took no collection", invoice.ID))
	}
	if invoice.Status != string(billing.InvoiceUncollectible) {
		return nil
	}
	// Collecting an uncollectible invoice reopens it.
	after := invoice
	after.Status, after.CollectionID, after.CollectionActionID = string(billing.InvoiceOpen), nil, &operation
	return changed(ctx, d, invoice, after, now)
}

// EndCollection ends a collection that moved no money (not executed) or
// whose payment Pay already applied: an invoice still owed takes payment
// again, next scheduled at next (nil: none). The operation's completion
// closes the operation.
func EndCollection(ctx context.Context, d *db.DB, merchantID, invoiceID, operation uuid.UUID, next *time.Time, now time.Time) error {
	q := d.Gen(ctx)
	n, err := q.EndUsageCollection(ctx, gen.EndUsageCollectionParams{MerchantID: merchantID, ID: invoiceID, OperationID: operation, NextAttemptAt: next, Now: now})
	if err != nil || n == 0 {
		return err
	}
	invoice, err := q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: merchantID, ID: invoiceID})
	if err != nil {
		return err
	}
	return changed(ctx, d, inCollection(invoice), invoice, now)
}

// DeclineCollection records a declined collection with the dunning case it
// left: the invoice is open again with why, its next try scheduled or a wait
// for a card, or uncollectible when terminal.
func DeclineCollection(ctx context.Context, d *db.DB, merchantID, invoiceID, operation uuid.UUID, failure billing.PaymentFailure, terminal bool, c collection.Case, now time.Time) error {
	q := d.Gen(ctx)
	raw, err := json.Marshal(failure)
	if err != nil {
		return err
	}
	saved := c.Save(merchantID, now)
	n, err := q.RecordUsageCollectionFailure(ctx, gen.RecordUsageCollectionFailureParams{MerchantID: merchantID, ID: invoiceID, OperationID: operation,
		Terminal: terminal, Declines: saved.Declines, TransientDeclines: saved.TransientDeclines, DeclinedAt: c.DeclinedAt, AdvisedAt: c.AdvisedAt, Wait: saved.Wait,
		RetryReason: saved.RetryReason, ScheduledWindow: saved.ScheduledWindow,
		NextAttemptAt: c.NextAttemptAt, LastPaymentError: raw, Now: now})
	if err != nil || n == 0 {
		return err
	}
	invoice, err := q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: merchantID, ID: invoiceID})
	if err != nil {
		return err
	}
	if err := invoiceevent.Enqueue(ctx, q, &invoice, "invoice.payment_failed", now, hostevents.Invoice{Reason: failure.Reason}); err != nil {
		return err
	}
	if invoice.Status == string(billing.InvoiceUncollectible) {
		if err := invoiceevent.Enqueue(ctx, q, &invoice, string(billing.HostEventInvoiceMarkedUncollectible), now, hostevents.Invoice{}); err != nil {
			return err
		}
	}
	return changed(ctx, d, inCollection(invoice), invoice, now)
}

// inCollection is invoice as it stood while its collection ran.
func inCollection(invoice gen.BillingInvoice) gen.BillingInvoice {
	invoice.Status = string(billing.InvoiceOpen)
	return invoice
}

// StopCollection stops collecting an open usage invoice until the
// customer acts, with why.
func StopCollection(ctx context.Context, q *gen.Queries, merchantID, invoiceID uuid.UUID, failure billing.PaymentFailure, now time.Time) error {
	raw, err := json.Marshal(failure)
	if err != nil {
		return err
	}
	n, err := q.StopUsageCollection(ctx, gen.StopUsageCollectionParams{MerchantID: merchantID, ID: invoiceID, LastPaymentError: raw, Now: now})
	if err != nil || n != 1 {
		return errors.Join(err, fmt.Errorf("usage invoice %s collection did not stop", invoiceID))
	}
	return nil
}

// WriteDownIssued takes amount off what an issued usage invoice still has
// due, a price drop of usage it billed: a line of source carries it (one
// dated posting), its total and due fall together, and it completes when
// nothing is left due.
func WriteDownIssued(ctx context.Context, d *db.DB, invoice gen.BillingInvoice, amount int64, source, description string, now time.Time) (gen.BillingInvoice, error) {
	if amount <= 0 || amount > Due(invoice) {
		return invoice, fmt.Errorf("usage invoice %s: no write-down of %d of %d due", invoice.ID, amount, Due(invoice))
	}
	q := d.Gen(ctx)
	after, err := q.WriteDownUsageInvoice(ctx, gen.WriteDownUsageInvoiceParams{MerchantID: invoice.MerchantID, ID: invoice.ID, Amount: amount, Now: now})
	if err != nil {
		return invoice, err
	}
	if err := q.AddUsagePriceDropLine(ctx, gen.AddUsagePriceDropLineParams{MerchantID: invoice.MerchantID, ID: uuidutil.NewV7(), InvoiceID: invoice.ID,
		CustomerID: invoice.CustomerID, Description: description, Source: source, Amount: -amount, Now: now}); err != nil {
		return after, err
	}
	if err := moveDue(ctx, q, after, -amount, now); err != nil {
		return after, err
	}
	return complete(ctx, d, invoice, after, nil, now)
}

// WriteDownReopened posts a reversal's reduction of reopened debt to its
// chargeback line, total and due. It closes the invoice when nothing is due
// and voids it when the total is zero.
func WriteDownReopened(ctx context.Context, d *db.DB, invoice gen.BillingInvoice, amount, principal int64, source uuid.UUID, now time.Time) error {
	due := Due(invoice)
	if invoice.ReopensPaymentID == nil || amount <= 0 || amount > due {
		return fmt.Errorf("usage invoice %s: no write-down of %d of %d due", invoice.ID, amount, due)
	}
	q := d.Gen(ctx)
	after, err := q.WriteDownReopenedInvoice(ctx, gen.WriteDownReopenedInvoiceParams{MerchantID: invoice.MerchantID, ID: invoice.ID, Amount: amount, Now: now})
	if err != nil {
		return err
	}
	n, err := q.WriteDownChargebackLine(ctx, gen.WriteDownChargebackLineParams{MerchantID: invoice.MerchantID, Amount: amount, Now: now, InvoiceID: invoice.ID, AdjustmentPaymentID: source, AdjustmentPrincipal: principal})
	if err != nil || n != 1 {
		return errors.Join(err, fmt.Errorf("usage invoice %s: its chargeback line did not take the write-down", invoice.ID))
	}
	if err := moveDue(ctx, q, after, -amount, now); err != nil {
		return err
	}
	if after.Total == 0 {
		voided, err := VoidInvoice(ctx, d, invoice, after, now)
		if err != nil || voided {
			return err
		}
	}
	_, err = complete(ctx, d, invoice, after, nil, now)
	return err
}

// VoidInvoice voids an unpaid usage invoice and reports the transition from
// before any write-down in this transaction.
func VoidInvoice(ctx context.Context, d *db.DB, before, invoice gen.BillingInvoice, now time.Time) (bool, error) {
	q := d.Gen(ctx)
	n, err := q.VoidUsageInvoice(ctx, gen.VoidUsageInvoiceParams{MerchantID: invoice.MerchantID, ID: invoice.ID, Now: now})
	if err != nil || n == 0 {
		return false, err
	}
	// What it had due is written off: the customer no longer owes it.
	if err := moveDue(ctx, q, invoice, -Due(invoice), now); err != nil {
		return false, err
	}
	// Its committed tax is reversed; a commit still in flight queues its own
	// reversal when it lands on the void (tax.RecordCommitResult).
	if invoice.TaxProvider == string(billing.TaxProviderExternal) && invoice.ExternalTaxTransactionID != nil {
		if err := jobargs.QueueTaxReverse(ctx, q, jobargs.TaxReverseArgs{MerchantID: invoice.MerchantID, InvoiceID: invoice.ID, InvoiceVoid: true}); err != nil {
			return false, err
		}
	}
	invoice.Status, invoice.PaymentStatus = string(billing.InvoiceVoid), string(billing.PaymentIntentRequiresPaymentMethod)
	if err := invoiceevent.Enqueue(ctx, q, &invoice, "invoice.voided", now, hostevents.Invoice{}); err != nil {
		return false, err
	}
	if err := notificationinbox.ResolveInvoice(ctx, d, before); err != nil {
		return false, err
	}
	return true, changed(ctx, d, before, invoice, now)
}

// MarkUncollectible writes an open usage invoice off; collecting it
// again reopens it.
func MarkUncollectible(ctx context.Context, d *db.DB, invoice gen.BillingInvoice, now time.Time) (bool, error) {
	n, err := d.Gen(ctx).MarkUsageInvoiceUncollectible(ctx, gen.MarkUsageInvoiceUncollectibleParams{MerchantID: invoice.MerchantID, ID: invoice.ID, Now: now})
	if err != nil || n != 1 {
		return false, err
	}
	before := invoice
	invoice.Status = string(billing.InvoiceUncollectible)
	if err := invoiceevent.Enqueue(ctx, d.Gen(ctx), &invoice, string(billing.HostEventInvoiceMarkedUncollectible), now, hostevents.Invoice{}); err != nil {
		return false, err
	}
	return true, changed(ctx, d, before, invoice, now)
}

// Due is what is still owed on a usage invoice.
func Due(o gen.BillingInvoice) int64 {
	if o.AmountPaid == nil {
		return 0
	}
	return max(o.Total-*o.AmountPaid-o.CreditedAmount, 0)
}

// Paid is what of a usage invoice's total is paid.
func Paid(o gen.BillingInvoice) int64 {
	if o.AmountPaid == nil {
		return 0
	}
	return *o.AmountPaid
}
