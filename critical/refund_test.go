//go:build integration

package critical_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/require"
)

func TestMixedMembershipRefunds(t *testing.T) {
	t.Run("OR-J20-S221/the-card-refund-keeps-access-until-the-prepaid-share-is-returned", func(t *testing.T) {
		period := buyMixedMembership(t, true)
		refundState := func() (revokedAt *time.Time, waiting bool) {
			t.Helper()
			require.NoError(t, period.a.pool.QueryRow(t.Context(), `SELECT access_revoked_at, COALESCE(metadata ? 'refund_access_waiting_for_credit', false) FROM `+
				pgx.Identifier{period.a.schema, "payments"}.Sanitize()+` WHERE merchant_id = $1 AND id = $2`,
				period.a.alpha.MerchantID().UUID(), period.payment.UUID()).Scan(&revokedAt, &waiting))
			return revokedAt, waiting
		}
		refund := period.refundCard(t, false)
		require.Equal(t, billing.PaymentSucceeded, refund.Status)
		period.checkAccess(t, true)
		revokedAt, waiting := refundState()
		require.Nil(t, revokedAt)
		require.True(t, waiting)
		balanceIn(t, period.a.alpha, period.customer, "USD", 0, 0, 0)
		require.Equal(t, refund.ID, period.refundCard(t, false).ID)

		period.a.clock.Advance(time.Minute)
		params := period.note(0)
		note, err := period.a.alphaRemote.CreditNotes().Create(t.Context(), params, openrails.WithIdempotencyKey("return-prepaid"))
		require.NoError(t, err)
		period.checkAccess(t, false)
		revokedAt, waiting = refundState()
		require.NotNil(t, revokedAt)
		sameInstant(t, period.a.clock.Now().Truncate(time.Microsecond), *revokedAt)
		require.False(t, waiting)
		replay, err := period.a.alphaRemote.CreditNotes().Create(t.Context(), params, openrails.WithIdempotencyKey("return-prepaid"))
		require.NoError(t, err)
		require.Equal(t, note.ID, replay.ID)
		require.Equal(t, note.CreditGrantID, replay.CreditGrantID)
		period.checkReturnedCredit(t, note)
		period.checkCashRefund(t)
	})

	t.Run("OR-J20-S222/an-unwind-with-returned-credit-keeps-access-until-the-card-refund-settles", func(t *testing.T) {
		period := buyMixedMembership(t, false)
		setWritePosture(t, period.a.world, "readonly", period.a.alpha.MerchantID())
		params := period.note(6_000_000)
		note, err := period.a.alphaRemote.CreditNotes().Create(t.Context(), params, openrails.WithIdempotencyKey("full-unwind"))
		require.NoError(t, err)
		require.NotNil(t, note.RefundStatus)
		require.Equal(t, billing.PaymentPending, *note.RefundStatus)
		period.checkReturnedCredit(t, note)
		period.checkAccess(t, true)
		sent, _ := refundsAsked(t, period.a, period.psp)
		require.Zero(t, sent)

		setWritePosture(t, period.a.world, "full", period.a.alpha.MerchantID())
		require.NotNil(t, note.RefundActionID)
		runToEnd(t, period.a.world, note.RefundActionID.UUID(), intents.StatusSucceeded)
		period.checkAccess(t, false)
		replay, err := period.a.alphaRemote.CreditNotes().Create(t.Context(), params, openrails.WithIdempotencyKey("full-unwind"))
		require.NoError(t, err)
		require.Equal(t, note.ID, replay.ID)
		require.Equal(t, note.RefundPaymentID, replay.RefundPaymentID)
		require.NotNil(t, replay.RefundStatus)
		require.Equal(t, billing.PaymentSucceeded, *replay.RefundStatus)
		period.checkReturnedCredit(t, replay)
		period.checkCashRefund(t)
	})

	t.Run("OR-J20-S223/returning-prepaid-credit-honors-the-staff-keep-access-decision", func(t *testing.T) {
		period := buyMixedMembership(t, false)
		require.Equal(t, billing.PaymentSucceeded, period.refundCard(t, true).Status)
		params := period.note(0)
		note, err := period.a.alphaRemote.CreditNotes().Create(t.Context(), params, openrails.WithIdempotencyKey("return-prepaid"))
		require.NoError(t, err)
		period.checkReturnedCredit(t, note)
		period.checkCashRefund(t)
		period.checkAccess(t, true)
	})

	t.Run("OR-J20-S224/a-refused-unwind-refund-can-be-retried-without-returning-credit-again", func(t *testing.T) {
		period := buyMixedMembership(t, false)
		period.psp.core.Intercept(nmiRefundRequest, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
			return answer(r, http.StatusOK, `{"response":"3","response_code":"300","response_text":"Transaction was rejected by gateway"}`), nil
		})
		params := period.note(6_000_000)
		note, err := period.a.alphaRemote.CreditNotes().Create(t.Context(), params, openrails.WithIdempotencyKey("full-unwind"))
		require.NoError(t, err)
		require.NotNil(t, note.RefundStatus)
		require.Equal(t, billing.PaymentFailed, *note.RefundStatus)
		period.checkReturnedCredit(t, note)
		period.checkAccess(t, true)
		require.Zero(t, period.psp.refundedTotal(t))

		period.psp.core.ClearIntercepts()
		require.Equal(t, billing.PaymentSucceeded, period.refundCard(t, false).Status)
		period.checkAccess(t, false)
		period.checkReturnedCredit(t, note)
		require.EqualValues(t, 600, period.psp.refundedTotal(t))
	})
}

