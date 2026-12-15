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

// Update binds a customer onto an open pre-login checkout session and/or
// updates its shipping and billing details.
func (g Checkouts) Update(ctx context.Context, id billing.CheckoutSessionID, params billing.UpdateMerchantCheckoutSessionParams) (*billing.CheckoutSession, error) {
	return call[*billing.CheckoutSession](ctx, g.c, "PATCH /v1/checkout-sessions/{id}", []string{id.String()}, "", params)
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

// Update updates lines, memo, due_at, or metadata on an editable draft merchant
// invoice. Returns 409 invoice_action_not_allowed once finalized.
func (g Invoices) Update(ctx context.Context, id billing.InvoiceID, params billing.UpdateInvoiceParams) (*billing.Invoice, error) {
	return call[*billing.Invoice](ctx, g.c, "PATCH /v1/invoices/{id}", []string{id.String()}, "", params)
}

// Delete deletes an editable draft merchant invoice and its lines. Returns 409
// invoice_action_not_allowed once finalized.
func (g Invoices) Delete(ctx context.Context, id billing.InvoiceID) (*billing.DeleteResult, error) {
	return call[*billing.DeleteResult](ctx, g.c, "DELETE /v1/invoices/{id}", []string{id.String()}, "", nil)
}

// Finalize atomically numbers and finalizes a draft merchant invoice, setting
// finalized_at, transitioning to open (or paid if zero-total or unit-funded),
// optionally attaching a pay URL, and emitting invoice.finalized.
func (g Invoices) Finalize(ctx context.Context, id billing.InvoiceID, params billing.FinalizeInvoiceParams) (*billing.Invoice, error) {
	return call[*billing.Invoice](ctx, g.c, "POST /v1/invoices/{id}/finalize", []string{id.String()}, "", params)
}

// Void voids an open merchant invoice.
func (g Invoices) Void(ctx context.Context, id billing.InvoiceID) (*billing.Invoice, error) {
	return call[*billing.Invoice](ctx, g.c, "POST /v1/invoices/{id}/void", []string{id.String()}, "", nil)
}

// CreditNotes manages immutable GAAP / EU-VAT credit notes adjusting finalized invoices.
type CreditNotes struct{ c *Client }

// CreditNotes is the handle's credit note operations.
func (c *Client) CreditNotes() CreditNotes { return CreditNotes{c} }

// Create issues an immutable credit note with a gapless CN-000001 number.
// Pass WithIdempotencyKey (required) so retries replay the same credit note.
func (g CreditNotes) Create(ctx context.Context, params billing.CreateCreditNoteParams, opts ...CallOption) (*billing.CreditNote, error) {
	key := resolveCallOptions(opts).idempotencyKey
	return call[*billing.CreditNote](ctx, g.c, "POST /v1/credit-notes", nil, key, params)
}

// Preview computes a credit note's totals, allocations, and remaining ceilings
// without writing rows or consuming a sequence number.
func (g CreditNotes) Preview(ctx context.Context, params billing.CreateCreditNoteParams) (*billing.CreditNotePreview, error) {
	return call[*billing.CreditNotePreview](ctx, g.c, "POST /v1/credit-notes/preview", nil, "", params)
}

// Get reads one immutable credit note with its lines.
func (g CreditNotes) Get(ctx context.Context, id billing.CreditNoteID) (*billing.CreditNote, error) {
	return call[*billing.CreditNote](ctx, g.c, "GET /v1/credit-notes/{id}", []string{id.String()}, "", nil)
}

// List lists the merchant's credit notes, newest first.
func (g CreditNotes) List(ctx context.Context, params billing.CreditNoteListParams) iter.Seq2[billing.CreditNote, error] {
	return paged[billing.CreditNoteListParams, billing.CreditNote](ctx, g.c, "GET /v1/credit-notes", &params, &params.Cursor)
}

// DuplicateResolutions manages duplicate-billing credit resolutions and
// operator-approved credit-to-refund conversions.
type DuplicateResolutions struct{ c *Client }

// DuplicateResolutions is the handle's duplicate-resolution operations.
func (c *Client) DuplicateResolutions() DuplicateResolutions { return DuplicateResolutions{c} }

// List lists duplicate-billing credit resolutions newest first.
func (g DuplicateResolutions) List(ctx context.Context, params billing.DuplicateResolutionListParams) iter.Seq2[billing.DuplicateResolution, error] {
	return paged[billing.DuplicateResolutionListParams, billing.DuplicateResolution](ctx, g.c, "GET /v1/duplicate-resolutions", &params, &params.Cursor)
}

// Get reads one duplicate-billing credit resolution with live remaining credit
// and 180-day refundable preview.
func (g DuplicateResolutions) Get(ctx context.Context, id billing.DuplicateResolutionID) (*billing.DuplicateResolution, error) {
	return call[*billing.DuplicateResolution](ctx, g.c, "GET /v1/duplicate-resolutions/{id}", []string{id.String()}, "", nil)
}

// ConvertToRefund atomically debits remaining unspent credit and queues cash
// refunds newest-first for eligible duplicate charges within 180 days. Use
// WithIdempotencyKey once per confirmation and reuse the key to read its
// reservations’ current outcomes.
func (g DuplicateResolutions) ConvertToRefund(ctx context.Context, id billing.DuplicateResolutionID, params billing.ConvertDuplicateResolutionToRefundParams, opts ...CallOption) (*billing.DuplicateResolutionRefundResult, error) {
	key := resolveCallOptions(opts).idempotencyKey
	return call[*billing.DuplicateResolutionRefundResult](ctx, g.c, "POST /v1/duplicate-resolutions/{id}/convert-to-refund", []string{id.String()}, key, params)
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
