package billing

import (
	"time"

	"github.com/open-rails/openrails/catalog"
)

// PaymentKind is what a payment row records: a charge, or a reversal of one.
type PaymentKind string

const (
	PaymentCharge          PaymentKind = "charge"
	PaymentRefund          PaymentKind = "refund"
	PaymentChargeback      PaymentKind = "chargeback"
	PaymentDisputeReversal PaymentKind = "dispute_reversal"
)

// PaymentStatus is where a payment stands. A charge exists once its money
// moved: it reads succeeded, or refunded or partially_refunded by its
// reversals. A decline is a PaymentAttempt, never a payment. A reversal reads
// pending, succeeded, or failed (a refund the PSP refused).
type PaymentStatus string

const (
	PaymentPending           PaymentStatus = "pending"
	PaymentSucceeded         PaymentStatus = "succeeded"
	PaymentFailed            PaymentStatus = "failed"
	PaymentRefunded          PaymentStatus = "refunded"
	PaymentPartiallyRefunded PaymentStatus = "partially_refunded"
)

// PaymentChannel is how money reached the merchant: through a PSP on a rail,
// or recorded by the merchant outside any rail.
type PaymentChannel string

const (
	ChannelRail   PaymentChannel = "rail"
	ChannelManual PaymentChannel = "manual"
)

// Payment is money that moved, or a reversal of it. A declined authorization
// is a PaymentAttempt, never a Payment. Amount is native units of Currency,
// positive for a charge or dispute reversal, negative for a refund or
// chargeback. Rail and PSPID are null off-rail.
type Payment struct {
	ID     PaymentID       `json:"id"`
	Kind   PaymentKind     `json:"kind"`
	Status PaymentStatus   `json:"status"`
	Amount catalog.Decimal `json:"amount"`
	// AmountRefunded is the magnitude of net settled reversals.
	AmountRefunded catalog.Decimal `json:"amount_refunded"`
	// RefundableAmount is the current refund ceiling on charge detail.
	RefundableAmount *catalog.Decimal `json:"refundable_amount"`
	Currency         catalog.Currency `json:"currency"`
	CustomerID       CustomerID       `json:"customer_id"`
	// CustomerContact is the customer's directory contact on a staff list;
	// null when the directory holds none or could not answer.
	CustomerContact *CustomerContact `json:"customer_contact"`
	SubscriptionID  *SubscriptionID  `json:"subscription_id"`
	// InvoiceID is the invoice the charge paid; its lines say what it bought.
	InvoiceID         *InvoiceID         `json:"invoice_id"`
	CheckoutSessionID *CheckoutSessionID `json:"checkout_session_id"`
	Channel           PaymentChannel     `json:"channel"`
	Rail              *Rail              `json:"rail"`
	PSPID             *PSPID             `json:"psp_id"`
	TransactionID     string             `json:"transaction_id"`
	Card              *CardDetails       `json:"card"`
	RefundedPaymentID *PaymentID         `json:"refunded_payment_id"`
	// ChargebackPaymentID identifies the debit repaid by an issuer credit.
	ChargebackPaymentID *PaymentID `json:"chargeback_payment_id"`
	// Reason is the merchant's stated reason for a refund, or for a change
	// staff charged at the customer's request.
	Reason *string `json:"reason"`
	// RefundReason is why a refund was made; null on every other payment.
	RefundReason *RefundReason `json:"refund_reason"`
	// TaxReversedAmount is the pro-rata tax reversed on a refund payment; null
	// on non-refund rows or refunds without tax reversal tracking.
	TaxReversedAmount *catalog.Decimal `json:"tax_reversed_amount"`
	// Refunds are a charge's reversals, filled when it is read alone; a list
	// leaves them empty (AmountRefunded totals them), and a reversal has none.
	Refunds []Payment `json:"refunds"`
	// CreatedAt is when the payment or reversal occurred, including imported history.
	CreatedAt time.Time `json:"created_at"`
}

// PaymentListParams selects payments, newest first; every filter is
// optional. IDs instead reads 1 to MaxBatchItems named payments in one page,
// whatever their state; unknown ones are absent.
type PaymentListParams struct {
	IDs            []PaymentID    `form:"ids,comma"`
	CustomerID     CustomerID     `form:"customer_id"`
	SubscriptionID SubscriptionID `form:"subscription_id"`
	InvoiceID      InvoiceID      `form:"invoice_id"`
	Status         PaymentStatus  `form:"status"`
	Rail           Rail           `form:"rail"`
	Kind           PaymentKind    `form:"kind"`
	TransactionID  string         `form:"transaction_id"`
	PageRequest
}

// RecordExternalPaymentParams records money the merchant received outside OpenRails
// (cash, a bank transfer) for one invoice; it moves no money. A usage invoice
// takes up to what it has due; any other invoice its total, and one with a
// recurring line is refused, since its renewals charge the customer's card.
// TransactionID is the remittance's identity: recording it again with the
// same terms answers the first payment, with other terms is
// idempotency_key_reused. PaidAt defaults to now.
type RecordExternalPaymentParams struct {
	InvoiceID     InvoiceID       `json:"invoice_id"`
	Amount        catalog.Decimal `json:"amount"`
	TransactionID string          `json:"transaction_id"`
	PaidAt        *time.Time      `json:"paid_at,omitempty"`
}
