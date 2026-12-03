package usage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/invoices/invoiceevent"
	"github.com/open-rails/openrails/internal/notificationinbox"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// Usage billed in arrears is an invoice (origin usage): a period's owed charges
// in one currency, one line per accrual source, due at finalization plus the
// customer's net terms. A funded balance, remittances and collections pay it,
// in part or whole; it is numbered and complete once paid. The money module
// owns the balance side of each transition; these are the invoice's.

// Changed runs in the transaction of every change to what a usage invoice has
// due or whether it is open, with the invoice before (zero for a new one) and
// as it now stands, d bound to that transaction: delinquency announces the
// transition it made there. The delinquency module installs it.
var Changed func(ctx context.Context, d *db.DB, before, after gen.BillingInvoice, now time.Time) error

// changed runs Changed for a usage invoice; the collection functions here
// also run a merchant invoice's automatic collection, which no delinquency
// counts.
func changed(ctx context.Context, d *db.DB, before, after gen.BillingInvoice, now time.Time) error {
	if Changed == nil || after.Origin != string(billing.InvoiceOriginUsage) {
		return nil
	}
	return Changed(ctx, d, before, after, now)
}

// maxLines is the most lines a usage invoice takes; further sources share
// the last one.
const maxLines = 100

// Line is the owed one invoice line bills.
type Line struct {
	Source string
	Amount int64
}

// Invoice is a new usage invoice.
type Invoice struct {
	CustomerID  uuid.UUID
	Currency    string
	PeriodStart time.Time
	PeriodEnd   time.Time
	// OwedThrough is the cutoff: when the last owed transaction it bills
	// was stored.
	OwedThrough time.Time
	DueAt       time.Time
	// Paid is what a funded balance already repaid of the lines' total.
	Paid             int64
	Lines            []Line
	CollectionMethod string
	PONumber         *string
	Memo             *string
	Tax              map[string]any
	BillingContacts  any
}

// Create opens the usage invoice of u's period; one the balance already
// paid in full is complete at once.
func Create(ctx context.Context, d *db.DB, merchantID uuid.UUID, u Invoice, now time.Time) (gen.BillingInvoice, error) {
	q := d.Gen(ctx)
	var total int64
	for _, l := range u.Lines {
		total += l.Amount
	}
	if u.CustomerID == uuid.Nil || len(u.Lines) == 0 || total <= 0 || u.Paid < 0 || u.Paid > total || !u.PeriodEnd.After(u.PeriodStart) || u.OwedThrough.IsZero() {
		return gen.BillingInvoice{}, errors.New("a usage invoice needs its customer, period and charges")
	}
	if err := db.EnsureCustomerRowQ(ctx, q, merchantID, u.CustomerID); err != nil {
		return gen.BillingInvoice{}, err
	}
	tax, err := json.Marshal(nonNilMap(u.Tax))
	if err != nil {
		return gen.BillingInvoice{}, err
	}
	contacts := []byte("[]")
	if u.BillingContacts != nil {
		if contacts, err = json.Marshal(u.BillingContacts); err != nil {
			return gen.BillingInvoice{}, err
		}
		if string(contacts) == "null" {
			contacts = []byte("[]")
		}
	}
	var number *int64
	if u.Paid == total {
		n, err := q.NextInvoiceNumber(ctx)
		if err != nil {
			return gen.BillingInvoice{}, err
		}
		number = &n
	}
	id := uuidutil.NewV7()
	if err := q.CreateUsageInvoice(ctx, gen.CreateUsageInvoiceParams{MerchantID: merchantID, ID: id, CustomerID: u.CustomerID, Currency: u.Currency,
		Total: total, AmountPaid: u.Paid, Number: number, PeriodStartsAt: u.PeriodStart.UTC(), PeriodEndsAt: u.PeriodEnd.UTC(), OwedThroughAt: u.OwedThrough.UTC(), DueAt: u.DueAt.UTC(),
		CollectionMethod: u.CollectionMethod, PoNumber: u.PONumber, Memo: u.Memo, Tax: tax, BillingContacts: contacts, Now: now}); err != nil {
		return gen.BillingInvoice{}, err
	}
	for i, l := range foldLines(u.Lines) {
		if err := q.CreateUsageInvoiceLine(ctx, gen.CreateUsageInvoiceLineParams{MerchantID: merchantID, ID: uuidutil.NewV7(), InvoiceID: id,
			CustomerID: u.CustomerID, Position: int32(i), Source: l.Source, Amount: l.Amount, Now: now}); err != nil {
			return gen.BillingInvoice{}, err
		}
	}
	invoice, err := q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: merchantID, ID: id})
	if err != nil {
		return invoice, err
	}
	if number == nil {
		return invoice, changed(ctx, d, gen.BillingInvoice{}, invoice, now)
	}
	return invoice, invoiceevent.Enqueue(ctx, q, &invoice, "invoice.paid", now, billing.InvoiceHostEvent{Number: number})
}

