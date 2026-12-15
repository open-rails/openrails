package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// PageMismatch is the charge.unexpected subject of a payment page that took
// other than its payable's frozen total: its payment is recorded and pays
// nothing, and its refund waits for a person's approval.
const PageMismatch = "page_mismatch"

// StripeCheckoutUnhonored is the repair a paid Checkout Session nothing can
// record raises: it names no collection, or took a currency the registry lacks.
const StripeCheckoutUnhonored = "stripe_checkout_unhonored"

// pageFailure reopens a payable its page did not pay.
var pageFailure = &billing.PaymentFailure{Reason: billing.DeclineProcessingError, Message: "The payment page took a payment other than this total, so it did not pay it."}

// holdMismatchedPage records money a Checkout Session took on other terms
// than its collection froze, in one transaction: the payment, at what Stripe
// took, beside its payable, which it does not pay; the payable takes another
// payment; an incident recommends the refund. A replay records nothing.
func (s *Collector) holdMismatchedPage(ctx context.Context, attempt gen.BillingPaymentCollection, paymentID uuid.UUID, sessionID, paymentIntent, transaction, currency string, amountMinor int64) error {
	paid := moneyutil.NormalizeCurrency(currency)
	amount, err := moneyutil.RailMinorToNative(paid, moneyutil.Cents(amountMinor))
	if moneyutil.RequireFiatCurrency(paid) != nil || err != nil || amountMinor < 0 {
		return s.refuseUnrecordablePage(ctx, attempt, sessionID, transaction, fmt.Errorf("checkout session %s took %d minor units of %q", sessionID, amountMinor, currency))
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	psp, customer := pspOf(attempt), customerOf(attempt)
	ctx = db.WithPSPID(ctx, psp)
	return s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.deps.db.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: customer}); err != nil {
			return err
		}
		if _, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: mid.UUID(), ID: paymentID}); err == nil {
			return nil
		} else if !db.IsNotFound(err) {
			return err
		}
		now := s.now()
		meta, err := models.ToJSONB(map[string]any{"stripe_payment_intent_id": paymentIntent, "stripe_checkout_session_id": sessionID})
		if err != nil {
			return err
		}
		payment := &gen.BillingPayment{ID: paymentID, CustomerID: customer, InvoiceID: attempt.InvoiceID, CheckoutSessionID: attempt.CheckoutSessionID,
			Channel: string(models.ChannelRail), Rail: new(string(models.RailStripe)), PspID: &psp, TransactionID: transaction, Amount: amount, Currency: paid,
			OccurredAt: now, CreatedAt: now, Metadata: meta}
		if err := payments.NewPaymentService(d, s.deps.clock).Create(ctx, payment); err != nil {
			return err
		}
		if _, err := q.SettleCollection(ctx, gen.SettleCollectionParams{MerchantID: mid.UUID(), ID: attempt.ID, PaymentID: paymentID, TransactionID: &transaction, Now: now}); err != nil {
			return err
		}
		if err := s.closeMismatchedPayable(ctx, d, attempt, payment); err != nil {
			return err
		}
		return raisePageMismatch(ctx, q, mid.UUID(), attempt, payment, sessionID)
	})
}

// refuseUnrecordablePage closes a page whose money no payment can hold at
// its scale: the payable takes another payment, and a repair asks for the
// refund at Stripe.
func (s *Collector) refuseUnrecordablePage(ctx context.Context, attempt gen.BillingPaymentCollection, sessionID, transaction string, refused error) error {
	return s.deps.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.deps.db.NewWithPgxTx(tx)
		if err := incidents.RecordLedgerRepair(ctx, d, s.now(), incidents.LedgerRepair{
			Provider: string(models.RailStripe), Operation: StripeCheckoutUnhonored, TransactionID: transaction,
			IdempotencyKey: StripeCheckoutUnhonored + ":" + sessionID, Err: refused,
			Action:   fmt.Sprintf("Stripe Checkout Session %s was paid in a currency OpenRails does not record, so nothing was granted. Refund payment %s in Stripe.", sessionID, transaction),
			Metadata: map[string]any{"checkout_session_id": sessionID, "order_attempt_id": billing.ProviderOperationID(attempt.ID).String()},
		}); err != nil {
			return err
		}
		if attempt.Status != models.OperationRequiresAction {
			return nil
		}
		return s.closeMismatchedPayable(ctx, d, attempt, nil)
	})
}

