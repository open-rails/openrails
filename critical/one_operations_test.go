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

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/stripemock"
)

// One operations table: a collection is the provider operation that pays an
// invoice or checkout session, written before it is tried; each PSP answer is
// its payment attempt, and money that moved its payment.

const liveCollection = "status IN ('pending', 'in_flight', 'requires_action', 'unknown_needs_verify', 'failed_retryable')"

// collectionRow is a payable's collection as provider_intents holds it.
type collectionRow struct {
	ID         uuid.UUID
	Type       string
	Status     string
	CustomerID *uuid.UUID
	Amount     *int64
	PaymentID  *uuid.UUID
}

// collectionsOf are the collections naming payable (invoice_id or
// checkout_session_id), oldest first.
func collectionsOf(t *testing.T, w *world, column string, payable uuid.UUID) []collectionRow {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), "SELECT id, intent_type, status, customer_id, amount, payment_id FROM "+pgx.Identifier{w.schema, "provider_intents"}.Sanitize()+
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
		invoice, err := a.alpha.CreateInvoice(t.Context(), "two-tabs", billing.CreateInvoiceParams{CustomerID: customerOf(a.alice), Lines: input.Lines})
		require.NoError(t, err)
		path := "/v1/me/invoices/" + invoice.ID.String() + "/pay"
		first := billing.PayParams{Payment: billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}, ExpectedTotal: invoice.Total, Reusable: ptr(true)}
		gate := &wireGate{arrived: make(chan struct{}), release: make(chan struct{})}
		p.mu.Lock()
		p.responseGate = gate
		p.mu.Unlock()
		defer gate.unblock()
		type answer struct {
			status int
			raw    []byte
			err    error
		}
		finished := make(chan answer, 1)
		go func() {
			status, raw, err := a.do(context.WithoutCancel(t.Context()), http.MethodPost, path, a.aliceToken, first, map[string]string{"Idempotency-Key": "tab-one"})
			finished <- answer{status, raw, err}
		}()
		select {
		case <-gate.arrived:
		case <-time.After(10 * time.Second):
			t.Fatal("the first tab's sale did not reach the held provider response")
		}

		// The first tab's sale is the invoice's one live collection, written
		// before its provider call.
		live := collectionsOf(t, a.world, "invoice_id", invoice.ID.UUID())
		require.Len(t, live, 1)
		require.Equal(t, "nmi_sale", live[0].Type)
		require.Contains(t, []string{"in_flight", "unknown_needs_verify"}, live[0].Status)
		require.Equal(t, customerOf(a.alice).UUID(), *live[0].CustomerID)
		require.EqualValues(t, invoice.Total, *live[0].Amount)

		// The second tab is refused while it runs, and charges nothing.
		second := billing.PayParams{Payment: billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}, ExpectedTotal: invoice.Total, Reusable: ptr(true)}
		status, raw := a.request(t, http.MethodPost, path, a.aliceToken, second, map[string]string{"Idempotency-Key": "tab-two"})
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Equal(t, billing.CodePaymentInProgress, wireErrorCode(t, raw))
		require.Len(t, collectionsOf(t, a.world, "invoice_id", invoice.ID.UUID()), 1, "a refused tab writes no collection")

		// The lock is the schema's: a second live collection of the invoice
		// is refused however it is written.
		var psp uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT psp_id FROM "+pgx.Identifier{a.schema, "provider_intents"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
			a.alpha.MerchantID().UUID(), live[0].ID).Scan(&psp))
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+pgx.Identifier{a.schema, "provider_intents"}.Sanitize()+
			" (merchant_id, rail, intent_type, idempotency_key, status, next_attempt_at, origin, psp_id, customer_id, invoice_id, amount, currency)"+
			" VALUES ($1, 'stripe', 'nmi_sale', 'critical-second-tab', 'pending', now(), 'user', $2, $3, $4, $5, 'USD')",
			a.alpha.MerchantID().UUID(), psp, customerOf(a.alice).UUID(), invoice.ID.UUID(), invoice.Total)
		var pgErr *pgconn.PgError
		require.True(t, errors.As(err, &pgErr), "a second live collection is refused: %v", err)
		require.Equal(t, "23505", pgErr.Code)
		require.Equal(t, "provider_intents_invoice_live_key", pgErr.ConstraintName)

		gate.unblock()
		paid := <-finished
		require.NoError(t, paid.err)
		require.Equal(t, http.StatusOK, paid.status, string(paid.raw))
		var completed billing.Invoice
		require.NoError(t, json.Unmarshal(paid.raw, &completed))
		require.Equal(t, billing.InvoicePaid, completed.Status)

		// The first tab's replay joins its collection: no second debit.
		status, raw = a.request(t, http.MethodPost, path, a.aliceToken, first, map[string]string{"Idempotency-Key": "tab-one"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Len(t, p.effects(t), 1, "one debit across both tabs and the replay")
		done := collectionsOf(t, a.world, "invoice_id", invoice.ID.UUID())
		require.Len(t, done, 1)
		require.Equal(t, "succeeded", done[0].Status)
		require.Equal(t, completed.Payment.PaymentID.UUID(), *done[0].PaymentID, "the collection names the payment it became")
		require.Zero(t, recoveryCount(t, a.world, "provider_intents", "invoice_id = $2 AND "+liveCollection, invoice.ID.UUID()))
	})

	t.Run("OR-J08-S99/a-conflicting-checkout-waits-for-a-live-collection-and-goes-ahead-once-it-ends", func(t *testing.T) {
		a, p := ownershipWorld(t)
		_, price := soleProduct(t, a, "one-at-a-time", 5_000_000, nil, nil)
		phone := newCheckout(t, a, "phone", price)
		startHosted(t, a, phone, "phone-pay")
		require.Equal(t, 1, recoveryCount(t, a.world, "provider_intents", "checkout_session_id = $2 AND intent_type = 'stripe_checkout' AND status = 'requires_action' AND expires_at IS NOT NULL", phone.ID.UUID()),
			"the phone's hosted page is its collection, waiting on the customer")

		// While the phone's collection is live the laptop waits.
		laptop := newCheckout(t, a, "laptop", price)
		owner, hint := heldBy(t)(a.request(t, http.MethodPost, checkoutPath(laptop)+"/pay", a.aliceToken, cardPayment(p, laptop.Total), map[string]string{"Idempotency-Key": "laptop-early"}))
		require.Equal(t, phone.ID.String(), owner)
		require.Equal(t, "resume", hint)
		require.Empty(t, collectionsOf(t, a.world, "checkout_session_id", laptop.ID.UUID()), "a refused payment writes no collection")

		// The phone gives up: its page closes, and the laptop goes ahead at once.
		status, raw := a.request(t, http.MethodPost, checkoutPath(phone)+"/expire", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		closed := collectionsOf(t, a.world, "checkout_session_id", phone.ID.UUID())
		require.Len(t, closed, 1)
		require.Equal(t, "expired", closed[0].Status)
		status, raw = a.request(t, http.MethodPost, checkoutPath(laptop)+"/pay", a.aliceToken, cardPayment(p, laptop.Total), map[string]string{"Idempotency-Key": "laptop-after"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Equal(t, billing.CheckoutSessionComplete, readCheckout(t, raw).Status)

		// A collection that stalls holds another device back for the
		// in-progress window only.
		_, other := soleProduct(t, a, "stalled-first", 3_000_000, nil, nil)
		stalled := newCheckout(t, a, "stalled", other)
		startHosted(t, a, stalled, "stalled-pay")
		waiting := newCheckout(t, a, "waiting", other)
		owner, _ = heldBy(t)(a.request(t, http.MethodPost, checkoutPath(waiting)+"/pay", a.aliceToken, cardPayment(p, waiting.Total), map[string]string{"Idempotency-Key": "waiting-early"}))
		require.Equal(t, stalled.ID.String(), owner)
		a.clock.Advance(16 * time.Minute)
		status, raw = a.request(t, http.MethodPost, checkoutPath(waiting)+"/pay", a.aliceToken, cardPayment(p, waiting.Total), map[string]string{"Idempotency-Key": "waiting-later"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Equal(t, billing.CheckoutSessionComplete, readCheckout(t, raw).Status)
		require.Equal(t, 1, recoveryCount(t, a.world, "provider_intents", "checkout_session_id = $2 AND "+liveCollection, stalled.ID.UUID()),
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

		// One operation: the sale, run and verified by the runner while the
		// customer authenticates; its customer and terms are the session's.
		ops := collectionsOf(t, a.world, "checkout_session_id", waiting.ID.UUID())
		require.Len(t, ops, 1)
		require.Equal(t, "nmi_sale", ops[0].Type)
		require.Contains(t, []string{"in_flight", "unknown_needs_verify"}, ops[0].Status)
		require.EqualValues(t, waiting.Total, *ops[0].Amount)
		require.Nil(t, ops[0].PaymentID)
		read := func() billing.Collection {
			t.Helper()
			status, raw := a.request(t, http.MethodGet, "/v1/me/checkout-sessions/"+waiting.ID.String()+"/collection", a.aliceToken, nil, map[string]string{"Idempotency-Key": "challenged-collection"})
			require.Equal(t, http.StatusOK, status, string(raw))
			var c billing.Collection
			require.NoError(t, json.Unmarshal(raw, &c))
			return c
		}
		pending := read()
		require.Equal(t, ops[0].ID, pending.ID.UUID(), "the receipt is the operation")
		require.Equal(t, billing.CollectionRequiresAction, pending.Status)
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

		done := collectionsOf(t, a.world, "checkout_session_id", waiting.ID.UUID())
		require.Len(t, done, 1, "authentication completed the same operation")
		require.Equal(t, ops[0].ID, done[0].ID)
		require.Equal(t, "succeeded", done[0].Status)
		require.Equal(t, completed.Payment.PaymentID.UUID(), *done[0].PaymentID)
		paid := read()
		require.Equal(t, billing.CollectionSucceeded, paid.Status)
		require.Equal(t, completed.Payment.PaymentID, paid.PaymentID)
		require.Equal(t, 1, recoveryCount(t, a.world, "payment_attempts", "provider_intent_id = $2 AND outcome = 'approved' AND payment_id = $3", done[0].ID, completed.Payment.PaymentID.UUID()),
			"the approval is the operation's attempt")
		require.Len(t, p.effects(t), 1)
	})

	t.Run("OR-J16-S87/a-declined-renewal-and-its-retry-are-collections-of-one-invoice-with-a-payment-only-on-success", func(t *testing.T) {
		a, p, sub := purchasedMembership(t, 7*24)
		due := *sub.CurrentPeriodEndsAt
		p.core.SetDecline("4242", "insufficient_funds")
		a.clock.Advance(due.Sub(a.clock.Now()))
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		subscriptionState(t, a, sub.ID, "past_due")
		var renewal uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT id FROM "+pgx.Identifier{a.schema, "invoices"}.Sanitize()+
			" WHERE merchant_id = $1 AND subscription_id = $2 AND origin = 'subscription' AND period_starts_at = $3", a.alpha.MerchantID().UUID(), sub.ID.UUID(), due).Scan(&renewal))
		declined := collectionsOf(t, a.world, "invoice_id", renewal)
		require.Len(t, declined, 1)
		require.Equal(t, "subscription_collection", declined[0].Type)
		require.Equal(t, "failed_terminal", declined[0].Status)
		require.Nil(t, declined[0].PaymentID)
		require.Equal(t, 1, recoveryCount(t, a.world, "payment_attempts", "provider_intent_id = $2 AND outcome = 'declined' AND payment_id IS NULL", declined[0].ID),
			"the decline is the operation's attempt")
		require.Zero(t, recoveryCount(t, a.world, "payments", "invoice_id = $2", renewal), "a decline writes no payment")

		p.core.SetDecline("4242", "")
		a.clock.Advance(24 * time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		renewalSettled(t, a, p, sub, due)
		tries := collectionsOf(t, a.world, "invoice_id", renewal)
		require.Len(t, tries, 2, "the retry is the invoice's next collection")
		require.Equal(t, declined[0].ID, tries[0].ID)
		require.Equal(t, "failed_terminal", tries[0].Status)
		require.Nil(t, tries[0].PaymentID)
		require.Equal(t, "subscription_collection", tries[1].Type)
		require.Equal(t, "succeeded", tries[1].Status)
		require.NotNil(t, tries[1].PaymentID)
		require.Equal(t, 1, recoveryCount(t, a.world, "payments", "invoice_id = $2", renewal), "one payment, the retry's")
		require.Equal(t, 1, recoveryCount(t, a.world, "payments", "id = $2 AND invoice_id = $3", *tries[1].PaymentID, renewal))
		require.Equal(t, 1, recoveryCount(t, a.world, "payment_attempts", "provider_intent_id = $2 AND outcome = 'approved' AND payment_id = $3", tries[1].ID, *tries[1].PaymentID))
		require.Equal(t, 1, recoveryCount(t, a.world, "invoices", "id = $2 AND status = 'paid' AND payment_id = $3 AND operation_id = $4", renewal, *tries[1].PaymentID, tries[1].ID))
	})

	t.Run("OR-J29-S79/an-expired-payment-page-is-deleted-after-90-days-and-a-settled-one-is-kept", func(t *testing.T) {
		a, p := newPaymentWorld(t, func(w *world) {
			w.clock.Advance(-100 * 24 * time.Hour)
			w.cfg.RateLimits.Purchase = &billing.RateLimit{}
		})
		fleet := passlessFleet(t, a.world)
		p.core.SendWebhooksTo(a.server.URL+"/v1/webhooks/stripe/acct_e2e", "whsec_critical_fixture")
		_, abandonedPrice := soleProduct(t, a, "abandoned-page", 5_000_000, nil, nil)
		_, paidPrice := soleProduct(t, a, "paid-page", 3_000_000, nil, nil)
		abandoned := newCheckout(t, a, "abandoned", abandonedPrice)
		startHosted(t, a, abandoned, "abandoned-pay")
		status, raw := a.request(t, http.MethodPost, checkoutPath(abandoned)+"/expire", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		paid := newCheckout(t, a, "paid", paidPrice)
		page := startHosted(t, a, paid, "paid-pay")
		_, err := p.core.CompleteCheckoutSession(t.Context(), page)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			current, err := a.alpha.GetCheckoutSession(t.Context(), paid.ID)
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
		require.Empty(t, collectionsOf(t, a.world, "checkout_session_id", abandoned.ID.UUID()), "a page that reached no provider is deleted")
		require.Equal(t, 1, recoveryCount(t, a.world, "checkout_sessions", "id = $2 AND status = 'expired' AND operation_id IS NULL", abandoned.ID.UUID()),
			"its session stays, forgetting it")
		settled := collectionsOf(t, a.world, "checkout_session_id", paid.ID.UUID())
		require.Len(t, settled, 1, "a settled collection is permanent")
		require.Equal(t, kept[0].ID, settled[0].ID)
		require.NotNil(t, settled[0].PaymentID)
	})
}