type mixedMembership struct {
	a        *authorityWorld
	psp      *nmiJournal
	customer billing.CustomerID
	invoice  billing.InvoiceID
	payment  billing.PaymentID
	original billing.CreditGrant
}

func buyMixedMembership(t *testing.T, onRenewal bool) mixedMembership {
	t.Helper()
	a, p := newNMIWorld(t)
	armDestructive(t, a, true)
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
		Key: "mixed-membership", DisplayName: "Mixed membership", Entitlements: []string{"member:mixed"},
	})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
		ProductID: product.ID, Key: "monthly", Currency: "USD", Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalMonths: ptr(1)},
	})
	require.NoError(t, err)
	customer := customerOf(a.alice)
	fund := func() billing.CreditGrant {
		grants, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
			CustomerID: customer, Currency: "USD", Amount: decUSD(4_000_000), Source: "critical", SourceID: "mixed-promotion",
			FundingSource: billing.CreditGrantFundingPromotion, ExpiresAt: ptr(a.clock.Now().Add(7 * 24 * time.Hour)),
		}})
		require.NoError(t, err)
		require.Len(t, grants, 1)
		return grants[0]
	}
	var original billing.CreditGrant
	expected := decUSD(10_000_000)
	if !onRenewal {
		original = fund()
		expected = decUSD(6_000_000)
	}

	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
		Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: &expected, Reusable: ptr(true),
		Payment: &billing.PaymentParams{Token: p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), BillingDetails: billedTo("US", "10001")},
	}, map[string]string{"Idempotency-Key": "mixed-membership"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, a, raw)
	if onRenewal {
		checkout := invoice.CheckoutSessionID
		require.NotNil(t, checkout)
		require.NotNil(t, invoice.Lines[0].SubscriptionID)
		sub, err := a.alpha.Subscriptions().Get(t.Context(), *invoice.Lines[0].SubscriptionID)
		require.NoError(t, err)
		require.NotNil(t, sub.CurrentPeriodEndsAt)
		due := *sub.CurrentPeriodEndsAt
		a.clock.advanceTo(due)
		original = fund()
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		eventually(t, func() bool {
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && current.CurrentPeriodStartsAt != nil && current.CurrentPeriodStartsAt.Equal(due)
		}, 20*time.Second, 20*time.Millisecond, "the mixed-tender renewal settles")
		for renewed, err := range a.alpha.Invoices().List(t.Context(), billing.InvoiceListParams{
			SubscriptionID: sub.ID, Status: billing.InvoicePaid, Origin: billing.InvoiceOriginSubscription,
		}) {
			require.NoError(t, err)
			invoice = renewed
			break
		}
		require.NotNil(t, invoice.Renewal)
		require.Equal(t, checkout, invoice.CheckoutSessionID)
		sameInstant(t, due, invoice.Renewal.PeriodStartsAt)
	}
	require.Equal(t, decUSD(10_000_000), invoice.Total)
	require.Equal(t, decUSD(4_000_000), invoice.CreditedAmount)
	require.NotNil(t, invoice.Payment.PaymentID)
	payment, err := a.alpha.Payments().Get(t.Context(), *invoice.Payment.PaymentID)
	require.NoError(t, err)
	require.Equal(t, decUSD(6_000_000), payment.Amount)
	period := mixedMembership{a: a, psp: p, customer: customer, invoice: invoice.ID, payment: payment.ID, original: original}
	period.checkAccess(t, true)
	return period
}

func (p mixedMembership) note(cash int64) billing.CreateCreditNoteParams {
	params := billing.CreateCreditNoteParams{
		InvoiceID: p.invoice, Reason: billing.CreditNoteReasonOrderChange,
		Lines:        []billing.CreditNoteLineParams{{Description: "Membership period", Amount: ptr(decUSD(4_000_000 + cash))}},
		CreditAmount: ptr(decUSD(4_000_000)), ReturnPrepaidCredit: true,
	}
	if cash > 0 {
		params.RefundAmount = ptr(decUSD(cash))
	}
	return params
}

