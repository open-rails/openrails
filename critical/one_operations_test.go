//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/stripemock"
)

// One operations table: a collection is the provider operation that pays an
// invoice or checkout session, written before it is tried; each PSP answer is
// its payment attempt, and money that moved its payment.

const (
	liveCollection       = "status = 'requires_action'"
	liveActionCollection = "collection_bound_at IS NOT NULL AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable')"
)

// collectionRow is a payable's collection as payment_collections or bound actions holds it.
type collectionRow struct {
	ID         uuid.UUID
	Type       string
	Status     string
	CustomerID *uuid.UUID
	Amount     *int64
	PaymentID  *uuid.UUID
}

// collectionsOf are the interactive collections naming payable (invoice_id or
// checkout_session_id), oldest first.
func collectionsOf(t *testing.T, w *world, column string, payable uuid.UUID) []collectionRow {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), "SELECT id, collection_type, status, customer_id, amount, payment_id FROM "+pgx.Identifier{w.schema, "payment_collections"}.Sanitize()+
		" WHERE merchant_id = $1 AND "+pgx.Identifier{column}.Sanitize()+" = $2 ORDER BY created_at, id", w.alpha.MerchantID().UUID(), payable)
	require.NoError(t, err)
	defer rows.Close()
	var out []collectionRow
	for rows.Next() {
		var c collectionRow
		require.NoError(t, rows.Scan(&c.ID, &c.Type, &c.Status, &c.CustomerID, &c.Amount, &c.PaymentID))
		out = append(out, c)
	}
	require.NoError(t, rows.Err())
	return out
}

// actionCollectionsOf are the bound direct charge actions naming payable
// (invoice_id or checkout_session_id), oldest first.
func actionCollectionsOf(t *testing.T, w *world, column string, payable uuid.UUID) []collectionRow {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), "SELECT id, intent_type, status, customer_id, amount, payment_id FROM "+pgx.Identifier{w.schema, "actions"}.Sanitize()+
		" WHERE merchant_id = $1 AND "+pgx.Identifier{column}.Sanitize()+" = $2 AND collection_bound_at IS NOT NULL ORDER BY created_at, id", w.alpha.MerchantID().UUID(), payable)
	require.NoError(t, err)
	defer rows.Close()
	var out []collectionRow
	for rows.Next() {
		var c collectionRow
		require.NoError(t, rows.Scan(&c.ID, &c.Type, &c.Status, &c.CustomerID, &c.Amount, &c.PaymentID))
		out = append(out, c)
	}
	require.NoError(t, rows.Err())
	return out
}

// runToEnd drives one operation through the engine's own runner, as its
// River job would, until it reaches want: a verification while it waits on
// its outcome, an execution while it waits to retry.
func runToEnd(t *testing.T, w *world, id uuid.UUID, want string) {
	t.Helper()
	runner := internalengine.Graph(w.engine).Runtime.IntentRunner()
	ctx := merchant.WithID(t.Context(), w.alpha.MerchantID())
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		var status string
		var reason *string
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT status, last_failure_reason FROM "+pgx.Identifier{w.schema, "actions"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
			w.alpha.MerchantID().UUID(), id).Scan(&status, &reason))
		if status == want {
			return
		}
		if time.Now().After(deadline) {
			why := ""
			if reason != nil {
				why = *reason
			}
			t.Fatalf("operation %s never reached %s: it is %s (%s)", id, want, status, why)
		}
		switch status {
		case "unknown_needs_verify":
			_, _ = runner.VerifyByID(ctx, id)
		case "failed_retryable", "pending":
			_, _ = runner.ExecuteNowByID(ctx, id)
		}
	}
}

func wireErrorCode(t *testing.T, raw []byte) billing.ErrorCode {
	t.Helper()
	var body struct {
		Error billing.ErrorDetails `json:"error"`
	}
	require.NoError(t, json.Unmarshal(raw, &body), string(raw))
	return body.Error.Code
}

