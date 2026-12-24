// Package invoices is the purchase: frozen lines and totals bought by one
// customer, the ownership checks that keep a customer to one live copy of a
// unique product, the merchant's gapless document numbers, and fulfilment
// when an invoice is paid. Charging is purchase's: an invoice's attempts are purchase
// attempts, and their provider intents settle the invoice through Paid.
package invoices

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/invoices/fulfil"
	"github.com/open-rails/openrails/internal/modules/invoices/usage"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/shipping"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

const (
	// MaxQuantity bounds one line.
	MaxQuantity = 10_000
)

var (
	ErrNotFound         = apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "Invoice not found.")
	ErrNotPayable       = apperr.New(http.StatusConflict, billing.CodeInvoiceNotPayable, "The invoice takes no payment.")
	ErrNotVoidable      = apperr.New(http.StatusConflict, billing.CodeInvoiceNotVoidable, "The invoice cannot be voided.")
	ErrActionNotAllowed = apperr.New(http.StatusConflict, billing.CodeInvoiceActionNotAllowed, "The invoice's origin or status does not allow this action.")
	ErrInProgress       = apperr.New(http.StatusConflict, billing.CodePaymentInProgress, "A payment is unresolved.")
	ErrTotalChanged     = apperr.New(http.StatusConflict, billing.CodeTotalChanged, "The total is different from expected_total.")
	ErrOptionMissing    = apperr.New(http.StatusUnprocessableEntity, billing.CodePaymentOptionUnavailable, "No PSP that can take these lines accepts this payment.")
	ErrRecurringLine    = apperr.New(http.StatusConflict, billing.CodeInvoiceHasRecurringLine, "An invoice with a recurring line is paid by its customer; it cannot be recorded as paid.")
	ErrAmountNotTotal   = apperr.New(http.StatusConflict, billing.CodePaymentExceedsDue, "A recorded payment must equal the invoice's total.")
)

// LineError refuses a line of a create or pay: already owned (409), sold
// only to holders of entitlements the customer lacks (403) or not buyable
// (422). Param is lines[i].
type LineError struct {
	Index   int
	Refusal billing.LineRefusal
}

func (e *LineError) Error() string {
	return fmt.Sprintf("lines[%d]: %s", e.Index, e.Refusal.Message)
}

// Code is the wire error code.
func (e *LineError) Code() billing.ErrorCode {
	switch e.Refusal.Code {
	case RefusalAlreadyOwned:
		return billing.CodeAlreadyOwned
	case RefusalQuantityNotAllowed:
		return billing.CodeQuantityNotAllowed
	case RefusalEntitlementRequired:
		return billing.CodeEntitlementRequired
	}
	return billing.CodeLineUnavailable
}

// Line refusal codes.
const (
	RefusalAlreadyOwned     = "already_owned"
	RefusalUnavailable      = "unavailable"
	RefusalCurrencyMismatch = "currency_mismatch"
	RefusalQuantityInvalid  = "quantity_invalid"
	// A chosen amount: on a fixed price, missing, or out of bounds.
	RefusalAmountNotAllowed = "amount_not_allowed"
	RefusalAmountRequired   = "amount_required"
	RefusalAmountInvalid    = "amount_invalid"
	// RefusalQuantityNotAllowed is also the line's error code.
	RefusalQuantityNotAllowed = string(billing.CodeQuantityNotAllowed)
)

// Service reads and writes invoices for the context's merchant.
type Service struct {
	DB    *db.DB
	Clock clockwork.Clock
	// Memberships creates the subscription a paid recurring line produces.
	Memberships *subscriptions.SubscriptionLifecycleService
	// Swaps queues the NMI schedule swaps a purchase's card becoming the
	// default makes (adoptCard); without it such a card stays the purchase's
	// own.
	Swaps subscriptions.PaymentSourceSwapper
	// Abandon closes, at the provider, the attempt of an invoice that closed
	// while its payment awaited the customer.
	Abandon    func(ctx context.Context, attemptID uuid.UUID) error
	Log        *slog.Logger
	fulfilment *fulfil.Registry
}

