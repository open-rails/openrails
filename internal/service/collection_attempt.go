package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/payment"
	"github.com/open-rails/openrails/internal/modules/payments"
)

// GetInvoiceCollectionAttempt reads the exact durable purchase attempt. A nil actor
// is the already-authorized merchant route; customer callers supply their
// original scoped actor. No provider, clock expiry or idempotency write runs.
func (s *Service) GetInvoiceCollectionAttempt(ctx context.Context, actor *InvoiceActor, id billing.InvoiceID, key string) (*billing.CollectionAttempt, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	rt, err := s.invoiceRuntime()
	if err != nil {
		return nil, err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	var invoice *invoices.Invoice
	if actor == nil {
		invoice, err = rt.Invoices.Get(ctx, id.UUID())
	} else {
		invoice, err = rt.Invoices.GetForCustomer(ctx, actor.Customer.UUID(), id.UUID())
	}
	if err != nil {
		return nil, err
	}
	attemptID := payment.CollectionAttemptID(mid.UUID(), invoice.ID, "pay:"+key)
	attempt, err := rt.DB.Gen(ctx).GetCollectionAttempt(ctx, gen.GetCollectionAttemptParams{MerchantID: mid.UUID(), ID: attemptID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, invoices.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if attempt.CustomerID != invoice.CustomerID || attempt.InvoiceID == nil || *attempt.InvoiceID != invoice.ID {
		return nil, invoices.ErrNotFound
	}
	return collectionReceipt(ctx, rt.DB.Gen(ctx), attempt)
}

// GetCheckoutSessionCollectionAttempt reads the checkout's attempt for the original
// payment key. It performs no provider read or write.
func (s *Service) GetCheckoutSessionCollectionAttempt(ctx context.Context, actor *InvoiceActor, id billing.CheckoutSessionID, key string) (*billing.CollectionAttempt, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	customer := uuid.Nil
	if actor != nil {
		customer = actor.Customer.UUID()
	}
	session, err := s.rt.Checkouts.Get(ctx, id, customer)
	if err != nil {
		return nil, err
	}
	attemptID := payment.CollectionAttemptID(session.MerchantID, session.ID, "pay:"+key)
	attempt, err := s.rt.DB.Gen(ctx).GetCollectionAttempt(ctx, gen.GetCollectionAttemptParams{MerchantID: session.MerchantID, ID: attemptID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, checkout.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if attempt.CustomerID != session.CustomerID || attempt.CheckoutSessionID == nil || *attempt.CheckoutSessionID != session.ID {
		return nil, checkout.ErrNotFound
	}
	return collectionReceipt(ctx, s.rt.DB.Gen(ctx), attempt)
}

func collectionReceipt(ctx context.Context, q *gen.Queries, attempt gen.BillingCollectionAttempt) (*billing.CollectionAttempt, error) {
	if attempt.Amount == nil || attempt.Currency == nil {
		return nil, fmt.Errorf("collection attempt has no accepted amount")
	}
	out := &billing.CollectionAttempt{CustomerID: billing.CustomerID(attempt.CustomerID), AttemptID: billing.CollectionAttemptID(attempt.ID),
		State: attempt.Status, PSPID: billing.PSPID(attempt.PspID), Amount: *attempt.Amount, Currency: catalog.Currency(*attempt.Currency)}
	if attempt.InvoiceID != nil {
		id := billing.InvoiceID(*attempt.InvoiceID)
		out.InvoiceID = &id
	}
	if attempt.CheckoutSessionID != nil {
		id := billing.CheckoutSessionID(*attempt.CheckoutSessionID)
		out.CheckoutSessionID = &id
	}
	if attempt.PaymentID != nil {
		id := billing.PaymentID(*attempt.PaymentID)
		out.PaymentID = &id
	}

	// The key resolves the operation the customer accepted for this attempt.
	// The payable's latest payment may be from a different attempt.
	operation, err := q.GetProviderIntentByIdempotencyKey(ctx, gen.GetProviderIntentByIdempotencyKeyParams{
		MerchantID: attempt.MerchantID, IdempotencyKey: payment.NMISaleIdempotencyKey("order:" + attempt.ID.String()),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	accepted, err := payments.DecodeNMISalePayload(operation)
	if err != nil {
		return nil, err
	}
	if accepted.InvoiceID != models.DerefUUID(attempt.InvoiceID) ||
		accepted.CheckoutSessionID != models.DerefUUID(attempt.CheckoutSessionID) ||
		accepted.CollectionAttemptID != attempt.ID || accepted.UserID != attempt.CustomerID.String() ||
		accepted.Instrument.PSPID != attempt.PspID {
		return nil, fmt.Errorf("collection receipt does not match its accepted operation")
	}
	if attempt.Status == "succeeded" && !accepted.PurchaseScoped && accepted.PaymentMethodID != uuid.Nil {
		value := billing.PaymentMethodID(accepted.PaymentMethodID)
		out.PaymentMethodID = &value
	}
	return out, nil
}
