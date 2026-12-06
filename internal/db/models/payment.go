package models

import (
	"time"

	"github.com/google/uuid"
)

// Payment is money that moved, one-time or subscription: a charge, written
// once it settled, or a reversal of one.
type Payment struct {
	ID uuid.UUID `json:"id"`
	// CustomerID is the host's subject UUID within MerchantID.
	CustomerID uuid.UUID `json:"customer_id,omitempty"`

	// Optional linkage to the subscription that generated this payment
	SubscriptionID *uuid.UUID `json:"subscription_id,omitempty"`
	// InvoiceID is the invoice this charge (or its refund) paid; its lines
	// say what it bought.
	InvoiceID         *uuid.UUID `json:"invoice_id,omitempty"`
	CheckoutSessionID *uuid.UUID `json:"checkout_session_id,omitempty"`

	// Optional linkage back to the payment that this record refunds
	RefundedPaymentID *uuid.UUID `json:"refunded_payment_id,omitempty"`

	// Channel defaults to rail; a manual payment has no Rail and no PspID.
	Channel       Channel `json:"channel"`
	Rail          Rail    `json:"rail"`
	TransactionID string  `json:"transaction_id"`

	// Amount is in MICROS (millionths of a major currency unit).
	Amount   int64  `json:"amount"`
	Currency string `json:"currency"`
	// Status is a reversal's: pending, succeeded or failed. Empty on a
	// charge, which exists only once its money moved.
	Status string `json:"status,omitempty"`

	// PspID is the PSP that processed this charge; nil only for manual entries.
	PspID *uuid.UUID `json:"psp_id,omitempty"`

	// Card snapshot of the payment method used for this charge. Immutable
	// per payment so history shows the card actually used even if the
	// default later changes.
	CardBrand *string `json:"card_brand,omitempty"`
	CardLast4 *string `json:"card_last4,omitempty"`

	// ReversalKind discriminates mirror rows: refund|chargeback|dispute_reversal.
	ReversalKind *string `json:"reversal_kind,omitempty"`
	// RefundReason is why a refund row was made; set exactly on refunds.
	RefundReason *string `json:"refund_reason,omitempty"`
	// TaxReversedAmount is the pro-rata tax reversed by a refund row (native units).
	TaxReversedAmount *int64 `json:"tax_reversed_amount,omitempty"`
	// PaymentMethodID is the saved card the charge was taken from, when known.
	PaymentMethodID *uuid.UUID `json:"payment_method_id,omitempty"`
	// TokenType is the credential form presented at charge time:
	// network_token|pan_via_proxy|psp_token. Nil = unknown/legacy.
	TokenType *string `json:"token_type,omitempty"`

	Metadata map[string]any `json:"metadata,omitempty"`

	// OccurredAt is when the money moved at its rail.
	OccurredAt time.Time `json:"occurred_at"`
	CreatedAt  time.Time `json:"created_at"`

	// Relationships
	Subscription *Subscription `json:"subscription,omitempty"`
}

// IsCharge reports whether p is a charge rather than a reversal of one.
func (p *Payment) IsCharge() bool { return p.ReversalKind == nil && p.RefundedPaymentID == nil }
