package invoices

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/modules/discounts"
	"github.com/open-rails/openrails/internal/modules/invoices/fulfil"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/notificationinbox"
	"github.com/open-rails/openrails/internal/ownership"
	"github.com/open-rails/openrails/internal/servicelog"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// A renewal of an engine-owned subscription is an invoice (origin
// subscription): one per subscription and period, due when the period
// starts. Each collection operation the due pass or the customer starts is
// bound to it; the operation's completion settles the invoice in its own
// transaction. The subscription's
// lifecycle (period, dunning) stays the subscription's; the invoice is what
// the customer owes and pays.

// RenewalLine is one recurring subscription item billed on a renewal invoice.
type RenewalLine struct {
	SubscriptionItemID    *uuid.UUID
	PriceID               uuid.UUID
	ProductID             uuid.UUID
	Description           string
	Quantity              *int
	UnitAmount            int64
	Amount                int64
	DiscountAmount        int64
	TaxAmount             int64
	TaxInclusiveAmount    int64
	BillingIntervalHours  *int
	BillingIntervalMonths *int
	AccessDurationHours   *int
	CreditGrant           *models.CreditGrantSnapshot
}

// Renewal is one period of a subscription, at its frozen terms.
type Renewal struct {
	SubscriptionID     uuid.UUID
	SubscriptionItemID *uuid.UUID
	CustomerID         uuid.UUID
	PriceID            uuid.UUID
	ProductID          uuid.UUID
	Description        string
	// Quantity is the seats of a per-seat price; Amount is the period's
	// total (Subtotal - DiscountAmount + TaxAmount).
	Quantity              *int
	Subtotal              int64
	DiscountAmount        int64
	TaxAmount             int64
	TaxInclusiveAmount    int64
	Amount                int64
	DiscountID            *uuid.UUID
	DiscountCodeID        *uuid.UUID
	DiscountSnapshot      *models.DiscountSnapshot
	TaxProvider           billing.TaxProvider
	TaxProviderKey        *string
	TaxBehavior           *billing.TaxBehavior
	TaxValuation          *billing.TaxValuation
	TaxCalculationID      *string
	TaxAddress            *billing.TaxAddress
	TaxExempt             billing.TaxExempt
	CustomerTaxID         *billing.TaxID
	TaxLines              []tax.CalculatedTaxLine
	Currency              string
	PeriodStart           time.Time
	PeriodEnd             time.Time
	BillingIntervalHours  *int
	BillingIntervalMonths *int
	AccessDurationHours   *int
	CreditGrant           *models.CreditGrantSnapshot
	// Lines are the individual recurring items billed on this renewal invoice.
	// When empty, a single line is synthesized from the top-level fields.
	Lines []RenewalLine
	// CollectionMethod is how the renewal is collected: charge_automatically
	// (the default) when its card can be charged, send_invoice when the
	// customer must pay it by its case's end.
	CollectionMethod string
}

// OpenRenewal is the invoice of r's period, created the first time.
// method is r's collection method, charge_automatically unless set.
func (r Renewal) method() string {
	if r.CollectionMethod == "" {
		return string(billing.CollectChargeAutomatically)
	}
	return r.CollectionMethod
}