// New is the invoices service.
func New(database *db.DB, memberships *subscriptions.SubscriptionLifecycleService, clocks ...clockwork.Clock) *Service {
	return &Service{DB: database, Memberships: memberships, Clock: timeutil.FirstClock(clocks...), Log: database.Log, fulfilment: fulfil.NewRegistry()}
}

// RegisterFulfilment installs the handler for a paid invoice line kind.
func (s *Service) RegisterFulfilment(kind fulfil.Kind, h fulfil.Handler) {
	if s.fulfilment == nil {
		s.fulfilment = fulfil.NewRegistry()
	}
	s.fulfilment.Register(kind, h)
}

// RegisterRenewalFulfilment installs the handler for settled renewal invoices.
func (s *Service) RegisterRenewalFulfilment(h fulfil.RenewalHandler) {
	if s.fulfilment == nil {
		s.fulfilment = fulfil.NewRegistry()
	}
	s.fulfilment.RegisterRenewal(h)
}

func (s *Service) now() time.Time {
	return s.Clock.Now()
}

// Invoice is one stored invoice with its lines.
type Invoice struct {
	gen.BillingInvoice
	Lines           []gen.BillingInvoiceLine
	TaxLines        []gen.BillingInvoiceTaxLine
	PriceReferences map[uuid.UUID]billing.PriceID
	// Reg holds the merchant's units when the invoice is in one.
	Reg currency.Registry
}

// Payable reports an engine-collected invoice available to pay.
func Payable(o gen.BillingInvoice) bool {
	return o.CollectionOwner == string(billing.InvoiceCollectionEngine) && o.Status == string(billing.InvoiceOpen) && o.PaymentStatus != string(billing.PaymentIntentProcessing)
}

// Live reports an invoice that may still take payment.
func (o *Invoice) Live() bool {
	return o.Status == string(billing.InvoiceOpen)
}

// AwaitsCustomer reports an open invoice whose payment waits for the customer's
// action.
func (o *Invoice) AwaitsCustomer() bool {
	return o.Status == string(billing.InvoiceOpen) && o.PaymentStatus == string(billing.PaymentIntentRequiresAction)
}

// HasRecurring reports a line that renews.
// recurringLines counts the invoice's subscriptions.
func (o *Invoice) HasRecurring() bool {
	for _, l := range o.Lines {
		if l.BillingIntervalHours != nil || l.BillingIntervalMonths != nil {
			return true
		}
	}
	return false
}

// HasOneOff reports a line bought once: the invoice's payment is a one-off
// purchase with its own receipt, beside any subscription it starts.
func (o *Invoice) HasOneOff() bool {
	for _, l := range o.Lines {
		if l.BillingIntervalHours == nil && l.BillingIntervalMonths == nil {
			return true
		}
	}
	return false
}

// Items names what the invoice bought, as its receipt does.
func (o *Invoice) Items() string { return payments.InvoiceItems(o.Lines) }

// AmountDue returns what remains owed on the invoice in native units: 0 when
// paid or void, total - amount_paid on usage invoices, and max(total - credited_amount, 0)
// on all other invoices.
func (o *Invoice) AmountDue() int64 {
	if o.Status == string(billing.InvoicePaid) || o.Status == string(billing.InvoiceVoid) {
		return 0
	}
	if o.Origin == string(billing.InvoiceOriginUsage) {
		return max(usage.Due(o.BillingInvoice), 0)
	}
	return max(o.Total-o.CreditedAmount, 0)
}