// closeMismatchedPayable ends a page that paid other terms. A checkout with
// credit closes so its allocation can be returned once its cash is refunded.
func (s *Collector) closeMismatchedPayable(ctx context.Context, d *db.DB, attempt gen.BillingPaymentCollection, payment *gen.BillingPayment) error {
	switch {
	case attempt.CheckoutSessionID != nil && s.sessions != nil:
		q := d.Gen(ctx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: attempt.MerchantID, ID: attempt.CustomerID}); err != nil {
			return err
		}
		row, err := q.LockCheckoutSession(ctx, gen.LockCheckoutSessionParams{MerchantID: attempt.MerchantID, ID: *attempt.CheckoutSessionID})
		if err != nil {
			return err
		}
		if row.CreditedAmount > 0 && checkoutHasAttempt(row, attempt.ID) && (payment == nil || payment.Amount > 0) {
			now := s.now()
			if err := expirePaidCheckout(ctx, q, row, attempt.PspID, now); err != nil {
				return err
			}
			if payment == nil {
				reason := pageFailure.Message
				_, err := q.CloseCollection(ctx, gen.CloseCollectionParams{
					MerchantID: attempt.MerchantID, ID: attempt.ID, Status: models.OperationFailed, Reason: &reason, Now: now,
				})
				return err
			}
			_, err = q.RecordCheckoutLatePayment(ctx, gen.RecordCheckoutLatePaymentParams{
				MerchantID: attempt.MerchantID, ID: row.ID, PaymentID: payment.ID, Now: now,
			})
			return err
		}
		return s.sessions.Declined(ctx, d, row.ID, attempt.ID, pageFailure)
	case attempt.InvoiceID != nil && s.deps.invoices != nil:
		return s.deps.invoices.Declined(ctx, d, *attempt.InvoiceID, attempt.ID, pageFailure)
	}
	return errors.New("collection payable is unavailable")
}

// raisePageMismatch is the payment's item under PageMismatch, whose approval
// refunds it.
func raisePageMismatch(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, attempt gen.BillingPaymentCollection, payment *gen.BillingPayment, sessionID string) error {
	pay := billing.PaymentID(payment.ID)
	kind, key, id := "invoice", "invoice_id", ""
	if attempt.CheckoutSessionID != nil {
		kind, key, id = "checkout", "checkout_session_id", billing.CheckoutSessionID(*attempt.CheckoutSessionID).String()
	} else {
		id = billing.InvoiceID(*attempt.InvoiceID).String()
	}
	action := fmt.Sprintf("Stripe Checkout Session %s took %s for %s %s, whose total is %s. Payment %s was recorded without fulfillment. Refund it (refund_charge), or dismiss it once you have settled it with the customer.",
		sessionID, moneyutil.FormatAmount(payment.Amount, payment.Currency), kind, id, moneyutil.FormatAmount(attempt.Amount, attempt.Currency), pay)
	evidence := map[string]any{
		"payment_id": pay.String(), key: id, "customer_id": payment.CustomerID.String(),
		"stripe_checkout_session_id": sessionID, "transaction_id": payment.TransactionID,
		"amount": strconv.FormatInt(payment.Amount, 10), "currency": payment.Currency,
		"expected_amount": strconv.FormatInt(attempt.Amount, 10), "expected_currency": attempt.Currency,
	}
	recommend.RefundChargeOffer(pay, 0, billing.RefundOther).Apply(evidence)
	raw, err := json.Marshal(evidence)
	if err != nil {
		return err
	}
	psp := attempt.PspID
	_, err = incidents.Raise(ctx, q, incidents.Incident{Merchant: merchantID, PSP: &psp, Type: incidents.ChargeUnexpected, Subject: PageMismatch,
		Severity: incidents.Critical, Action: action, Evidence: raw}, incidents.Item{Key: payment.ID.String(), Body: raw})
	return err
}