func OpenRenewal(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, r Renewal, now time.Time) (gen.BillingInvoice, error) {
	if r.SubscriptionID == uuid.Nil || r.CustomerID == uuid.Nil || r.PriceID == uuid.Nil || !r.PeriodEnd.After(r.PeriodStart) || r.Amount < 0 {
		return gen.BillingInvoice{}, errors.New("a renewal invoice needs its subscription, customer, price and period")
	}
	if err := db.EnsureCustomerRowQ(ctx, q, merchantID, r.CustomerID); err != nil {
		return gen.BillingInvoice{}, err
	}
	id := uuidutil.NewV7()
	start := r.PeriodStart.UTC()
	if existing, err := q.GetRenewalInvoice(ctx, gen.GetRenewalInvoiceParams{MerchantID: merchantID, SubscriptionID: r.SubscriptionID, PeriodStartsAt: start}); err == nil {
		return existing, nil
	} else if !db.IsNotFound(err) {
		return gen.BillingInvoice{}, err
	}
	if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: merchantID, ID: r.CustomerID}); err != nil {
		return gen.BillingInvoice{}, err
	}
	if existing, err := q.GetRenewalInvoice(ctx, gen.GetRenewalInvoiceParams{MerchantID: merchantID, SubscriptionID: r.SubscriptionID, PeriodStartsAt: start}); err == nil {
		return existing, nil
	} else if !db.IsNotFound(err) {
		return gen.BillingInvoice{}, err
	}
	subtotal := r.Subtotal
	if subtotal == 0 && r.DiscountAmount == 0 && r.TaxAmount == 0 {
		subtotal = r.Amount
	}
	var discountSnap []byte
	if r.DiscountSnapshot != nil {
		var err error
		discountSnap, err = json.Marshal(r.DiscountSnapshot)
		if err != nil {
			return gen.BillingInvoice{}, err
		}
	}
	taxProvider := string(r.TaxProvider)
	if taxProvider == "" {
		taxProvider = string(billing.TaxProviderNone)
	}
	taxExempt := string(r.TaxExempt)
	if taxExempt == "" {
		taxExempt = string(billing.TaxExemptNone)
	}
	taxAddrRaw, err := tax.MarshalOptionalJSON(r.TaxAddress)
	if err != nil {
		return gen.BillingInvoice{}, err
	}
	custTaxIDRaw, err := tax.MarshalOptionalJSON(r.CustomerTaxID)
	if err != nil {
		return gen.BillingInvoice{}, err
	}
	taxValRaw, err := tax.MarshalOptionalJSON(r.TaxValuation)
	if err != nil {
		return gen.BillingInvoice{}, err
	}
	lines := r.Lines
	if len(lines) == 0 {
		unit := subtotal
		if r.Quantity != nil && *r.Quantity > 1 {
			unit = subtotal / int64(*r.Quantity)
		}
		itemID := r.SubscriptionItemID
		if itemID == nil {
			if primary, perr := q.GetPrimarySubscriptionItem(ctx, gen.GetPrimarySubscriptionItemParams{
				MerchantID:     merchantID,
				SubscriptionID: r.SubscriptionID,
			}); perr == nil {
				pid := primary.ID
				itemID = &pid
			} else if !db.IsNotFound(perr) {
				return gen.BillingInvoice{}, perr
			}
		}
		lines = []RenewalLine{{
			SubscriptionItemID:    itemID,
			PriceID:               r.PriceID,
			ProductID:             r.ProductID,
			Description:           r.Description,
			Quantity:              r.Quantity,
			UnitAmount:            unit,
			Amount:                subtotal,
			DiscountAmount:        r.DiscountAmount,
			TaxAmount:             r.TaxAmount,
			TaxInclusiveAmount:    r.TaxInclusiveAmount,
			BillingIntervalHours:  r.BillingIntervalHours,
			BillingIntervalMonths: r.BillingIntervalMonths,
			AccessDurationHours:   r.AccessDurationHours,
			CreditGrant:           r.CreditGrant,
		}}
	}
	type preparedRenewalLine struct {
		create   gen.CreateInvoiceLineParams
		produced gen.SetInvoiceLineProducedParams
	}
	preparedLines := make([]preparedRenewalLine, 0, len(lines))
	lineIDs := make([]uuid.UUID, 0, len(lines))
	for pos, ln := range lines {
		var credit []byte
		if ln.CreditGrant != nil {
			if err := ln.CreditGrant.Validate(); err != nil {
				return gen.BillingInvoice{}, err
			}
			var err error
			if credit, err = json.Marshal(ln.CreditGrant); err != nil {
				return gen.BillingInvoice{}, err
			}
		}
		quantity, err := LineInt32(ln.Quantity)
		if err != nil {
			return gen.BillingInvoice{}, err
		}
		interval, err := LineInt32(ln.BillingIntervalHours)
		if err != nil {
			return gen.BillingInvoice{}, err
		}
		months, err := LineInt32(ln.BillingIntervalMonths)
		if err != nil {
			return gen.BillingInvoice{}, err
		}
		access, err := LineInt32(ln.AccessDurationHours)
		if err != nil {
			return gen.BillingInvoice{}, err
		}
		unit := ln.UnitAmount
		if unit == 0 && ln.Amount > 0 {
			unit = ln.Amount
			if ln.Quantity != nil && *ln.Quantity > 1 {
				unit = ln.Amount / int64(*ln.Quantity)
			}
		}
		product, err := q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: merchantID, ID: ln.ProductID})
		if err != nil {
			return gen.BillingInvoice{}, err
		}
		claim := ownership.Key(product.ID, product.TierGroup)
		lineID := uuidutil.NewV7()
		preparedLines = append(preparedLines, preparedRenewalLine{
			create: gen.CreateInvoiceLineParams{
				MerchantID: merchantID, ID: lineID, InvoiceID: id, CustomerID: r.CustomerID, Position: int32(pos), // #nosec G115 -- capped by MaxSubscriptionItems
				PriceID: ln.PriceID, ProductID: ln.ProductID, Description: ln.Description, Quantity: quantity,
				UnitAmount: unit, Amount: ln.Amount, DiscountAmount: ln.DiscountAmount,
				TaxAmount: ln.TaxAmount, TaxInclusiveAmount: ln.TaxInclusiveAmount,
				Ownership: string(catalog.OwnershipUnique), ClaimKey: &claim,
				BillingIntervalHours: interval, BillingIntervalMonths: months, AccessDurationHours: access,
				CreditGrant: credit, Now: now,
			},
			produced: gen.SetInvoiceLineProducedParams{
				MerchantID:         merchantID,
				ID:                 lineID,
				SubscriptionID:     &r.SubscriptionID,
				SubscriptionItemID: ln.SubscriptionItemID,
			},
		})
		lineIDs = append(lineIDs, lineID)
	}
	number, err := q.NextInvoiceNumber(ctx, merchantID)
	if err != nil {
		return gen.BillingInvoice{}, err
	}
	n, err := q.CreateRenewalInvoice(ctx, gen.CreateRenewalInvoiceParams{
		MerchantID: merchantID, ID: id, CustomerID: r.CustomerID, Currency: r.Currency,
		Subtotal: subtotal, DiscountAmount: r.DiscountAmount,
		TaxAmount: r.TaxAmount, TaxInclusiveAmount: r.TaxInclusiveAmount,
		TaxProvider: taxProvider, TaxProviderKey: r.TaxProviderKey, TaxBehavior: tax.BehaviorStringPtr(r.TaxBehavior), TaxValuation: taxValRaw,
		TaxCalculationID: r.TaxCalculationID,
		TaxAddress:       taxAddrRaw, TaxExempt: taxExempt, CustomerTaxID: custTaxIDRaw,
		Total:      r.Amount,
		DiscountID: r.DiscountID, DiscountCodeID: r.DiscountCodeID, DiscountSnapshot: discountSnap,
		Number: number, SubscriptionID: r.SubscriptionID, PeriodStartsAt: start, PeriodEndsAt: r.PeriodEnd.UTC(),
		DueAt: start, Now: now, CollectionMethod: r.method(),
	})
	if err != nil {
		return gen.BillingInvoice{}, err
	}
	// Another transaction opened the period's invoice first.
	if n == 0 {
		if given, err := q.ReturnInvoiceNumber(ctx, gen.ReturnInvoiceNumberParams{MerchantID: merchantID, Number: number}); err != nil || given != 1 {
			return gen.BillingInvoice{}, errors.Join(err, fmt.Errorf("renewal invoice number %d was not given back", number))
		}
	}
	if n == 1 {
		for _, pl := range preparedLines {
			if err := q.CreateInvoiceLine(ctx, pl.create); err != nil {
				return gen.BillingInvoice{}, err
			}
			if err := q.SetInvoiceLineProduced(ctx, pl.produced); err != nil {
				return gen.BillingInvoice{}, err
			}
		}
		if len(r.TaxLines) > 0 {
			if err := insertInvoiceTaxLines(ctx, q, merchantID, id, lineIDs, r.TaxLines, now); err != nil {
				return gen.BillingInvoice{}, err
			}
		}
		if taxProvider == string(billing.TaxProviderExternal) {
			if err := jobargs.QueueTaxCommit(ctx, q, merchantID, id); err != nil {
				return gen.BillingInvoice{}, err
			}
		}
	}
	invoice, err := q.GetRenewalInvoice(ctx, gen.GetRenewalInvoiceParams{MerchantID: merchantID, SubscriptionID: r.SubscriptionID, PeriodStartsAt: start})
	if err != nil {
		return invoice, err
	}
	if n == 1 {
		if err := invoiceEvent(ctx, q, &invoice, string(billing.HostEventInvoiceCreated), now, hostevents.Invoice{}); err != nil {
			return invoice, err
		}
		if err := invoiceEvent(ctx, q, &invoice, string(billing.HostEventInvoiceFinalized), now, hostevents.Invoice{}); err != nil {
			return invoice, err
		}
	}
	return invoice, nil
}

