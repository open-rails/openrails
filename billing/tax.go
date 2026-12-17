package billing

import (
	"context"
	"time"

	"github.com/open-rails/openrails/catalog"
)

// TaxMode selects how a merchant computes tax on checkouts, invoices, and renewals.
type TaxMode string

const (
	// TaxModeNone disables tax calculation (the default): zero external calls,
	// tax_amount = 0, and tax_lines = [].
	TaxModeNone TaxMode = "none"
	// TaxModeExternal delegates tax calculation, commit, and reversal to the
	// merchant's configured external tax provider in Vault (tax_providers/<key>)
	// or the host-provided TaxCalculator wired on embedded.Deps.TaxCalculator.
	TaxModeExternal TaxMode = "external"
)

// Valid reports whether m is a recognized tax mode.
func (m TaxMode) Valid() bool {
	return m == TaxModeNone || m == TaxModeExternal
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

// TaxType classifies a tax breakdown line.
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
	TaxProviderExternal TaxProvider = "external"
)

// TaxProviderKind identifies a registered external tax provider driver.
type TaxProviderKind string

const (
	// TaxProviderHTTP delegates Calculate, Commit, and Reverse to a
	// merchant-configured external HTTPS tax service.
	TaxProviderHTTP TaxProviderKind = "http"
	// TaxProviderSphere delegates Calculate, Commit, and Reverse to Sphere's
	// Tax Calculation and Transaction v1 APIs.
	TaxProviderSphere TaxProviderKind = "sphere"
	// TaxProviderAnrok delegates Calculate, Commit, and Reverse to Anrok's
	// Seller Transactions API.
	TaxProviderAnrok TaxProviderKind = "anrok"
	// TaxProviderNumeral delegates Calculate, Commit, and Reverse to Numeral's
	// tax calculation and compliance API.
	TaxProviderNumeral TaxProviderKind = "numeral"
	// TaxProviderAvalara delegates Calculate, Commit, and Reverse to Avalara
	// AvaTax REST v2.
	TaxProviderAvalara TaxProviderKind = "avalara"
)

// TaxProviderConfig is one merchant-declared external tax provider account
// stored in Vault under tax_providers/<key>. Credentials report presence only;
// secret values are write-only and never returned.
type TaxProviderConfig struct {
	// ApplicationStatus appears on edits, where Revision names the saved revision.
	ApplicationStatus ConfigurationApplicationStatus `json:"application_status,omitempty"`
	Key               string                         `json:"key"`
	Kind              TaxProviderKind                `json:"kind"`
	Environment       Environment                    `json:"environment"`
	Settings          map[string]any                 `json:"settings"`
	Credentials       map[string]PSPCredential       `json:"credentials"`
	Active            bool                           `json:"active"`
	Archived          bool                           `json:"archived"`
	Revision          int64                          `json:"revision"`
}

// SetTaxProviderParams creates or updates one merchant-owned external tax
// provider document in Vault at its explicit revision. ExpectedRevision is 0
// for a new key; edits name the revision read. Kind and environment are
// immutable once created. Omitted settings and credentials retain their stored
// values; supplied credential values are written and never returned. Archiving
// disables new calculations while keeping credentials in Vault so historical
// Commit and Reverse jobs referencing the key still succeed.
type SetTaxProviderParams struct {
	ExpectedRevision int64             `json:"expected_revision"`
	Kind             TaxProviderKind   `json:"kind"`
	Environment      Environment       `json:"environment"`
	Settings         map[string]any    `json:"settings,omitempty"`
	Credentials      map[string]string `json:"credentials,omitempty"`
	Active           *bool             `json:"active,omitempty"`
	Archived         *bool             `json:"archived,omitempty"`
}

// TaxSettings configures per-merchant tax calculation in MerchantSettings.
type TaxSettings struct {
	// Mode selects none (default) or external.
	Mode TaxMode `json:"mode,omitempty" yaml:"mode,omitempty"`
	// DefaultBehavior selects exclusive (default) or inclusive.
	DefaultBehavior TaxBehavior `json:"default_behavior,omitempty" yaml:"default_behavior,omitempty"`
	// RequireAddress refuses checkouts when no tax address is supplied (either
	// on the checkout or stored on the customer) while Mode is external.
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
	Line2      string `json:"line2,omitempty"`
}

// TaxID is a customer tax identifier (e.g. type "eu_vat", value "DE123456789").
type TaxID struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

