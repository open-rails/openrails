package billing

import (
	"context"
	"time"

	"github.com/open-rails/openrails/catalog"
)

// TaxMode selects how a merchant computes tax on checkouts, invoices, and renewals.
type TaxMode string

const (
	// TaxModeNone disables tax calculation (the default): zero DB queries to
	// tax_rates, zero external calls, tax_amount = 0, and tax_lines = [].
	TaxModeNone TaxMode = "none"
	// TaxModeManual evaluates the merchant's active billing.tax_rates table by
	// jurisdiction specificity (postal prefix > state > country).
	TaxModeManual TaxMode = "manual"
	// TaxModeExternal delegates tax calculation, commit, and reversal to the
	// host-provided TaxCalculator wired on embedded.Deps.TaxCalculator.
	TaxModeExternal TaxMode = "external"
)

// Valid reports whether m is a recognized tax mode.
func (m TaxMode) Valid() bool {
	return m == TaxModeNone || m == TaxModeManual || m == TaxModeExternal
}

// TaxBehavior controls whether prices exclude or include tax by default.
type TaxBehavior string

const (
	// TaxBehaviorExclusive adds tax on top of subtotal - discount_amount.
	TaxBehaviorExclusive TaxBehavior = "exclusive"
	// TaxBehaviorInclusive treats catalog prices as already containing tax.
	TaxBehaviorInclusive TaxBehavior = "inclusive"
)

// Valid reports whether b is a recognized tax behavior.
func (b TaxBehavior) Valid() bool {
	return b == TaxBehaviorExclusive || b == TaxBehaviorInclusive
}

// TaxFallback controls how external tax calculation behaves when the external
// TaxCalculator fails or times out.
type TaxFallback string

const (
	// TaxFallbackFailClosed refuses checkout/invoice creation with
	// tax_calculation_failed on external calculator failure (the default).
	TaxFallbackFailClosed TaxFallback = "fail_closed"
	// TaxFallbackZero falls back to zero tax on external calculator failure so
	// checkout continues uninterrupted.
	TaxFallbackZero TaxFallback = "zero"
)

// Valid reports whether f is a recognized tax fallback policy.
func (f TaxFallback) Valid() bool {
	return f == TaxFallbackFailClosed || f == TaxFallbackZero
}

// TaxExempt is a customer's tax exemption posture.
type TaxExempt string

const (
	TaxExemptNone    TaxExempt = "none"
	TaxExemptExempt  TaxExempt = "exempt"
	TaxExemptReverse TaxExempt = "reverse"
)

// Valid reports whether e is a recognized customer tax exemption posture.
func (e TaxExempt) Valid() bool {
	return e == TaxExemptNone || e == TaxExemptExempt || e == TaxExemptReverse
}

// TaxType classifies a tax rate or tax breakdown line.
type TaxType string

const (
	TaxTypeSalesTax TaxType = "sales_tax"
	TaxTypeVAT      TaxType = "vat"
	TaxTypeGST      TaxType = "gst"
	TaxTypeHST      TaxType = "hst"
	TaxTypePST      TaxType = "pst"
	TaxTypeQST      TaxType = "qst"
	TaxTypeOther    TaxType = "other"
)

// Valid reports whether t is a recognized tax type.
func (t TaxType) Valid() bool {
	switch t {
	case TaxTypeSalesTax, TaxTypeVAT, TaxTypeGST, TaxTypeHST, TaxTypePST, TaxTypeQST, TaxTypeOther:
		return true
	}
	return false
}

// TaxabilityReason explains why a line was taxed at its rate or zeroed.
type TaxabilityReason string

const (
	TaxabilityStandard        TaxabilityReason = "standard"
	TaxabilityZeroRated       TaxabilityReason = "zero_rated"
	TaxabilityExempt          TaxabilityReason = "exempt"
	TaxabilityReverseCharge   TaxabilityReason = "reverse_charge"
	TaxabilityNotSubjectToTax TaxabilityReason = "not_subject_to_tax"
)

// Valid reports whether r is a recognized taxability reason.
func (r TaxabilityReason) Valid() bool {
	switch r {
	case TaxabilityStandard, TaxabilityZeroRated, TaxabilityExempt, TaxabilityReverseCharge, TaxabilityNotSubjectToTax:
		return true
	}
	return false
}

// TaxProvider records which engine produced the tax lines on a checkout or invoice.
type TaxProvider string

const (
	TaxProviderNone     TaxProvider = "none"
	TaxProviderManual   TaxProvider = "manual"
	TaxProviderExternal TaxProvider = "external"
)

