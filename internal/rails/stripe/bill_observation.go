package stripe

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/retention"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// BillSubscriptionID implements reconcile.ProviderBill.
func (b *StripeBill) BillSubscriptionID() string { return b.SubscriptionID }

// Observe implements reconcile.ProviderBill.
func (b *StripeBill) Observe(ctx context.Context, d *db.DB, sub *models.Subscription) (observed.Bill, []*gen.BillingPayment, error) {
	return StripeBillObservation(ctx, d, sub, *b)
}

// Record implements reconcile.ProviderBill.
func (b *StripeBill) Record(ctx context.Context, d *db.DB, sub *models.Subscription, now time.Time) (observed.Result, error) {
	return RecordStripeBill(ctx, d, sub, *b, now)
}

var _ reconcile.ProviderBill = (*StripeBill)(nil)

// StripeBillObservation translates an invoice's immutable lines and verified
// settlements. Catalog entries supply identities only: amounts, quantities and
// service periods always come from the invoice itself.
func StripeBillObservation(ctx context.Context, d *db.DB, sub *models.Subscription, invoice StripeBill) (observed.Bill, []*gen.BillingPayment, error) {
	bill, ctx, err := initStripeObservedBill(ctx, sub, invoice)
	if err != nil {
		return bill, nil, err
	}
	if err := buildStripeObservedLines(ctx, d, sub, &bill, invoice); err != nil {
		return bill, nil, err
	}
	receipts, cash, err := buildStripeObservedReceipts(ctx, d, sub, invoice)
	if err != nil {
		return bill, nil, err
	}
	if err := verifyStripeBillSettlement(&bill, invoice, cash); err != nil {
		return bill, nil, err
	}
	return bill, receipts, nil
}

func initStripeObservedBill(ctx context.Context, sub *models.Subscription, invoice StripeBill) (observed.Bill, context.Context, error) {
	var bill observed.Bill
	if sub == nil || sub.Rail != models.RailStripe || sub.CollectionPolicy != models.CollectionPolicyProvider || invoice.SubscriptionID != sub.RailSubscriptionID {
		return bill, ctx, errors.New("Stripe invoice does not belong to the provider-owned subscription")
	}
	if pinned := db.PSPIDFromContext(ctx); pinned != uuid.Nil && pinned != sub.PspID {
		return bill, ctx, errors.New("Stripe invoice PSP differs from the verified subscription")
	}
	ctx = db.WithPSPID(ctx, sub.PspID)
	bill = observed.Bill{
		PSPID: sub.PspID, CustomerID: sub.CustomerID, SubscriptionID: &sub.ID,
		Owner: observed.OwnerProvider, Kind: "renewal", SourceKind: "stripe_invoice", SourceKey: invoice.ID,
		ProviderReference: invoice.ID, Currency: invoice.Currency, DueAt: invoice.DueAt,
	}
	switch invoice.Reason {
	case "subscription_create":
		bill.Kind = "initial"
	case "subscription_cycle":
	case "subscription_update", "subscription_threshold", "manual":
		bill.Kind = "adjustment"
	default:
		return bill, ctx, fmt.Errorf("Stripe invoice %s has unsupported billing reason %q", invoice.ID, invoice.Reason)
	}
	if invoice.Total < 0 || invoice.AmountDue < 0 || invoice.AmountRemaining < 0 || invoice.AmountPaid < 0 || invoice.AmountOffStripe < 0 {
		return bill, ctx, errors.New("Stripe invoice has unsupported negative billing amounts")
	}
	var err error
	if bill.Total, err = moneyutil.RailMinorToNative(invoice.Currency, moneyutil.Cents(invoice.Total)); err != nil {
		return bill, ctx, err
	}
	return bill, ctx, nil
}