// StartRenewalCollection makes the operation the renewal invoice's
// collection: its payment is with the provider until the operation completes.
func StartRenewalCollection(ctx context.Context, q *gen.Queries, invoice gen.BillingInvoice, operation, psp uuid.UUID, method *uuid.UUID, now time.Time) error {
	if invoice.Origin != string(billing.InvoiceOriginSubscription) || invoice.PeriodEndsAt == nil {
		return errors.New("a renewal attempt pays a renewal invoice")
	}
	if invoice.Status != string(billing.InvoiceOpen) || invoice.PaymentStatus == string(billing.PaymentIntentProcessing) {
		return fmt.Errorf("renewal invoice %s is %s", invoice.ID, invoice.Status)
	}
	if n, err := q.BindActionCollection(ctx, gen.BindActionCollectionParams{MerchantID: invoice.MerchantID, ID: operation, CustomerID: invoice.CustomerID, InvoiceID: &invoice.ID,
		Amount: max(invoice.Total-invoice.CreditedAmount, 0), Currency: invoice.Currency, Now: now}); err != nil || n != 1 {
		return errors.Join(err, fmt.Errorf("renewal invoice %s took no collection", invoice.ID))
	}
	if n, err := q.StartInvoiceActionCollection(ctx, gen.StartInvoiceActionCollectionParams{MerchantID: invoice.MerchantID, ID: invoice.ID, OperationID: operation, PaymentMethodID: method, PspID: psp, Now: now}); err != nil || n != 1 {
		return errors.Join(err, fmt.Errorf("renewal invoice %s took no collection", invoice.ID))
	}
	_, err := q.SetInvoicePending(ctx, gen.SetInvoicePendingParams{MerchantID: invoice.MerchantID, ID: invoice.ID, OperationID: operation, PaymentStatus: string(billing.PaymentIntentProcessing), Now: now})
	return err
}

