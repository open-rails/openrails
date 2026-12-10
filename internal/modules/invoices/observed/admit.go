package observed

import (
	"context"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/ccoveille/go-safecast/v2"
	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/catalogrules"
	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/modules/invoices/invoiceevent"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

func admit(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, b Bill, now time.Time) (gen.BillingInvoice, bool, error) {
	differentAccount := false
	if b.SubscriptionID != nil {
		sub, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: merchantID, ID: *b.SubscriptionID})
		if err != nil {
			return gen.BillingInvoice{}, false, err
		}
		if sub.CustomerID != b.CustomerID || sub.CollectionPolicy != b.Owner {
			return gen.BillingInvoice{}, false, ErrConflict
		}
		differentAccount = sub.PspID != b.PSPID
		if differentAccount && (b.Owner != OwnerEngine || b.Kind != "renewal" || b.SourceKind != "accepted_renewal" || b.ExistingInvoiceID == nil || b.Payment == nil) {
			return gen.BillingInvoice{}, false, ErrConflict
		}
	}
	if b.ExistingInvoiceID != nil {
		invoice, err := q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: merchantID, ID: *b.ExistingInvoiceID})
		if err != nil {
			return invoice, false, err
		}
		if invoice.CustomerID != b.CustomerID || invoice.Currency != b.Currency || invoice.PspID != nil && *invoice.PspID != b.PSPID || invoice.SubscriptionID != nil && !sameID(invoice.SubscriptionID, b.SubscriptionID) {
			return invoice, false, ErrConflict
		}
		if differentAccount {
			if err := platformRenewalAttempt(ctx, q, merchantID, invoice, b); err != nil {
				return invoice, false, err
			}
		}
		lines, err := q.ListInvoiceLines(ctx, gen.ListInvoiceLinesParams{MerchantID: merchantID, InvoiceIds: []uuid.UUID{invoice.ID}})
		if err != nil {
			return invoice, false, err
		}
		// A checkout buying several subscriptions holds a bill of each: the
		// lines of the bill's subscription.
		if b.SubscriptionID != nil {
			var own []gen.BillingInvoiceLine
			for _, l := range lines {
				if sameID(l.SubscriptionID, b.SubscriptionID) {
					own = append(own, l)
				}
			}
			if len(own) > 0 {
				lines = own
			}
		}
		if err := sameLines(lines, b.Lines); err != nil {
			return invoice, false, err
		}
		n, err := q.BindObservedInvoiceOwner(ctx, gen.BindObservedInvoiceOwnerParams{MerchantID: merchantID, InvoiceID: invoice.ID, CollectionOwner: b.Owner, PspID: b.PSPID})
		if err != nil {
			return invoice, false, err
		}
		if n != 1 {
			return invoice, false, ErrConflict
		}
		invoice.CollectionOwner, invoice.PspID = b.Owner, &b.PSPID
		// A subscription a checkout bought names it, whichever path
		// recorded its first bill.
		if b.Kind == "initial" && b.SubscriptionID != nil {
			if _, err := subscriptionlog.Write(ctx, q, merchantID, []uuid.UUID{*b.SubscriptionID}, subscriptionlog.By(ctx, ""), func(q *gen.Queries) ([]gen.BillingSubscription, error) {
				return q.SetSubscriptionCheckout(ctx, gen.SetSubscriptionCheckoutParams{MerchantID: merchantID, ID: *b.SubscriptionID, InvoiceID: invoice.ID})
			}); err != nil {
				return invoice, false, err
			}
		}
		return invoice, false, nil
	}
	if err := db.EnsureCustomerRowQ(ctx, q, merchantID, b.CustomerID); err != nil {
		return gen.BillingInvoice{}, false, err
	}
	if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: merchantID, ID: b.CustomerID}); err != nil {
		return gen.BillingInvoice{}, false, err
	}
	var discountTotal int64
	for _, line := range b.Lines {
		discountTotal += line.DiscountAmount
	}
	taxProvider := string(b.TaxProvider)
	if taxProvider == "" {
		taxProvider = string(billing.TaxProviderNone)
	}
	taxExempt := string(b.TaxExempt)
	if taxExempt == "" {
		taxExempt = string(billing.TaxExemptNone)
	}
	taxAddrRaw, err := tax.MarshalOptionalJSON(b.TaxAddress)
	if err != nil {
		return gen.BillingInvoice{}, false, err
	}
	custTaxIDRaw, err := tax.MarshalOptionalJSON(b.CustomerTaxID)
	if err != nil {
		return gen.BillingInvoice{}, false, err
	}
	taxValRaw, err := tax.MarshalOptionalJSON(b.TaxValuation)
	if err != nil {
		return gen.BillingInvoice{}, false, err
	}
	invoiceID := uuidutil.NewV7()
	preparedLines := make([]gen.CreateObservedInvoiceLineParams, 0, len(b.Lines))
	lineIDs := make([]uuid.UUID, 0, len(b.Lines))
	for i, line := range b.Lines {
		lp, err := prepareLine(ctx, q, merchantID, invoiceID, b.CustomerID, b.SubscriptionID, i, line, now)
		if err != nil {
			return gen.BillingInvoice{}, false, err
		}
		preparedLines = append(preparedLines, lp)
		lineIDs = append(lineIDs, lp.ID)
	}
	preparedTaxLines := make([]gen.CreateInvoiceTaxLineParams, 0, len(b.TaxLines))
	for _, tl := range b.TaxLines {
		var invLineID *uuid.UUID
		if tl.LinePosition != nil && *tl.LinePosition >= 0 && *tl.LinePosition < len(lineIDs) {
			id := lineIDs[*tl.LinePosition]
			invLineID = &id
		}
		position, err := safecast.Convert[int32](tl.Position)
		if err != nil {
			return gen.BillingInvoice{}, false, err
		}
		ratePPM, err := safecast.Convert[int32](tl.RatePPM)
		if err != nil {
			return gen.BillingInvoice{}, false, err
		}
		preparedTaxLines = append(preparedTaxLines, gen.CreateInvoiceTaxLineParams{
			MerchantID:       merchantID,
			ID:               uuidutil.NewV7(),
			InvoiceID:        invoiceID,
			Position:         position,
			InvoiceLineID:    invLineID,
			DisplayName:      tl.DisplayName,
			Jurisdiction:     tl.Jurisdiction,
			TaxType:          string(tl.TaxType),
			RatePpm:          ratePPM,
			Inclusive:        tl.Inclusive,
			TaxableAmount:    tl.TaxableAmount,
			TaxAmount:        tl.TaxAmount,
			TaxabilityReason: string(tl.TaxabilityReason),
			ProviderRef:      tl.ProviderRef,
			Now:              now,
		})
	}
	number, err := q.NextInvoiceNumber(ctx, merchantID)
	if err != nil {
		return gen.BillingInvoice{}, false, err
	}
	params := gen.CreateObservedInvoiceParams{
		MerchantID: merchantID, ID: invoiceID, CustomerID: b.CustomerID, Origin: "subscription", Currency: b.Currency,
		Subtotal: b.Total + discountTotal - b.TaxAmount, DiscountAmount: discountTotal,
		TaxAmount: b.TaxAmount, TaxInclusiveAmount: b.TaxInclusiveAmount, TaxProvider: taxProvider,
		TaxProviderKey: b.TaxProviderKey, TaxBehavior: tax.BehaviorStringPtr(b.TaxBehavior), TaxValuation: taxValRaw,
		TaxCalculationID: b.TaxCalculationID, TaxAddress: taxAddrRaw, TaxExempt: taxExempt, CustomerTaxID: custTaxIDRaw,
		Total: b.Total, Number: number, PspID: b.PSPID, CollectionOwner: b.Owner, SubscriptionBillKind: &b.Kind,
		SubscriptionID: b.SubscriptionID, PeriodStartsAt: &b.PeriodStart, PeriodEndsAt: &b.PeriodEnd,
		SourceKind: b.SourceKind, SourceKey: b.SourceKey, Now: now,
	}
	due := b.DueAt
	if due.IsZero() {
		due = b.PeriodStart
	}
	params.DueAt = &due
	if b.Kind == KindUnknown {
		params.SubscriptionBillKind = nil
	}
	if b.Kind == "purchase" {
		params.Origin = "merchant"
		if b.Owner == OwnerProvider {
			params.Origin = "checkout"
		}
		params.SubscriptionBillKind = nil
		params.PeriodStartsAt = nil
		params.PeriodEndsAt = nil
		params.DueAt = nil
	}
	invoice, err := q.CreateObservedInvoice(ctx, params)
	if err != nil {
		return invoice, false, err
	}
	for _, lp := range preparedLines {
		if err := q.CreateObservedInvoiceLine(ctx, lp); err != nil {
			return invoice, false, err
		}
	}
	for _, tlp := range preparedTaxLines {
		if err := q.CreateInvoiceTaxLine(ctx, tlp); err != nil {
			return invoice, false, err
		}
	}
	if taxProvider == string(billing.TaxProviderExternal) {
		if err := jobargs.QueueTaxCommit(ctx, q, merchantID, invoice.ID); err != nil {
			return invoice, false, err
		}
	}
	if err := invoiceevent.Enqueue(ctx, q, &invoice, string(billing.HostEventInvoiceCreated), now, hostevents.Invoice{}); err != nil {
		return invoice, false, err
	}
	if err := invoiceevent.Enqueue(ctx, q, &invoice, string(billing.HostEventInvoiceFinalized), now, hostevents.Invoice{}); err != nil {
		return invoice, false, err
	}
	return invoice, true, nil
}