func TestOneOperationsTable(t *testing.T) {
	t.Run("OR-J10-S08/two-tabs-paying-one-invoice-hold-one-live-collection", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		input := saleInput(t, a, p)
		invoice, err := a.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: customerOf(a.alice), Lines: input.Lines}, openrails.WithIdempotencyKey("two-tabs"))
		require.NoError(t, err)
		path := "/v1/me/invoices/" + invoice.ID.String() + "/pay"
		tabs := map[string]billing.PayParams{}
		for _, key := range []string{"tab-one", "tab-two"} {
			tabs[key] = billing.PayParams{Payment: billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}, ExpectedTotal: invoice.Total, Reusable: ptr(true)}
		}
		gate := &wireGate{arrived: make(chan struct{}), release: make(chan struct{})}
		p.mu.Lock()
		p.responseGate = gate
		p.mu.Unlock()
		defer gate.unblock()
		type answer struct {
			key    string
			status int
			raw    []byte
			err    error
		}
		answers := make(chan answer, 2)
		for key, body := range tabs {
			go func() {
				status, raw, err := a.do(context.WithoutCancel(t.Context()), http.MethodPost, path, a.aliceToken, body, map[string]string{"Idempotency-Key": key})
				answers <- answer{key, status, raw, err}
			}()
		}
		select {
		case <-gate.arrived:
		case <-time.After(10 * time.Second):
			t.Fatal("no tab's sale reached the held provider response")
		}

		// Both tabs raced through the payable's lock: one tab's sale is held
		// at the provider and the other was refused while it runs.
		var refused answer
		select {
		case refused = <-answers:
		case <-time.After(10 * time.Second):
			t.Fatal("the second tab was not answered while the first ran")
		}
		require.NoError(t, refused.err)
		require.Equal(t, http.StatusConflict, refused.status, string(refused.raw))
		require.Equal(t, billing.CodePaymentInProgress, wireErrorCode(t, refused.raw))
		winner := "tab-one"
		if refused.key == winner {
			winner = "tab-two"
		}

		// The winning tab's sale is the invoice's one live collection action,
		// written before its provider call; the refused tab wrote none.
		live := actionCollectionsOf(t, a.world, "invoice_id", invoice.ID.UUID())
		require.Len(t, live, 1)
		require.Equal(t, "card_sale", live[0].Type)
		require.Contains(t, []string{"pending", "in_flight", "unknown_needs_verify", "failed_retryable"}, live[0].Status)
		require.Equal(t, customerOf(a.alice).UUID(), *live[0].CustomerID)
		require.EqualValues(t, parseUSD(t, invoice.Total), *live[0].Amount)

		// The lock is the schema's: a second live collection action of the
		// invoice is refused however it is written.
		var psp uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT psp_id FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), live[0].ID).Scan(&psp))
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
			" (merchant_id, rail, intent_type, idempotency_key, status, next_attempt_at, origin, psp_id, customer_id, invoice_id, amount, currency, collection_bound_at)"+
			" VALUES ($1, 'stripe', 'card_sale', 'dup-live-lock-test', 'in_flight', now(), 'user', $2, $3, $4, $5, 'USD', now())",
			a.alpha.MerchantID().UUID(), psp, customerOf(a.alice).UUID(), invoice.ID.UUID(), parseUSD(t, invoice.Total))
		var pgErr *pgconn.PgError
		require.True(t, errors.As(err, &pgErr), "a second live collection is refused: %v", err)
		require.Equal(t, "23505", pgErr.Code)
		require.Equal(t, "actions_invoice_collection_live_key", pgErr.ConstraintName)

		gate.unblock()
		var paid answer
		select {
		case paid = <-answers:
		case <-time.After(20 * time.Second):
			t.Fatal("the winning tab was not answered")
		}
		require.Equal(t, winner, paid.key)
		require.NoError(t, paid.err)
		require.Equal(t, http.StatusOK, paid.status, string(paid.raw))
		var completed billing.Invoice
		require.NoError(t, json.Unmarshal(paid.raw, &completed))
		require.Equal(t, billing.InvoicePaid, completed.Status)

		// The winning tab's replay joins its collection: no second debit.
		status, raw := a.request(t, http.MethodPost, path, a.aliceToken, tabs[winner], map[string]string{"Idempotency-Key": winner})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Len(t, p.effects(t), 1, "one debit across both tabs and the replay")
		done := actionCollectionsOf(t, a.world, "invoice_id", invoice.ID.UUID())
		require.Len(t, done, 1)
		require.Equal(t, "succeeded", done[0].Status)
		require.Equal(t, completed.Payment.PaymentID.UUID(), *done[0].PaymentID, "the collection names the payment it became")
		require.Zero(t, recoveryCount(t, a.world, "actions", "invoice_id = $2 AND "+liveActionCollection, invoice.ID.UUID()))
	})

	t.Run("OR-J08-S99/a-conflicting-checkout-waits-for-a-live-collection-and-goes-ahead-once-it-ends", func(t *testing.T) {
		a, p := ownershipWorld(t)
		_, price := soleProduct(t, a, "one-at-a-time", amount("5 USD"), nil, nil)
		phone := newCheckout(t, a, "phone", price)
		startHosted(t, a, phone, "phone-pay")
		require.Equal(t, 1, recoveryCount(t, a.world, "payment_collections", "checkout_session_id = $2 AND collection_type = 'stripe_checkout' AND status = 'requires_action' AND expires_at IS NOT NULL", phone.ID.UUID()),
			"the phone's hosted page is its collection, waiting on the customer")

		// While the phone's collection is live the laptop waits.
		laptop := newCheckout(t, a, "laptop", price)
		owner, hint := heldBy(t)(a.request(t, http.MethodPost, checkoutPath(laptop)+"/pay", a.aliceToken, cardPayment(p, parseUSD(t, laptop.Total)), map[string]string{"Idempotency-Key": "laptop-early"}))
		require.Equal(t, phone.ID.String(), owner)
		require.Equal(t, "resume", hint)
		require.Empty(t, collectionsOf(t, a.world, "checkout_session_id", laptop.ID.UUID()), "a refused payment writes no collection")

		// The phone gives up: its page closes, and the laptop goes ahead at once.
		status, raw := a.request(t, http.MethodPost, checkoutPath(phone)+"/expire", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		closed := collectionsOf(t, a.world, "checkout_session_id", phone.ID.UUID())
		require.Len(t, closed, 1)
		require.Equal(t, "expired", closed[0].Status)
		status, raw = a.request(t, http.MethodPost, checkoutPath(laptop)+"/pay", a.aliceToken, cardPayment(p, parseUSD(t, laptop.Total)), map[string]string{"Idempotency-Key": "laptop-after"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Equal(t, billing.CheckoutSessionComplete, readCheckout(t, raw).Status)

		// A collection that stalls holds another device back for the
		// in-progress window only.
		_, other := soleProduct(t, a, "stalled-first", amount("3 USD"), nil, nil)
		stalled := newCheckout(t, a, "stalled", other)
		startHosted(t, a, stalled, "stalled-pay")
		waiting := newCheckout(t, a, "waiting", other)
		owner, _ = heldBy(t)(a.request(t, http.MethodPost, checkoutPath(waiting)+"/pay", a.aliceToken, cardPayment(p, parseUSD(t, waiting.Total)), map[string]string{"Idempotency-Key": "waiting-early"}))
		require.Equal(t, stalled.ID.String(), owner)
		a.clock.Advance(16 * time.Minute)
		status, raw = a.request(t, http.MethodPost, checkoutPath(waiting)+"/pay", a.aliceToken, cardPayment(p, parseUSD(t, waiting.Total)), map[string]string{"Idempotency-Key": "waiting-later"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Equal(t, billing.CheckoutSessionComplete, readCheckout(t, raw).Status)
		require.Equal(t, 1, recoveryCount(t, a.world, "payment_collections", "checkout_session_id = $2 AND "+liveCollection, stalled.ID.UUID()),
			"the stalled page is still live; it only stopped holding the customer back")
	})

	t.Run("OR-J09-S86/a-3ds-payment-waits-on-the-customer-as-one-collection-then-completes", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		input := saleInput(t, a, p)
		p.core.SetDecline("4242", "auth")
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "challenged-collection"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		waiting := readCheckout(t, raw)
		require.Equal(t, billing.PaymentIntentRequiresAction, waiting.Payment.Status)

		// One bound sale action, run and verified by the runner while the
		// customer authenticates; its customer and terms are the session's.
		ops := actionCollectionsOf(t, a.world, "checkout_session_id", waiting.ID.UUID())
		require.Len(t, ops, 1)
		require.Equal(t, "card_sale", ops[0].Type)
		require.Contains(t, []string{"in_flight", "unknown_needs_verify"}, ops[0].Status)
		require.EqualValues(t, parseUSD(t, waiting.Total), *ops[0].Amount)
		require.Nil(t, ops[0].PaymentID)
		read := func() billing.PaymentIntent {
			t.Helper()
			status, raw := a.request(t, http.MethodGet, "/v1/me/checkout-sessions/"+waiting.ID.String()+"/payment-intent?idempotency_key=challenged-collection", a.aliceToken, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			var c billing.PaymentIntent
			require.NoError(t, json.Unmarshal(raw, &c))
			return c
		}
		pending := read()
		require.Equal(t, ops[0].ID, pending.ID.UUID(), "the receipt is the operation")
		require.Equal(t, billing.PaymentIntentRequiresAction, pending.Status)
		require.Nil(t, pending.PaymentID)

		require.NotNil(t, waiting.Payment.NextAction)
		intent, _, ok := strings.Cut(waiting.Payment.NextAction.Payload["client_secret"], "_secret_")
		require.True(t, ok, "the challenge carries the provider's client capability")
		require.True(t, p.core.Authenticate(intent))
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+waiting.ID.String()+"/confirm", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		completed := readCheckout(t, raw)
		require.Equal(t, billing.CheckoutSessionComplete, completed.Status)
		require.NotNil(t, completed.Payment.PaymentID)

		done := actionCollectionsOf(t, a.world, "checkout_session_id", waiting.ID.UUID())
		require.Len(t, done, 1, "authentication completed the same operation")
		require.Equal(t, ops[0].ID, done[0].ID)
		require.Equal(t, "succeeded", done[0].Status)
		require.Equal(t, completed.Payment.PaymentID.UUID(), *done[0].PaymentID)
		paid := read()
		require.Equal(t, billing.PaymentIntentSucceeded, paid.Status)
		require.Equal(t, completed.Payment.PaymentID, paid.PaymentID)
		require.Equal(t, 1, recoveryCount(t, a.world, "payment_attempts", "action_id = $2 AND outcome = 'approved' AND payment_id = $3", done[0].ID, completed.Payment.PaymentID.UUID()),
			"the approval is the operation's attempt")
		require.Len(t, p.effects(t), 1)
	})

	t.Run("OR-J16-S87/a-declined-renewal-and-its-retry-are-collections-of-one-invoice-with-a-payment-only-on-success", func(t *testing.T) {
		a, p, sub := purchasedMembership(t, 7*24)
		due := *sub.CurrentPeriodEndsAt
		p.core.SetDecline("4242", "insufficient_funds")
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		subscriptionState(t, a, sub.ID, "past_due")
		var renewal uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT id FROM "+pgx.Identifier{a.schema, "invoices"}.Sanitize()+
			" WHERE merchant_id = $1 AND subscription_id = $2 AND origin = 'subscription' AND period_starts_at = $3", a.alpha.MerchantID().UUID(), sub.ID.UUID(), due).Scan(&renewal))
		declined := actionCollectionsOf(t, a.world, "invoice_id", renewal)
		require.Len(t, declined, 1)
		require.Equal(t, "subscription_collection", declined[0].Type)
		require.Equal(t, "failed_terminal", declined[0].Status)
		require.Nil(t, declined[0].PaymentID)
		require.Equal(t, 1, recoveryCount(t, a.world, "payment_attempts", "action_id = $2 AND outcome = 'declined' AND payment_id IS NULL", declined[0].ID),
			"the decline is the operation's attempt")
		require.Zero(t, recoveryCount(t, a.world, "payments", "invoice_id = $2", renewal), "a decline writes no payment")

		p.core.SetDecline("4242", "")
		a.clock.advanceTo(scheduledRenewalRetry(t, a, sub.ID, 1))
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		renewalSettled(t, a, p, sub, due)
		tries := actionCollectionsOf(t, a.world, "invoice_id", renewal)
		require.Len(t, tries, 2, "the retry is the invoice's next collection")
		require.Equal(t, declined[0].ID, tries[0].ID)
		require.Equal(t, "failed_terminal", tries[0].Status)
		require.Nil(t, tries[0].PaymentID)
		require.Equal(t, "subscription_collection", tries[1].Type)
		require.Equal(t, "succeeded", tries[1].Status)
		require.NotNil(t, tries[1].PaymentID)
		require.Equal(t, 1, recoveryCount(t, a.world, "payments", "invoice_id = $2", renewal), "one payment, the retry's")
		require.Equal(t, 1, recoveryCount(t, a.world, "payments", "id = $2 AND invoice_id = $3", *tries[1].PaymentID, renewal))
		require.Equal(t, 1, recoveryCount(t, a.world, "payment_attempts", "action_id = $2 AND outcome = 'approved' AND transaction_id = (SELECT transaction_id FROM "+
			pgx.Identifier{a.schema, "payments"}.Sanitize()+" WHERE id = $3)", tries[1].ID, *tries[1].PaymentID), "the approval is the retry's attempt, of its payment")
		require.Equal(t, 1, recoveryCount(t, a.world, "invoices", "id = $2 AND status = 'paid' AND payment_id = $3 AND collection_action_id = $4", renewal, *tries[1].PaymentID, tries[1].ID))
	})

	t.Run("OR-J29-S79/an-expired-stripe-page-is-deleted-after-90-days-and-a-settled-one-is-kept", func(t *testing.T) {
		a, p := newPaymentWorld(t, func(w *world) { w.cfg.RateLimits.Purchase = &billing.RateLimit{} })
		fleet := quietFleet(t, a.world)
		p.core.SendWebhooksTo(a.server.URL+"/v1/webhooks/stripe/acct_e2e", "whsec_critical_fixture")
		_, abandonedPrice := soleProduct(t, a, "abandoned-page", amount("5 USD"), nil, nil)
		_, paidPrice := soleProduct(t, a, "paid-page", amount("3 USD"), nil, nil)
		abandoned := newCheckout(t, a, "abandoned", abandonedPrice)
		startHosted(t, a, abandoned, "abandoned-pay")
		status, raw := a.request(t, http.MethodPost, checkoutPath(abandoned)+"/expire", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		paid := newCheckout(t, a, "paid", paidPrice)
		page := startHosted(t, a, paid, "paid-pay")
		_, err := p.core.CompleteCheckoutSession(t.Context(), page)
		require.NoError(t, err)
		eventually(t, func() bool {
			current, err := a.alpha.Checkouts().Get(t.Context(), paid.ID)
			return err == nil && current.Status == billing.CheckoutSessionComplete
		}, 20*time.Second, 50*time.Millisecond)
		gone := collectionsOf(t, a.world, "checkout_session_id", abandoned.ID.UUID())
		require.Len(t, gone, 1)
		require.Equal(t, "expired", gone[0].Status)
		kept := collectionsOf(t, a.world, "checkout_session_id", paid.ID.UUID())
		require.Len(t, kept, 1)
		require.Equal(t, "succeeded", kept[0].Status)

		a.clock.Advance(90 * 24 * time.Hour)
		runRegistered(t, fleet, "openrails.cleanup_expired_data", 1)
		require.Len(t, collectionsOf(t, a.world, "checkout_session_id", abandoned.ID.UUID()), 1, "kept 90 days past its expiry")

		a.clock.Advance(2 * 24 * time.Hour)
		runRegistered(t, fleet, "openrails.cleanup_expired_data", 1)
		require.Empty(t, collectionsOf(t, a.world, "checkout_session_id", abandoned.ID.UUID()), "a Stripe page that expired with nothing paid is deleted")
		require.Zero(t, recoveryCount(t, a.world, "checkout_sessions", "id = $2", abandoned.ID.UUID()),
			"its session, left with nothing paid, follows it")
		settled := collectionsOf(t, a.world, "checkout_session_id", paid.ID.UUID())
		require.Len(t, settled, 1, "a settled collection is permanent")
		require.Equal(t, kept[0].ID, settled[0].ID)
		require.NotNil(t, settled[0].PaymentID)
	})

	t.Run("OR-J29-S80/a-ccbill-page-is-kept-past-90-days-and-a-late-sale-on-it-settles", func(t *testing.T) {
		a, _, lines, page := ccbillMembership(t)
		fleet := quietFleet(t, a.world)
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: lines})
		require.Equal(t, http.StatusCreated, status, string(raw))
		session := readCheckout(t, raw)
		status, raw = a.request(t, http.MethodPost, checkoutPath(session)+"/pay", a.aliceToken,
			billing.PayParams{ExpectedTotal: session.Total, Payment: billing.PaymentParams{PSPID: &page, ReturnURL: alphaSite + "/paid"}}, map[string]string{"Idempotency-Key": "old-flexform"})
		require.Equal(t, http.StatusOK, status, string(raw))
		reservation := ccbillReservation(t, raw)
		status, raw = a.request(t, http.MethodPost, checkoutPath(session)+"/expire", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		closed := collectionsOf(t, a.world, "checkout_session_id", session.ID.UUID())
		require.Len(t, closed, 1)
		require.Equal(t, "ccbill_flexform", closed[0].Type)
		require.Equal(t, "expired", closed[0].Status)

		// A FlexForm link never expires: its collection outlives retention.
		a.clock.Advance(92 * 24 * time.Hour)
		runRegistered(t, fleet, "openrails.cleanup_expired_data", 1)
		kept := collectionsOf(t, a.world, "checkout_session_id", session.ID.UUID())
		require.Len(t, kept, 1, "a CCBill page's collection is kept for a sale on its link")
		require.Equal(t, closed[0].ID, kept[0].ID)

		// The customer pays the old link: the sale settles as late money on
		// its collection, not a sale CCBill refuses.
		sale := ccbillLateSale(a, reservation, "0778899001122334491", "0812233445566778891")
		status, body := ccbillNotice(t, a, "NewSaleSuccess", sale)
		require.Equal(t, http.StatusOK, status, body)
		settled := collectionsOf(t, a.world, "checkout_session_id", session.ID.UUID())
		require.Len(t, settled, 1)
		require.Equal(t, "succeeded", settled[0].Status)
		require.NotNil(t, settled[0].PaymentID)
		payment, err := a.alpha.Payments().Get(t.Context(), billing.PaymentID(*settled[0].PaymentID))
		require.NoError(t, err)
		require.Equal(t, "812233445566778891", payment.TransactionID, "its sale, as CCBill numbers it")
		require.Zero(t, recoveryCount(t, a.world, "incidents", "type = $2 AND state = 'open'", incidents.LedgerUnbooked),
			"nothing to refund by hand")
	})

	t.Run("OR-J28-S25/a-paid-stripe-page-that-names-no-collection-raises-a-refund-repair-once", func(t *testing.T) {
		a, p := ownershipWorld(t)
		_, price := soleProduct(t, a, "orphan-page", amount("5 USD"), nil, nil)
		session := newCheckout(t, a, "orphan", price)
		page := startHosted(t, a, session, "orphan-pay")
		// The page's collection is gone (a book restored without it): the
		// paid page names an operation OpenRails does not hold.
		_, err := a.pool.Exec(t.Context(), "DELETE FROM "+pgx.Identifier{a.schema, "payment_collections"}.Sanitize()+" WHERE merchant_id = $1 AND checkout_session_id = $2",
			a.alpha.MerchantID().UUID(), session.ID.UUID())
		require.NoError(t, err)
		event, err := p.core.CompleteCheckoutSession(t.Context(), page)
		require.NoError(t, err)
		repairs := func() int {
			return recoveryCount(t, a.world, "incident_items", "type = $2 AND body::text LIKE '%' || $3::text || '%'", incidents.LedgerUnbooked, "stripe_checkout_unhonored")
		}
		eventually(t, func() bool { return repairs() == 1 }, 20*time.Second, 50*time.Millisecond, "the paid page asks for a refund by hand")
		current, err := a.alpha.Checkouts().Get(t.Context(), session.ID)
		require.NoError(t, err)
		require.Nil(t, current.Payment.PaymentID, "nothing is granted for it")
		require.NoError(t, p.core.Redeliver(t.Context(), event))
		holds(t, func() bool { return repairs() == 1 }, time.Second, 100*time.Millisecond, "a replay raises it once")
	})
	t.Run("OR-J28-S29/a-stripe-delivery-refused-for-good-is-answered-refused-with-its-code", func(t *testing.T) {
		a, p := ownershipWorld(t)
		_, price := soleProduct(t, a, "refused-page", amount("5 USD"), nil, nil)
		session := newCheckout(t, a, "refused", price)
		page := startHosted(t, a, session, "refused-pay")
		_, err := a.pool.Exec(t.Context(), "DELETE FROM "+pgx.Identifier{a.schema, "payment_collections"}.Sanitize()+" WHERE merchant_id = $1 AND checkout_session_id = $2",
			a.alpha.MerchantID().UUID(), session.ID.UUID())
		require.NoError(t, err)
		_, err = p.core.CompleteCheckoutSession(t.Context(), page)
		require.NoError(t, err)
		var paid stripemock.Object
		for _, s := range p.core.CheckoutSessions() {
			if s["id"] == page {
				paid = s
			}
		}
		require.NotNil(t, paid)
		body := stripeNotice(t, "evt_refused_page_direct", "checkout.session.completed", paid)
		status, response := callback(t, a, "acct_e2e", body, stripeSignature(body, "whsec_critical_fixture"))
		require.Equal(t, http.StatusOK, status, "a refusal is acknowledged, as redelivery cannot change it: %s", response)
		require.Contains(t, response, `"status":"refused"`, "never mistaken for acceptance")
		require.Contains(t, response, `"code":"`+checkout.StripeCheckoutUnhonored+`"`)
	})
}
