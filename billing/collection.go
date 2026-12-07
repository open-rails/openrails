package billing

import (
	"github.com/google/uuid"
	"github.com/open-rails/openrails/catalog"
)

// PaymentIntentID names one payment intent; on the wire "pi_<uuid>".
type PaymentIntentID uuid.UUID

const paymentIntentIDPrefix = "pi_"

func ParsePaymentIntentID(s string) (PaymentIntentID, error) {
	u, err := parsePrefixedID("payment intent", paymentIntentIDPrefix, s)
	return PaymentIntentID(u), err
}

func (id PaymentIntentID) UUID() uuid.UUID { return uuid.UUID(id) }
func (id PaymentIntentID) IsZero() bool    { return uuid.UUID(id) == uuid.Nil }
func (id PaymentIntentID) String() string {
	return formatPrefixedID(paymentIntentIDPrefix, uuid.UUID(id))
}
func (id PaymentIntentID) MarshalText() ([]byte, error) { return []byte(id.String()), nil }
func (id *PaymentIntentID) UnmarshalText(b []byte) error {
	v, err := ParsePaymentIntentID(string(b))
	*id = v
	return err
}

// GetPaymentIntentParams identifies the payment request whose payment intent is read.
type GetPaymentIntentParams struct {
	// IdempotencyKey is the original payment request's Idempotency-Key.
	IdempotencyKey string `form:"idempotency_key"`
}

// PaymentIntent is the payment operation one payment request made on an invoice or
// checkout session, read by that request's idempotency key. Reading it neither
// executes nor retries a charge. A key that made no payment intent on the payable
// answers not found, even when another request paid it.
type PaymentIntent struct {
	ID                PaymentIntentID    `json:"id"`
	InvoiceID         *InvoiceID         `json:"invoice_id"`
	CheckoutSessionID *CheckoutSessionID `json:"checkout_session_id"`
	CustomerID        CustomerID         `json:"customer_id"`
	// Status is where the payment stands. processing and requires_action
	// are not proof that a provider did or did not debit money.
	Status    PaymentIntentStatus `json:"status"`
	PaymentID *PaymentID          `json:"payment_id"`
	// PaymentMethodID is the succeeded payment intent's retained method. Null for
	// purchase-scoped instruments and payment intents without a retained card.
	PaymentMethodID *PaymentMethodID `json:"payment_method_id"`
	PSPID           PSPID            `json:"psp_id"`
	Amount          catalog.Decimal  `json:"amount"`
	Currency        catalog.Currency `json:"currency"`
}