// View is the invoice as its customer reads it. nextAction and options are
// the caller's: they come from the live attempt and the routing.
func (o *Invoice) View(nextAction *billing.NextAction, options []billing.PaymentOption) (billing.Invoice, error) {
	money := moneyutil.Wire{Reg: o.Reg}
	taxExempt := billing.TaxExempt(o.TaxExempt)
	if taxExempt == "" {
		taxExempt = billing.TaxExemptNone
	}
	var taxBehavior *billing.TaxBehavior
	if o.TaxBehavior != nil && *o.TaxBehavior != "" {
		b := billing.TaxBehavior(*o.TaxBehavior)
		taxBehavior = &b
	}
	out := billing.Invoice{
		ID: billing.InvoiceID(o.ID), CustomerID: billing.CustomerID(o.CustomerID), Origin: billing.InvoiceOrigin(o.Origin),
		Status: billing.InvoiceStatus(o.Status), Number: o.Number, Currency: catalog.Currency(o.Currency),
		Subtotal: money.Amount(o.Subtotal, o.Currency), DiscountAmount: money.Amount(o.DiscountAmount, o.Currency),
		TaxAmount: money.Amount(o.TaxAmount, o.Currency), TaxInclusiveAmount: money.Amount(o.TaxInclusiveAmount, o.Currency),
		TaxProviderKey: o.TaxProviderKey, TaxBehavior: taxBehavior, TaxValuation: tax.ParseStoredValuation(o.TaxValuation),
		Total:          money.Amount(o.Total, o.Currency),
		CreditedAmount: money.Amount(o.CreditedAmount, o.Currency), AmountDue: money.Amount(o.AmountDue(), o.Currency),
		TaxAddress:    tax.ParseStoredAddress(o.TaxAddress),
		TaxExempt:     taxExempt,
		CustomerTaxID: tax.ParseStoredTaxID(o.CustomerTaxID),
		TaxLines:      tax.WireInvoiceTaxLines(&money, o.Currency, o.TaxLines),
		DueAt:         o.DueAt, Memo: o.Memo,
		CollectionOwner: billing.InvoiceCollectionOwner(o.CollectionOwner), CollectionMethod: billing.InvoiceCollectionMethod(o.CollectionMethod),
		Lines: make([]billing.InvoiceLine, 0, len(o.Lines)), PaymentOptions: []billing.PaymentOption{},
		Payment:     billing.PaymentState{Status: billing.PaymentIntentStatus(o.PaymentStatus)},
		FinalizedAt: o.FinalizedAt, CompletedAt: o.CompletedAt, VoidedAt: o.VoidedAt, UncollectibleAt: o.UncollectibleAt, CreatedAt: o.CreatedAt,
	}
	if o.ShippingAmount > 0 || (o.ShippingProvider != "" && o.ShippingProvider != string(billing.ShippingProviderNone)) || len(o.ShippingOption) > 0 || len(o.ShippingAddress) > 0 || len(o.BillingAddress) > 0 {
		out.ShippingAddress = shipping.ParseStoredAddress(o.ShippingAddress)
		out.BillingAddress = shipping.ParseStoredAddress(o.BillingAddress)
		if snap := shipping.ParseStoredSnapshot(o.ShippingOption); snap != nil {
			out.ShippingOption = shipping.WireStoredSnapshot(&money, o.Currency, snap)
		}
		if o.ShippingAmount > 0 || (o.ShippingProvider != "" && o.ShippingProvider != string(billing.ShippingProviderNone)) || len(o.ShippingOption) > 0 {
			out.ShippingAmount = money.Amount(o.ShippingAmount, o.Currency)
		}
		if o.ShippingProvider != "" && o.ShippingProvider != string(billing.ShippingProviderNone) {
			out.ShippingProvider = billing.ShippingProvider(o.ShippingProvider)
		}
	}
	if len(o.Metadata) > 0 && string(o.Metadata) != "null" {
		var meta map[string]string
		if json.Unmarshal(o.Metadata, &meta) == nil && len(meta) > 0 {
			out.Metadata = meta
		}
	}
	if len(o.DiscountSnapshot) > 0 && string(o.DiscountSnapshot) != "null" {
		var snap models.DiscountSnapshot
		if json.Unmarshal(o.DiscountSnapshot, &snap) == nil {
			out.Discount = snap.Wire(&money)
		}
	}
	if o.CheckoutSessionID != nil {
		id := billing.CheckoutSessionID(*o.CheckoutSessionID)
		out.CheckoutSessionID = &id
	}
	if o.SourceKind != nil && o.SourceKey != nil {
		out.Source = &billing.InvoiceSource{Kind: *o.SourceKind, Key: *o.SourceKey}
	}
	if o.PspID != nil {
		psp := billing.PSPID(*o.PspID)
		out.CollectionPSPID = &psp
	}
	if o.SubscriptionID != nil && o.PeriodStartsAt != nil && o.PeriodEndsAt != nil && o.DueAt != nil {
		out.Renewal = &billing.InvoiceRenewal{SubscriptionID: billing.SubscriptionID(*o.SubscriptionID), PeriodStartsAt: *o.PeriodStartsAt, PeriodEndsAt: *o.PeriodEndsAt, DueAt: *o.DueAt}
	}
	if o.Origin == string(billing.InvoiceOriginUsage) {
		out.Usage = usageView(&money, o.BillingInvoice)
	}
	if o.CollectionOwner == string(billing.InvoiceCollectionEngine) && o.AwaitsCustomer() {
		out.Payment.NextAction = nextAction
	}
	if o.PayUrlExpiresAt != nil && o.SavedPaymentMethods != nil && o.Embedded != nil {
		expires := o.PayUrlExpiresAt.UTC()
		out.PayURLExpiresAt, out.Embedded, out.SavedPaymentMethods = &expires, *o.Embedded, *o.SavedPaymentMethods
		out.SuccessURL, out.CancelURL = o.SuccessUrl, o.CancelUrl
	}
	if o.CollectionOwner == string(billing.InvoiceCollectionEngine) && o.Status == string(billing.InvoiceOpen) && o.PaymentStatus != string(billing.PaymentIntentProcessing) && options != nil {
		out.PaymentOptions = options
	}
	if len(o.LastPaymentError) > 0 {
		var failure billing.PaymentFailure
		if json.Unmarshal(o.LastPaymentError, &failure) == nil {
			out.Payment.LastPaymentError = &failure
		}
	}
	if o.PaymentMethodID != nil {
		id := billing.PaymentMethodID(*o.PaymentMethodID)
		out.Payment.PaymentMethodID = &id
	}
	if o.PaymentID != nil {
		id := billing.PaymentID(*o.PaymentID)
		out.Payment.PaymentID = &id
	}
	for _, l := range o.Lines {
		line := billing.InvoiceLine{ID: billing.InvoiceLineID(l.ID), Description: l.Description, Quantity: intPtr(l.Quantity), UnitAmount: money.Amount(l.UnitAmount, o.Currency), Amount: money.Amount(l.Amount, o.Currency), DiscountAmount: money.Amount(l.DiscountAmount, o.Currency),
			TaxAmount: money.Amount(l.TaxAmount, o.Currency), TaxInclusiveAmount: money.Amount(l.TaxInclusiveAmount, o.Currency),
			BillingIntervalHours: intPtr(l.BillingIntervalHours), BillingIntervalMonths: intPtr(l.BillingIntervalMonths), AccessDurationHours: intPtr(l.AccessDurationHours), Source: l.Source}
		if l.ProductID != nil && l.Ownership != nil {
			product, ownership := billing.ProductID(*l.ProductID), catalog.Ownership(*l.Ownership)
			line.ProductID, line.Ownership = &product, &ownership
			// An imported sale its source recorded no price for has none.
			if l.PriceID != nil {
				price := o.PriceReferences[*l.PriceID]
				line.PriceID = &price
			}
		}
		if l.SubscriptionID != nil {
			id := billing.SubscriptionID(*l.SubscriptionID)
			line.SubscriptionID = &id
		}
		if l.SubscriptionItemID != nil {
			id := billing.SubscriptionItemID(*l.SubscriptionItemID)
			line.SubscriptionItemID = &id
		}
		if l.ProductAccessID != nil {
			id := billing.EntitlementGrantID(*l.ProductAccessID)
			line.EntitlementGrantID = &id
		}
		line.Usage = usageLine(l)
		if line.Usage != nil {
			if l.PriceID != nil {
				price := o.PriceReferences[*l.PriceID]
				line.PriceID = &price
			}
			if l.CustomerPriceOverrideID != nil {
				line.CustomerPriceOverrideID = billing.CustomerPriceOverrideID(*l.CustomerPriceOverrideID)
			}
		}
		out.Lines = append(out.Lines, line)
	}
	return out, money.Err
}