// TaxSettings configures per-merchant tax calculation in MerchantSettings.
type TaxSettings struct {
	// Mode selects none (default), manual, or external.
	Mode TaxMode `json:"mode,omitempty" yaml:"mode,omitempty"`
	// DefaultBehavior selects exclusive (default) or inclusive.
	DefaultBehavior TaxBehavior `json:"default_behavior,omitempty" yaml:"default_behavior,omitempty"`
	// RequireAddress refuses checkouts when no tax address is supplied (either
	// on the checkout or stored on the customer) while Mode is not none.
	RequireAddress bool `json:"require_address,omitempty" yaml:"require_address,omitempty"`
	// FallbackOnError selects fail_closed (default) or zero for external mode.
	FallbackOnError TaxFallback `json:"fallback_on_error,omitempty" yaml:"fallback_on_error,omitempty"`
	// DefaultTaxCode is passed to an external TaxCalculator for products that
	// do not declare their own tax_code.
	DefaultTaxCode string `json:"default_tax_code,omitempty" yaml:"default_tax_code,omitempty"`
}

// TaxAddress is the customer jurisdiction used for tax calculation.
type TaxAddress struct {
	// Country is an ISO 3166-1 alpha-2 country code (e.g. "US", "DE").
	Country    string `json:"country"`
	State      string `json:"state,omitempty"`
	PostalCode string `json:"postal_code,omitempty"`
	City       string `json:"city,omitempty"`
	Line1      string `json:"line1,omitempty"`
}

// TaxID is a customer tax identifier (e.g. type "eu_vat", value "DE123456789").
type TaxID struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