func buildStripeObservedLines(ctx context.Context, d *db.DB, sub *models.Subscription, bill *observed.Bill, invoice StripeBill) error {
	subItems, err := d.Gen(ctx).ListAllSubscriptionItems(ctx, gen.ListAllSubscriptionItemsParams{
		MerchantID:     sub.MerchantID,
		SubscriptionID: sub.ID,
	})
	if err != nil {
		return fmt.Errorf("load subscription items for Stripe invoice %s: %w", invoice.ID, err)
	}
	var lineTotal int64
	for _, line := range invoice.Lines {
		amount, err := moneyutil.RailMinorToNative(invoice.Currency, moneyutil.Cents(line.Amount))
		if err != nil {
			return err
		}
		if amount > 0 && lineTotal > math.MaxInt64-amount || amount < 0 && lineTotal < math.MinInt64-amount {
			return errors.New("Stripe invoice line total overflows")
		}
		lineTotal += amount
		frozen, err := buildStripeObservedLine(ctx, d, sub, bill.PSPID, invoice.ID, line, amount, subItems)
		if err != nil {
			return err
		}
		bill.Lines = append(bill.Lines, frozen)
		if !line.PeriodStart.IsZero() && line.PeriodEnd.After(line.PeriodStart) {
			if bill.PeriodStart.IsZero() || line.PeriodStart.Before(bill.PeriodStart) {
				bill.PeriodStart = line.PeriodStart
			}
			if line.PeriodEnd.After(bill.PeriodEnd) {
				bill.PeriodEnd = line.PeriodEnd
			}
		}
	}
	if len(bill.Lines) == 0 {
		return errors.New("Stripe invoice has no attributable billing lines")
	}
	// Stripe's total includes explicit invoice-level discounts, taxes and
	// shipping not present in line.amount. Preserve that exact adjustment;
	// never multiply a rounded seat price to replace the provider total.
	if lineTotal != bill.Total {
		if lineTotal < 0 && bill.Total > math.MaxInt64+lineTotal {
			return errors.New("Stripe invoice adjustment overflows")
		}
		adjustment := bill.Total - lineTotal
		bill.Lines = append(bill.Lines, observed.Line{
			Source: "provider_adjustment", Description: "Stripe invoice tax, discount and shipping adjustment",
			Amount: adjustment, UnitAmount: max(int64(0), adjustment), ProviderReference: invoice.ID + ":adjustment",
		})
	}
	if bill.Kind != "adjustment" && (bill.PeriodStart.IsZero() || !bill.PeriodEnd.After(bill.PeriodStart)) {
		return errors.New("Stripe subscription invoice has no verified service period")
	}
	return nil
}

func buildStripeObservedLine(
	ctx context.Context,
	d *db.DB,
	sub *models.Subscription,
	pspID uuid.UUID,
	invoiceID string,
	line StripeBillLine,
	amount int64,
	subItems []gen.BillingSubscriptionItem,
) (observed.Line, error) {
	frozen := observed.Line{
		Description: line.Description, Quantity: line.Quantity, Amount: amount,
		UnitAmount: amount, Source: "provider_adjustment", ProviderReference: line.ID,
	}
	if line.Quantity != nil {
		frozen.UnitAmount = amount / int64(*line.Quantity)
	}
	if line.PriceID != "" && amount >= 0 {
		priceSvc := catalog.NewPriceService(d)
		price, err := priceSvc.GetByStripePriceID(ctx, line.PriceID)
		if err != nil {
			return frozen, fmt.Errorf("Stripe invoice %s line %s price %s is unresolved: %w", invoiceID, line.ID, line.PriceID, err)
		}
		if sub != nil {
			prior, priorErr := priceSvc.GetByID(ctx, sub.PriceID)
			if priorErr != nil {
				return frozen, priorErr
			}
			_, link, same := prior.ProviderLink()
			if same && link[models.RailKeyPSPID] == pspID.String() && link[models.RailKeyStripePriceID] == line.PriceID {
				price = prior
			}
		}
		frozen.AccessDurationHours, frozen.ProviderAccessDefault = price.AccessDurationHours, price.ProviderAccessDefault
		if matched := matchStripeBillSubscriptionItem(subItems, line.SubscriptionItemID, price.ID, price.ProductID); matched != nil {
			itemID := matched.ID
			frozen.SubscriptionItemID = &itemID
			frozen.AccessDurationHours = models.DerefIntPtr(matched.AccessDurationHoursSnapshot)
			frozen.ProviderAccessDefault = matched.ProviderAccessDefaultSnapshot
		} else if sub != nil && price.ID == sub.PriceID {
			frozen.AccessDurationHours, frozen.ProviderAccessDefault = sub.AccessDurationHoursSnapshot, sub.ProviderAccessDefaultSnapshot
		}
		frozen.PriceID, frozen.ProductID, frozen.Source = &price.ID, &price.ProductID, ""
		if frozen.Quantity != nil && *frozen.Quantity > 1 {
			h := stripeLineSeatIntervalHours(price, line.PeriodStart, line.PeriodEnd)
			if h <= 0 {
				h = 1
			}
			frozen.BillingIntervalHours = &h
		}
	} else {
		// Negative proration credits and unpriced adjustment lines are
		// recorded as provider_adjustment; clearing quantity avoids
		// invoice_lines_seats_check failures when Stripe reports quantity > 1.
		frozen.Quantity = nil
		frozen.UnitAmount = max(int64(0), amount)
	}
	if frozen.UnitAmount < 0 {
		frozen.UnitAmount = 0
	}
	if frozen.Description == "" {
		frozen.Description = "Stripe invoice line"
	}
	return frozen, nil
}

