package billing

import "github.com/open-rails/openrails/catalog"

// CollectionAttempt is the retained receipt of one purchase payment request.
// Its original POST /me/invoices/{id}/pay Idempotency-Key selects the attempt;
// create-invoice-with-payment keys and recurring/usage collection keys are separate.
// The latest invoice payment
// does not. Reading it neither executes nor retries a charge. A missing key
// returns not found even when a different request paid the invoice.
type CollectionAttempt struct {
	InvoiceID         *InvoiceID          `json:"invoice_id,omitempty"`
	CheckoutSessionID *CheckoutSessionID  `json:"checkout_session_id,omitempty"`
	CustomerID        CustomerID          `json:"customer_id"`
	AttemptID         CollectionAttemptID `json:"attempt_id"`
	// State is the attempt's own state: created, processing, requires_action,
	// succeeded, failed, expired or canceled. Nonterminal states are not proof
	// that a provider did or did not debit money.
	State     string     `json:"state"`
	PaymentID *PaymentID `json:"payment_id,omitempty"`
	// PaymentMethodID is the succeeded operation's retained method. Before
	// success an intended UUID is not proof of an attached card. Omitted for
	// purchase-scoped instruments and attempts without a retained card.
	PaymentMethodID *PaymentMethodID `json:"payment_method_id,omitempty"`
	PSPID           PSPID            `json:"psp_id"`
	Amount          int64            `json:"amount,string"`
	Currency        catalog.Currency `json:"currency"`
}
