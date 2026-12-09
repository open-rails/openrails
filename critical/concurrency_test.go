//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db/gen"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/stripemock"
)

// Concurrency: replicas on one database racing one operation. Each scenario
// forces its interleaving with provider holds or by taking a claim and
// committing late, and counts what reached the provider. They run on one
// engine's runner and store; every step is a database claim, so a second
// engine on the same database interleaves identically.

// operationOf is the one operation of kind on payment.
func operationOf(t *testing.T, w *world, kind string, payment billing.PaymentID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT id FROM "+pgx.Identifier{w.schema, "actions"}.Sanitize()+
		" WHERE merchant_id = $1 AND intent_type = $2 AND payment_id = $3", w.alpha.MerchantID().UUID(), kind, payment.UUID()).Scan(&id))
	return id
}

// lapseLease ends operation id's lease on the database's clock, as an
// executor that stopped renewing its claim leaves it.
func lapseLease(t *testing.T, w *world, id uuid.UUID) {
	t.Helper()
	_, err := w.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{w.schema, "actions"}.Sanitize()+
		" SET lease_expires_at = now() - interval '1 second' WHERE id = $1 AND lease_expires_at IS NOT NULL", id)
	require.NoError(t, err)
}

// ageSubmission shifts operation id's database-clock submission stamp back by
// by, simulating elapsed database time for Stripe's 24h idempotency window.
func ageSubmission(t *testing.T, w *world, id uuid.UUID, by time.Duration) {
	t.Helper()
	_, err := w.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{w.schema, "actions"}.Sanitize()+
		" SET result_evidence = jsonb_set(result_evidence, '{submitted_db_at}', to_jsonb(to_char((now() - make_interval(secs => $2::float8)) AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS.US\"Z\"')))"+
		" WHERE id = $1 AND COALESCE(result_evidence->>'submitted_db_at', '') <> ''", id, by.Seconds())
	require.NoError(t, err)
}

// fencedOutcomes are the answers of lapsed claims kept on operation id.
func fencedOutcomes(t *testing.T, row gen.BillingAction) []map[string]any {
	t.Helper()
	var evidence struct {
		Fenced []map[string]any `json:"fenced_outcomes"`
	}
	if len(row.ResultEvidence) > 0 {
		require.NoError(t, json.Unmarshal(row.ResultEvidence, &evidence))
	}
	return evidence.Fenced
}

// heldStripeRefund is a staff refund of paid accepted under readonly writes:
// held, never tried. Writes are full again when it returns.
func heldStripeRefund(t *testing.T, s *sales, paid billing.PaymentID, key string) (billing.Payment, uuid.UUID) {
	t.Helper()
	alpha := s.a.alpha.MerchantID()
	setWritePosture(t, s.a.world, "readonly", alpha)
	refund, err := s.a.alpha.Payments().Refund(t.Context(), paid, billing.RefundPaymentParams{Full: true, Reason: "Concurrency scenario"}, openrails.WithIdempotencyKey(key))
	require.NoError(t, err)
	require.Equal(t, billing.PaymentPending, refund.Status)
	setWritePosture(t, s.a.world, "full", alpha)
	return *refund, operationOf(t, s.a.world, intents.TypeRefund, paid)
}

// stripeRefundPosts matches Stripe refund creates.
func stripeRefundPosts(r *http.Request) bool {
	return r.Method == http.MethodPost && r.URL.Path == "/v1/refunds"
}

func TestConcurrency(t *testing.T) {
	t.Run("OR-J29-S201/a-lapsed-claim-writes-no-outcome-over-the-live-claim-and-its-answer-is-kept", staleClaimFenced)
	t.Run("OR-J29-S202/a-lapsed-claim-is-read-back-before-any-new-claim-executes-it", lapsedClaimReadBack)
	t.Run("OR-J15-S201/an-nmi-read-leaves-a-sale-its-operation-is-completing-to-that-operation", nmiReadDefersInFlightSale)
	t.Run("OR-J18-S201/nmi-schedule-writers-run-one-at-a-time", nmiScheduleWritersSerialize)
	t.Run("OR-J17-S201/a-resume-waits-out-an-nmi-delete-already-underway", resumeWaitsOutDelete)
	t.Run("OR-J12-S201/an-account-update-held-past-the-vaults-key-window-is-never-sent-again", accountUpdateHeldPastWindow)
	t.Run("OR-J12-S202/a-second-card-change-waits-for-the-first-to-reach-nmi", cardSwapsOneAtATime)
	t.Run("OR-J16-S201/a-resume-after-a-new-card-waits-for-the-pause-still-being-written", resumeWaitsForPause)
	t.Run("OR-J14-S201/a-lapsed-claims-nonexecution-proof-never-closes-a-renewal", lapsedProofNeverCloses)
	t.Run("OR-J16-S202/two-due-runs-of-a-merchant-at-once-share-its-resumed-attempt-budget", resumedBudgetAcrossRuns)
	t.Run("OR-J20-S201/a-stripe-refund-refused-over-its-key-in-use-is-read-back-never-released", stripeRefundKeyInUse)
	t.Run("OR-J20-S202/a-chargeback-releases-a-held-refund-of-its-charge-which-is-never-sent", chargebackReleasesHeldRefund)
	t.Run("OR-J09-S90/a-lost-stripe-sale-post-resends-with-the-same-key-and-settles", stripeSaleLostPostResends)
	t.Run("OR-J18-S204/a-lost-stripe-upgrade-post-resends-with-the-same-key-and-completes", stripeUpgradeLostPostResends)
	t.Run("OR-J08-S140/a-concurrent-decline-is-never-overwritten-back-to-processing", concurrentDeclineNotOverwrittenPending)
	t.Run("OR-J15-S320/nmi-transactions-watermark-never-regresses-and-refuses-future-mark", nmiTransactionsWatermarkGuard)
}