// TaxRate is a merchant-configured manual tax rate. Its financial terms
// (country, state, postal_code_prefix, tax_type, rate_ppm, inclusive) are
// immutable once created; only display_name and active may be updated.
type TaxRate struct {
	ID               TaxRateID `json:"id"`
	DisplayName      string    `json:"display_name"`
	Jurisdiction     *string   `json:"jurisdiction"`
	Country          string    `json:"country"`
	State            *string   `json:"state"`
	PostalCodePrefix *string   `json:"postal_code_prefix"`
	TaxType          TaxType   `json:"tax_type"`
	// RatePPM is the tax rate in parts per million (0..1000000; 8.875% = 88750).
	RatePPM   int       `json:"rate_ppm"`
	Inclusive bool      `json:"inclusive"`
	Active    bool      `json:"active"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// CreateTaxRateParams creates an immutable manual tax rate.
type CreateTaxRateParams struct {
	DisplayName      string  `json:"display_name"`
	Jurisdiction     *string `json:"jurisdiction,omitempty"`
	Country          string  `json:"country"`
	State            *string `json:"state,omitempty"`
	PostalCodePrefix *string `json:"postal_code_prefix,omitempty"`
	TaxType          TaxType `json:"tax_type"`
	RatePPM          int     `json:"rate_ppm"`
	Inclusive        bool    `json:"inclusive,omitempty"`
	Active           *bool   `json:"active,omitempty"`
}

// UpdateTaxRateParams updates the mutable operational fields of a tax rate.
type UpdateTaxRateParams struct {
	DisplayName *string `json:"display_name,omitempty"`
	Active      *bool   `json:"active,omitempty"`
}

// TaxRateListParams lists a merchant's manual tax rates, newest first.
type TaxRateListParams struct {
	Country string `form:"country"`
	Active  *bool  `form:"active"`
	PageRequest
}

// TaxLine is one frozen or immutable tax breakdown line on a preview, checkout
// session, or invoice.
type TaxLine struct {
	ID               *InvoiceTaxLineID `json:"id,omitempty"`
	Position         int               `json:"position"`
	LinePosition     *int              `json:"line_position"`
	InvoiceLineID    *InvoiceLineID    `json:"invoice_line_id,omitempty"`
	TaxRateID        *TaxRateID        `json:"tax_rate_id"`
	DisplayName      string            `json:"display_name"`
	Jurisdiction     *string           `json:"jurisdiction"`
	TaxType          TaxType           `json:"tax_type"`
	RatePPM          int               `json:"rate_ppm"`
	Inclusive        bool              `json:"inclusive"`
	TaxableAmount    catalog.Decimal   `json:"taxable_amount"`
	TaxAmount        catalog.Decimal   `json:"tax_amount"`
	TaxabilityReason TaxabilityReason  `json:"taxability_reason"`
	ProviderRef      *string           `json:"provider_ref,omitempty"`
}

// TaxCalculator is the pluggable vendor-neutral external tax engine interface
// wired by hosts via embedded.Deps.TaxCalculator when a merchant configures
// tax.mode = "external". Implementations must be safe for concurrent use and
// respect context deadlines.
type TaxCalculator interface {
	Calculate(ctx context.Context, req TaxCalculationRequest) (TaxCalculationResult, error)
	Commit(ctx context.Context, req TaxCommitRequest) (TaxCommitResult, error)
	Reverse(ctx context.Context, req TaxReversalRequest) (TaxReversalResult, error)
}

// TaxCalculationRequest is the input passed to TaxCalculator.Calculate.
type TaxCalculationRequest struct {
	MerchantID      MerchantID           `json:"merchant_id"`
	CustomerID      CustomerID           `json:"customer_id"`
	Currency        catalog.Currency     `json:"currency"`
	Address         *TaxAddress          `json:"address,omitempty"`
	CustomerTaxID   *TaxID               `json:"customer_tax_id,omitempty"`
	TaxExempt       TaxExempt            `json:"tax_exempt"`
	Behavior        TaxBehavior          `json:"behavior"`
	ShippingAmount  catalog.Decimal      `json:"shipping_amount,omitempty"`
	ShippingTaxCode string               `json:"shipping_tax_code,omitempty"`
	Lines           []TaxCalculationLine `json:"lines"`
}

// TaxCalculationLine is one discounted taxable line sent to TaxCalculator.Calculate.
type TaxCalculationLine struct {
	Position    int       `json:"position"`
	ProductID   ProductID `json:"product_id"`
	PriceID     PriceID   `json:"price_id"`
	TaxCode     string    `json:"tax_code,omitempty"`
	Description string    `json:"description"`
	Quantity    int       `json:"quantity"`
	// Amount is the post-discount taxable line amount (subtotal - discount_amount).
	Amount catalog.Decimal `json:"amount"`
}

// TaxCalculationResult is returned by TaxCalculator.Calculate.
type TaxCalculationResult struct {
	CalculationID      string              `json:"calculation_id,omitempty"`
	TaxAmount          catalog.Decimal     `json:"tax_amount"`
	TaxInclusiveAmount catalog.Decimal     `json:"tax_inclusive_amount"`
	Lines              []TaxCalculatedLine `json:"lines"`
}

// TaxCalculatedLine is one tax breakdown line returned by TaxCalculator.Calculate.
type TaxCalculatedLine struct {
	LinePosition     *int             `json:"line_position,omitempty"`
	DisplayName      string           `json:"display_name"`
	Jurisdiction     string           `json:"jurisdiction,omitempty"`
	TaxType          TaxType          `json:"tax_type"`
	RatePPM          int              `json:"rate_ppm"`
	Inclusive        bool             `json:"inclusive"`
	TaxableAmount    catalog.Decimal  `json:"taxable_amount"`
	TaxAmount        catalog.Decimal  `json:"tax_amount"`
	TaxabilityReason TaxabilityReason `json:"taxability_reason"`
	ProviderRef      string           `json:"provider_ref,omitempty"`
}

// TaxCommitRequest is passed to TaxCalculator.Commit by the durable River tax
// commit worker after an invoice finalizes or settles.
type TaxCommitRequest struct {
	MerchantID         MerchantID       `json:"merchant_id"`
	InvoiceID          InvoiceID        `json:"invoice_id"`
	InvoiceNumber      int64            `json:"invoice_number"`
	CustomerID         CustomerID       `json:"customer_id"`
	CalculationID      string           `json:"calculation_id,omitempty"`
	Currency           catalog.Currency `json:"currency"`
	Subtotal           catalog.Decimal  `json:"subtotal"`
	DiscountAmount     catalog.Decimal  `json:"discount_amount"`
	ShippingAmount     catalog.Decimal  `json:"shipping_amount,omitempty"`
	TaxAmount          catalog.Decimal  `json:"tax_amount"`
	TaxInclusiveAmount catalog.Decimal  `json:"tax_inclusive_amount"`
	Total              catalog.Decimal  `json:"total"`
	Address            *TaxAddress      `json:"address,omitempty"`
	CustomerTaxID      *TaxID           `json:"customer_tax_id,omitempty"`
	TaxExempt          TaxExempt        `json:"tax_exempt"`
	TaxLines           []TaxLine        `json:"tax_lines"`
	CommittedAt        time.Time        `json:"committed_at"`
}

// TaxCommitResult is returned by TaxCalculator.Commit.
type TaxCommitResult struct {
	TransactionID string `json:"transaction_id"`
}

// TaxReversalRequest is passed to TaxCalculator.Reverse by the durable River
// tax reversal worker after a credit note is issued or a standalone refund
// settles against an externally taxed invoice.
type TaxReversalRequest struct {
	MerchantID            MerchantID       `json:"merchant_id"`
	InvoiceID             InvoiceID        `json:"invoice_id"`
	ExternalTransactionID string           `json:"external_transaction_id"`
	CreditNoteID          *CreditNoteID    `json:"credit_note_id,omitempty"`
	PaymentID             *PaymentID       `json:"payment_id,omitempty"`
	Reference             string           `json:"reference"`
	Currency              catalog.Currency `json:"currency"`
	Amount                catalog.Decimal  `json:"amount"`
	TaxAmount             catalog.Decimal  `json:"tax_amount"`
	Reason                string           `json:"reason,omitempty"`
	ReversedAt            time.Time        `json:"reversed_at"`
}

// TaxReversalResult is returned by TaxCalculator.Reverse.
type TaxReversalResult struct {
	ReversalID string `json:"reversal_id"`
}
