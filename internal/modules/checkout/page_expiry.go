package checkout

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/railresolve"
)

// ExpireLapsedPages closes an invoice's Stripe Checkout page past its
// deadline only on Stripe's word: Stripe expires an unpaid page, which
// reopens its invoice; a paid one settles it; one whose delayed payment (a
// bank debit) Stripe is still processing holds the invoice processing, so
// nothing else collects it, and is asked again a day later. A page Stripe
// does not answer for waits for the next pass.
func (s *Collector) ExpireLapsedPages(ctx context.Context, now time.Time, limit int32) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	pages, err := s.deps.db.Gen(ctx).ListLapsedStripePages(ctx, gen.ListLapsedStripePagesParams{MerchantID: mid.UUID(), Now: now, RowLimit: limit})
	if err != nil {
		return err
	}
	var errs []error
	for _, page := range pages {
		if err := s.expireLapsedPage(ctx, page, now); err != nil {
			errs = append(errs, fmt.Errorf("collection %s: %w", page.ID, err))
		}
	}
	return errors.Join(errs...)
}

func (s *Collector) expireLapsedPage(ctx context.Context, attempt gen.BillingPaymentCollection, now time.Time) error {
	id := railStateText(attempt.RailState, "checkout_session_id")
	if id == "" && attempt.CheckoutSessionID != nil {
		// Fence the unpublished page against a concurrent attempt to publish it.
		err := s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			d := s.deps.db.NewWithPgxTx(tx)
			q := d.Gen(ctx)
			if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: attempt.MerchantID, ID: attempt.CustomerID}); err != nil {
				return err
			}
			current, err := q.GetCollection(ctx, gen.GetCollectionParams{MerchantID: attempt.MerchantID, ID: attempt.ID})
			if err != nil {
				return err
			}
			id = railStateText(current.RailState, "checkout_session_id")
			if id != "" {
				return nil
			}
			failure := &billing.PaymentFailure{Reason: billing.DeclinePaymentPageExpired, Message: "The payment page expired before you paid."}
			return s.sessions.Declined(ctx, d, *attempt.CheckoutSessionID, attempt.ID, failure)
		})
		if err != nil || id == "" {
			return err
		}
	}
	if id == "" {
		// No page reached the customer: nothing at Stripe can be paid.
		return s.CloseInvoiceHosted(ctx, attempt.ID, false)
	}
	session, err := s.stripeCheckoutSession(db.WithPSPID(ctx, pspOf(attempt)), id, true)
	if err != nil {
		if errors.Is(err, railresolve.ErrPSPArchived) {
			return nil
		}
		return err
	}
	switch {
	case session.Status == "complete" && (session.PaymentStatus == "paid" || session.PaymentStatus == "no_payment_required" || session.PaymentIntentStatus == "succeeded"):
		return s.SettleInvoiceHosted(ctx, attempt.ID, session.ID, session.PaymentIntent, session.Currency, session.AmountTotal)
	case session.Status == "complete" && (session.PaymentIntentStatus == "requires_payment_method" || session.PaymentIntentStatus == "canceled"):
		return s.CloseInvoiceHosted(ctx, attempt.ID, true)
	case session.Status == "complete":
		return s.holdHostedProcessing(ctx, attempt, now)
	case session.Status == "expired":
		return s.CloseInvoiceHosted(ctx, attempt.ID, false)
	}
	return fmt.Errorf("checkout session %s is %s past its deadline", id, session.Status)
}

func (s *Collector) holdHostedProcessing(ctx context.Context, attempt gen.BillingPaymentCollection, now time.Time) error {
	return s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.deps.db.NewWithPgxTx(tx).Gen(ctx)
		switch {
		case attempt.CheckoutSessionID != nil:
			if _, err := q.SetCheckoutPaymentPending(ctx, gen.SetCheckoutPaymentPendingParams{
				MerchantID: attempt.MerchantID, ID: *attempt.CheckoutSessionID, OperationID: attempt.ID,
				PaymentStatus: string(billing.PaymentIntentProcessing), Now: now,
			}); err != nil {
				return err
			}
		case attempt.InvoiceID != nil:
			if _, err := q.SetInvoicePending(ctx, gen.SetInvoicePendingParams{
				MerchantID: attempt.MerchantID, ID: *attempt.InvoiceID, OperationID: attempt.ID,
				PaymentStatus: string(billing.PaymentIntentProcessing), Now: now,
			}); err != nil {
				return err
			}
		}
		_, err := q.ExtendWaitingCollection(ctx, gen.ExtendWaitingCollectionParams{MerchantID: attempt.MerchantID, ID: attempt.ID, ExpiresAt: now.Add(collectionTTL), Now: now})
		return err
	})
}