// RenewalPaid completes the renewal invoice its collection paid, in the
// collection's completion transaction: preserving the number assigned when it
// opened, linked to the payment the renewal recorded, with invoice.paid. A
// renewal whose subscription ended without receiving this paid period is void
// instead, with the refunded payment. keepCanceled means the lifecycle granted
// the period without resuming renewal. payment is nil when a reversal recorded
// none.
func (s *Service) RenewalPaid(ctx context.Context, d *db.DB, merchantID, invoiceID, attemptID uuid.UUID, payment *uuid.UUID, transactionID string, now time.Time, keepCanceled bool) error {
	q := d.Gen(ctx)
	invoice, err := q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: merchantID, ID: invoiceID})
	if err != nil {
		return err
	}
	if payment != nil {
		n, err := q.LinkAcceptedRenewalPaymentInvoice(ctx, gen.LinkAcceptedRenewalPaymentInvoiceParams{MerchantID: merchantID, InvoiceID: invoiceID, PaymentID: *payment})
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("renewal payment does not belong to this invoice")
		}
	}
	if payment != nil {
		if _, err := q.SetActionPaymentID(ctx, gen.SetActionPaymentIDParams{MerchantID: merchantID, ID: attemptID, PaymentID: *payment, Now: &now}); err != nil {
			return err
		}
	}
	if invoice.Status != string(billing.InvoiceOpen) {
		return nil
	}
	ended, err := renewalEnded(ctx, q, invoice)
	if err != nil {
		return err
	}
	if ended && !keepCanceled {
		return voidRenewal(ctx, d, &invoice, payment, now)
	}
	if payment == nil && invoice.Total > invoice.CreditedAmount {
		return fmt.Errorf("renewal invoice %s was paid without a payment", invoiceID)
	}
	if invoice.Number == nil {
		return fmt.Errorf("renewal invoice %s has no number", invoiceID)
	}
	if n, err := q.SetInvoicePaid(ctx, gen.SetInvoicePaidParams{MerchantID: merchantID, ID: invoiceID, PaymentID: payment, Now: now}); err != nil || n != 1 {
		return errors.Join(err, fmt.Errorf("renewal invoice %s did not complete", invoiceID))
	}
	if err := s.fulfilment.FulfilRenewal(ctx, d, invoice, now); err != nil {
		return fmt.Errorf("roll comps for paid renewal %s: %w", invoiceID, err)
	}
	if invoice.SubscriptionID != nil {
		if err := subscriptionlog.SupersedeUnsubmittedManualRebill(ctx, q, merchantID, *invoice.SubscriptionID, &invoice.ID, attemptID, "renewal invoice paid", now); err != nil {
			return err
		}
	}
	if invoice.DiscountID != nil && invoice.SubscriptionID != nil {
		if err := discounts.AdvanceSubscriptionDiscountCycle(ctx, q, merchantID, *invoice.SubscriptionID, *invoice.DiscountID, now); err != nil {
			return err
		}
	}
	before := invoice
	invoice.Status, invoice.PaymentStatus = string(billing.InvoicePaid), string(billing.PaymentIntentSucceeded)
	lines, err := q.ListInvoiceLines(ctx, gen.ListInvoiceLinesParams{MerchantID: merchantID, InvoiceIds: []uuid.UUID{invoiceID}})
	if err != nil {
		return err
	}
	if payment != nil {
		charge := &fulfil.Charge{PaymentID: *payment}
		inv := fulfil.Invoice{Row: &invoice, LineCount: len(lines)}
		for _, line := range lines {
			if !hasCreditGrant(line) {
				continue
			}
			if _, err := s.fulfilment.Fulfil(ctx, d, fulfil.KindCredit, fulfil.Request{
				Invoice: inv,
				Line:    line,
				Charge:  charge,
				Now:     now,
				Clock:   s.Clock,
			}); err != nil {
				return err
			}
		}
	}
	if err := servicelog.Record(ctx, q, invoice.MerchantID, invoiceID, nil); err != nil {
		return err
	}
	if err := invoiceEvent(ctx, q, &invoice, "invoice.paid", now, hostevents.Invoice{Number: invoice.Number, PaymentID: (*billing.PaymentID)(payment)}); err != nil {
		return err
	}
	return notificationinbox.ResolveInvoice(ctx, d, before)
}