// foldLines keeps the first maxLines-1 sources and folds the rest
// into one line.
func foldLines(lines []Line) []Line {
	if len(lines) <= maxLines {
		return lines
	}
	out := append([]Line{}, lines[:maxLines-1]...)
	rest := Line{Source: "other"}
	for _, l := range lines[maxLines-1:] {
		rest.Amount += l.Amount
	}
	return append(out, rest)
}

func nonNilMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

// Pay applies amount to a usage invoice, completing it when that pays it
// in full: numbered, with payment (nil for a balance repayment) and
// invoice.paid. attempt is the live collection that paid it, nil for any
// other payment, which a live collection's claim refuses.
func Pay(ctx context.Context, d *db.DB, merchantID, invoiceID uuid.UUID, amount int64, payment, attempt *uuid.UUID, now time.Time) (gen.BillingInvoice, error) {
	q := d.Gen(ctx)
	invoice, err := q.PayUsageInvoice(ctx, gen.PayUsageInvoiceParams{MerchantID: merchantID, ID: invoiceID, Amount: amount, OperationID: attempt, Now: now})
	if err != nil {
		return invoice, err
	}
	before := invoice
	if invoice.AmountPaid != nil {
		paid := *invoice.AmountPaid - amount
		before.AmountPaid = &paid
	}
	if invoice.AmountPaid == nil || *invoice.AmountPaid != invoice.Total {
		return invoice, changed(ctx, d, before, invoice, now)
	}
	n, err := q.NextInvoiceNumber(ctx)
	if err != nil {
		return invoice, err
	}
	number := n
	if c, err := q.CompleteUsageInvoice(ctx, gen.CompleteUsageInvoiceParams{MerchantID: merchantID, ID: invoiceID, Number: number, PaymentID: payment, Now: now}); err != nil || c != 1 {
		return invoice, errors.Join(err, fmt.Errorf("usage invoice %s did not complete", invoiceID))
	}
	invoice.Status, invoice.PaymentStatus, invoice.Number = string(billing.InvoicePaid), string(billing.PaymentIntentSucceeded), &number
	data := billing.InvoiceHostEvent{Number: &number}
	if payment != nil {
		data.PaymentID = (*billing.PaymentID)(payment)
	}
	if err := invoiceevent.Enqueue(ctx, q, &invoice, "invoice.paid", now, data); err != nil {
		return invoice, err
	}
	if err := notificationinbox.ResolveInvoice(ctx, d, before); err != nil {
		return invoice, err
	}
	return invoice, changed(ctx, d, before, invoice, now)
}

// StartCollection makes the operation the collection of an open (or
// uncollectible) usage invoice, live until the operation ends.
func StartCollection(ctx context.Context, d *db.DB, invoice gen.BillingInvoice, operation, psp uuid.UUID, method uuid.UUID, amount int64, now time.Time) error {
	q := d.Gen(ctx)
	bound, err := q.BindCollection(ctx, gen.BindCollectionParams{MerchantID: invoice.MerchantID, ID: operation, CustomerID: invoice.CustomerID, InvoiceID: &invoice.ID,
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
	after.Status, after.OperationID = string(billing.InvoiceOpen), &operation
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
		NextAttemptAt: c.NextAttemptAt, LastPaymentError: raw, Now: now})
	if err != nil || n == 0 {
		return err
	}
	invoice, err := q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: merchantID, ID: invoiceID})
	if err != nil {
		return err
	}
	if err := invoiceevent.Enqueue(ctx, q, &invoice, "invoice.payment_failed", now, billing.InvoiceHostEvent{Reason: failure.Reason}); err != nil {
		return err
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

// VoidInvoice voids an unpaid usage invoice, with invoice.voided; false when it
// was not open or uncollectible.
func VoidInvoice(ctx context.Context, d *db.DB, invoice gen.BillingInvoice, now time.Time) (bool, error) {
	q := d.Gen(ctx)
	n, err := q.VoidUsageInvoice(ctx, gen.VoidUsageInvoiceParams{MerchantID: invoice.MerchantID, ID: invoice.ID, Now: now})
	if err != nil || n == 0 {
		return false, err
	}
	before := invoice
	invoice.Status, invoice.PaymentStatus = string(billing.InvoiceVoid), string(billing.PaymentIntentRequiresPaymentMethod)
	if err := invoiceevent.Enqueue(ctx, q, &invoice, "invoice.voided", now, billing.InvoiceHostEvent{}); err != nil {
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
	return true, changed(ctx, d, before, invoice, now)
}

// Due is what is still owed on a usage invoice.
func Due(o gen.BillingInvoice) int64 {
	if o.AmountPaid == nil {
		return 0
	}
	return o.Total - *o.AmountPaid
}

// Paid is what of a usage invoice's total is paid.
func Paid(o gen.BillingInvoice) int64 {
	if o.AmountPaid == nil {
		return 0
	}
	return *o.AmountPaid
}
