//go:build integration

package critical_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/providerposture"
)

func TestRefundSendFence(t *testing.T) {
	t.Run("OR-J20-S211/a-refund-the-posture-gate-held-is-released-by-a-chargeback-and-never-sent-once-armed", func(t *testing.T) {
		a, p, sub := nmiEngineMembership(t)
		armDestructive(t, a, true)
		paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
		require.NoError(t, err)
		require.Len(t, paid.Items, 1)
		charge := paid.Items[0]
		require.NotNil(t, charge.PSPID)

		// Asked while the merchant's writes are read-only, the refund waits.
		setWritePosture(t, a.world, "readonly", a.alpha.MerchantID())
		refund, err := a.alpha.Payments().Refund(t.Context(), charge.ID, billing.RefundPaymentParams{Full: true, Reason: "Customer asked"}, openrails.WithIdempotencyKey("held"))
		require.NoError(t, err)
		require.Equal(t, billing.PaymentPending, refund.Status)
		operation := operationOf(t, a.world, intents.TypeRefund, charge.ID)

		// NMI now reads the test account as live: when writes open, the
		// posture gate holds the refund instead.
		rt := internalengine.Graph(a.engine).Runtime
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		psp := charge.PSPID.UUID()
		client, ok, err := rt.NMIArmer().ResolveNMIClient(ctx, a.alpha.MerchantID().UUID(), &psp)
		require.NoError(t, err)
		require.True(t, ok)
		key := client.PostureKey()
		live := func(context.Context) (providerposture.Verdict, error) { return providerposture.Live, nil }
		require.False(t, providerposture.Process().Verify(ctx, key, live).Armed())
		setWritePosture(t, a.world, "full", a.alpha.MerchantID())
		held, err := rt.IntentRunner().ExecuteNowByID(ctx, operation)
		require.NoError(t, err)
		require.Equal(t, intents.StatusPending, held.Status)
		require.NotNil(t, held.BlockedBy, "it waits on the PSP's credentials")

		// Its card's issuer charges the sale back meanwhile: the held refund
		// was never sent, so the chargeback releases it.
		receiveNMIChargebackForCard(t, a, charge, "held-refund-chargeback", "4242")
		released, err := a.alpha.Payments().Get(t.Context(), refund.ID)
		require.NoError(t, err)
		require.Equal(t, billing.PaymentFailed, released.Status)

		// Armed again, the refund is not sent.
		require.True(t, providerposture.Process().Verify(ctx, key, client.CheckPosture).Armed())
		runToEnd(t, a.world, operation, intents.StatusSuperseded)
		for _, entry := range p.core.Ledger("") {
			require.Zero(t, entry.RefundedCents, "NMI refunds nothing")
		}
		reversed, err := a.alpha.Payments().Get(t.Context(), charge.ID)
		require.NoError(t, err)
		for _, r := range reversed.Refunds {
			require.False(t, r.Kind == billing.PaymentRefund && r.Status == billing.PaymentSucceeded, "the charged-back sale is not refunded too")
		}
		require.Equal(t, decUSD(10_000_000), reversed.AmountRefunded, "the chargeback alone")
	})

	t.Run("OR-J20-S216/an-nmi-chargeback-that-could-not-be-booked-stops-later-refunds-of-the-charge", func(t *testing.T) {
		t.Run("unbooked-chargeback", func(t *testing.T) {
			a, p, sub := nmiEngineMembership(t)
			armDestructive(t, a, true)
			paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
			require.NoError(t, err)
			require.Len(t, paid.Items, 1)
			charge := paid.Items[0]

			refund, err := a.alpha.Payments().Refund(t.Context(), charge.ID, billing.RefundPaymentParams{Amount: decUSD(3_000_000), Reason: "Customer asked"}, openrails.WithIdempotencyKey("first-refund"))
			require.NoError(t, err)
			require.Equal(t, billing.PaymentSucceeded, refund.Status)

			dispute := receiveNMIChargebackForCard(t, a, charge, "unbooked-chargeback", "4242")
			require.Equal(t, &charge.ID, dispute.PaymentID)
			require.Nil(t, dispute.ReversalPaymentID)

			_, err = a.alpha.Payments().Refund(t.Context(), charge.ID, billing.RefundPaymentParams{Amount: decUSD(1_000_000), Reason: "Customer asked"}, openrails.WithIdempotencyKey("later-refund"))
			refusal := requireCode(t, err, billing.CodeRefundFailed)
			require.Contains(t, refusal.Message, "a dispute of the charge claims what the refund would return")
			var refunded int64
			for _, entry := range p.core.Ledger("") {
				refunded += entry.RefundedCents
			}
			require.EqualValues(t, 300, refunded)
			payment, err := a.alpha.Payments().Get(t.Context(), charge.ID)
			require.NoError(t, err)
			require.Equal(t, decUSD(3_000_000), payment.AmountRefunded)
		})

		t.Run("booked-chargeback", func(t *testing.T) {
			a, p, sub := nmiEngineMembership(t)
			paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
			require.NoError(t, err)
			require.Len(t, paid.Items, 1)
			charge := paid.Items[0]

			dispute := receiveNMIChargebackForCard(t, a, charge, "booked-chargeback", "4242")
			require.NotNil(t, dispute.ReversalPaymentID)

			_, err = a.alpha.Payments().Refund(t.Context(), charge.ID, billing.RefundPaymentParams{Amount: decUSD(1_000_000), Reason: "Customer asked"}, openrails.WithIdempotencyKey("later-refund"))
			requireCode(t, err, billing.CodePaymentNotRefundable)
			for _, entry := range p.core.Ledger("") {
				require.Zero(t, entry.RefundedCents, "NMI refunds nothing")
			}
		})

		t.Run("no-chargeback", func(t *testing.T) {
			a, p, sub := nmiEngineMembership(t)
			armDestructive(t, a, true)
			paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
			require.NoError(t, err)
			require.Len(t, paid.Items, 1)
			charge := paid.Items[0]

			refund, err := a.alpha.Payments().Refund(t.Context(), charge.ID, billing.RefundPaymentParams{Amount: decUSD(1_000_000), Reason: "Customer asked"}, openrails.WithIdempotencyKey("first-refund"))
			require.NoError(t, err)
			require.Equal(t, billing.PaymentSucceeded, refund.Status)
			ledger := p.core.Ledger("")
			require.Len(t, ledger, 1)
			require.EqualValues(t, 100, ledger[0].RefundedCents)
		})
	})
}
