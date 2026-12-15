package billing

import (
	"time"

	"github.com/open-rails/openrails/catalog"
)

// The types a checkout session and an invoice share: the lines to price, how
// to pay, the payment's state and the options that can take it.

// MaxLines bounds the lines of one checkout session or invoice.
const MaxLines = 100

// LineParams is one line to buy: a price and how many. Quantity is
// seats on a per-seat price (omitted: its minimum), units of a consumable
// product (omitted: 1) and 1 on another one-time price; any other recurring
// price takes none (quantity_not_allowed). Amount is what the customer
// chose on a price whose customer picks it (a deposit, a top-up), within
// its bounds; a fixed price takes none.
type LineParams struct {
	PriceID  PriceID          `json:"price_id"`
	Quantity *int             `json:"quantity,omitempty"`
	Amount   *catalog.Decimal `json:"amount,omitempty"`
}

// PreviewParams prices lines for one customer, as a merchant's checkout
// session or invoice would freeze them.
type PreviewParams struct {
	CustomerID         CustomerID       `json:"customer_id,omitzero"`
	Lines              []LineParams     `json:"lines"`
	DiscountCode       string           `json:"discount_code,omitempty"`
	TaxAddress         *TaxAddress      `json:"tax_address,omitempty"`
	CollectShipping    bool             `json:"collect_shipping,omitempty"`
	ShippingAddress    *ShippingAddress `json:"shipping_address,omitempty"`
	ShippingAddressID  AddressID        `json:"shipping_address_id,omitzero"`
	ShippingOptionID   string           `json:"shipping_option_id,omitempty"`
	ShippingOptionCode string           `json:"shipping_option_code,omitempty"`
}

// Preview prices lines as a checkout session or invoice would freeze them.
type Preview struct {
	Currency               catalog.Currency       `json:"currency"`
	Subtotal               catalog.Decimal        `json:"subtotal"`
	DiscountAmount         catalog.Decimal        `json:"discount_amount"`
	CollectShipping        bool                   `json:"collect_shipping,omitempty"`
	ShippingAddress        *ShippingAddress       `json:"shipping_address,omitempty"`
	ShippingOptions        []ShippingQuotedOption `json:"shipping_options,omitempty"`
	ShippingOption         *ShippingSnapshot      `json:"shipping_option,omitempty"`
	ShippingAmount         catalog.Decimal        `json:"shipping_amount,omitempty"`
	ShippingProvider       ShippingProvider       `json:"shipping_provider,omitempty"`
	ShippingQuoteID        *string                `json:"shipping_quote_id,omitempty"`
	ShippingQuoteExpiresAt *time.Time             `json:"shipping_quote_expires_at,omitempty"`
	TaxAmount              catalog.Decimal        `json:"tax_amount"`
	TaxInclusiveAmount     catalog.Decimal        `json:"tax_inclusive_amount"`
	Total                  catalog.Decimal        `json:"total"`
	// CreditedAmount is the customer's same-currency fiat prepaid credit
	// balance that will offset Total at checkout.
	CreditedAmount catalog.Decimal `json:"credited_amount"`
	// AmountDue is what remains owed after CreditedAmount (max(Total - CreditedAmount, 0)).
	AmountDue      catalog.Decimal   `json:"amount_due"`
	Discount       *DiscountSnapshot `json:"discount"`
	TaxLines       []TaxLine         `json:"tax_lines"`
	Lines          []PreviewLine     `json:"lines"`
	PaymentOptions []PaymentOption   `json:"payment_options"`
}

// PreviewLine is one priced line, or why it cannot be bought.
type PreviewLine struct {
	PriceID               PriceID           `json:"price_id"`
	ProductID             ProductID         `json:"product_id"`
	Description           string            `json:"description"`
	Quantity              *int              `json:"quantity"`
	UnitAmount            catalog.Decimal   `json:"unit_amount"`
	Amount                catalog.Decimal   `json:"amount"`
	DiscountAmount        catalog.Decimal   `json:"discount_amount"`
	TaxAmount             catalog.Decimal   `json:"tax_amount"`
	TaxInclusiveAmount    catalog.Decimal   `json:"tax_inclusive_amount"`
	Ownership             catalog.Ownership `json:"ownership"`
	BillingIntervalHours  *int              `json:"billing_interval_hours"`
	BillingIntervalMonths *int              `json:"billing_interval_months"`
	AccessDurationHours   *int              `json:"access_duration_hours"`
	Refusal               *LineRefusal      `json:"refusal"`
}

// LineRefusal is why a line cannot be bought. Code is already_owned,
// entitlement_required, unavailable, currency_mismatch, quantity_invalid,
// quantity_not_allowed, amount_not_allowed, amount_required or amount_invalid.
// An already_owned line names its owner (a subscription, product access, an
// open checkout session or an unpaid invoice) and a hint: change (change that
// subscription instead) or resume (pay that checkout or invoice, or resume
// that subscription). An entitlement_required line lists the product's
// required entitlements the customer lacks in Missing.
type LineRefusal struct {
	Code    string   `json:"code"`
	Message string   `json:"message"`
	OwnedBy *string  `json:"owned_by"`
	Hint    *string  `json:"hint"`
	Missing []string `json:"missing,omitempty"`
}