// A claims a refund and stalls past its lease. B recovers it, reads Stripe
// (nothing under the key), claims it again and sends; Stripe holds B's call.
// A then commits every outcome late: none lands on B's claim, each is kept
// beside it, and B's refund settles once. A lapsed claim's success on an
// operation that finished otherwise is an item of the unsettled-operation
// incident.
func staleClaimFenced(t *testing.T) {
	s := newSales(t)
	w := s.a.world
	runner := internalengine.Graph(w.engine).Runtime.IntentRunner()
	store := runner.Store
	ctx := merchant.WithID(t.Context(), s.a.alpha.MerchantID())

	paid := s.buy(t, "s201-sale")
	reservation, id := heldStripeRefund(t, s, paid.ID, "s201-refund")
	now := w.clock.Now()
	stale, ok, err := store.ClaimNowByID(ctx, id, now, intents.DefaultLease)
	require.NoError(t, err)
	require.True(t, ok)

	lapseLease(t, w, id)
	_, err = store.PrepareDispatch(ctx, id, w.clock.Now())
	require.NoError(t, err)
	verified, err := runner.VerifyByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, intents.StatusFailedRetryable, verified.Status, "Stripe holds no refund under the key: it may be sent")

	held := s.p.core.Hold(stripeRefundPosts, stripemock.HoldRequest)
	done := make(chan gen.BillingAction, 1)
	go func() {
		row, _ := runner.ExecuteNowByID(context.WithoutCancel(ctx), id)
		done <- row
	}()
	select {
	case <-held.Arrived():
	case <-time.After(15 * time.Second):
		t.Fatal("B's refund never reached Stripe")
	}
	live, err := store.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, intents.StatusInFlight, live.Status)
	require.Greater(t, live.ClaimToken, stale.ClaimToken)

	at := w.clock.Now()
	require.ErrorIs(t, store.MarkFailedTerminal(ctx, stale, "stale: not executed", map[string]any{"not_executed": true}), intents.ErrClaimFenced)
	require.ErrorIs(t, store.MarkFailedRetryable(ctx, stale, at, "stale: retry"), intents.ErrClaimFenced)
	require.ErrorIs(t, store.MarkUnknown(ctx, stale, at, "stale: unknown", nil), intents.ErrClaimFenced)
	require.ErrorIs(t, store.Park(ctx, stale, at, "stale: park"), intents.ErrClaimFenced)
	hold, err := incidents.Raise(ctx, internalengine.Graph(w.engine).Runtime.DB.Gen(ctx), incidents.Incident{Merchant: s.a.alpha.MerchantID().UUID(), Type: incidents.HoldControls, Subject: incidents.ControlReadonly})
	require.NoError(t, err)
	require.ErrorIs(t, store.Block(ctx, stale, hold.ID, "stale: block", nil, false, at), intents.ErrClaimFenced)
	require.ErrorIs(t, store.MarkSuperseded(ctx, stale, "stale: supersede"), intents.ErrClaimFenced)
	require.ErrorIs(t, store.MarkSucceeded(ctx, stale, at, map[string]any{"provider_refund_id": "re_stale_answer"}), intents.ErrClaimFenced)
	renewed, err := store.RenewClaim(ctx, id, stale.Status, stale.ClaimToken, time.Minute)
	require.NoError(t, err)
	require.False(t, renewed, "a lapsed claim renews nothing")

	after, err := store.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, intents.StatusInFlight, after.Status, "B's claim stands")
	require.Equal(t, live.Attempts, after.Attempts)
	require.Equal(t, live.ClaimToken, after.ClaimToken)
	same(t, live.LeaseExpiresAt, after.LeaseExpiresAt)
	kept := fencedOutcomes(t, after)
	require.Len(t, kept, 7, "every late outcome is kept")
	require.Equal(t, intents.StatusSucceeded, kept[6]["status"])
	require.Equal(t, "re_stale_answer", kept[6]["evidence"].(map[string]any)["provider_refund_id"], "the late provider answer is not dropped")

	held.Release()
	var final gen.BillingAction
	select {
	case final = <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("B's refund never finished")
	}
	require.Equal(t, intents.StatusSucceeded, final.Status)
	require.Len(t, s.p.core.Refunds(), 1, "one refund reached Stripe")
	refunded, err := s.a.alpha.Payments().Get(t.Context(), reservation.ID)
	require.NoError(t, err)
	require.Equal(t, billing.PaymentSucceeded, refunded.Status)

	// A second refund ends refused at Stripe while a lapsed claim of it later
	// gets a success: that answer reaches a finished operation.
	second := s.buy(t, "s201-second-sale")
	_, id2 := heldStripeRefund(t, s, second.ID, "s201-second-refund")
	now = w.clock.Now()
	stale2, ok, err := store.ClaimNowByID(ctx, id2, now, intents.DefaultLease)
	require.NoError(t, err)
	require.True(t, ok)
	lapseLease(t, w, id2)
	_, err = store.PrepareDispatch(ctx, id2, w.clock.Now())
	require.NoError(t, err)
	_, err = runner.VerifyByID(ctx, id2)
	require.NoError(t, err)
	s.p.core.Intercept(stripeRefundPosts, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{"Content-Type": {"application/json"}}, Request: r,
			Body: io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","code":"charge_already_refunded","message":"Charge has already been refunded."}}`))}, nil
	})
	refused, err := runner.ExecuteNowByID(ctx, id2)
	require.NoError(t, err)
	require.Equal(t, intents.StatusFailedTerminal, refused.Status)
	require.ErrorIs(t, store.MarkSucceeded(ctx, stale2, w.clock.Now(), map[string]any{"provider_refund_id": "re_late_answer"}), intents.ErrClaimFenced)
	ended, err := store.Get(ctx, id2)
	require.NoError(t, err)
	require.Equal(t, intents.StatusFailedTerminal, ended.Status, "the late answer is not applied")
	open := incidentsOf(t, s.a.alpha, incidents.OperationUnsettled, intents.FencedOutcome, "")
	require.Len(t, open, 1)
	require.Equal(t, []string{id2.String()}, incidentItems(t, s.a.alpha, open[0].ID))
}

// A claim lapses mid-call. No wake or explicit retry claims the in_flight row
// straight into Execute: it is recovered to unknown_needs_verify, and only
// the provider read reopens it.
func lapsedClaimReadBack(t *testing.T) {
	s := newSales(t)
	w := s.a.world
	runner := internalengine.Graph(w.engine).Runtime.IntentRunner()
	store := runner.Store
	ctx := merchant.WithID(t.Context(), s.a.alpha.MerchantID())
	paid := s.buy(t, "s202-sale")
	_, id := heldStripeRefund(t, s, paid.ID, "s202-refund")
	now := w.clock.Now()
	_, ok, err := store.ClaimNowByID(ctx, id, now, intents.DefaultLease)
	require.NoError(t, err)
	require.True(t, ok)

	lapseLease(t, w, id)
	now = w.clock.Now()
	for name, claim := range map[string]func(context.Context, uuid.UUID, time.Time, time.Duration) (gen.BillingAction, bool, error){
		"due": store.ClaimDueByID, "now": store.ClaimNowByID, "first": store.ClaimFirstByID,
	} {
		_, ok, err := claim(ctx, id, now, intents.DefaultLease)
		require.NoError(t, err)
		require.False(t, ok, "a %s claim of a lapsed in_flight row", name)
	}
	recovered, err := store.PrepareDispatch(ctx, id, now)
	require.NoError(t, err)
	require.Equal(t, intents.StatusUnknownNeedsVerify, recovered.Status)
	require.EqualValues(t, 1, recovered.Attempts, "nothing executed it again")
	require.Empty(t, s.p.core.Submitted("/v1/refunds"))
}

// A's staff refund is held at Stripe before it acts, holding the key. A's
// lease lapses; B finds nothing under the key and sends it again: Stripe
// answers 409 idempotency_key_in_use. That proves nothing about A's request,
// so B leaves it unknown with its amount held; A's request then lands, and
// the refund settles once. A staff re-issue finds nothing left to refund.
func stripeRefundKeyInUse(t *testing.T) {
	s := newSales(t)
	w := s.a.world
	runner := internalengine.Graph(w.engine).Runtime.IntentRunner()
	store := runner.Store
	ctx := merchant.WithID(t.Context(), s.a.alpha.MerchantID())
	paid := s.buy(t, "s20-201-sale")

	var posts atomic.Int32
	first := s.p.core.Hold(func(r *http.Request) bool { return stripeRefundPosts(r) && posts.Add(1) == 1 }, stripemock.HoldRequest)
	type answer struct {
		refund *billing.Payment
		err    error
	}
	inline := make(chan answer, 1)
	go func() {
		refund, err := s.a.alpha.Payments().Refund(context.WithoutCancel(t.Context()), paid.ID, billing.RefundPaymentParams{Full: true, Reason: "Key in use"}, openrails.WithIdempotencyKey("s20-201-refund"))
		inline <- answer{refund, err}
	}()
	select {
	case <-first.Arrived():
	case <-time.After(15 * time.Second):
		t.Fatal("A's refund never reached Stripe")
	}
	id := operationOf(t, w, intents.TypeRefund, paid.ID)

	lapseLease(t, w, id)
	_, err := store.PrepareDispatch(ctx, id, w.clock.Now())
	require.NoError(t, err)
	verified, err := runner.VerifyByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, intents.StatusFailedRetryable, verified.Status)
	resent, err := runner.ExecuteNowByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, intents.StatusUnknownNeedsVerify, resent.Status, "a 409 over the key is ambiguous, never a refusal")
	require.Len(t, s.p.core.Submitted("/v1/refunds"), 2, "A's and B's sends both reached Stripe")
	require.Empty(t, s.p.core.Refunds(), "neither has acted yet")

	first.Release()
	var a answer
	select {
	case a = <-inline:
	case <-time.After(15 * time.Second):
		t.Fatal("A's refund never returned")
	}
	require.NoError(t, a.err)
	runToEnd(t, w, id, intents.StatusSucceeded)
	require.Len(t, s.p.core.Refunds(), 1, "one refund at Stripe")
	refund, err := s.a.alpha.Payments().Get(t.Context(), a.refund.ID)
	require.NoError(t, err)
	require.Equal(t, billing.PaymentSucceeded, refund.Status, "the reservation completes with Stripe's refund")
	_, err = s.a.alpha.Payments().Refund(t.Context(), paid.ID, billing.RefundPaymentParams{Full: true, Reason: "Re-issue"}, openrails.WithIdempotencyKey("s20-201-reissue"))
	requireCode(t, err, billing.CodePaymentNotRefundable)
	require.Len(t, s.p.core.Refunds(), 1)
}

