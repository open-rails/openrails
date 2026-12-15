//go:build integration

package critical_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/providerposture"
	"github.com/open-rails/openrails/internal/stripemock"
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

	t.Run("OR-J20-S218/a-partial-chargeback-keeps-a-held-refund-that-still-fits-and-the-refund-is-sent", func(t *testing.T) {
		a, p, sub := nmiEngineMembership(t)
		armDestructive(t, a, true)
		paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
		require.NoError(t, err)
		require.Len(t, paid.Items, 1)
		charge := paid.Items[0]

		setWritePosture(t, a.world, "readonly", a.alpha.MerchantID())
		refund, err := a.alpha.Payments().Refund(t.Context(), charge.ID, billing.RefundPaymentParams{Amount: decUSD(3_000_000), Reason: "Customer asked"}, openrails.WithIdempotencyKey("held"))
		require.NoError(t, err)
		require.Equal(t, billing.PaymentPending, refund.Status)
		operation := operationOf(t, a.world, intents.TypeRefund, charge.ID)

		entry := map[string]string{"id": "partial-chargeback", "date": charge.CreatedAt.UTC().Format(time.DateOnly), "cc_number": "************4242", "amount": "7.00", "reason_code": "10.4", "reason": "Fraud"}
		batch := map[string]any{"event_id": "partial-chargeback", "event_type": "chargeback.batch.complete", "event_body": map[string]any{
			"merchant": map[string]string{"id": "critical-gateway"}, "count": 1,
			"chargebacks": []map[string]string{entry}}}
		status, body := nmiSignedDelivery(t, a, batch, "partial-chargeback")
		require.Equal(t, http.StatusOK, status, body)
		cases, err := invoke[*billing.ListPage[billing.Dispute]](t.Context(), a.alpha, "ListDisputes", billing.DisputeListParams{})
		require.NoError(t, err)
		require.Len(t, cases.Items, 1)
		unmatched := cases.Items[0]
		require.Nil(t, unmatched.PaymentID, "a held refund is not evidence for matching the charge")
		require.Nil(t, unmatched.ReversalPaymentID)

		// NMI identifies the charge for the $7 debit. The held $3 still fits.
		entry["transaction_id"] = charge.TransactionID
		batch["event_id"] = "identified-partial-chargeback"
		status, body = nmiSignedDelivery(t, a, batch, "identified-partial-chargeback")
		require.Equal(t, http.StatusOK, status, body)
		booked := disputeOf(t, a, charge.ID)
		require.Equal(t, unmatched.ID, booked.ID)
		require.NotNil(t, booked.ReversalPaymentID, "the chargeback is booked")
		kept, err := a.alpha.Payments().Get(t.Context(), refund.ID)
		require.NoError(t, err)
		require.Equal(t, billing.PaymentPending, kept.Status, "the refund still fits beside the chargeback")

		setWritePosture(t, a.world, "full", a.alpha.MerchantID())
		runToEnd(t, a.world, operation, intents.StatusSucceeded)
		var refunded int64
		for _, entry := range p.core.Ledger("") {
			refunded += entry.RefundedCents
		}
		require.EqualValues(t, 300, refunded, "NMI refunds the $3")
		reversed, err := a.alpha.Payments().Get(t.Context(), charge.ID)
		require.NoError(t, err)
		require.Equal(t, decUSD(10_000_000), reversed.AmountRefunded, "the refund and the chargeback")
	})

	t.Run("OR-J20-S219/a-partial-chargeback-releases-the-newest-held-refunds-until-the-rest-fit", func(t *testing.T) {
		s := newSales(t)
		paid := s.buy(t, "s20-219-sale")
		setWritePosture(t, s.a.world, "readonly", s.a.alpha.MerchantID())
		older, err := s.a.alpha.Payments().Refund(t.Context(), paid.ID, billing.RefundPaymentParams{Amount: decUSD(1_000_000), Reason: "Customer asked"}, openrails.WithIdempotencyKey("s20-219-older"))
		require.NoError(t, err)
		require.Equal(t, billing.PaymentPending, older.Status)
		newer, err := s.a.alpha.Payments().Refund(t.Context(), paid.ID, billing.RefundPaymentParams{Amount: decUSD(5_000_000), Reason: "Customer asked"}, openrails.WithIdempotencyKey("s20-219-newer"))
		require.NoError(t, err)
		require.Equal(t, billing.PaymentPending, newer.Status)

		// A $7 dispute of the $10 charge: releasing the newer $5 refund
		// makes room; the older $1 still fits.
		ch := s.charges[paid.ID]
		dispute := stripemock.Object{"id": "dp_s20_219", "object": "dispute", "amount": int64(700), "currency": "usd", "charge": ch[0], "payment_intent": ch[1],
			"status": "needs_response", "reason": "fraudulent", "created": s.a.clock.Now().Unix(),
			"payment_method_details": map[string]any{"type": "card", "card": map[string]any{"brand": "visa", "case_type": "chargeback", "network_reason_code": "10.4"}}}
		notice := stripeNotice(t, "evt_dp_s20_219", "charge.dispute.created", dispute)
		status, raw := callback(t, s.a, "acct_e2e", notice, stripeSignature(notice, "whsec_critical_fixture"))
		require.Equal(t, http.StatusOK, status, raw)
		read, err := s.a.alpha.Payments().Get(t.Context(), paid.ID)
		require.NoError(t, err)
		require.Equal(t, decUSD(7_000_000), read.AmountRefunded, "the chargeback is booked")
		released, err := s.a.alpha.Payments().Get(t.Context(), newer.ID)
		require.NoError(t, err)
		require.Equal(t, billing.PaymentFailed, released.Status, "the newer refund is released")
		kept, err := s.a.alpha.Payments().Get(t.Context(), older.ID)
		require.NoError(t, err)
		require.Equal(t, billing.PaymentPending, kept.Status, "the older refund still fits")
	})

	t.Run("OR-J20-S220/a-chargeback-whose-case-link-fails-books-nothing-and-a-kept-refund-is-still-sent", func(t *testing.T) {
		t.Run("nmi", func(t *testing.T) {
			a, p, sub := nmiEngineMembership(t)
			armDestructive(t, a, true)
			paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
			require.NoError(t, err)
			require.Len(t, paid.Items, 1)
			charge := paid.Items[0]

			setWritePosture(t, a.world, "readonly", a.alpha.MerchantID())
			refund, err := a.alpha.Payments().Refund(t.Context(), charge.ID, billing.RefundPaymentParams{Amount: decUSD(3_000_000), Reason: "Customer asked"}, openrails.WithIdempotencyKey("s20-220-nmi-held"))
			require.NoError(t, err)
			require.Equal(t, billing.PaymentPending, refund.Status)
			operation := operationOf(t, a.world, intents.TypeRefund, charge.ID)

			fn, table := pgx.Identifier{a.schema, "critical_refuse_nmi_dispute_link"}.Sanitize(), pgx.Identifier{a.schema, "disputes"}.Sanitize()
			_, err = a.pool.Exec(t.Context(), "CREATE FUNCTION "+fn+"() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'critical dispute link fault'; END $$; "+
				"CREATE TRIGGER critical_refuse_nmi_dispute_link BEFORE UPDATE ON "+table+" FOR EACH ROW WHEN (OLD.reversal_payment_id IS NULL AND NEW.reversal_payment_id IS NOT NULL) EXECUTE FUNCTION "+fn+"()")
			require.NoError(t, err)
			remove := func(ctx context.Context) error {
				_, err := a.pool.Exec(ctx, "DROP TRIGGER IF EXISTS critical_refuse_nmi_dispute_link ON "+table+"; DROP FUNCTION IF EXISTS "+fn+"()")
				return err
			}
			t.Cleanup(func() { require.NoError(t, remove(context.Background())) })

			batch := map[string]any{"event_id": "s220-chargeback", "event_type": "chargeback.batch.complete", "event_body": map[string]any{
				"merchant": map[string]string{"id": "critical-gateway"}, "count": 1,
				"chargebacks": []map[string]string{{"id": "s220-chargeback", "transaction_id": charge.TransactionID, "date": charge.CreatedAt.UTC().Format(time.DateOnly), "cc_number": "************4242", "amount": "7.00", "reason_code": "10.4", "reason": "Fraud"}}}}
			status, body := nmiSignedDelivery(t, a, batch, "s220-chargeback")
			require.Equal(t, http.StatusInternalServerError, status, body)
			before, err := a.alpha.Payments().Get(t.Context(), charge.ID)
			require.NoError(t, err)
			require.Len(t, before.Refunds, 1, "the debit rolled back with its case link")
			require.Equal(t, refund.ID, before.Refunds[0].ID)
			require.Equal(t, billing.PaymentPending, before.Refunds[0].Status)

			setWritePosture(t, a.world, "full", a.alpha.MerchantID())
			runToEnd(t, a.world, operation, intents.StatusSucceeded)
			var refunded int64
			for _, entry := range p.core.Ledger("") {
				refunded += entry.RefundedCents
			}
			require.EqualValues(t, 300, refunded, "NMI refunds the $3")

			require.NoError(t, remove(t.Context()))
			status, body = nmiSignedDelivery(t, a, batch, "s220-chargeback")
			require.Equal(t, http.StatusOK, status, body)
			cases, err := invoke[*billing.ListPage[billing.Dispute]](t.Context(), a.alpha, "ListDisputes", billing.DisputeListParams{})
			require.NoError(t, err)
			require.Len(t, cases.Items, 1)
			require.NotNil(t, cases.Items[0].ReversalPaymentID, "the chargeback is booked")
			reversed, err := a.alpha.Payments().Get(t.Context(), charge.ID)
			require.NoError(t, err)
			require.Equal(t, decUSD(10_000_000), reversed.AmountRefunded, "the refund and the chargeback")
		})

		t.Run("stripe", func(t *testing.T) {
			s := newSales(t)
			paid := s.buy(t, "s20-220-sale")
			setWritePosture(t, s.a.world, "readonly", s.a.alpha.MerchantID())
			refund, err := s.a.alpha.Payments().Refund(t.Context(), paid.ID, billing.RefundPaymentParams{Amount: decUSD(3_000_000), Reason: "Customer asked"}, openrails.WithIdempotencyKey("s20-220-stripe-held"))
			require.NoError(t, err)
			require.Equal(t, billing.PaymentPending, refund.Status)
			operation := operationOf(t, s.a.world, intents.TypeRefund, paid.ID)

			fn, table := pgx.Identifier{s.a.schema, "critical_refuse_stripe_dispute_link"}.Sanitize(), pgx.Identifier{s.a.schema, "disputes"}.Sanitize()
			_, err = s.a.pool.Exec(t.Context(), "CREATE FUNCTION "+fn+"() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'critical dispute link fault'; END $$; "+
				"CREATE TRIGGER critical_refuse_stripe_dispute_link BEFORE UPDATE ON "+table+" FOR EACH ROW WHEN (OLD.reversal_payment_id IS NULL AND NEW.reversal_payment_id IS NOT NULL) EXECUTE FUNCTION "+fn+"()")
			require.NoError(t, err)
			remove := func(ctx context.Context) error {
				_, err := s.a.pool.Exec(ctx, "DROP TRIGGER IF EXISTS critical_refuse_stripe_dispute_link ON "+table+"; DROP FUNCTION IF EXISTS "+fn+"()")
				return err
			}
			t.Cleanup(func() { require.NoError(t, remove(context.Background())) })

			ch := s.charges[paid.ID]
			dispute := stripemock.Object{"id": "dp_s20_220", "object": "dispute", "amount": int64(700), "currency": "usd", "charge": ch[0], "payment_intent": ch[1],
				"status": "needs_response", "reason": "fraudulent", "created": s.a.clock.Now().Unix(),
				"payment_method_details": map[string]any{"type": "card", "card": map[string]any{"brand": "visa", "case_type": "chargeback", "network_reason_code": "10.4"}}}
			notice := stripeNotice(t, "evt_dp_s20_220", "charge.dispute.created", dispute)
			status, raw := callback(t, s.a, "acct_e2e", notice, stripeSignature(notice, "whsec_critical_fixture"))
			require.NotEqual(t, http.StatusOK, status, raw)

			setWritePosture(t, s.a.world, "full", s.a.alpha.MerchantID())
			runToEnd(t, s.a.world, operation, intents.StatusSucceeded)
			sent, err := s.a.alpha.Payments().Get(t.Context(), refund.ID)
			require.NoError(t, err)
			require.Equal(t, billing.PaymentSucceeded, sent.Status)

			require.NoError(t, remove(t.Context()))
			status, raw = callback(t, s.a, "acct_e2e", notice, stripeSignature(notice, "whsec_critical_fixture"))
			require.Equal(t, http.StatusOK, status, raw)
			cases, err := invoke[*billing.ListPage[billing.Dispute]](t.Context(), s.a.alpha, "ListDisputes", billing.DisputeListParams{})
			require.NoError(t, err)
			require.Len(t, cases.Items, 1)
			require.NotNil(t, cases.Items[0].ReversalPaymentID, "the chargeback is booked")
			read, err := s.a.alpha.Payments().Get(t.Context(), paid.ID)
			require.NoError(t, err)
			require.Equal(t, decUSD(10_000_000), read.AmountRefunded, "the refund and the chargeback")
		})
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

			dispute := reportNMIChargeback(t, a, "unbooked-chargeback", "10.01", charge.TransactionID, charge.CreatedAt, "4242")
			require.Equal(t, &charge.ID, dispute.PaymentID)
			require.Nil(t, dispute.ReversalPaymentID)

			_, err = a.alpha.Payments().Refund(t.Context(), charge.ID, billing.RefundPaymentParams{Amount: decUSD(1_000_000), Reason: "Customer asked"}, openrails.WithIdempotencyKey("later-refund"))
			requireCode(t, err, billing.CodePaymentNotRefundable)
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
	t.Run("OR-J20-S226/chargeback-books-while-a-fenced-refund-awaits-its-receipt", func(t *testing.T) {
		chargebackDuringRefund(t, true)
	})
	t.Run("OR-J20-S227/chargeback-releases-a-partial-refund-that-never-crossed-the-fence", func(t *testing.T) {
		chargebackDuringRefund(t, false)
	})

}

func chargebackDuringRefund(t *testing.T, sent bool) {
	t.Helper()
	s := newSalesAtPrice(t, 100_000_000)
	a := s.a
	quietFleet(t, a.world)
	sale := s.buy(t, "sale")
	setWritePosture(t, a.world, "readonly", a.alpha.MerchantID())
	refund, err := a.alpha.Payments().Refund(t.Context(), sale.ID, billing.RefundPaymentParams{Amount: decUSD(30_000_000), Reason: "Part of the order"}, openrails.WithIdempotencyKey("pending-before-loss"))
	require.NoError(t, err)
	require.Equal(t, billing.PaymentPending, refund.Status)
	id := operationOf(t, a.world, intents.TypeRefund, sale.ID)
	rt := internalengine.Graph(a.engine).Runtime
	ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
	var held *stripemock.Held
	done := make(chan error, 1)
	if sent {
		setWritePosture(t, a.world, "full", a.alpha.MerchantID())
		held = s.p.core.Hold(stripeRefundPosts, stripemock.HoldRequest)
		t.Cleanup(held.Release)
		go func() {
			_, err := rt.IntentRunner().ExecuteNowByID(context.WithoutCancel(ctx), id)
			done <- err
		}()
		select {
		case <-held.Arrived():
		case <-time.After(15 * time.Second):
			t.Fatal("the refund did not cross the Stripe send fence")
		}
	}
	refs := s.charges[sale.ID]
	m := &disputedMembership{a: a, payment: sale.ID, charge: refs[0], intent: refs[1]}
	dispute := m.dispute("dp_fenced_refund", "lost", "chargeback", "fraudulent")
	dispute["amount"] = int64(10000)
	m.notice(t, "evt_fenced_refund_loss", "charge.dispute.funds_withdrawn", dispute)
	read, err := a.alpha.Payments().Get(t.Context(), sale.ID)
	require.NoError(t, err)
	require.Equal(t, decUSD(100_000_000), read.AmountRefunded)
	require.Len(t, read.Refunds, 2)
	pending, err := a.alpha.Payments().Get(t.Context(), refund.ID)
	require.NoError(t, err)
	if !sent {
		require.Equal(t, billing.PaymentFailed, pending.Status)
		setWritePosture(t, a.world, "full", a.alpha.MerchantID())
		runToEnd(t, a.world, id, intents.StatusSuperseded)
		require.Empty(t, s.p.core.Submitted("/v1/refunds"))
		return
	}
	require.Equal(t, billing.PaymentPending, pending.Status)
	d := disputeOf(t, a, sale.ID)
	require.NotNil(t, d.ReversalPaymentID)
	held.Release()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(15 * time.Second):
		t.Fatal("the sent refund never settled")
	}
	assertOverlappingDebit(t, a, sale.ID, *d.ReversalPaymentID)
	require.Len(t, s.p.core.Refunds(), 1)
}
