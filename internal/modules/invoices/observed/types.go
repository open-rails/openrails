// Package observed records verified provider bills and money locally. It
// never executes collection or creates subscription entitlements.
package observed

import (
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/tax"
)

const (
	OwnerEngine      = "engine"
	OwnerNMISchedule = "nmi_schedule"
	OwnerProvider    = "provider"
)

// ErrConflict means an already recorded identity was presented with different
// immutable terms. The caller retains the observation for reconciliation.
var ErrConflict = errors.New("provider bill identity conflicts with accepted terms")

// ErrPriceUnknown is a receipt of a subscription whose price its source did
// not record: no bill holds it until the price is known.
var ErrPriceUnknown = errors.New("the subscription's price is unknown: no bill holds its receipt until it is known")

// KindUnknown is a subscription bill no evidence says is the initial or a
// renewal: a receipt of a subscription whose start no source recorded, on or
// before its earliest evidence. Its invoice and payment record no kind.
const KindUnknown = "unknown"

// Bill is a verified, finalized obligation. SourceKind/SourceKey identify the
// bill within PSPID and key the invoice it records; a transaction or webhook
// ID alone does not identify it. A bill recorded onto an existing invoice
// (ExistingInvoiceID) is keyed by that invoice and leaves its source empty.
// Record requires a transaction-bound DB. Repeated calls may append distinct
// actual payments to the same bill, without repeating its completion event.
type Bill struct {
	// CalendarAnchor retains the original day across calendar amendments whose
	// first effective due date may be clamped in a shorter month.
	CalendarAnchor    *time.Time `json:"CalendarAnchor,omitempty"`
	Execution         *Execution `json:"execution,omitempty"`
	PSPID, CustomerID uuid.UUID
	SubscriptionID    *uuid.UUID
	// ExistingInvoiceID is the invoice the bill is recorded onto.
	ExistingInvoiceID             *uuid.UUID `json:"ExistingOrderID"`
	Owner, Kind                   string
	SourceKind, SourceKey         string
	Currency                      string
	Total                         int64
	CreditedAmount                int64                   `json:"credited_amount,omitempty"`
	TaxAmount                     int64                   `json:"tax_amount,omitempty"`
	TaxInclusiveAmount            int64                   `json:"tax_inclusive_amount,omitempty"`
	TaxProvider                   billing.TaxProvider     `json:"tax_provider,omitempty"`
	TaxProviderKey                *string                 `json:"tax_provider_key,omitempty"`
	TaxBehavior                   *billing.TaxBehavior    `json:"tax_behavior,omitempty"`
	TaxValuation                  *billing.TaxValuation   `json:"tax_valuation,omitempty"`
	TaxCalculationID              *string                 `json:"tax_calculation_id,omitempty"`
	TaxAddress                    *billing.TaxAddress     `json:"tax_address,omitempty"`
	TaxExempt                     billing.TaxExempt       `json:"tax_exempt,omitempty"`
	CustomerTaxID                 *billing.TaxID          `json:"customer_tax_id,omitempty"`
	TaxLines                      []tax.CalculatedTaxLine `json:"tax_lines,omitempty"`
	PeriodStart, PeriodEnd, DueAt time.Time
	Lines                         []Line
	ProviderReference             string
	// Payment is one actual movement; Record supplies its order reference.
	// Nil records the bill without inventing gateway money.
	Payment *gen.BillingPayment
	// AttachCustomerPayment permits moving this capture from its standalone bill.
	AttachCustomerPayment bool `json:"-"`
	// Settled is verified provider evidence that the obligation is paid.
	// SettlementSource is cash, or how a provider settled it without cash
	// (credit, out_of_band, mixed): its invoice.paid event says so.
	Settled          bool
	SettlementSource string
	// Restores: the caller restores the canceled subscription with this
	// charge, so it is no charge after cancellation.
	Restores bool `json:"-"`
}

// Line retains the accepted terms. ProviderReference is the provider line
// identity. A source line records an explicit adjustment without pretending
// it was a catalog price. Amount is authoritative, including seat rounding.
type Line struct {
	ProviderAccessDefault                                            bool `json:"ProviderAccessDefault,omitempty"`
	SubscriptionItemID                                               *uuid.UUID
	PriceID, ProductID                                               *uuid.UUID
	Description                                                      string
	Quantity                                                         *int
	UnitAmount, Amount                                               int64
	DiscountAmount                                                   int64 `json:"discount_amount,omitempty"`
	TaxAmount                                                        int64 `json:"tax_amount,omitempty"`
	TaxInclusiveAmount                                               int64 `json:"tax_inclusive_amount,omitempty"`
	Source                                                           string
	BillingIntervalHours, BillingIntervalMonths, AccessDurationHours *int
	Ownership, ClaimKey                                              string
	ProviderReference                                                string
}

// Result distinguishes a replay from new local facts. Completed is true only
// for the first completion transition; recording another real capture never
// grants another period or emits another completion.
type Result struct {
	Invoice                            gen.BillingInvoice
	Payment                            *gen.BillingPayment
	Created, PaymentCreated, Completed bool
}