// A staff refund is held (readonly writes). The charge is charged back:
// booking the chargeback releases the unsent refund. With writes full again
// the refund is superseded when it runs, never sent; the chargeback is the
// charge's one reversal.
func chargebackReleasesHeldRefund(t *testing.T) {
	s := newSales(t)
	w := s.a.world
	paid := s.buy(t, "s20-202-sale")
	setWritePosture(t, w, "readonly", s.a.alpha.MerchantID())
	refund, err := s.a.alpha.Payments().Refund(t.Context(), paid.ID, billing.RefundPaymentParams{Full: true, Reason: "Before the chargeback"}, openrails.WithIdempotencyKey("s20-202-refund"))
	require.NoError(t, err)
	require.Equal(t, billing.PaymentPending, refund.Status)
	id := operationOf(t, w, intents.TypeRefund, paid.ID)

	s.chargeback(t, paid.ID, "dp_s20_202")
	read, err := s.a.alpha.Payments().Get(t.Context(), paid.ID)
	require.NoError(t, err)
	var chargebacks []billing.Payment
	for _, r := range read.Refunds {
		if r.Kind == billing.PaymentChargeback {
			chargebacks = append(chargebacks, r)
		}
	}
	require.Len(t, chargebacks, 1, "the chargeback is booked")
	require.EqualValues(t, -10_000_000, parseUSD(t, chargebacks[0].Amount))
	released, err := s.a.alpha.Payments().Get(t.Context(), refund.ID)
	require.NoError(t, err)
	require.Equal(t, billing.PaymentFailed, released.Status, "the unsent refund is released")

	setWritePosture(t, w, "full", s.a.alpha.MerchantID())
	runToEnd(t, w, id, intents.StatusSuperseded)
	require.Empty(t, s.p.core.Submitted("/v1/refunds"), "the refund never reaches Stripe")
	require.Empty(t, s.p.core.Refunds())
}

// A saved-card NMI sale is approved and its completion waits. Another
// replica's daily read of NMI's transactions meets the sale on alice's known
// vault: its order names the unresolved operation, so the read leaves it,
// and the completion books it once, on the checkout's invoice.
func nmiReadDefersInFlightSale(t *testing.T) {
	nmi, journal := newNMIWorld(t, func(w *world) { w.cfg.RateLimits.Purchase = &billing.RateLimit{} })
	fleet := quietFleet(t, nmi.world)
	_, book := soleProduct(t, nmi, "x1-book", amount("5 USD"), nil, nil)
	_, film := soleProduct(t, nmi, "x1-film", amount("3 USD"), nil, nil)
	runRegistered(t, fleet, "openrails.psp_transactions", 1)

	first := newCheckout(t, nmi, "x1-first", book)
	status, raw := nmi.request(t, http.MethodPost, checkoutPath(first)+"/pay", nmi.aliceToken, billing.PayParams{ExpectedTotal: first.Total, Reusable: ptr(true),
		Payment: billing.PaymentParams{Token: journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242", AVS: "Z", CVV: "M"}), BillingDetails: billedTo("US", "10001")}},
		map[string]string{"Idempotency-Key": "x1-first-pay"})
	require.Equal(t, http.StatusOK, status, string(raw))
	require.Equal(t, billing.CheckoutSessionComplete, readCheckout(t, raw).Status)
	methods, err := invoke[*billing.ListPage[billing.PaymentMethod]](t.Context(), nmi.alpha, "ListPaymentMethods", customerOf(nmi.alice), billing.PaymentMethodListParams{})
	require.NoError(t, err)
	require.Len(t, methods.Items, 1)
	saved := methods.Items[0].ID

	arrived, release := make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseOnce)
	var once sync.Once
	t.Cleanup(failpoint.Set(func(_ context.Context, site failpoint.Site) error {
		if site.Point == failpoint.BeforeComplete && site.Kind == "card_sale" {
			once.Do(func() { close(arrived); <-release })
		}
		return nil
	}))
	second := newCheckout(t, nmi, "x1-second", film)
	paid := make(chan int, 1)
	go func() {
		status, _, _ := nmi.do(context.WithoutCancel(t.Context()), http.MethodPost, checkoutPath(second)+"/pay", nmi.aliceToken,
			billing.PayParams{ExpectedTotal: second.Total, Payment: billing.PaymentParams{PaymentMethodID: &saved}}, map[string]string{"Idempotency-Key": "x1-second-pay"})
		paid <- status
	}()
	select {
	case <-arrived:
	case <-time.After(15 * time.Second):
		t.Fatal("the second sale never reached its completion")
	}
	sale := journal.core.LastSale()
	require.NotNil(t, sale)
	charged := func() []billing.Payment {
		listed, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), nmi.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customerOf(nmi.alice)})
		require.NoError(t, err)
		var out []billing.Payment
		for _, p := range listed.Items {
			if p.TransactionID == sale.TransactionID {
				out = append(out, p)
			}
		}
		return out
	}

	nmi.clock.Advance(time.Minute)
	runRegistered(t, fleet, "openrails.psp_transactions", 1)
	require.Empty(t, charged(), "the read leaves the operation's own sale to it")

	releaseOnce()
	select {
	case status = <-paid:
	case <-time.After(15 * time.Second):
		t.Fatal("the second pay never answered")
	}
	require.Equal(t, http.StatusOK, status)
	done, err := nmi.alpha.Checkouts().Get(t.Context(), second.ID)
	require.NoError(t, err)
	require.Equal(t, billing.CheckoutSessionComplete, done.Status)
	booked := charged()
	require.Len(t, booked, 1, "the sale is one payment")
	require.NotNil(t, booked[0].InvoiceID)
	require.Equal(t, *done.InvoiceID, *booked[0].InvoiceID, "on the checkout's own invoice")
	var state string
	require.NoError(t, nmi.pool.QueryRow(t.Context(), "SELECT a.status FROM "+pgx.Identifier{nmi.schema, "actions"}.Sanitize()+" a"+
		" JOIN "+pgx.Identifier{nmi.schema, "payment_collections"}.Sanitize()+" pc ON pc.merchant_id = a.merchant_id AND pc.action_id = a.id"+
		" WHERE pc.merchant_id = $1 AND pc.checkout_session_id = $2 AND a.intent_type = 'card_sale'", nmi.alpha.MerchantID().UUID(), second.ID.UUID()).Scan(&state))
	require.Equal(t, intents.StatusSucceeded, state)
	runRegistered(t, fleet, "openrails.psp_transactions", 1)
	require.Len(t, charged(), 1, "a later read books nothing more")
}

// subscriptionOperation is the one operation of kind on subscription.
func subscriptionOperation(t *testing.T, w *world, kind string, subscription billing.SubscriptionID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT id FROM "+pgx.Identifier{w.schema, "actions"}.Sanitize()+
		" WHERE merchant_id = $1 AND intent_type = $2 AND subscription_id = $3 ORDER BY created_at DESC LIMIT 1", w.alpha.MerchantID().UUID(), kind, subscription.UUID()).Scan(&id))
	return id
}

// An NMI upgrade's proration is paid but NMI refuses its schedule update
// once. A price migration's push of the old price runs meanwhile: it waits
// for the upgrade instead of moving the schedule under it, the upgrade then
// applies, and the push no longer applies. While another push holds the
// schedule, a further upgrade is refused before anything is charged.
func nmiScheduleWritersSerialize(t *testing.T) {
	a, p, sub := nmiMembership(t, func(s *nmimock.Schedule) { s.Plan, s.Custom = "", true })
	runner := internalengine.Graph(a.engine).Runtime.IntentRunner()
	ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
	schedule := *sub.RailSubscriptionID
	_, err := invoke[*billing.Product](t.Context(), a.alpha, "UpdateProduct", sub.ProductID, billing.UpdateProductParams{TierGroup: catalog.Value("membership-level"), TierRank: catalog.Value(1)})
	require.NoError(t, err)
	tier := func(key string, rank int, amount int64) billing.PriceID {
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key, TierGroup: ptr("membership-level"), TierRank: rank, Entitlements: []string{"membership:" + key}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: key + "-weekly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(amount), BillingIntervalHours: ptr(168), AccessDurationHours: ptr(168)}})
		require.NoError(t, err)
		return price.ID
	}
	migrationOf := func(from billing.PriceID, key string, amount int64) uuid.UUID {
		target, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: sub.ProductID, Key: key, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(amount), BillingIntervalHours: ptr(168), AccessDurationHours: ptr(168)}})
		require.NoError(t, err)
		_, err = a.alpha.Catalog().Migrate(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: from, ToPriceID: target.ID, AcknowledgeShortNotice: true})
		require.NoError(t, err)
		return subscriptionOperation(t, a.world, intents.TypePriceMigrationPush, sub.ID)
	}
	higher := tier("higher", 2, 20_000_000)
	top := tier("top", 3, 30_000_000)

	p.core.FailScheduleUpdates(1)
	status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", a.aliceToken, map[string]any{"price_id": higher}, map[string]string{"Idempotency-Key": "c4-upgrade"})
	require.Less(t, status, 300, string(raw))
	upgrade := subscriptionOperation(t, a.world, "tier_change", sub.ID)
	waiting, err := runner.Store.Get(ctx, upgrade)
	require.NoError(t, err)
	require.Equal(t, intents.StatusFailedRetryable, waiting.Status, "the proration is paid; the schedule update waits")
	updates := len(p.core.ScheduleUpdates(schedule))

	push := migrationOf(*sub.PriceID, "migrated-weekly", 15_000_000)
	held, err := runner.ExecuteNowByID(ctx, push)
	require.NoError(t, err)
	require.Equal(t, intents.StatusPending, held.Status, "the push waits for the live upgrade")
	require.NotNil(t, held.LastFailureReason)
	require.Contains(t, *held.LastFailureReason, "tier change")
	require.Len(t, p.core.ScheduleUpdates(schedule), updates, "the push wrote nothing")

	runToEnd(t, a.world, upgrade, intents.StatusSucceeded)
	require.Equal(t, "20.00", p.core.Schedule(schedule).Amount)
	current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
	require.NoError(t, err)
	require.Equal(t, higher, *current.PriceID)
	runToEnd(t, a.world, push, intents.StatusSuperseded)
	require.Equal(t, "20.00", p.core.Schedule(schedule).Amount, "NMI bills the subscription's own price")

	second := migrationOf(higher, "migrated-higher", 25_000_000)
	now := a.clock.Now()
	_, claimed, err := runner.Store.ClaimNowByID(ctx, second, now, intents.DefaultLease)
	require.NoError(t, err)
	require.True(t, claimed)
	sales := len(p.core.Sales())
	status, raw = a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", a.aliceToken, map[string]any{"price_id": top}, map[string]string{"Idempotency-Key": "c4-blocked-upgrade"})
	require.Equal(t, http.StatusConflict, status, string(raw))
	require.Len(t, p.core.Sales(), sales, "no proration is charged while a push holds the schedule")
	require.Equal(t, "20.00", p.core.Schedule(schedule).Amount)
}