func usageView(money *moneyutil.Wire, o gen.BillingInvoice) *billing.InvoiceUsage {
	out := &billing.InvoiceUsage{AmountPaid: money.Amount(usage.Paid(o), o.Currency), AmountDue: money.Amount(usage.Due(o), o.Currency), NextCollectionAttemptAt: o.NextCollectionAttemptAt,
		PONumber: o.PoNumber, Memo: o.Memo, Tax: map[string]any{}, BillingContacts: []billing.InvoiceContact{}}
	if o.NextCollectionAttemptAt != nil {
		if o.DunningRetryReason != nil && *o.DunningRetryReason != "" {
			r := billing.DunningRetryReason(*o.DunningRetryReason)
			out.RetryReason = &r
		}
		if o.DunningScheduledWindow != nil && *o.DunningScheduledWindow != "" {
			w := *o.DunningScheduledWindow
			out.ScheduledWindow = &w
		}
	}
	if o.PeriodStartsAt != nil && o.PeriodEndsAt != nil && o.DueAt != nil {
		out.PeriodStartsAt, out.PeriodEndsAt, out.DueAt = *o.PeriodStartsAt, *o.PeriodEndsAt, *o.DueAt
	}
	if o.Status == string(billing.InvoiceVoid) {
		out.AmountDue = money.Amount(0, o.Currency)
	}
	out.CollectionMethod = billing.InvoiceCollectionMethod(o.CollectionMethod)
	if len(o.Tax) > 0 {
		_ = json.Unmarshal(o.Tax, &out.Tax)
	}
	if len(o.BillingContacts) > 0 {
		_ = json.Unmarshal(o.BillingContacts, &out.BillingContacts)
	}
	return out
}