// sameLines reports whether lines are a bill's: the same prices, products,
// quantities and amounts, in order, totalling the bill.
func sameLines(lines []gen.BillingInvoiceLine, bill []Line) error {
	if len(lines) != len(bill) {
		return ErrConflict
	}
	for i, l := range lines {
		x := bill[i]
		if !sameID(l.PriceID, x.PriceID) || !sameID(l.ProductID, x.ProductID) || l.Amount != x.Amount || l.DiscountAmount != x.DiscountAmount || l.TaxAmount != x.TaxAmount || l.UnitAmount != x.UnitAmount || !sameQuantity(l.Quantity, x.Quantity) || models.DerefStr(l.Source) != x.Source {
			return ErrConflict
		}
	}
	return nil
}

// sameBill reports whether a bill replays the invoice its source recorded:
// its subscription, kind, period and lines.
func sameBill(ctx context.Context, q *gen.Queries, invoice gen.BillingInvoice, b Bill) error {
	kind := b.Kind
	if kind == KindUnknown || kind == "purchase" {
		kind = ""
	}
	if !sameID(invoice.SubscriptionID, b.SubscriptionID) || models.DerefStr(invoice.SubscriptionBillKind) != kind {
		return ErrConflict
	}
	if b.Kind != "purchase" && (invoice.PeriodStartsAt == nil || !invoice.PeriodStartsAt.Equal(b.PeriodStart) || invoice.PeriodEndsAt == nil || !invoice.PeriodEndsAt.Equal(b.PeriodEnd)) {
		return ErrConflict
	}
	lines, err := q.ListInvoiceLines(ctx, gen.ListInvoiceLinesParams{MerchantID: invoice.MerchantID, InvoiceIds: []uuid.UUID{invoice.ID}})
	if err != nil {
		return err
	}
	return sameLines(lines, b.Lines)
}