// An NMI member cancels inside the paid period; the deferred delete is
// claimed and NMI holds its delete_subscription request. The member resumes
// meanwhile: the resume waits out a delete that may have reached NMI and is
// refused, so when NMI deletes the schedule the subscription ends canceled
// rather than active with no schedule billing it.
func resumeWaitsOutDelete(t *testing.T) {
	a, p, sub := nmiMembershipWithAccess(t, catalog.Value(168))
	enableLifecycleMaintenance(t, a)
	runner := internalengine.Graph(a.engine).Runtime.IntentRunner()
	ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
	schedule := *sub.RailSubscriptionID
	path := "/v1/me/subscriptions/" + sub.ID.String()
	a.clock.Advance(24 * time.Hour)
	status, raw := a.request(t, http.MethodPost, path+"/cancel", a.aliceToken, map[string]any{})
	require.Equal(t, http.StatusOK, status, string(raw))
	deletion := subscriptionOperation(t, a.world, intents.TypeProviderCancel, sub.ID)

	held := p.core.Hold(func(r *http.Request) bool {
		return r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/subscriptions/")
	}, nmimock.HoldRequest)
	done := make(chan gen.BillingAction, 1)
	go func() {
		row, _ := runner.ExecuteNowByID(context.WithoutCancel(ctx), deletion)
		done <- row
	}()
	select {
	case <-held.Arrived():
	case <-time.After(15 * time.Second):
		t.Fatal("the delete never reached NMI")
	}
	status, raw = a.request(t, http.MethodPost, path+"/resume", a.aliceToken, map[string]any{})
	require.Equal(t, http.StatusBadRequest, status, "a resume waits out a delete that may have reached NMI: %s", raw)
	inFlight := subscriptionState(t, a, sub.ID, "active")
	require.True(t, inFlight.CancelAtPeriodEnd)

	held.Release()
	select {
	case row := <-done:
		require.Equal(t, intents.StatusSucceeded, row.Status)
	case <-time.After(15 * time.Second):
		t.Fatal("the delete never finished")
	}
	require.False(t, p.core.ScheduleLive(schedule), "NMI deleted the schedule")
	ended := subscriptionState(t, a, sub.ID, "active")
	require.True(t, ended.CancelAtPeriodEnd)
	require.False(t, ended.Resumable, "its cancellation is final")
	status, raw = a.request(t, http.MethodPost, path+"/resume", a.aliceToken, map[string]any{})
	require.Equal(t, http.StatusBadRequest, status, string(raw))
	stillEnded := subscriptionState(t, a, sub.ID, "active")
	require.True(t, stillEnded.CancelAtPeriodEnd)
	require.False(t, stillEnded.Resumable)
}

// An ahead-of-renewal account update is throttled by the vault, then held by
// readonly writes, which keep its attempt. Writes return a day later: past
// the vault's 24-hour key window the same key would be a new billed request,
// so the operation expires unsent and the vault never hears that key again.
func accountUpdateHeldPastWindow(t *testing.T) {
	v := newVaultCards(t, false, true)
	card := v.saveCard(t, v.aliceToken, "4111111111111111", "visa", "1111")
	v.subscribe(t, v.aliceToken, "daily", 24, 23_000_000, card)
	v.vendor.setThrottle(true)
	fleet := startVaultFleet(t, v)
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	refreshesDue(t, v, fleet)
	eventually(t, func() bool { return v.vendor.throttledCalls() == 1 && operationsIdle(t, fleet) }, 20*time.Second, 20*time.Millisecond)
	var request uuid.UUID
	require.NoError(t, v.pool.QueryRow(t.Context(), "SELECT id FROM "+pgx.Identifier{v.schema, "actions"}.Sanitize()+
		" WHERE merchant_id = $1 AND intent_type = 'account_updater' ORDER BY created_at LIMIT 1", v.alpha.MerchantID().UUID()).Scan(&request))
	require.Equal(t, 1, v.vendor.throttledAt(request.String()))

	setWritePosture(t, v.world, "readonly", v.alpha.MerchantID())
	v.clock.Advance(3 * time.Hour)
	driveOperations(t, fleet)
	eventually(t, func() bool { return operationsIdle(t, fleet) }, 20*time.Second, 20*time.Millisecond)
	require.Equal(t, 1, v.vendor.throttledAt(request.String()), "a held attempt sends nothing")

	v.clock.Advance(25 * time.Hour)
	setWritePosture(t, v.world, "full", v.alpha.MerchantID())
	var state string
	eventually(t, func() bool {
		driveOperations(t, fleet)
		require.NoError(t, v.pool.QueryRow(t.Context(), "SELECT status FROM "+pgx.Identifier{v.schema, "actions"}.Sanitize()+
			" WHERE merchant_id = $1 AND id = $2", v.alpha.MerchantID().UUID(), request).Scan(&state))
		return state == intents.StatusExpired
	}, 20*time.Second, 50*time.Millisecond, "the request expires past its window")
	require.Equal(t, 1, v.vendor.throttledAt(request.String()), "the key is never sent past the vault's window")
}

// Alice's NMI schedule moves to card B, and NMI holds the update. A second
// change, to card C, is refused while the first is unresolved: two swaps
// racing at NMI would leave the local card apart from the vault NMI bills.
// The first completes; NMI and the subscription agree on B.
func cardSwapsOneAtATime(t *testing.T) {
	a, p := newNMIWorld(t)
	sub, _ := importNMISchedule(t, a, p, catalog.Field[int]{}, nil)
	psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	require.Len(t, psps.Items, 1)
	save := func(last4 string) billing.PaymentMethod {
		status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{PSPID: psps.Items[0].ID,
			Token: p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: last4, Exp: "1235"}), BillingDetails: billedTo("US", "10001")})
		require.Equal(t, http.StatusCreated, status, string(raw))
		var method billing.PaymentMethod
		require.NoError(t, json.Unmarshal(raw, &method))
		return method
	}
	cardB, cardC := save("1881"), save("1111")
	vaultOf := func(last4 string) string {
		for _, v := range p.core.Vaults() {
			if v.Card.Last4 == last4 {
				return v.ID
			}
		}
		t.Fatalf("no vault holds %s", last4)
		return ""
	}
	path := "/v1/me/subscriptions/" + sub.ID.String() + "/payment-method"
	var updates atomic.Int32
	held := p.core.Hold(func(r *http.Request) bool {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		return strings.Contains(string(body), "recurring=update_subscription") && updates.Add(1) == 1
	}, nmimock.HoldRequest)
	first := make(chan int, 1)
	go func() {
		status, _, _ := a.do(context.WithoutCancel(t.Context()), http.MethodPut, path, a.aliceToken, billing.SetSubscriptionPaymentMethodParams{PaymentMethodID: &cardB.ID})
		first <- status
	}()
	select {
	case <-held.Arrived():
	case <-time.After(15 * time.Second):
		t.Fatal("the first card change never reached NMI")
	}
	status, raw := a.request(t, http.MethodPut, path, a.aliceToken, billing.SetSubscriptionPaymentMethodParams{PaymentMethodID: &cardC.ID})
	require.Equal(t, http.StatusConflict, status, string(raw))
	require.Contains(t, string(raw), `"code":"resource_conflict"`)

	held.Release()
	select {
	case status = <-first:
	case <-time.After(15 * time.Second):
		t.Fatal("the first card change never answered")
	}
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, vaultOf("1881"), p.core.Schedule(*sub.RailSubscriptionID).Vault, "NMI bills B")
	current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
	require.NoError(t, err)
	require.Equal(t, &cardB.ID, current.PaymentMethodID, "and so does the subscription")
	require.Len(t, p.core.CallsTo(http.MethodPost, "transact.php", func(v url.Values) bool { return v.Get("recurring") == "update_subscription" }), 1,
		"one schedule update reached NMI")
}