// usageLine is what a usage line bills; nil on any other.
func usageLine(l gen.BillingInvoiceLine) *billing.InvoiceLineUsage {
	if l.PeriodStartsAt == nil || l.PeriodEndsAt == nil {
		return nil
	}
	var qty *catalog.Decimal
	if l.MeteredQuantity != nil {
		d := catalog.FormatQuantity(*l.MeteredQuantity)
		qty = &d
	}
	out := &billing.InvoiceLineUsage{Cell: l.Cell, Quantity: qty, PeriodStartsAt: l.PeriodStartsAt.UTC(), PeriodEndsAt: l.PeriodEndsAt.UTC()}
	if l.Source != nil {
		if meter, ok := strings.CutPrefix(*l.Source, "metered:"); ok {
			out.MeterKey = &meter
		}
	}
	if l.UsageSessionID != nil {
		id := billing.UsageSessionID(*l.UsageSessionID)
		out.UsageSessionID = &id
	}
	return out
}

func intPtr(v *int32) *int {
	if v == nil {
		return nil
	}
	out := int(*v)
	return &out
}

func LineInt32(v *int) (*int32, error) {
	if v == nil {
		return nil, nil
	}
	if *v < math.MinInt32 || *v > math.MaxInt32 {
		return nil, fmt.Errorf("invoice line value %d is out of range", *v)
	}
	out := int32(*v)
	return &out, nil
}

// creditOf reads a line's frozen credit benefit.
func creditOf(l gen.BillingInvoiceLine) (*models.CreditGrantSnapshot, error) {
	if len(l.CreditGrant) == 0 || string(l.CreditGrant) == "null" {
		return nil, nil
	}
	var out models.CreditGrantSnapshot
	if err := json.Unmarshal(l.CreditGrant, &out); err != nil {
		return nil, err
	}
	return &out, out.Validate()
}

// uuidOf reads an optional typed id.
func uuidOf(id *uuid.UUID) uuid.UUID {
	if id == nil {
		return uuid.Nil
	}
	return *id
}
