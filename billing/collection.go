package billing

import "github.com/open-rails/openrails/catalog"

// GetCollectionParams identifies the payment request whose collection is read.
type GetCollectionParams struct {
	// IdempotencyKey is the original payment request's Idempotency-Key.
	IdempotencyKey string `form:"idempotency_key"`
}

// Collection is the operation one payment request made on an invoice or
// checkout session, read by that request's idempotency key. Reading it neither
// executes nor retries a charge. A key that made no collection on the payable
// answers not found, even when another request paid it.
type Collection struct {
	ID                ProviderIntentID   `json:"id"`
	InvoiceID         *InvoiceID         `json:"invoice_id"`
	CheckoutSessionID *CheckoutSessionID `json:"checkout_session_id"`
	CustomerID        CustomerID         `json:"customer_id"`
	// Status is where the payment stands. processing and requires_action
	// are not proof that a provider did or did not debit money.
	Status    CollectionStatus `json:"status"`
	PaymentID *PaymentID       `json:"payment_id"`
	// PaymentMethodID is the succeeded collection's retained method. Null for
	// purchase-scoped instruments and collections without a retained card.
	PaymentMethodID *PaymentMethodID `json:"payment_method_id"`
	PSPID           PSPID            `json:"psp_id"`
	Amount          catalog.Decimal  `json:"amount"`
	Currency        catalog.Currency `json:"currency"`
}

// CollectionStatus is where a collection's payment stands.
type CollectionStatus string

const (
	CollectionProcessing     CollectionStatus = "processing"
	CollectionRequiresAction CollectionStatus = "requires_action"
	CollectionSucceeded      CollectionStatus = "succeeded"
	CollectionFailed         CollectionStatus = "failed"
	// CollectionExpired: its page or wallet closed before it was paid.
	CollectionExpired CollectionStatus = "expired"
	// CollectionCanceled: it never ran.
	CollectionCanceled CollectionStatus = "canceled"
)