// A renewal declined for a card to replace pauses the NMI schedule, and NMI
// holds the pause's write. The customer puts a new card on the subscription
// meanwhile, which queues the resume: it waits for the pause still being
// written rather than reading the flag before it lands, then resumes the
// schedule, which NMI bills again.
func resumeWaitsForPause(t *testing.T) {
	n := newNMIEnds(t)
	fleet := startFleet(t, n.a.world)
	held := n.p.core.Hold(func(r *http.Request) bool {
		return r.Method == http.MethodPost && r.FormValue("recurring") == "update_subscription" && r.FormValue("paused_subscription") == "true"
	}, nmimock.HoldRequest)
	n.declineRenewal(t, fleet, "222")
	subscriptionSubState(t, n.a, n.sub.ID, "past_due", "awaiting_method")
	wakeOperations(t, fleet)
	select {
	case <-held.Arrived():
	case <-time.After(15 * time.Second):
		t.Fatal("the pause never reached NMI")
	}

	n.newCard(t)
	require.NotEqual(t, n.vault, n.p.core.Schedule(n.schedule).Vault, "the schedule moves to the new card first")
	wakeOperations(t, fleet)
	held.Release()
	n.paused(t, true, "the held pause lands")
	eventually(t, func() bool {
		n.a.clock.Advance(intents.ParkRetryInterval)
		wakeOperations(t, fleet)
		return !n.p.core.Schedule(n.schedule).Paused
	}, 20*time.Second, 100*time.Millisecond, "the resume, run after the pause, unpauses the schedule")
	eventually(t, func() bool { return n.intents(t, "nmi_schedule_pause", "succeeded") == 2 }, 20*time.Second, 20*time.Millisecond)
}

// A renewal collection is claimed and fenced (submitted_at) by A, which
// stalls past its lease; the row is recovered for a later claim. A's proof
// that its submission never left is its claim's: sealed late, it would close
// a renewal a later claim may have sent again, so it is refused.
func lapsedProofNeverCloses(t *testing.T) {
	a, _, sub := purchasedMembership(t)
	runner := internalengine.Graph(a.engine).Runtime.IntentRunner()
	store := runner.Store
	ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
	// Limited writes admit the renewal and hold its charge unsent.
	setWritePosture(t, a.world, "limited", a.alpha.MerchantID())
	fleet := quietFleet(t, a.world)
	a.clock.advanceTo(*sub.CurrentPeriodEndsAt)
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	var collection uuid.UUID
	var stale gen.BillingAction
	eventually(t, func() bool {
		var status string
		if a.pool.QueryRow(t.Context(), "SELECT id, status FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
			" WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'subscription_collection' AND lease_expires_at IS NULL",
			a.alpha.MerchantID().UUID(), sub.ID.UUID()).Scan(&collection, &status) != nil {
			return false
		}
		var ok bool
		var err error
		switch status {
		case intents.StatusPending, intents.StatusFailedRetryable:
			stale, ok, err = store.ClaimNowByID(ctx, collection, a.clock.Now(), intents.DefaultLease)
		case intents.StatusUnknownNeedsVerify:
			stale, ok, err = store.ClaimUnknownByID(ctx, collection, intents.DefaultLease)
		}
		return err == nil && ok
	}, 20*time.Second, 50*time.Millisecond, "the held renewal is claimed")

	proof, fenced, err := store.BeginCollectedPayment(ctx, stale, a.clock.Now())
	require.NoError(t, err)
	require.True(t, fenced)
	// A stalls past its lease; a later claim takes the renewal.
	lapseLease(t, a.world, collection)
	_, err = store.PrepareDispatch(ctx, collection, a.clock.Now())
	require.NoError(t, err)
	_, _, err = store.ClaimUnknownByID(ctx, collection, intents.DefaultLease)
	require.NoError(t, err)
	later, err := store.Get(ctx, collection)
	require.NoError(t, err)
	require.Greater(t, later.ClaimToken, stale.ClaimToken)

	require.Error(t, store.RetainCollectionNonexecution(ctx, stale, proof, "not_dispatched", "stale executor's refusal"), "a lapsed claim's proof does not seal")
	after, err := store.Get(ctx, collection)
	require.NoError(t, err)
	require.False(t, intents.OperationTerminal(after.Status), "nothing closed the renewal")
	require.NotContains(t, string(after.ResultEvidence), "qualified_collection_nonexecution")
}

// Two resumed cases, alice's and bob's, are due their first attempt and the
// merchant's budget is one resumed attempt a day. Two runs of the merchant's
// due work start at once on two workers: one runs while the other waits for
// it (one run per merchant across every replica), so the day's budget, read
// and counted by the running one, admits one attempt.
func resumedBudgetAcrossRuns(t *testing.T) {
	n := newResumedEnds(t, resumedBudget(1))
	start := n.a.clock.Now() // UTC midnight
	n.a.clock.Advance(5 * 24 * time.Hour)
	bob, bobVault := n.importBob(t)
	n.card("202")
	n.p.core.EditVault(bobVault, func(v *nmimock.Vault) { v.Card.Decline = "202" })
	n.a.clock.advanceTo(start.Add(36*24*time.Hour + time.Hour))
	require.Len(t, n.p.core.RunDue(), 9, "NMI declines both schedules through the pause")
	require.NoError(t, n.p.persist(t.Context()))
	fleet := startFleet(t, n.a.world)
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	subscriptionState(t, n.a, n.sub.ID, "past_due")
	subscriptionState(t, n.a, bob.ID, "past_due")
	settleOperations(t, fleet)

	n.a.clock.advanceTo(start.Add(36*24*time.Hour + 2*time.Hour))
	merchantID := n.a.alpha.MerchantID().UUID()
	var runs []int64
	for _, args := range []controls.DueArgs{{MerchantID: merchantID}, {MerchantID: merchantID, After: 1}} {
		job, err := fleet.Insert(t.Context(), args, nil)
		require.NoError(t, err)
		runs = append(runs, job.Job.ID)
	}
	eventually(t, func() bool {
		for _, id := range runs {
			job, err := fleet.JobGet(t.Context(), id)
			if err != nil || job.State != rivertype.JobStateCompleted {
				return false
			}
		}
		return true
	}, 60*time.Second, 100*time.Millisecond, "both due runs finish, one after the other")
	wakeOperations(t, fleet)
	settleOperations(t, fleet)
	require.Equal(t, 1, n.rebills(t, n.sub.ID)+n.rebills(t, bob.ID), "the day's budget admits one resumed attempt")
}

func stripePaymentIntentPosts(r *http.Request) bool {
	return r.Method == http.MethodPost && r.URL.Path == "/v1/payment_intents"
}