// RenewalUnpaid ends a collection that moved no money: the renewal
// invoice is open again, with why, or void once its subscription ended.
func RenewalUnpaid(ctx context.Context, d *db.DB, merchantID, invoiceID, attemptID uuid.UUID, failure billing.PaymentFailure, now time.Time) error {
	q := d.Gen(ctx)
	invoice, err := q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: merchantID, ID: invoiceID})
	if err != nil {
		return err
	}
	if invoice.CollectionActionID == nil || *invoice.CollectionActionID != attemptID || invoice.Status != string(billing.InvoiceOpen) {
		return nil
	}
	ended, err := renewalEnded(ctx, q, invoice)
	if err != nil {
		return err
	}
	if ended {
		return voidRenewal(ctx, d, &invoice, nil, now)
	}
	raw, err := json.Marshal(failure)
	if err != nil {
		return err
	}
	if _, err := q.SetInvoiceDeclined(ctx, gen.SetInvoiceDeclinedParams{MerchantID: merchantID, ID: invoiceID, OperationID: attemptID, LastPaymentError: raw, Now: now}); err != nil {
		return err
	}
	invoice.Status, invoice.PaymentStatus = string(billing.InvoiceOpen), string(billing.PaymentIntentRequiresPaymentMethod)
	return invoiceEvent(ctx, q, &invoice, "invoice.payment_failed", now, hostevents.Invoice{Reason: failure.Reason})
}