func buildStripeObservedReceipts(ctx context.Context, d *db.DB, sub *models.Subscription, invoice StripeBill) ([]*gen.BillingPayment, int64, error) {
	var receipts []*gen.BillingPayment
	var cash int64
	seen := map[string]bool{}
	for _, receipt := range invoice.Payments {
		if receipt.Status != "paid" || receipt.Kind == "payment_record" {
			continue
		}
		if receipt.ChargeID == "" || receipt.Amount <= 0 || !strings.EqualFold(receipt.Currency, invoice.Currency) || seen[receipt.ChargeID] {
			return nil, 0, errors.New("Stripe invoice contains conflicting monetary allocations")
		}
		seen[receipt.ChargeID] = true
		amount, err := moneyutil.RailMinorToNative(invoice.Currency, moneyutil.Cents(receipt.Amount))
		if err != nil || cash > math.MaxInt64-amount {
			return nil, 0, errors.New("Stripe invoice payment amount is not representable")
		}
		cash += amount
		at := receipt.PaidAt
		if at.IsZero() {
			return nil, 0, errors.New("Stripe invoice payment has no verified payment time")
		}
		meta, err := models.ToJSONB(map[string]any{"stripe_payment_intent_id": receipt.PaymentIntentID})
		if err != nil {
			return nil, 0, err
		}
		paid := &gen.BillingPayment{
			ID: uuidutil.NewV7(), CustomerID: sub.CustomerID, SubscriptionID: &sub.ID,
			PspID: &sub.PspID, Rail: new(string(models.RailStripe)), TransactionID: receipt.ChargeID, Amount: amount,
			Currency: invoice.Currency, OccurredAt: at, CreatedAt: at, Metadata: meta,
		}
		if card := models.ParseCard(receipt.CardBrand, receipt.CardLast4, ""); card.Last4 != "" {
			paid.CardLast4 = &card.Last4
			if card.Brand != "" {
				paid.CardBrand = &card.Brand
			}
		}
		// The card the Charge was taken from, when the customer saved it here.
		if ref := receipt.PaymentMethodRef; ref != "" {
			method, err := d.Gen(ctx).GetPaymentMethodByRailMethodRefForPSP(ctx, gen.GetPaymentMethodByRailMethodRefForPSPParams{
				MerchantID: sub.MerchantID, Rail: string(models.RailStripe), PspID: sub.PspID, RailMethodRef: ref,
			})
			if err == nil && method.CustomerID == sub.CustomerID {
				paid.PaymentMethodID = &method.ID
				if paid.CardLast4 == nil && method.CardLast4 != nil {
					paid.CardLast4 = method.CardLast4
				}
				if paid.CardBrand == nil && method.CardBrand != nil {
					paid.CardBrand = method.CardBrand
				}
			} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return nil, 0, err
			}
		}
		receipts = append(receipts, paid)
	}
	return receipts, cash, nil
}