// TaxValuation records the frozen sale-time currency conversion snapshot used
// when calculating, committing, and reversing tax for a non-fiat settlement
// currency (for example SOL converted to USD via a price feed at sale time).
type TaxValuation struct {
	SourceCurrency catalog.Currency `json:"source_currency"`
	TargetCurrency catalog.Currency `json:"target_currency"`
	// Rate is the decimal price of 1 unit of SourceCurrency in TargetCurrency.
	Rate          catalog.Decimal `json:"rate"`
	Source        string          `json:"source"`
	FeedID        string          `json:"feed_id,omitempty"`
	ConfidenceBPS float64         `json:"confidence_bps,omitempty"`
	PublishedAt   *time.Time      `json:"published_at,omitempty"`
	ValuedAt      time.Time       `json:"valued_at"`
}

// TaxLine is one frozen or immutable tax breakdown line on a preview, checkout
// session, or invoice.
type TaxLine struct {
	ID               *InvoiceTaxLineID `json:"id,omitempty"`
	Position         int               `json:"position"`
	LinePosition     *int              `json:"line_position"`
	InvoiceLineID    *InvoiceLineID    `json:"invoice_line_id,omitempty"`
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
// implemented by per-merchant external tax provider drivers and wired by hosts
// via embedded.Deps.TaxCalculator when a merchant configures tax.mode = "external".
// Implementations must be safe for concurrent use and respect context deadlines.
type TaxCalculator interface {
	Calculate(ctx context.Context, req TaxCalculationRequest) (TaxCalculationResult, error)
	Commit(ctx context.Context, req TaxCommitRequest) (TaxCommitResult, error)
	Reverse(ctx context.Context, req TaxReversalRequest) (TaxReversalResult, error)
}

// TaxCalculationRequest is the input passed to TaxCalculator.Calculate.
type TaxCalculationRequest struct {
	MerchantID         MerchantID           `json:"merchant_id"`
	CustomerID         CustomerID           `json:"customer_id"`
	Currency           catalog.Currency     `json:"currency"`
	SettlementCurrency catalog.Currency     `json:"settlement_currency,omitempty"`
	Valuation          *TaxValuation        `json:"valuation,omitempty"`
	CalculatedAt       time.Time            `json:"calculated_at,omitempty"`
	CustomerIP         string               `json:"customer_ip,omitempty"`
	CustomerName       string               `json:"customer_name,omitempty"`
	CustomerEmail      string               `json:"customer_email,omitempty"`
	Address            *TaxAddress          `json:"address,omitempty"`
	CustomerTaxID      *TaxID               `json:"customer_tax_id,omitempty"`
	TaxExempt          TaxExempt            `json:"tax_exempt"`
	Behavior           TaxBehavior          `json:"behavior"`
	ShippingAmount     catalog.Decimal      `json:"shipping_amount,omitempty"`
	ShippingTaxCode    string               `json:"shipping_tax_code,omitempty"`
	Lines              []TaxCalculationLine `json:"lines"`
}

// TaxCalculationLine is one discounted taxable line sent to TaxCalculator.Calculate.
type TaxCalculationLine struct {
	Position    int       `json:"position"`
	ProductID   ProductID `json:"product_id"`
	ProductKey  string    `json:"product_key,omitempty"`
	PriceID     PriceID   `json:"price_id"`
	TaxCode     string    `json:"tax_code,omitempty"`
	Description string    `json:"description"`
	Quantity    int       `json:"quantity"`
	// Amount is the post-discount taxable line amount (subtotal - discount_amount).
	Amount catalog.Decimal `json:"amount"`
}

// TaxCalculationResult is returned by TaxCalculator.Calculate.
type TaxCalculationResult struct {
	ProviderKey        string              `json:"provider_key,omitempty"`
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

// TaxCommitLine is one finalized invoice line passed to TaxCalculator.Commit.
type TaxCommitLine struct {
	Position           int             `json:"position"`
	InvoiceLineID      InvoiceLineID   `json:"invoice_line_id"`
	ProductID          *ProductID      `json:"product_id,omitempty"`
	ProductKey         string          `json:"product_key,omitempty"`
	PriceID            *PriceID        `json:"price_id,omitempty"`
	TaxCode            string          `json:"tax_code,omitempty"`
	Description        string          `json:"description"`
	Quantity           int             `json:"quantity"`
	Subtotal           catalog.Decimal `json:"subtotal"`
	DiscountAmount     catalog.Decimal `json:"discount_amount"`
	TaxableAmount      catalog.Decimal `json:"taxable_amount"`
	TaxAmount          catalog.Decimal `json:"tax_amount"`
	TaxInclusiveAmount catalog.Decimal `json:"tax_inclusive_amount"`
}

// TaxCommitRequest is passed to TaxCalculator.Commit by the durable River tax
// commit worker after an invoice finalizes or settles.
type TaxCommitRequest struct {
	MerchantID         MerchantID       `json:"merchant_id"`
	InvoiceID          InvoiceID        `json:"invoice_id"`
	InvoiceNumber      int64            `json:"invoice_number"`
	CustomerID         CustomerID       `json:"customer_id"`
	CustomerName       string           `json:"customer_name,omitempty"`
	CustomerEmail      string           `json:"customer_email,omitempty"`
	ProviderKey        string           `json:"provider_key,omitempty"`
	Behavior           TaxBehavior      `json:"behavior,omitempty"`
	CalculationID      string           `json:"calculation_id,omitempty"`
	Currency           catalog.Currency `json:"currency"`
	SettlementCurrency catalog.Currency `json:"settlement_currency,omitempty"`
	Valuation          *TaxValuation    `json:"valuation,omitempty"`
	Subtotal           catalog.Decimal  `json:"subtotal"`
	DiscountAmount     catalog.Decimal  `json:"discount_amount"`
	ShippingAmount     catalog.Decimal  `json:"shipping_amount,omitempty"`
	ShippingTaxCode    string           `json:"shipping_tax_code,omitempty"`
	TaxAmount          catalog.Decimal  `json:"tax_amount"`
	TaxInclusiveAmount catalog.Decimal  `json:"tax_inclusive_amount"`
	Total              catalog.Decimal  `json:"total"`
	Address            *TaxAddress      `json:"address,omitempty"`
	CustomerTaxID      *TaxID           `json:"customer_tax_id,omitempty"`
	TaxExempt          TaxExempt        `json:"tax_exempt"`
	Lines              []TaxCommitLine  `json:"lines,omitempty"`
	TaxLines           []TaxLine        `json:"tax_lines"`
	CommittedAt        time.Time        `json:"committed_at"`
}

// TaxCommitResult is returned by TaxCalculator.Commit.
type TaxCommitResult struct {
	TransactionID string `json:"transaction_id"`
}

// TaxReversalLine is one reversed line passed to TaxCalculator.Reverse.
type TaxReversalLine struct {
	Position           int             `json:"position"`
	InvoiceLineID      *InvoiceLineID  `json:"invoice_line_id,omitempty"`
	ProductID          *ProductID      `json:"product_id,omitempty"`
	ProductKey         string          `json:"product_key,omitempty"`
	TaxCode            string          `json:"tax_code,omitempty"`
	Description        string          `json:"description"`
	Quantity           int             `json:"quantity"`
	Subtotal           catalog.Decimal `json:"subtotal"`
	TaxAmount          catalog.Decimal `json:"tax_amount"`
	TaxInclusiveAmount catalog.Decimal `json:"tax_inclusive_amount"`
}

// TaxReversalRequest is passed to TaxCalculator.Reverse by the durable River
// tax reversal worker after a credit note is issued, a standalone refund
// settles, or a committed externally-taxed invoice is voided.
type TaxReversalRequest struct {
	MerchantID            MerchantID        `json:"merchant_id"`
	InvoiceID             InvoiceID         `json:"invoice_id"`
	InvoiceNumber         int64             `json:"invoice_number,omitempty"`
	CustomerID            CustomerID        `json:"customer_id,omitempty"`
	ProviderKey           string            `json:"provider_key,omitempty"`
	Behavior              TaxBehavior       `json:"behavior,omitempty"`
	ExternalTransactionID string            `json:"external_transaction_id"`
	CreditNoteID          *CreditNoteID     `json:"credit_note_id,omitempty"`
	PaymentID             *PaymentID        `json:"payment_id,omitempty"`
	IsVoid                bool              `json:"is_void,omitempty"`
	IsFull                bool              `json:"is_full,omitempty"`
	Reference             string            `json:"reference"`
	Currency              catalog.Currency  `json:"currency"`
	SettlementCurrency    catalog.Currency  `json:"settlement_currency,omitempty"`
	Valuation             *TaxValuation     `json:"valuation,omitempty"`
	OriginalInvoiceDate   time.Time         `json:"original_invoice_date,omitempty"`
	Subtotal              catalog.Decimal   `json:"subtotal,omitempty"`
	Amount                catalog.Decimal   `json:"amount"`
	TaxAmount             catalog.Decimal   `json:"tax_amount"`
	TaxInclusiveAmount    catalog.Decimal   `json:"tax_inclusive_amount,omitempty"`
	OriginalTotal         catalog.Decimal   `json:"original_total,omitempty"`
	OriginalTaxAmount     catalog.Decimal   `json:"original_tax_amount,omitempty"`
	Address               *TaxAddress       `json:"address,omitempty"`
	CustomerTaxID         *TaxID            `json:"customer_tax_id,omitempty"`
	TaxExempt             TaxExempt         `json:"tax_exempt,omitempty"`
	Lines                 []TaxReversalLine `json:"lines,omitempty"`
	Reason                string            `json:"reason,omitempty"`
	ReversedAt            time.Time         `json:"reversed_at"`
}

// TaxReversalResult is returned by TaxCalculator.Reverse.
type TaxReversalResult struct {
	ReversalID string `json:"reversal_id"`
}
