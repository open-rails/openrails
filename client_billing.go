package openrails

import (
	"context"
	"iter"

	"github.com/open-rails/openrails/billing"
)

// Checkouts is purchases the host prepares for its customers to pay.
type Checkouts struct{ c *Client }

// Checkouts is the handle's checkout operations.
func (c *Client) Checkouts() Checkouts { return Checkouts{c} }

// List lists checkout sessions, newest first.
func (g Checkouts) List(ctx context.Context, params billing.CheckoutSessionListParams) iter.Seq2[billing.CheckoutSession, error] {
	return paged[billing.CheckoutSessionListParams, billing.CheckoutSession](ctx, g.c, "GET /v1/checkout-sessions", &params, &params.Cursor)
}

// Preview prices a purchase for one customer: per-line refusals, the total
// and what can pay it.
func (g Checkouts) Preview(ctx context.Context, params billing.PreviewParams) (*billing.Preview, error) {
	return call[*billing.Preview](ctx, g.c, "POST /v1/checkout-sessions/preview", nil, "", params)
}

// Create prepares a purchase with its PayURL. Pass WithIdempotencyKey
// (required) so retries replay the same session.
func (g Checkouts) Create(ctx context.Context, params billing.CreateCheckoutSessionParams, opts ...CallOption) (*billing.CheckoutSession, error) {
	key := resolveCallOptions(opts).idempotencyKey
	return call[*billing.CheckoutSession](ctx, g.c, "POST /v1/checkout-sessions", nil, key, params)
}

// Get reads a purchase: verify it at success_url before fulfilling.
func (g Checkouts) Get(ctx context.Context, id billing.CheckoutSessionID) (*billing.CheckoutSession, error) {
	return call[*billing.CheckoutSession](ctx, g.c, "GET /v1/checkout-sessions/{id}", []string{id.String()}, "", nil)
}

// Expire abandons an open checkout session.
func (g Checkouts) Expire(ctx context.Context, id billing.CheckoutSessionID) (*billing.CheckoutSession, error) {
	return call[*billing.CheckoutSession](ctx, g.c, "POST /v1/checkout-sessions/{id}/expire", []string{id.String()}, "", nil)
}

// Invoices is the merchant's invoices.
type Invoices struct{ c *Client }

// Invoices is the handle's invoice operations.
func (c *Client) Invoices() Invoices { return Invoices{c} }

// List lists invoices, newest first.
func (g Invoices) List(ctx context.Context, params billing.InvoiceListParams) iter.Seq2[billing.Invoice, error] {
	return paged[billing.InvoiceListParams, billing.Invoice](ctx, g.c, "GET /v1/invoices", &params, &params.Cursor)
}

// Preview prices lines for one customer as a merchant invoice would freeze
// them.
func (g Invoices) Preview(ctx context.Context, params billing.PreviewParams) (*billing.Preview, error) {
	return call[*billing.Preview](ctx, g.c, "POST /v1/invoices/preview", nil, "", params)
}

// Create creates an unpaid invoice for one customer, paid later on the
// host's site, or with CollectionMethod charge_automatically charged to their
// default card and retried on the dunning policy; one in the merchant's own
// units is paid from the balance at once. Pass WithIdempotencyKey (required)
// so retries replay the same invoice.
func (g Invoices) Create(ctx context.Context, params billing.CreateInvoiceParams, opts ...CallOption) (*billing.Invoice, error) {
	key := resolveCallOptions(opts).idempotencyKey
	return call[*billing.Invoice](ctx, g.c, "POST /v1/invoices", nil, key, params)
}

// Get reads an invoice.
func (g Invoices) Get(ctx context.Context, id billing.InvoiceID) (*billing.Invoice, error) {
	return call[*billing.Invoice](ctx, g.c, "GET /v1/invoices/{id}", []string{id.String()}, "", nil)
}

// Void voids an open merchant invoice.
func (g Invoices) Void(ctx context.Context, id billing.InvoiceID) (*billing.Invoice, error) {
	return call[*billing.Invoice](ctx, g.c, "POST /v1/invoices/{id}/void", []string{id.String()}, "", nil)
}

// Payments is money received and refunded.
type Payments struct{ c *Client }

// Payments is the handle's payment operations.
func (c *Client) Payments() Payments { return Payments{c} }

// List lists payments, newest first.
func (g Payments) List(ctx context.Context, params billing.PaymentListParams) iter.Seq2[billing.Payment, error] {
	return paged[billing.PaymentListParams, billing.Payment](ctx, g.c, "GET /v1/payments", &params, &params.Cursor)
}

// Create records money the merchant received outside OpenRails for one invoice.
func (g Payments) Create(ctx context.Context, params billing.RecordExternalPaymentParams) (*billing.Payment, error) {
	return call[*billing.Payment](ctx, g.c, "POST /v1/payments", nil, "", params)
}

// Get reads a payment with its refunds.
func (g Payments) Get(ctx context.Context, id billing.PaymentID) (*billing.Payment, error) {
	return call[*billing.Payment](ctx, g.c, "GET /v1/payments/{id}", []string{id.String()}, "", nil)
}

// Refund refunds a charge through its rail: "succeeded" once the provider
// confirmed it, "pending" while it settles on its own. Pass WithIdempotencyKey
// (required) so retries replay the same refund.
func (g Payments) Refund(ctx context.Context, id billing.PaymentID, params billing.RefundPaymentParams, opts ...CallOption) (*billing.Payment, error) {
	key := resolveCallOptions(opts).idempotencyKey
	return call[*billing.Payment](ctx, g.c, "POST /v1/payments/{id}/refunds", []string{id.String()}, key, params)
}