func verifyStripeBillSettlement(bill *observed.Bill, invoice StripeBill, cash int64) error {
	if invoice.Status != "paid" || invoice.AmountRemaining != 0 {
		return nil
	}
	bill.Settled = true
	cashMinor, err := moneyutil.NativeToRailMinorExact(invoice.Currency, cash)
	if err != nil {
		return err
	}
	// A paid flag is not gateway cash. Require the remainder to be
	// explained by an explicit off-Stripe amount or credit application.
	credit := invoice.PrePaymentCredit
	if invoice.StartingBalance < 0 {
		if invoice.StartingBalance == math.MinInt64 || credit > math.MaxInt64+invoice.StartingBalance {
			return errors.New("Stripe invoice credit overflows")
		}
		credit -= invoice.StartingBalance
	}
	if int64(cashMinor) > math.MaxInt64-invoice.AmountOffStripe || int64(cashMinor)+invoice.AmountOffStripe < invoice.AmountPaid {
		return errors.New("Stripe paid invoice has unresolved settlement evidence")
	}
	remaining := max(int64(0), invoice.Total-int64(cashMinor))
	if invoice.AmountOffStripe > math.MaxInt64-credit || invoice.AmountOffStripe+credit < remaining {
		return errors.New("Stripe invoice total is not covered by verified settlement")
	}
	// How Stripe settled what cash did not: its invoice's total less
	// its captured cash is non-cash.
	noncash := min(invoice.Total, invoice.AmountOffStripe+credit)
	switch {
	case noncash == 0:
		bill.SettlementSource = "cash"
	case cash > 0 || invoice.AmountOffStripe > 0 && credit > 0:
		bill.SettlementSource = "mixed"
	case invoice.AmountOffStripe > 0:
		bill.SettlementSource = "out_of_band"
	default:
		bill.SettlementSource = "credit"
	}
	return nil
}

// RecordStripeBill writes all real movements and the settlement transition in
// the caller's transaction. It never calls a provider or fulfills a product.
func RecordStripeBill(ctx context.Context, d *db.DB, sub *models.Subscription, invoice StripeBill, now time.Time) (observed.Result, error) {
	bill, receipts, err := StripeBillObservation(ctx, d, sub, invoice)
	if err != nil {
		return observed.Result{}, err
	}
	if bill.Kind == "initial" {
		if id := invoice.Metadata["order_id"]; id != "" {
			parsed, err := uuid.Parse(id)
			if err != nil {
				return observed.Result{}, errors.New("Stripe initial invoice has invalid accepted invoice identity")
			}
			bill.ExistingInvoiceID = &parsed
		}
	}
	settled, source := bill.Settled, bill.SettlementSource
	bill.Settled, bill.SettlementSource = false, ""
	var result observed.Result
	var created, paymentCreated, completed bool
	for _, receipt := range receipts {
		bill.Payment = receipt
		if result, err = observed.Record(ctx, d, bill, now); err != nil {
			return result, err
		}
		if !result.PaymentCreated && receipt.CardLast4 != nil && result.Payment != nil && result.Payment.CardLast4 == nil {
			card := models.ParseCard(models.DerefStr(receipt.CardBrand), *receipt.CardLast4, "")
			if card.Last4 != "" {
				if err := payments.SnapshotPaymentCard(db.WithPSPID(ctx, sub.PspID), d, []string{receipt.TransactionID}, &card); err != nil {
					return result, err
				}
			}
		}
		if bill.Kind == "renewal" && !result.Payment.OccurredAt.Before(now.Add(-retention.PaymentAttempts)) {
			if err := recordRenewalAttempt(ctx, d.Gen(ctx), sub, bill, result); err != nil {
				return result, err
			}
		}
		created = created || result.Created
		paymentCreated = paymentCreated || result.PaymentCreated
		completed = completed || result.Completed
	}
	bill.Settled, bill.SettlementSource = settled, source
	result, err = observed.Record(ctx, d, bill, now)
	result.Created = result.Created || created
	result.PaymentCreated = result.PaymentCreated || paymentCreated
	result.Completed = result.Completed || completed
	return result, err
}