// A Stripe card sale whose initial POST never reached Stripe stays unknown
// through the settle delay, then arms a resend inside Stripe's 24h retention
// window, resends with the exact same engine:<op> idempotency key, and settles
// once. Past the 24h window it never resends, and operator --not-executed
// releases the invoice cleanly so the customer can pay again.
func stripeSaleLostPostResends(t *testing.T) {
	a, p := newPaymentWorld(t)
	input := saleInput(t, a, p)
	customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
	runner := internalengine.Graph(a.engine).Runtime.IntentRunner()
	ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())

	// Part 1: lost initial POST inside the 24h retention window resends with the
	// exact same idempotency key and settles once.
	invoice, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: customer, Lines: input.Lines}, openrails.WithIdempotencyKey("p4-sale-resend-inv"))
	require.NoError(t, err)

	var keysMu sync.Mutex
	var seenKeys []string
	var drops atomic.Int32
	p.core.Intercept(stripePaymentIntentPosts, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
		keysMu.Lock()
		seenKeys = append(seenKeys, r.Header.Get("Idempotency-Key"))
		keysMu.Unlock()
		if drops.Add(1) == 1 {
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Request:    r,
				Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"api_error","message":"lost before reaching Stripe"}}`)),
			}, nil
		}
		return serve(), nil
	})

	token := p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
	pay := billing.PayParams{Payment: billing.PaymentParams{Token: token}, ExpectedTotal: decUSD(30_000_000), Reusable: ptr(true)}
	status, raw := a.request(t, http.MethodPost, "/v1/me/invoices/"+invoice.ID.String()+"/pay", a.aliceToken, pay, map[string]string{"Idempotency-Key": "p4-sale-resend-pay"})
	require.Equal(t, http.StatusOK, status, string(raw))
	var processing billing.Invoice
	require.NoError(t, json.Unmarshal(raw, &processing))
	require.Equal(t, billing.InvoiceOpen, processing.Status)
	require.Equal(t, billing.PaymentIntentProcessing, processing.Payment.Status)
	require.Empty(t, p.effects(t), "first POST never reached Stripe")

	var opID uuid.UUID
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT a.id FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" a"+
		" JOIN "+pgx.Identifier{a.schema, "payment_collections"}.Sanitize()+" pc ON pc.merchant_id = a.merchant_id AND pc.action_id = a.id"+
		" WHERE pc.merchant_id = $1 AND pc.invoice_id = $2 AND a.intent_type = 'card_sale'", a.alpha.MerchantID().UUID(), invoice.ID.UUID()).Scan(&opID))

	// Before the settle delay, verification stays unknown and sends nothing.
	beforeSettle, err := runner.VerifyByID(ctx, opID)
	require.NoError(t, err)
	require.Equal(t, intents.StatusUnknownNeedsVerify, beforeSettle.Status)

	// After the settle delay, a clean empty readback arms the resend; gated
	// execution resends under the exact same engine:<op> key and settles.
	a.clock.Advance(intents.LostSubmissionSettle)
	armed, err := runner.VerifyByID(ctx, opID)
	require.NoError(t, err)
	require.Equal(t, intents.StatusFailedRetryable, armed.Status, "empty readback after settle delay must arm resend")

	settled, err := runner.ExecuteNowByID(ctx, opID)
	require.NoError(t, err)
	require.Equal(t, intents.StatusSucceeded, settled.Status)

	keysMu.Lock()
	keys := append([]string(nil), seenKeys...)
	keysMu.Unlock()
	require.Len(t, keys, 2, "initial lost POST plus one same-key resend")
	require.Equal(t, "engine:"+opID.String(), keys[0])
	require.Equal(t, keys[0], keys[1], "resend must reuse the exact engine:<op> idempotency key")
	require.Len(t, p.effects(t), 1, "one PaymentIntent charge at Stripe")

	paid, err := a.alpha.Invoices().Get(t.Context(), invoice.ID)
	require.NoError(t, err)
	require.Equal(t, billing.InvoicePaid, paid.Status)
	require.NotNil(t, paid.Payment.PaymentID)

	// Part 2: past Stripe's 24h idempotency window, no resend occurs and
	// operator --not-executed cleanly releases the invoice so it is payable again.
	p.core.ClearIntercepts()
	p.core.Intercept(stripePaymentIntentPosts, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Request:    r,
			Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"api_error","message":"lost before reaching Stripe"}}`)),
		}, nil
	})
	invoice2, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: customer, Lines: input.Lines}, openrails.WithIdempotencyKey("p4-sale-expired-inv"))
	require.NoError(t, err)
	token2 := p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
	pay2 := billing.PayParams{Payment: billing.PaymentParams{Token: token2}, ExpectedTotal: decUSD(30_000_000)}
	status, raw = a.request(t, http.MethodPost, "/v1/me/invoices/"+invoice2.ID.String()+"/pay", a.aliceToken, pay2, map[string]string{"Idempotency-Key": "p4-sale-expired-pay"})
	require.Equal(t, http.StatusOK, status, string(raw))

	var opID2 uuid.UUID
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT a.id FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" a"+
		" JOIN "+pgx.Identifier{a.schema, "payment_collections"}.Sanitize()+" pc ON pc.merchant_id = a.merchant_id AND pc.action_id = a.id"+
		" WHERE pc.merchant_id = $1 AND pc.invoice_id = $2 AND a.intent_type = 'card_sale'", a.alpha.MerchantID().UUID(), invoice2.ID.UUID()).Scan(&opID2))

	// Inside the 24h window, --not-executed is refused (automatic resend owns it).
	p.core.ClearIntercepts()
	_, err = runner.Resolve(ctx, opID2, intents.Resolution{NotExecuted: true, Actor: "operator", Reason: "Too early"})
	require.ErrorIs(t, err, intents.ErrResolutionRejected)

	// Past the 24h window, verification never resends; operator --not-executed
	// releases the invoice cleanly.
	a.clock.Advance(25 * time.Hour)
	ageSubmission(t, a.world, opID2, 25*time.Hour)
	pastWindow, err := runner.VerifyByID(ctx, opID2)
	require.NoError(t, err)
	require.Equal(t, intents.StatusUnknownNeedsVerify, pastWindow.Status, "never resend past Stripe's 24h idempotency window")
	require.Len(t, p.effects(t), 1, "still only the first invoice's charge at Stripe")

	released, err := runner.Resolve(ctx, opID2, intents.Resolution{NotExecuted: true, Actor: "operator", Reason: "Verified no PaymentIntent in Stripe past 24h"})
	require.NoError(t, err)
	require.Equal(t, intents.StatusFailedTerminal, released.Status)

	reopened, err := a.alpha.Invoices().Get(t.Context(), invoice2.ID)
	require.NoError(t, err)
	require.Equal(t, billing.InvoiceOpen, reopened.Status)
	require.Equal(t, billing.PaymentIntentRequiresPaymentMethod, reopened.Payment.Status)

	token3 := p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
	status, raw = a.request(t, http.MethodPost, "/v1/me/invoices/"+invoice2.ID.String()+"/pay", a.aliceToken,
		billing.PayParams{Payment: billing.PaymentParams{Token: token3}, ExpectedTotal: decUSD(30_000_000)},
		map[string]string{"Idempotency-Key": "p4-sale-repay"})
	require.Equal(t, http.StatusOK, status, string(raw))
	var paid2 billing.Invoice
	require.NoError(t, json.Unmarshal(raw, &paid2))
	require.Equal(t, billing.InvoicePaid, paid2.Status)
	require.Len(t, p.effects(t), 2)
}