// PaymentParams names how to pay: exactly one of a saved card
// (PaymentMethodID), a card just entered (Token or Card), a Solana wallet
// (TokenSymbol, the token it pays in) or the PSP's hosted page (ReturnURL).
type PaymentParams struct {
	PaymentMethodID *PaymentMethodID `json:"payment_method_id,omitempty"`
	// Token is the single-use output of the PSP's own card fields: a Stripe
	// pm_ from Elements, an NMI Collect.js payment_token. The card is saved and
	// charged in the same call; the charge is its storing transaction.
	Token string `json:"token,omitempty"`
	// Card is a payment card entered directly, accepted only when deployment
	// pci_compliance is saq_d on a supported non-custodial card PSP (NMI).
	// Mutually exclusive with PaymentMethodID, Token, TokenSymbol and ReturnURL.
	Card *Card `json:"card,omitempty"`
	// PSPID is the PSP whose fields made Token or that charges Card; optional
	// while one payment option takes new cards.
	PSPID          *PSPID          `json:"psp_id,omitempty"`
	BillingDetails *BillingDetails `json:"billing_details,omitempty"`
	// TokenSymbol pays from a Solana wallet in this token (one of GET
	// /v1/me/config's payment.solana.tokens): the payable answers requires_action
	// with a solana_pay next_action, a Solana Pay transaction request the
	// wallet completes.
	TokenSymbol string `json:"token_symbol,omitempty"`
	// ReturnURL pays on the PSP's hosted page (Stripe Checkout, an option
	// that accepts redirect): the payable answers requires_action with a
	// redirect_to_url next action, and the customer comes back to ReturnURL.
	ReturnURL string `json:"return_url,omitempty"`
}

// PayParams pays an open checkout session or invoice; Reusable sets the
// customer's choice to keep a new card. The card paid with becomes the
// customer's default card unless KeepDefault keeps the one they have; the
// subscriptions it pays then keep it as their own card.
// An open one-off checkout fully funded by credit uses an empty Payment.
type PayParams struct {
	Payment       PaymentParams   `json:"payment"`
	ExpectedTotal catalog.Decimal `json:"expected_total"`
	Reusable      *bool           `json:"reusable,omitempty"`
	KeepDefault   bool            `json:"keep_default,omitempty"`
}

// ConfirmParams confirms a payment awaiting its customer. Signature is
// the transaction a Solana wallet sent for it: OpenRails reads it at once.
type ConfirmParams struct {
	Signature *string `json:"signature,omitempty"`
}

// PaymentIntentStatus is where a payable's payment stands, as a Stripe
// PaymentIntent's: a decline returns it to requires_payment_method with
// LastPaymentError.
type PaymentIntentStatus string

const (
	PaymentIntentRequiresPaymentMethod PaymentIntentStatus = "requires_payment_method"
	// PaymentIntentRequiresAction waits for the customer: NextAction says how.
	PaymentIntentRequiresAction PaymentIntentStatus = "requires_action"
	PaymentIntentProcessing     PaymentIntentStatus = "processing"
	PaymentIntentSucceeded      PaymentIntentStatus = "succeeded"
	PaymentIntentFailed         PaymentIntentStatus = "failed"
	// PaymentIntentExpired: its page or wallet closed before it was paid.
	PaymentIntentExpired PaymentIntentStatus = "expired"
	// PaymentIntentCanceled: it never ran.
	PaymentIntentCanceled PaymentIntentStatus = "canceled"
)

// PaymentState is a checkout session's or invoice's payment, as a Stripe
// PaymentIntent reads.
type PaymentState struct {
	Status PaymentIntentStatus `json:"status"`
	// NextAction is what the customer completes while Status is
	// requires_action.
	NextAction *NextAction `json:"next_action"`
	// LastPaymentError is why the latest attempt failed.
	LastPaymentError *PaymentFailure `json:"last_payment_error"`
	// PaymentMethodID is the card the latest attempt charged.
	PaymentMethodID *PaymentMethodID `json:"payment_method_id"`
	// PaymentID is the money that moved.
	PaymentID *PaymentID `json:"payment_id"`
}

// PaymentOption is one PSP that can take a payable's lines, and what it
// accepts: saved_card and new_card on a card PSP; redirect (its hosted page)
// on Stripe for one-time lines and on CCBill for one subscription;
// solana_pay on Solana. FailedAttempts counts the payable's failed payments
// through the PSP; 0 on a preview.
type PaymentOption struct {
	// SavedPaymentMethodIDs are platform cards this customer may reuse through
	// this PSP. PSP-held cards remain identified by their own psp_id.
	SavedPaymentMethodIDs []PaymentMethodID `json:"saved_payment_method_ids,omitempty"`
	PSPID                 PSPID             `json:"psp_id"`
	Rail                  Rail              `json:"rail"`
	Accepts               []string          `json:"accepts"`
	FailedAttempts        int               `json:"failed_attempts"`
	// Requires is what the customer must add before this PSP can take the
	// payment: "verified_email" and "username" for a CCBill page. Omitted when
	// nothing is missing, and on the merchant's reads.
	Requires []string `json:"requires,omitempty"`
	// Fallback marks an option governed by the merchant's checkout.fallbacks
	// rules that has been revealed because its primary PSPs hit their failure
	// threshold or are unavailable.
	Fallback bool `json:"fallback,omitempty"`
}