// A platform renewal can settle on its accepted attempt's account. An observed
// provider bill or another engine operation cannot relax subscription binding.
func platformRenewalAttempt(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, invoice gen.BillingInvoice, b Bill) error {
	if invoice.CollectionID == nil || !sameID(invoice.SubscriptionID, b.SubscriptionID) || invoice.PeriodStartsAt == nil || !invoice.PeriodStartsAt.Equal(b.PeriodStart) || invoice.PeriodEndsAt == nil || !invoice.PeriodEndsAt.Equal(b.PeriodEnd) {
		return ErrConflict
	}
	in, err := q.GetCollection(ctx, gen.GetCollectionParams{MerchantID: merchantID, ID: *invoice.CollectionID})
	if err != nil {
		return err
	}
	if in.InvoiceID == nil || *in.InvoiceID != invoice.ID || in.CustomerID != b.CustomerID || in.Amount != b.Total || in.Currency != b.Currency || in.Rail != models.DerefStr(b.Payment.Rail) || in.ActionID == nil {
		return ErrConflict
	}
	act, err := q.GetAction(ctx, gen.GetActionParams{MerchantID: merchantID, ID: *in.ActionID})
	if err != nil {
		return err
	}
	if act.IntentType != "subscription_collection" || !sameID(act.SubscriptionID, b.SubscriptionID) || act.PspID == nil || *act.PspID != b.PSPID || act.CardVaultID == nil {
		return ErrConflict
	}
	custodian, err := q.GetCustodian(ctx, gen.GetCustodianParams{MerchantID: merchantID, ID: *act.CardVaultID})
	if err != nil {
		return err
	}
	if desc, ok := custodians.DescriptorOf(custodian.Kind); !ok || !desc.PortableAcrossPSPs {
		return ErrConflict
	}
	return nil
}