// A Stripe engine upgrade (initial_membership) whose initial POST never reached
// Stripe resends inside the 24h window with the exact same engine:<op> key and
// completes. Past the 24h window it never resends, and operator --not-executed
// cleanly releases the live tier-change index so the subscription can upgrade
// or renew again. A stale claim's nonexecution proof never closes a newer resend.
func stripeUpgradeLostPostResends(t *testing.T) {
	a, p, sub := purchasedMembership(t)
	runner := internalengine.Graph(a.engine).Runtime.IntentRunner()
	ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
	higher := upgradePrice(t, a, sub)
	a.clock.Advance(12 * time.Hour)

	var keysMu sync.Mutex
	var seenKeys []string
	var drops atomic.Int32
	p.core.Intercept(stripePaymentIntentPosts, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
		keysMu.Lock()
		seenKeys = append(seenKeys, r.Header.Get("Idempotency-Key"))
		keysMu.Unlock()
		if drops.Add(1) == 1 {
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Request:    r,
				Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"api_error","message":"lost upgrade POST"}}`)),
			}, nil
		}
		return serve(), nil
	})

	path := "/v1/me/subscriptions/" + sub.ID.String()
	status, raw := a.request(t, http.MethodPost, path+"/change", a.aliceToken, map[string]any{"price_id": higher.ID}, map[string]string{"Idempotency-Key": "p4-upgrade-resend"})
	require.Equal(t, http.StatusAccepted, status, string(raw))
	require.Len(t, p.effects(t), 1, "only the initial enrollment charge exists at Stripe")

	opID := subscriptionOperation(t, a.world, "initial_membership", sub.ID)
	unknown, err := runner.Store.Get(ctx, opID)
	require.NoError(t, err)
	require.Equal(t, intents.StatusUnknownNeedsVerify, unknown.Status)
	require.NotNil(t, unknown.PspID)
	require.Equal(t, intents.InitialMembershipOperationID(a.alpha.MerchantID().UUID(), *unknown.PspID, sub.CustomerID.UUID(), unknown.IdempotencyKey), opID,
		"initial_membership operation ID must be obligation-derived across copies")

	a.clock.Advance(intents.LostSubmissionSettle)
	armed, err := runner.VerifyByID(ctx, opID)
	require.NoError(t, err)
	require.Equal(t, intents.StatusFailedRetryable, armed.Status, "empty readback after settle delay must arm upgrade resend")

	settled, err := runner.ExecuteNowByID(ctx, opID)
	require.NoError(t, err)
	require.Equal(t, intents.StatusSucceeded, settled.Status)

	keysMu.Lock()
	keys := append([]string(nil), seenKeys...)
	keysMu.Unlock()
	require.Len(t, keys, 2, "initial lost POST plus one same-key resend")
	require.Equal(t, "engine:"+opID.String(), keys[0])
	require.Equal(t, keys[0], keys[1], "upgrade resend must reuse the exact engine:<op> idempotency key")
	require.Len(t, p.effects(t), 2, "initial enrollment plus one upgrade charge")

	upgraded, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
	require.NoError(t, err)
	require.Equal(t, higher.ID, *upgraded.PriceID)

	// Part 2: past 24h window, no resend occurs and operator --not-executed
	// releases the live tier-change index so a subsequent upgrade succeeds.
	topProduct, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
		Key: "membership-top", DisplayName: "Top", TierGroup: ptr("membership-level"), TierRank: 3, Entitlements: []string{"membership:top"},
	})
	require.NoError(t, err)
	topPrice, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
		ProductID: topProduct.ID, Key: "membership-top-day", Currency: "USD", Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(40_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)},
	})
	require.NoError(t, err)

	p.core.ClearIntercepts()
	p.core.Intercept(stripePaymentIntentPosts, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Request:    r,
			Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"api_error","message":"lost upgrade POST 2"}}`)),
		}, nil
	})
	status, raw = a.request(t, http.MethodPost, path+"/change", a.aliceToken, map[string]any{"price_id": topPrice.ID}, map[string]string{"Idempotency-Key": "p4-upgrade-expired"})
	require.Equal(t, http.StatusAccepted, status, string(raw))
	opID2 := subscriptionOperation(t, a.world, "initial_membership", sub.ID)
	require.NotEqual(t, opID, opID2)

	// Inside the 24h window, --not-executed is refused.
	p.core.ClearIntercepts()
	_, err = runner.Resolve(ctx, opID2, intents.Resolution{NotExecuted: true, Actor: "operator", Reason: "Too early"})
	require.ErrorIs(t, err, intents.ErrResolutionRejected)

	// Stale-claim fencing: arm resend 1, let claim A fence the resend and
	// lapse, then take claim B. Claim A's stale nonexecution proof must be
	// refused and never close claim B's live operation.
	a.clock.Advance(intents.LostSubmissionSettle)
	armed2, err := runner.VerifyByID(ctx, opID2)
	require.NoError(t, err)
	require.Equal(t, intents.StatusFailedRetryable, armed2.Status)
	staleA, ok, err := runner.Store.ClaimNowByID(ctx, opID2, a.clock.Now(), intents.DefaultLease)
	require.NoError(t, err)
	require.True(t, ok)
	proofA, fencedA, err := runner.Store.BeginLostInitialMembershipResend(ctx, staleA, 1, a.clock.Now())
	require.NoError(t, err)
	require.True(t, fencedA)
	lapseLease(t, a.world, opID2)
	_, err = runner.Store.PrepareDispatch(ctx, opID2, a.clock.Now())
	require.NoError(t, err)
	claimB, ok, err := runner.Store.ClaimUnknownByID(ctx, opID2, intents.DefaultLease)
	require.NoError(t, err)
	require.True(t, ok)
	require.Greater(t, claimB.ClaimToken, staleA.ClaimToken)
	require.Error(t, runner.Store.RetainInitialMembershipNonexecution(ctx, staleA, proofA), "stale resend fence proof must not close a newer claim")
	releasedB, err := runner.Store.ReleaseUnknownClaim(ctx, claimB)
	require.NoError(t, err)
	require.True(t, releasedB)

	// Advance past 24h window: Verify stays unknown (no resend), and while
	// unresolved the live tier-change index blocks the due renewal. Then
	// --not-executed closes the upgrade cleanly, unblocking both renewal and
	// a subsequent upgrade.
	a.clock.Advance(25 * time.Hour)
	ageSubmission(t, a.world, opID2, 25*time.Hour)
	pastWindow, err := runner.VerifyByID(ctx, opID2)
	require.NoError(t, err)
	require.Equal(t, intents.StatusUnknownNeedsVerify, pastWindow.Status)
	require.Len(t, p.effects(t), 2, "no resend past 24h")

	rt := internalengine.Graph(a.engine).Runtime
	_, err = rt.Collector.AdmitDueSubscriptionCollection(ctx, sub.ID.UUID(), a.clock.Now())
	require.Error(t, err, "unresolved upgrade holds the live tier-change index and blocks renewal")

	released, err := runner.Resolve(ctx, opID2, intents.Resolution{NotExecuted: true, Actor: "operator", Reason: "Verified no PaymentIntent in Stripe past 24h"})
	require.NoError(t, err)
	require.Equal(t, intents.StatusFailedTerminal, released.Status)

	// Releasing opID2 unblocks the due renewal first.
	renewal, err := rt.Collector.AdmitDueSubscriptionCollection(ctx, sub.ID.UUID(), a.clock.Now())
	require.NoError(t, err)
	renewal, err = runner.ExecuteNowByID(ctx, renewal.ID)
	require.NoError(t, err)
	require.Equal(t, intents.StatusSucceeded, renewal.Status)

	// Subscription can now be upgraded cleanly under a new key (index released).
	status, raw = a.request(t, http.MethodPost, path+"/change", a.aliceToken, map[string]any{"price_id": topPrice.ID}, map[string]string{"Idempotency-Key": "p4-upgrade-retry"})
	require.Equal(t, http.StatusOK, status, string(raw))
	finalSub, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
	require.NoError(t, err)
	require.Equal(t, topPrice.ID, *finalSub.PriceID)
	require.Len(t, p.effects(t), 4)
}