// recordRenewalAttempt records the approved rebill attempt of a renewal charge
// Stripe collected on its own schedule, linked to its payment. A replayed
// charge records nothing.
func recordRenewalAttempt(ctx context.Context, q *gen.Queries, sub *models.Subscription, bill observed.Bill, result observed.Result) error {
	p := result.Payment
	return payments.RecordAttempt(ctx, q, payments.Attempt{
		MerchantID: sub.MerchantID, CustomerID: sub.CustomerID, PSPID: sub.PspID, Rail: string(models.RailStripe),
		Kind: payments.AttemptKindRebill, Owner: payments.OwnerProvider, ProviderSchedule: true, ObservedVia: payments.ObservedFrom(ctx, "pull"),
		Approved: true, TransactionID: p.TransactionID, Amount: p.Amount, Currency: p.Currency, At: p.OccurredAt,
		Renewal: &payments.RenewalAttempt{SubscriptionID: sub.ID, DueAt: bill.PeriodStart}, InvoiceID: &result.Invoice.ID, PaymentID: &p.ID, PaymentMethodID: p.PaymentMethodID,
	})
}

// matchStripeBillSubscriptionItem resolves the subscription_items row for one
// Stripe invoice line: exact Stripe subscription_item id (si_…) first, then
// local price_id, then product_id (live items take priority over removed ones,
// matching ListAllSubscriptionItems ordering).
func matchStripeBillSubscriptionItem(items []gen.BillingSubscriptionItem, railItemID string, priceID, productID uuid.UUID) *gen.BillingSubscriptionItem {
	railItemID = strings.TrimSpace(railItemID)
	if railItemID != "" {
		for i := range items {
			if items[i].RailItemID != nil && *items[i].RailItemID == railItemID {
				return &items[i]
			}
		}
	}
	if priceID != uuid.Nil {
		for i := range items {
			if items[i].PriceID != nil && *items[i].PriceID == priceID {
				return &items[i]
			}
		}
	}
	if productID != uuid.Nil {
		for i := range items {
			if items[i].ProductID == productID {
				return &items[i]
			}
		}
	}
	return nil
}

// stripeLineSeatIntervalHours returns a positive recurring hour cadence for a
// seated (quantity > 1) Stripe invoice line so billing.invoice_lines satisfies
// invoice_lines_seats_check while preserving exact MRR semantics for named
// calendar cadences (720/2160/4320/8760 hours = 1/3/6/12 months).
func stripeLineSeatIntervalHours(price *models.Price, periodStart, periodEnd time.Time) int {
	if price != nil {
		if price.BillingIntervalHours != nil && *price.BillingIntervalHours > 0 {
			return *price.BillingIntervalHours
		}
		if h := price.ProviderBillingInterval(); h != nil && *h > 0 {
			return *h
		}
		if m := price.ProviderBillingMonths(); m != nil && *m > 0 {
			return namedMonthHours(*m)
		}
		if price.BillingIntervalMonths != nil && *price.BillingIntervalMonths > 0 {
			return namedMonthHours(*price.BillingIntervalMonths)
		}
	}
	if !periodStart.IsZero() && periodEnd.After(periodStart) {
		if h := int(periodEnd.Sub(periodStart) / time.Hour); h > 0 {
			return h
		}
		return 1
	}
	return 0
}

func namedMonthHours(months int) int {
	switch months {
	case 1:
		return 720
	case 3:
		return 2160
	case 6:
		return 4320
	case 12:
		return 8760
	default:
		return months * 720
	}
}