// renewalEnded reports a renewal invoice whose subscription ended.
func renewalEnded(ctx context.Context, q *gen.Queries, invoice gen.BillingInvoice) (bool, error) {
	sub, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: invoice.MerchantID, ID: *invoice.SubscriptionID})
	if err != nil {
		return false, err
	}
	return sub.Status == "ended" || sub.DeletedAt != nil, nil
}

// voidRenewal voids a live renewal invoice, with invoice.voided, and restores
// any drawn partial prepaid fiat credit when no payment settled it.
func voidRenewal(ctx context.Context, d *db.DB, invoice *gen.BillingInvoice, payment *uuid.UUID, now time.Time) error {
	q := d.Gen(ctx)
	n, err := q.VoidRenewalInvoice(ctx, gen.VoidRenewalInvoiceParams{MerchantID: invoice.MerchantID, ID: invoice.ID, PaymentID: payment, Now: now})
	if err != nil || n == 0 {
		return err
	}
	// An unpaid renewal's committed tax is reversed with its void; a commit
	// still in flight queues its own reversal when it lands on the void
	// (tax.RecordCommitResult). A paid one's is reversed by its refund.
	if payment == nil && invoice.TaxProvider == string(billing.TaxProviderExternal) && invoice.ExternalTaxTransactionID != nil {
		if err := jobargs.QueueTaxReverse(ctx, q, jobargs.TaxReverseArgs{MerchantID: invoice.MerchantID, InvoiceID: invoice.ID, InvoiceVoid: true}); err != nil {
			return err
		}
	}
	if payment == nil && invoice.CreditedAmount > 0 && moneyutil.RequireFiatCurrency(invoice.Currency) == nil {
		key := "void_renewal:" + invoice.ID.String()
		book := ledger.NewBook(q, invoice.MerchantID, func() time.Time { return now })
		draw := ledger.Draw{Coord: ledger.Coord{Operation: ledger.OpInvoice, Source: "renewal_credit"}, Invoice: invoice.ID}
		if err := book.GiveBackDrawn(ctx, invoice.CustomerID, invoice.Currency, draw, invoice.CreditedAmount, invoice.CreditedAmount, ledger.Coord{
			Operation: ledger.OpCreditRelease,
			Source:    "void_renewal",
			SourceID:  key,
		}, &invoice.ID); err != nil {
			return fmt.Errorf("restore renewal invoice %s credited balance: %w", invoice.ID, err)
		}
	}
	before := *invoice
	invoice.Status, invoice.PaymentStatus = string(billing.InvoiceVoid), string(billing.PaymentIntentRequiresPaymentMethod)
	data := hostevents.Invoice{}
	if payment != nil {
		invoice.PaymentStatus = string(billing.PaymentIntentSucceeded)
		data.PaymentID = (*billing.PaymentID)(payment)
	}
	if err := invoiceEvent(ctx, q, invoice, "invoice.voided", now, data); err != nil {
		return err
	}
	return notificationinbox.ResolveInvoice(ctx, d, before)
}

// RenewalAwaitsCustomer marks the renewal invoice's payment as waiting for the
// customer's authentication; it reports whether it was not already.
func RenewalAwaitsCustomer(ctx context.Context, q *gen.Queries, merchantID, invoiceID, attemptID uuid.UUID, now time.Time) (bool, error) {
	invoice, err := q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: merchantID, ID: invoiceID})
	if err != nil {
		return false, err
	}
	if invoice.CollectionActionID == nil || *invoice.CollectionActionID != attemptID || invoice.PaymentStatus == string(billing.PaymentIntentRequiresAction) {
		return false, nil
	}
	n, err := q.SetInvoicePending(ctx, gen.SetInvoicePendingParams{MerchantID: merchantID, ID: invoiceID, OperationID: attemptID, PaymentStatus: string(billing.PaymentIntentRequiresAction), Now: now})
	if err != nil || n == 0 {
		return false, err
	}
	invoice.Status, invoice.PaymentStatus = string(billing.InvoiceOpen), string(billing.PaymentIntentRequiresAction)
	return true, invoiceEvent(ctx, q, &invoice, "invoice.requires_action", now, hostevents.Invoice{})
}