func prepareLine(ctx context.Context, q *gen.Queries, merchantID, invoiceID, customerID uuid.UUID, sub *uuid.UUID, position int, l Line, now time.Time) (gen.CreateObservedInvoiceLineParams, error) {
	if l.Source == "" && l.PriceID != nil {
		price, err := q.GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: merchantID, ID: *l.PriceID})
		if err != nil {
			return gen.CreateObservedInvoiceLineParams{}, err
		}
		if price.ProductID != *l.ProductID {
			return gen.CreateObservedInvoiceLineParams{}, ErrConflict
		}
	}
	if err := freezeLineOwnership(ctx, q, merchantID, &l, sub != nil); err != nil {
		return gen.CreateObservedInvoiceLineParams{}, err
	}
	quantity, err := int32Ptr(l.Quantity)
	if err != nil {
		return gen.CreateObservedInvoiceLineParams{}, err
	}
	interval, err := int32Ptr(l.BillingIntervalHours)
	if err != nil {
		return gen.CreateObservedInvoiceLineParams{}, err
	}
	months, err := int32Ptr(l.BillingIntervalMonths)
	if err != nil {
		return gen.CreateObservedInvoiceLineParams{}, err
	}
	if months != nil && (interval != nil || *months > 1200) {
		return gen.CreateObservedInvoiceLineParams{}, errors.New("provider line calendar cadence is invalid")
	}
	// Catalog lines with neither an hourly nor a calendar-month cadence (for
	// example one-off items or undated provider lines) default to quantity 1 to
	// satisfy invoice_lines_quantified_check; lines with billing_interval_months
	// already satisfy that constraint without synthesizing a quantity.
	if quantity == nil && interval == nil && months == nil && l.Source == "" {
		quantity = new(int32(1))
	}
	access, err := int32Ptr(l.AccessDurationHours)
	if err != nil {
		return gen.CreateObservedInvoiceLineParams{}, err
	}
	position32, err := int32Value(position)
	if err != nil {
		return gen.CreateObservedInvoiceLineParams{}, err
	}
	return gen.CreateObservedInvoiceLineParams{
		MerchantID: merchantID, ID: uuidutil.NewV7(), InvoiceID: invoiceID, CustomerID: customerID,
		Position: position32, PriceID: l.PriceID, ProductID: l.ProductID, Description: l.Description,
		Quantity: quantity, UnitAmount: l.UnitAmount, Amount: l.Amount, DiscountAmount: l.DiscountAmount,
		TaxAmount: l.TaxAmount, TaxInclusiveAmount: l.TaxInclusiveAmount, Ownership: optional(l.Ownership),
		ClaimKey: optional(l.ClaimKey), BillingIntervalHours: interval, BillingIntervalMonths: months,
		AccessDurationHours: access, ProviderAccessDefault: l.ProviderAccessDefault,
		SubscriptionID: sub, SubscriptionItemID: l.SubscriptionItemID, Source: optional(l.Source), Now: now,
	}, nil
}

// freezeLineOwnership resolves ownership once at acceptance. An accepted
// schedule supplies recurring=true even when its cadence is calendar months.
func freezeLineOwnership(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, l *Line, recurring bool) error {
	if l.Source != "" {
		return nil
	}
	if l.ProductID == nil {
		return errors.New("accepted catalog line requires its product")
	}
	if l.Source == "" && l.Ownership == "" {
		p, err := q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: merchantID, ID: *l.ProductID})
		if err != nil {
			return err
		}
		l.Ownership = string(catalogrules.DeriveOwnership(catalog.Ownership(models.DerefStr(p.Ownership)), len(p.CreditGrant) > 0 && string(p.CreditGrant) != "null", []catalogrules.OwnershipPrice{{Recurring: recurring || l.BillingIntervalHours != nil || l.BillingIntervalMonths != nil, AccessDuration: l.AccessDurationHours != nil}}))
		if l.Ownership == "unique" {
			l.ClaimKey = "product:" + p.ID.String()
			if p.TierGroup != nil && strings.TrimSpace(*p.TierGroup) != "" {
				l.ClaimKey = "tier_group:" + *p.TierGroup
			}
		}
	}
	if l.Source == "" && l.Ownership == "unique" && l.ClaimKey == "" {
		return errors.New("unique provider line requires accepted claim key")
	}
	return nil
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
func int32Ptr(n *int) (*int32, error) {
	if n == nil {
		return nil, nil
	}
	if *n < 1 || *n > math.MaxInt32 {
		return nil, errors.New("provider line integer is out of range")
	}
	value, err := int32Value(*n)
	if err != nil {
		return nil, errors.New("provider line integer is out of range")
	}
	return &value, nil
}

func int32Value(n int) (int32, error) {
	if n < math.MinInt32 || n > math.MaxInt32 {
		return 0, errors.New("provider integer is out of range")
	}
	return int32(n), nil
}

// Flat-price purchase omits quantity, while providers report one unit. These
// represent the same accepted line; money and product identity still match above.
func sameQuantity[T ~int | ~int32](a *T, b *int) bool {
	left, right := int64(1), int64(1)
	if a != nil {
		left = int64(*a)
	}
	if b != nil {
		right = int64(*b)
	}
	return left == right
}