func (p mixedMembership) refundCard(t *testing.T, keep bool) *billing.Payment {
	t.Helper()
	refund, err := p.a.alpha.Payments().Refund(t.Context(), p.payment, billing.RefundPaymentParams{
		Full: true, Reason: "Return card share", KeepAccess: keep,
	}, openrails.WithIdempotencyKey("return-card"))
	require.NoError(t, err)
	return refund
}

func (p mixedMembership) checkAccess(t *testing.T, want bool) {
	t.Helper()
	access, err := p.a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: p.customer, Entitlements: []string{"member:mixed"}})
	require.NoError(t, err)
	require.Equal(t, want, access.Entitlements["member:mixed"])
}

func (p mixedMembership) checkReturnedCredit(t *testing.T, note *billing.CreditNote) {
	t.Helper()
	require.NotNil(t, note.CreditGrantID)
	require.NotEqual(t, p.original.ID, *note.CreditGrantID)
	returned, err := invoke[*billing.CreditGrant](t.Context(), p.a.alpha, "GetCreditGrant", *note.CreditGrantID)
	require.NoError(t, err)
	require.Equal(t, billing.CreditFundingPromotion, returned.FundingSource)
	require.Equal(t, decUSD(4_000_000), returned.RemainingAmount)
	require.NotNil(t, p.original.ExpiresAt)
	require.NotNil(t, returned.ExpiresAt)
	sameInstant(t, *p.original.ExpiresAt, *returned.ExpiresAt)
	original, err := invoke[*billing.CreditGrant](t.Context(), p.a.alpha, "GetCreditGrant", p.original.ID)
	require.NoError(t, err)
	require.Equal(t, decUSD(0), original.RemainingAmount)
	balanceIn(t, p.a.alpha, p.customer, "USD", 4_000_000, 0, 4_000_000)
}

func (p mixedMembership) checkCashRefund(t *testing.T) {
	t.Helper()
	payment, err := p.a.alpha.Payments().Get(t.Context(), p.payment)
	require.NoError(t, err)
	require.Equal(t, decUSD(6_000_000), payment.AmountRefunded)
	require.Len(t, payment.Refunds, 1)
	require.EqualValues(t, 600, p.psp.refundedTotal(t))
	sent, queued := refundsAsked(t, p.a, p.psp)
	require.Equal(t, 1, sent)
	require.Equal(t, 1, queued)
}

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
		openedAt := a.clock.Now().Unix()
		debit := stripemock.Object{"id": "txn_dp_won_debit", "amount": -3000, "currency": "usd", "created": openedAt, "reporting_category": "dispute"}
		dispute := stripemock.Object{"id": "dp_won", "object": "dispute", "amount": 3000, "currency": "usd", "charge": charge, "payment_intent": intent, "status": "needs_response", "reason": "fraudulent", "created": openedAt,
			"balance_transactions": []stripemock.Object{debit}}
		notice("evt_dispute_opened", "charge.dispute.created", dispute)
		reads(billing.PaymentRefunded, 30_000_000)
		disputeCase := disputeOf(t, a, paymentID)
		require.NotNil(t, disputeCase.ReversalPaymentID)
		a.clock.Advance(time.Second)
		dispute["status"] = "won"
		dispute["balance_transactions"] = []stripemock.Object{debit,
			{"id": "txn_dp_won_credit", "amount": 3000, "currency": "usd", "created": a.clock.Now().Unix(), "reporting_category": "dispute_reversal"}}
		notice("evt_dispute_won", "charge.dispute.closed", dispute)
		reads(billing.PaymentSucceeded, 0)
		won := disputeOf(t, a, paymentID)
		require.Equal(t, billing.DisputeWon, won.Status)
		require.NotNil(t, won.RecoveryPaymentID)
		credit, err := a.alpha.Payments().Get(t.Context(), *won.RecoveryPaymentID)
		require.NoError(t, err)
		require.Equal(t, billing.PaymentDisputeReversal, credit.Kind)
		require.Equal(t, decUSD(30_000_000), credit.Amount)
		require.Equal(t, disputeCase.ReversalPaymentID, credit.ChargebackPaymentID)
		// A later partial refund is all that is refunded.
		_, err = a.alpha.Payments().Refund(t.Context(), paymentID, billing.RefundPaymentParams{Amount: decUSD(10_000_000), Reason: "Partial refund after the dispute"}, openrails.WithIdempotencyKey("after-won-dispute"))
		require.NoError(t, err)
		reads(billing.PaymentPartiallyRefunded, 10_000_000)
		read, err := a.alpha.Payments().Get(t.Context(), paymentID)
		require.NoError(t, err)
		require.Len(t, read.Refunds, 3, "the chargeback, its recovery and the refund")
	})
}