// Replica E1 runs a card sale whose provider answer is lost (unknown_needs_verify)
// and pauses right before afterCardCharge writes SetInvoicePending /
// SetCheckoutPaymentPending. Meanwhile replica E2 verifies the decline at Stripe
// and transitions the invoice / checkout session back to requires_payment_method.
// When E1 resumes, its stale pending write must match 0 rows and never overwrite
// the concurrent decline back to processing.
func concurrentDeclineNotOverwrittenPending(t *testing.T) {
	a, p := newPaymentWorld(t)
	input := saleInput(t, a, p)
	customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
	runner := internalengine.Graph(a.engine).Runtime.IntentRunner()
	ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())

	// Subcase 1: Invoice (SetInvoicePending)
	{
		invoice, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: customer, Lines: input.Lines}, openrails.WithIdempotencyKey("p5-invoice"))
		require.NoError(t, err)

		p.core.SetDecline("4242", "generic_decline")
		var lostOnce atomic.Int32
		p.core.Intercept(stripePaymentIntentPosts, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			resp := serve()
			if lostOnce.Add(1) == 1 {
				_ = resp.Body.Close()
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Request:    r,
					Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"api_error","message":"reply lost after decline"}}`)),
				}, nil
			}
			return resp, nil
		})

		arrived, release := make(chan struct{}), make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(release) })
		t.Cleanup(releaseOnce)
		var paused sync.Once
		removeFP := failpoint.Set(func(_ context.Context, site failpoint.Site) error {
			if site.Point == failpoint.BeforePending && site.Kind == "card_sale" {
				paused.Do(func() { close(arrived); <-release })
			}
			return nil
		})

		token := p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242", Decline: "insufficient_funds"})
		pay := billing.PayParams{Payment: billing.PaymentParams{Token: token}, ExpectedTotal: decUSD(30_000_000)}
		payDone := make(chan int, 1)
		go func() {
			status, _, _ := a.do(context.WithoutCancel(t.Context()), http.MethodPost, "/v1/me/invoices/"+invoice.ID.String()+"/pay", a.aliceToken, pay, map[string]string{"Idempotency-Key": "p5-invoice-pay-1"})
			payDone <- status
		}()

		select {
		case <-arrived:
		case <-time.After(15 * time.Second):
			t.Fatal("E1 never reached BeforePending on invoice")
		}
		removeFP()
		p.core.ClearIntercepts()

		// E2 verifies the declined PaymentIntent and cancels/completes it.
		var opID uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT a.id FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" a"+
			" JOIN "+pgx.Identifier{a.schema, "payment_collections"}.Sanitize()+" pc ON pc.merchant_id = a.merchant_id AND pc.action_id = a.id"+
			" WHERE pc.merchant_id = $1 AND pc.invoice_id = $2 AND a.intent_type = 'card_sale'", a.alpha.MerchantID().UUID(), invoice.ID.UUID()).Scan(&opID))
		v, err := runner.VerifyByID(ctx, opID)
		require.NoError(t, err)
		require.Equal(t, intents.StatusFailedRetryable, v.Status)
		runToEnd(t, a.world, opID, intents.StatusFailedTerminal)

		declinedInv, err := a.alpha.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceOpen, declinedInv.Status)
		require.Equal(t, billing.PaymentIntentRequiresPaymentMethod, declinedInv.Payment.Status)

		// Release E1: its stale SetInvoicePending must not overwrite the decline.
		releaseOnce()
		select {
		case status := <-payDone:
			require.Equal(t, http.StatusOK, status)
		case <-time.After(15 * time.Second):
			t.Fatal("E1 invoice pay never finished")
		}

		afterInv, err := a.alpha.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoiceOpen, afterInv.Status)
		require.Equal(t, billing.PaymentIntentRequiresPaymentMethod, afterInv.Payment.Status, "stale afterCardCharge must not overwrite a concurrent decline back to processing")

		// Customer can pay the invoice again immediately and succeed.
		p.core.SetDecline("4242", "")
		tokenOK := p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
		status, raw := a.request(t, http.MethodPost, "/v1/me/invoices/"+invoice.ID.String()+"/pay", a.aliceToken,
			billing.PayParams{Payment: billing.PaymentParams{Token: tokenOK}, ExpectedTotal: decUSD(30_000_000)},
			map[string]string{"Idempotency-Key": "p5-invoice-pay-2"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var paidInv billing.Invoice
		require.NoError(t, json.Unmarshal(raw, &paidInv))
		require.Equal(t, billing.InvoicePaid, paidInv.Status)
	}

	// Subcase 2: Checkout session (SetCheckoutPaymentPending)
	{
		session, err := a.alpha.Checkouts().Create(t.Context(), billing.CreateCheckoutSessionParams{CustomerID: customer, Lines: input.Lines}, openrails.WithIdempotencyKey("p5-checkout"))
		require.NoError(t, err)

		p.core.SetDecline("4242", "generic_decline")
		var lostOnce atomic.Int32
		p.core.Intercept(stripePaymentIntentPosts, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			resp := serve()
			if lostOnce.Add(1) == 1 {
				_ = resp.Body.Close()
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Request:    r,
					Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"api_error","message":"reply lost after decline"}}`)),
				}, nil
			}
			return resp, nil
		})

		arrived, release := make(chan struct{}), make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(release) })
		t.Cleanup(releaseOnce)
		var paused sync.Once
		removeFP := failpoint.Set(func(_ context.Context, site failpoint.Site) error {
			if site.Point == failpoint.BeforePending && site.Kind == "card_sale" {
				paused.Do(func() { close(arrived); <-release })
			}
			return nil
		})

		token := p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242", Decline: "insufficient_funds"})
		pay := billing.PayParams{Payment: billing.PaymentParams{Token: token}, ExpectedTotal: decUSD(30_000_000)}
		payDone := make(chan int, 1)
		go func() {
			status, _, _ := a.do(context.WithoutCancel(t.Context()), http.MethodPost, checkoutPath(*session)+"/pay", a.aliceToken, pay, map[string]string{"Idempotency-Key": "p5-checkout-pay-1"})
			payDone <- status
		}()

		select {
		case <-arrived:
		case <-time.After(15 * time.Second):
			t.Fatal("E1 never reached BeforePending on checkout")
		}
		removeFP()
		p.core.ClearIntercepts()

		var opID uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT a.id FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" a"+
			" JOIN "+pgx.Identifier{a.schema, "payment_collections"}.Sanitize()+" pc ON pc.merchant_id = a.merchant_id AND pc.action_id = a.id"+
			" WHERE pc.merchant_id = $1 AND pc.checkout_session_id = $2 AND a.intent_type = 'card_sale'", a.alpha.MerchantID().UUID(), session.ID.UUID()).Scan(&opID))
		v, err := runner.VerifyByID(ctx, opID)
		require.NoError(t, err)
		require.Equal(t, intents.StatusFailedRetryable, v.Status)
		runToEnd(t, a.world, opID, intents.StatusFailedTerminal)

		declinedSession, err := a.alpha.Checkouts().Get(t.Context(), session.ID)
		require.NoError(t, err)
		require.Equal(t, billing.CheckoutSessionOpen, declinedSession.Status)
		require.Equal(t, billing.PaymentIntentRequiresPaymentMethod, declinedSession.Payment.Status)

		releaseOnce()
		select {
		case status := <-payDone:
			require.Equal(t, http.StatusOK, status)
		case <-time.After(15 * time.Second):
			t.Fatal("E1 checkout pay never finished")
		}

		afterSession, err := a.alpha.Checkouts().Get(t.Context(), session.ID)
		require.NoError(t, err)
		require.Equal(t, billing.CheckoutSessionOpen, afterSession.Status)
		require.Equal(t, billing.PaymentIntentRequiresPaymentMethod, afterSession.Payment.Status, "stale afterCardCharge must not overwrite a concurrent checkout decline back to processing")

		p.core.SetDecline("4242", "")
		tokenOK := p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
		status, raw := a.request(t, http.MethodPost, checkoutPath(*session)+"/pay", a.aliceToken,
			billing.PayParams{Payment: billing.PaymentParams{Token: tokenOK}, ExpectedTotal: decUSD(30_000_000)},
			map[string]string{"Idempotency-Key": "p5-checkout-pay-2"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Equal(t, billing.CheckoutSessionComplete, readCheckout(t, raw).Status)
	}
}

// The NMI transactions watermark advances monotonically (GREATEST) so a slower
// concurrent read never regresses it, and refuses a watermark skewed beyond the
// future tolerance so healthy replicas never silently skip a span.
func nmiTransactionsWatermarkGuard(t *testing.T) {
	a, _ := newNMIWorld(t)
	mid := a.alpha.MerchantID()
	psp := onlyPSP(t, a.alpha).UUID()
	verifier := worldVerifier(a.world)
	rt := internalengine.Graph(a.engine).Runtime
	mctx := merchant.WithID(t.Context(), mid)

	require.NoError(t, verifier.ReadNewTransactions(t.Context(), mid, psp))
	var firstMark time.Time
	require.NoError(t, rt.DB.RunInMerchantConn(mctx, func(ctx context.Context) error {
		var marked bool
		var err error
		firstMark, marked, err = reconcile.TransactionsMarkOf(ctx, rt.DB.Gen(ctx), mid.UUID(), psp)
		require.True(t, marked)
		return err
	}))

	a.clock.Advance(2 * time.Hour)
	require.NoError(t, verifier.ReadNewTransactions(t.Context(), mid, psp))
	var advancedMark time.Time
	require.NoError(t, rt.DB.RunInMerchantConn(mctx, func(ctx context.Context) error {
		var marked bool
		var err error
		advancedMark, marked, err = reconcile.TransactionsMarkOf(ctx, rt.DB.Gen(ctx), mid.UUID(), psp)
		require.True(t, marked)
		return err
	}))
	require.True(t, advancedMark.After(firstMark))

	// A stale upsert with an earlier timestamp must not move the watermark back.
	rows := int32(99)
	require.NoError(t, rt.DB.RunInMerchantConn(mctx, func(ctx context.Context) error {
		return rt.DB.Gen(ctx).UpsertPSPTransactionsMark(ctx, gen.UpsertPSPTransactionsMarkParams{
			MerchantID: mid.UUID(), PspID: psp, WatermarkAt: firstMark, RowsRead: &rows,
		})
	}))
	require.NoError(t, rt.DB.RunInMerchantConn(mctx, func(ctx context.Context) error {
		got, marked, err := reconcile.TransactionsMarkOf(ctx, rt.DB.Gen(ctx), mid.UUID(), psp)
		require.NoError(t, err)
		require.True(t, marked)
		sameInstant(t, advancedMark, got)
		return nil
	}))

	// A watermark skewed into the future past the tolerance is refused loudly.
	futureMark := a.clock.Now().Truncate(time.Second).Add(30 * time.Minute)
	require.NoError(t, rt.DB.RunInMerchantConn(mctx, func(ctx context.Context) error {
		return rt.DB.Gen(ctx).UpsertPSPTransactionsMark(ctx, gen.UpsertPSPTransactionsMarkParams{
			MerchantID: mid.UUID(), PspID: psp, WatermarkAt: futureMark,
		})
	}))
	err := verifier.ReadNewTransactions(t.Context(), mid, psp)
	require.Error(t, err)
	require.Contains(t, err.Error(), "future-dated transactions watermark")
}
