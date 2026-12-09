//go:build integration

package critical_test

import (
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/require"
)

func TestRefunds(t *testing.T) {
	t.Run("OR-J20-S01/partial-then-final-refund-conserves-settled-value", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		armDestructive(t, a, true)
		input := saleInput(t, a, p)
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "refund-purchase"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		invoice := paidCheckoutInvoice(t, a, raw)
		require.NotNil(t, invoice.Payment.PaymentID)
		paymentID := *invoice.Payment.PaymentID
		first, err := a.alpha.Payments().Refund(t.Context(), paymentID, billing.RefundPaymentParams{Amount: decUSD(10_000_000), Reason: "Partial customer refund"}, openrails.WithIdempotencyKey("partial-refund"))
		require.NoError(t, err)
		require.Equal(t, billing.PaymentSucceeded, first.Status)
		require.Equal(t, billing.PaymentRefund, first.Kind)
		require.EqualValues(t, -10_000_000, parseUSD(t, first.Amount))
		require.Equal(t, paymentID, *first.RefundedPaymentID)
		require.NotNil(t, first.Card, "a refund names the card it returns money to")
		require.Equal(t, "visa", *first.Card.Brand)
		require.Equal(t, "4242", *first.Card.Last4)
		replay, err := a.alpha.Payments().Refund(t.Context(), paymentID, billing.RefundPaymentParams{Amount: decUSD(10_000_000), Reason: "Partial customer refund"}, openrails.WithIdempotencyKey("partial-refund"))
		require.NoError(t, err)
		require.Equal(t, first.ID, replay.ID)
		// A charge whose card Stripe has not named yet: its refund learns the
		// card with the charge.
		paid, err := a.alpha.Payments().Get(t.Context(), paymentID)
		require.NoError(t, err)
		_, err = a.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{a.schema, "payments"}.Sanitize()+" SET card_brand = NULL, card_last4 = NULL WHERE merchant_id = $1 AND id = $2", a.alpha.MerchantID().UUID(), paymentID.UUID())
		require.NoError(t, err)
		final, err := a.alpha.Payments().Refund(t.Context(), paymentID, billing.RefundPaymentParams{Full: true, Reason: "Refund remaining balance"}, openrails.WithIdempotencyKey("final-refund"))
		require.NoError(t, err)
		require.Equal(t, billing.PaymentSucceeded, final.Status)
		require.EqualValues(t, -20_000_000, parseUSD(t, final.Amount))
		require.Nil(t, final.Card)
		database, err := producerDB(a.pool, a.schema)
		require.NoError(t, err)
		ctx := db.WithPSPID(merchant.WithID(t.Context(), a.alpha.MerchantID()), final.PSPID.UUID())
		require.NoError(t, payments.SnapshotPaymentCard(ctx, database, []string{paid.TransactionID}, &models.Card{Brand: "visa", Last4: "4242"}))
		final, err = a.alpha.Payments().Get(t.Context(), final.ID)
		require.NoError(t, err)
		require.NotNil(t, final.Card, "the late card snapshot reaches the charge's refunds")
		require.Equal(t, "4242", *final.Card.Last4)
		charge, err := a.alpha.Payments().Get(t.Context(), paymentID)
		require.NoError(t, err)
		require.Equal(t, billing.PaymentRefunded, charge.Status)
		require.EqualValues(t, 30_000_000, parseUSD(t, charge.Amount))
		require.EqualValues(t, 30_000_000, parseUSD(t, charge.AmountRefunded))
		require.Len(t, charge.Refunds, 2)
		effects := p.effects(t)
		require.Len(t, effects, 3)
		var debits, refunds []int64
		for _, effect := range effects {
			require.Equal(t, "usd", effect.Currency)
			switch effect.Kind {
			case "charge":
				debits = append(debits, effect.Amount)
			case "refund":
				refunds = append(refunds, effect.Amount)
			default:
				t.Fatalf("unexpected economic effect %q", effect.Kind)
			}
		}
		require.Equal(t, []int64{3000}, debits)
		require.ElementsMatch(t, []int64{1000, 2000}, refunds)
		_, err = a.alpha.Payments().Refund(t.Context(), paymentID, billing.RefundPaymentParams{Amount: decUSD(1_000_000), Reason: "Cannot exceed settled value"}, openrails.WithIdempotencyKey("excess-refund"))
		requireCode(t, err, billing.CodePaymentNotRefundable)
		require.Len(t, p.effects(t), 3, "over-refund creates no provider economic effect")
	})
	t.Run("OR-J20-S11/the-exact-remainder-is-refunded-a-micro-or-cent-more-or-a-part-cent-is-refused-unsent", func(t *testing.T) {
		a, p, invoice := purchasedSale(t)
		payment := *invoice.Payment.PaymentID
		refund := func(key string, amount int64) error {
			_, err := a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Amount: decUSD(amount), Reason: "Boundary"}, openrails.WithIdempotencyKey(key))
			return err
		}
		sent := func() int { return len(p.core.Submitted("/v1/refunds")) }
		// $10.00 of the $30.00 charge leaves $20.00.
		require.NoError(t, refund("boundary-first", 10_000_000))
		before := sent()
		requireCode(t, refund("boundary-micro-over", 20_000_001), billing.CodePaymentNotRefundable)
		requireCode(t, refund("boundary-cent-over", 20_010_000), billing.CodePaymentNotRefundable)
		requireCode(t, refund("boundary-part-cent", 5_000_001), billing.CodeInvalidParam)
		require.Equal(t, before, sent(), "a refused refund never reaches Stripe")
		require.NoError(t, refund("boundary-remainder", 20_000_000))
		require.Equal(t, before+1, sent())
		charge, err := a.alpha.Payments().Get(t.Context(), payment)
		require.NoError(t, err)
		require.Equal(t, billing.PaymentRefunded, charge.Status)
		require.EqualValues(t, 30_000_000, parseUSD(t, charge.AmountRefunded))
		requireCode(t, refund("boundary-after-full", 1), billing.CodePaymentNotRefundable)
		var refunds []int64
		for _, effect := range p.effects(t) {
			if effect.Kind == "refund" {
				refunds = append(refunds, effect.Amount)
			}
		}
		require.ElementsMatch(t, []int64{1000, 2000}, refunds, "Stripe returns whole cents, the remainder exactly")
	})
	t.Run("OR-J20-S06/a-won-dispute-gives-back-what-its-chargeback-took", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		armDestructive(t, a, true)
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, saleInput(t, a, p), map[string]string{"Idempotency-Key": "disputed-purchase"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		invoice := paidCheckoutInvoice(t, a, raw)
		require.NotNil(t, invoice.Payment.PaymentID)
		paymentID := *invoice.Payment.PaymentID
		paid, err := a.alpha.Payments().Get(t.Context(), paymentID)
		require.NoError(t, err)
		var charge, intent string
		for _, effect := range p.effects(t) {
			if effect.Kind == "charge" && (effect.ID == paid.TransactionID || effect.Operation == paid.TransactionID) {
				charge, intent = effect.ID, effect.Operation
			}
		}
		require.NotEmpty(t, charge)
		notice := func(id, kind string, object stripemock.Object) {
			t.Helper()
			body := stripeNotice(t, id, kind, object)
			status, raw := callback(t, a, "acct_e2e", body, stripeSignature(body, "whsec_critical_fixture"))
			require.Equal(t, http.StatusOK, status, raw)
		}
		// The charge as its detail and the merchant's list both read it.
		reads := func(status billing.PaymentStatus, refunded int64) {
			t.Helper()
			read, err := a.alpha.Payments().Get(t.Context(), paymentID)
			require.NoError(t, err)
			require.Equal(t, status, read.Status)
			require.Equal(t, refunded, parseUSD(t, read.AmountRefunded))
			page, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: paid.CustomerID})
			require.NoError(t, err)
			found := false
			for _, listed := range page.Items {
				if listed.ID == paymentID {
					found = true
					require.Equal(t, status, listed.Status)
					require.Equal(t, refunded, parseUSD(t, listed.AmountRefunded))
				}
			}
			require.True(t, found, "the charge is listed")
			for _, filter := range []billing.PaymentStatus{billing.PaymentSucceeded, billing.PaymentPartiallyRefunded, billing.PaymentRefunded} {
				page, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: paid.CustomerID, Status: filter})
				require.NoError(t, err)
				listed := false
				for _, item := range page.Items {
					listed = listed || item.ID == paymentID
				}
				require.Equal(t, filter == status, listed, "?status=%s", filter)
			}
		}
		dispute := stripemock.Object{"id": "dp_won", "object": "dispute", "amount": 3000, "currency": "usd", "charge": charge, "payment_intent": intent, "status": "needs_response", "reason": "fraudulent"}
		notice("evt_dispute_opened", "charge.dispute.created", dispute)
		reads(billing.PaymentRefunded, 30_000_000)
		dispute["status"] = "won"
		notice("evt_dispute_won", "charge.dispute.closed", dispute)
		reads(billing.PaymentSucceeded, 0)
		// A later partial refund is all that is refunded.
		_, err = a.alpha.Payments().Refund(t.Context(), paymentID, billing.RefundPaymentParams{Amount: decUSD(10_000_000), Reason: "Partial refund after the dispute"}, openrails.WithIdempotencyKey("after-won-dispute"))
		require.NoError(t, err)
		reads(billing.PaymentPartiallyRefunded, 10_000_000)
		read, err := a.alpha.Payments().Get(t.Context(), paymentID)
		require.NoError(t, err)
		require.Len(t, read.Refunds, 3, "the chargeback, its recovery and the refund")
	})
}
