//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/nmimock"
	nmirail "github.com/open-rails/openrails/internal/rails/nmi"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

func purchasedSale(t *testing.T, configure ...func(*world)) (*authorityWorld, *providerLedger, billing.Invoice) {
	t.Helper()
	a, p := newPaymentWorld(t, configure...)
	armDestructive(t, a, true)
	input := saleInput(t, a, p)
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "sale-for-refund"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, a, raw)
	require.Equal(t, billing.InvoicePaid, invoice.Status)
	require.NotNil(t, invoice.Payment.PaymentID)
	return a, p, invoice
}

func purchasedNMISale(t *testing.T) (*authorityWorld, *nmiJournal, billing.PaymentID) {
	t.Helper()
	a, p := newNMIWorld(t)
	armDestructive(t, a, true)
	invoice := nmiCheckoutInvoice(t, a, "refund-sale", false)
	invoice = payNMICheckout(t, a, invoice, p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"}), true)
	require.Equal(t, billing.InvoicePaid, invoice.Status)
	require.NotNil(t, invoice.Payment.PaymentID)
	return a, p, *invoice.Payment.PaymentID
}

func nmiRefundRequest(r *http.Request) bool {
	return r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/refund")
}

func refundOperation(t *testing.T, a *authorityWorld, payment billing.PaymentID, key string, verify bool) gen.BillingAction {
	t.Helper()
	rt := internalengine.Graph(a.engine).Runtime
	var row gen.BillingAction
	require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
		var err error
		row, err = intents.NewStore(rt.DB).GetByIdempotencyKey(ctx, intents.RefundIdempotencyKey(payment.UUID(), key))
		if err == nil && verify {
			row, err = rt.IntentRunner().VerifyByID(ctx, row.ID)
		}
		return err
	}))
	return row
}

func TestRefundRecovery(t *testing.T) {
	t.Run("OR-J20-S02/overlapping-refunds-conserve-original-charge", func(t *testing.T) {
		a, p, invoice := purchasedSale(t)
		payment := *invoice.Payment.PaymentID
		type answer struct {
			refund *billing.Payment
			err    error
		}
		answers := make(chan answer, 2)
		start := make(chan struct{})
		for _, key := range []string{"overlap-first", "overlap-second"} {
			go func() {
				<-start
				refund, err := a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Amount: decUSD(20_000_000), Reason: "Overlapping request"}, openrails.WithIdempotencyKey(key))
				answers <- answer{refund, err}
			}()
		}
		close(start)
		succeeded := 0
		for range 2 {
			result := <-answers
			if result.err == nil {
				succeeded++
				require.NotNil(t, result.refund)
				require.Equal(t, billing.PaymentSucceeded, result.refund.Status)
				require.Equal(t, decUSD(-20_000_000), result.refund.Amount)
			}
		}
		require.Equal(t, 1, succeeded, "only one overlapping refund fits the settled charge")
		read, err := a.alpha.Payments().Get(t.Context(), payment)
		require.NoError(t, err)
		require.Equal(t, decUSD(20_000_000), read.AmountRefunded)
		require.Len(t, read.Refunds, 1)
		final, err := a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Full: true, Reason: "Return remainder"}, openrails.WithIdempotencyKey("overlap-remainder"))
		require.NoError(t, err)
		require.Equal(t, decUSD(-10_000_000), final.Amount)
		var debited, refunded int64
		for _, effect := range p.effects(t) {
			if effect.Kind == "charge" {
				debited += effect.Amount
			} else if effect.Kind == "refund" {
				refunded += effect.Amount
			} else {
				t.Fatalf("unknown effect %s", effect.Kind)
			}
		}
		require.EqualValues(t, 3000, debited)
		require.EqualValues(t, 3000, refunded)
		read, err = a.alpha.Payments().Get(t.Context(), payment)
		require.NoError(t, err)
		require.Equal(t, billing.PaymentRefunded, read.Status)
		require.Equal(t, decUSD(30_000_000), read.AmountRefunded)
		t.Run("pending-sibling-reservation-failure-keeps-access-when-settled-refund-is-partial", func(t *testing.T) {
			a, p, invoice := purchasedSale(t)
			payment := *invoice.Payment.PaymentID
			customer := invoice.CustomerID
			require.True(t, entitled(t, a.alpha, customer, "sale:owned"))

			// Hold reservation A ($10) in pending via 503 while sibling reservation B ($20) settles immediately.
			p.core.Intercept(func(r *http.Request) bool {
				return r.Method == http.MethodPost && r.URL.Path == "/v1/refunds"
			}, func(r *http.Request, next func() *http.Response) (*http.Response, error) {
				rawBody, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				r.Body = io.NopCloser(bytes.NewReader(rawBody))
				form, err := url.ParseQuery(string(rawBody))
				if err == nil && form.Get("amount") == "1000" {
					return &http.Response{
						StatusCode: http.StatusServiceUnavailable,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Request:    r,
						Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"api_error","message":"refund unavailable"}}`)),
					}, nil
				}
				return next(), nil
			})

			pendingA, err := a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Amount: decUSD(10_000_000), Reason: "First partial refund"}, openrails.WithIdempotencyKey("sibling-pending-a"))
			require.NoError(t, err)
			require.Equal(t, billing.PaymentPending, pendingA.Status)

			settledB, err := a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Amount: decUSD(20_000_000), Reason: "Second partial refund"}, openrails.WithIdempotencyKey("sibling-settled-b"))
			require.NoError(t, err)
			require.Equal(t, billing.PaymentSucceeded, settledB.Status)

			// Only $20 of $30 has settled while $10 is still pending: access must survive.
			require.True(t, entitled(t, a.alpha, customer, "sale:owned"))

			// Reservation A fails terminally without executing at Stripe.
			a.clock.Advance(34 * time.Hour)
			rowA := refundOperation(t, a, payment, "sibling-pending-a", true)
			require.Equal(t, intents.StatusUnknownNeedsVerify, rowA.Status)
			p.core.ClearIntercepts()
			rt := internalengine.Graph(a.engine).Runtime
			require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
				_, err := rt.IntentRunner().Resolve(ctx, rowA.ID, intents.Resolution{NotExecuted: true, Actor: "operator", Reason: "Confirmed absent at Stripe"})
				return err
			}))

			require.True(t, entitled(t, a.alpha, customer, "sale:owned"))
			settled, err := a.alpha.Payments().Get(t.Context(), payment)
			require.NoError(t, err)
			require.Equal(t, decUSD(20_000_000), settled.AmountRefunded)
		})
	})
	t.Run("OR-J20-S03/lost-refund-response-resolves-original-provider-refund", func(t *testing.T) {
		a, p, invoice := purchasedSale(t)
		payment := *invoice.Payment.PaymentID
		p.mu.Lock()
		p.lostRefundResponse = true
		p.mu.Unlock()
		params := billing.RefundPaymentParams{Amount: decUSD(10_000_000), Reason: "Refund with response lost"}
		_, _ = a.alpha.Payments().Refund(t.Context(), payment, params, openrails.WithIdempotencyKey("refund-response-lost"))
		effects := p.effects(t)
		require.Len(t, effects, 2, "provider must actually have returned money before the loss")
		var refundID string
		for _, effect := range effects {
			if effect.Kind == "refund" {
				refundID = effect.ID
				require.EqualValues(t, 1000, effect.Amount)
			}
		}
		require.NotEmpty(t, refundID)
		before, err := a.alpha.Payments().Get(t.Context(), payment)
		require.NoError(t, err)
		require.Equal(t, decUSD(0), before.AmountRefunded, "the fault must leave local refund receipt unresolved")
		p.mu.Lock()
		p.lostRefundResponse = false
		p.refundListResponse = func(*http.Request) string {
			return `{"object":"list","has_more":false,"data":[]}`
		}
		p.mu.Unlock()
		// Past Stripe's idempotency window the verifier never resends.
		a.clock.Advance(30 * time.Hour)
		operation := refundOperation(t, a, payment, "refund-response-lost", true)
		require.Equal(t, intents.StatusUnknownNeedsVerify, operation.Status)
		require.NotNil(t, operation.LastFailureReason)
		require.Contains(t, *operation.LastFailureReason, "safe Stripe replay window has closed")
		require.Len(t, p.effects(t), 2)

		// The original receipt can still settle after the replay window. Have
		// Stripe put it after an unrelated item so verification has to page.
		p.mu.Lock()
		p.refundListResponse = func(r *http.Request) string {
			switch r.URL.Query().Get("starting_after") {
			case "":
				return `{"object":"list","has_more":true,"data":[{"id":"re_newer"}]}`
			case "re_newer":
				return fmt.Sprintf(`{"object":"list","has_more":false,"data":[{"id":%q,"status":"succeeded","metadata":{"openrails_idempotency_key":%q}}]}`, refundID, operation.IdempotencyKey)
			default:
				return `{"object":"list","has_more":false,"data":[]}`
			}
		}
		p.mu.Unlock()
		a.clock.Advance(intents.DefaultBackoff.Cap)
		fleet := startFleet(t, a.world)
		jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.provider_operation"))
		require.NoError(t, err)
		for _, job := range jobs.Jobs {
			if job.State != rivertype.JobStateCompleted && job.State != rivertype.JobStateRunning {
				_, err = fleet.JobRetry(t.Context(), job.ID)
				require.NoError(t, err)
			}
		}
		eventually(t, func() bool {
			read, err := a.alpha.Payments().Get(t.Context(), payment)
			return err == nil && read.AmountRefunded == decUSD(10_000_000)
		}, 20*time.Second, 20*time.Millisecond)
		replay, err := a.alpha.Payments().Refund(t.Context(), payment, params, openrails.WithIdempotencyKey("refund-response-lost"))
		require.NoError(t, err)
		require.Equal(t, billing.PaymentSucceeded, replay.Status)
		require.Equal(t, decUSD(-10_000_000), replay.Amount)
		read, err := a.alpha.Payments().Get(t.Context(), payment)
		require.NoError(t, err)
		require.Len(t, read.Refunds, 1)
		require.Len(t, p.effects(t), 2, "recovery and caller replay cannot refund twice")
	})
	t.Run("OR-J20-S71/a-stripe-refund-unseen-past-the-replay-window-is-named-and-closed-by-the-operator", func(t *testing.T) {
		for _, profile := range []string{"refunded-in-the-dashboard", "never-sent"} {
			t.Run(profile, func(t *testing.T) {
				a, p, invoice := purchasedSale(t)
				payment := *invoice.Payment.PaymentID
				var charge string
				for _, effect := range p.effects(t) {
					if effect.Kind == "charge" {
						charge = effect.ID
					}
				}
				require.NotEmpty(t, charge)
				// Stripe never answers the refund, and it never lands.
				p.core.Intercept(func(r *http.Request) bool { return r.Method == http.MethodPost && r.URL.Path == "/v1/refunds" },
					func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
						return answer(r, http.StatusServiceUnavailable, `{"error":{"type":"api_error","message":"refund unavailable"}}`), nil
					})
				refund, err := a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Amount: decUSD(10_000_000), Reason: "Customer requested a refund"}, openrails.WithIdempotencyKey("unseen"))
				require.NoError(t, err)
				require.Equal(t, billing.PaymentPending, refund.Status)
				row := refundOperation(t, a, payment, "unseen", false)
				require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
				// Past Stripe's idempotency window the verifier never resends.
				a.clock.Advance(34 * time.Hour)
				row = refundOperation(t, a, payment, "unseen", true)
				require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
				require.Contains(t, *row.LastFailureReason, "safe Stripe replay window has closed")
				unsettled := incidentsOf(t, a.alpha, incidents.OperationUnsettled, intents.RefundUnresolved, "")
				require.Len(t, unsettled, 1, "a refund held past the window is named")
				incident := unsettled[0]
				require.True(t, incident.NeedsPerson)
				require.Equal(t, row.ID.String(), incident.ItemKey)
				require.Contains(t, *incident.Action, "Stripe cannot confirm the refund of 10.00 USD")
				require.Contains(t, *incident.Action, "openrails intents resolve --intent "+row.ID.String())
				require.Equal(t, payment.String(), incident.Evidence["payment_id"])
				p.core.ClearIntercepts()

				rt := internalengine.Graph(a.engine).Runtime
				resolve := func(resolution intents.Resolution) error {
					return rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
						resolved, err := rt.IntentRunner().Resolve(ctx, row.ID, resolution)
						if err == nil {
							row = resolved
						}
						return err
					})
				}
				release := intents.Resolution{NotExecuted: true, Actor: "operator", Reason: "Checked Stripe's refunds and attest release"}
				// An unreadable refund list proves nothing.
				p.mu.Lock()
				p.refundListResponse = func(*http.Request) string { return `{"object":"list","has_more":false}` }
				p.mu.Unlock()
				require.ErrorIs(t, resolve(release), intents.ErrResolutionRejected)
				p.mu.Lock()
				p.refundListResponse = nil
				p.mu.Unlock()
				if profile == "refunded-in-the-dashboard" {
					// Staff refunded the charge at Stripe instead; no notice reached OpenRails.
					partial, err := p.core.Refund(charge, 500)
					require.NoError(t, err)
					exact, err := p.core.Refund(charge, 1000)
					require.NoError(t, err)
					err = resolve(release)
					require.ErrorIs(t, err, intents.ErrResolutionRejected)
					require.ErrorContains(t, err, "not recorded")
					err = resolve(intents.Resolution{ProviderReference: partial["id"].(string), Actor: "operator", Reason: "The smaller refund"})
					require.ErrorIs(t, err, intents.ErrResolutionRejected)
					require.ErrorContains(t, err, "not the reserved")
					err = resolve(intents.Resolution{ProviderReference: "re_missing", Actor: "operator", Reason: "A refund Stripe does not know"})
					require.ErrorIs(t, err, intents.ErrResolutionRejected)
					require.NoError(t, resolve(intents.Resolution{ProviderReference: exact["id"].(string), Actor: "operator", Reason: "Found the exact refund at Stripe"}))
					require.Equal(t, intents.StatusSucceeded, row.Status)
					read, err := a.alpha.Payments().Get(t.Context(), payment)
					require.NoError(t, err)
					require.Equal(t, decUSD(10_000_000), read.AmountRefunded)
				} else {
					require.NoError(t, resolve(release))
					require.Equal(t, intents.StatusFailedTerminal, row.Status)
					require.Equal(t, "operator attested release; Stripe lists no unrecorded refund of the charge", *row.LastFailureReason)
					reservation, err := a.alpha.Payments().Get(t.Context(), refund.ID)
					require.NoError(t, err)
					require.Equal(t, billing.PaymentFailed, reservation.Status)
					read, err := a.alpha.Payments().Get(t.Context(), payment)
					require.NoError(t, err)
					require.Equal(t, decUSD(0), read.AmountRefunded, "the released amount is refundable again")
				}
				resolved := incidentsOf(t, a.alpha, incidents.OperationUnsettled, intents.RefundUnresolved, billing.IncidentResolved)
				require.Len(t, resolved, 1)
				require.Equal(t, incident.ID, resolved[0].ID)
				require.Empty(t, incidentsOf(t, a.alpha, incidents.OperationUnsettled, intents.RefundUnresolved, ""))
			})
		}
		t.Run("another-refunds-receipt", func(t *testing.T) {
			a, p, invoice := purchasedSale(t)
			payment := *invoice.Payment.PaymentID
			refundOf := func(key string, want billing.PaymentStatus) {
				t.Helper()
				refund, err := a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Amount: decUSD(3_000_000), Reason: "Part of the order"}, openrails.WithIdempotencyKey(key))
				require.NoError(t, err)
				require.Equal(t, want, refund.Status, key)
			}
			// A: refunded and recorded.
			refundOf("recorded", billing.PaymentSucceeded)
			read, err := a.alpha.Payments().Get(t.Context(), payment)
			require.NoError(t, err)
			require.Len(t, read.Refunds, 1)
			recorded := read.Refunds[0].TransactionID
			require.True(t, strings.HasPrefix(recorded, "re_"), recorded)
			// B: Stripe made it, its answer was lost; OpenRails holds no receipt.
			var lost string
			p.core.Intercept(func(r *http.Request) bool { return r.Method == http.MethodPost && r.URL.Path == "/v1/refunds" },
				func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
					made := serve()
					var refund struct {
						ID string `json:"id"`
					}
					require.NoError(t, json.NewDecoder(made.Body).Decode(&refund))
					lost = refund.ID
					return answer(r, http.StatusServiceUnavailable, `{"error":{"type":"api_error","message":"answer lost"}}`), nil
				})
			refundOf("lost", billing.PaymentPending)
			require.True(t, strings.HasPrefix(lost, "re_"), lost)
			// C: never sent, and unseen past Stripe's idempotency window.
			p.core.Intercept(func(r *http.Request) bool { return r.Method == http.MethodPost && r.URL.Path == "/v1/refunds" },
				func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
					return answer(r, http.StatusServiceUnavailable, `{"error":{"type":"api_error","message":"refund unavailable"}}`), nil
				})
			refundOf("unseen", billing.PaymentPending)
			p.core.ClearIntercepts()
			a.clock.Advance(34 * time.Hour)
			row := refundOperation(t, a, payment, "unseen", true)
			require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)

			rt := internalengine.Graph(a.engine).Runtime
			resolve := func(id uuid.UUID, resolution intents.Resolution) error {
				return rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
					_, err := rt.IntentRunner().Resolve(ctx, id, resolution)
					return err
				})
			}
			// Both are refunds of this charge for C's amount, and neither is C.
			err = resolve(row.ID, intents.Resolution{ProviderReference: recorded, Actor: "operator", Reason: "Looks like the same refund"})
			require.ErrorIs(t, err, intents.ErrResolutionRejected)
			require.ErrorContains(t, err, "already recorded")
			err = resolve(row.ID, intents.Resolution{ProviderReference: lost, Actor: "operator", Reason: "Looks like the same refund"})
			require.ErrorIs(t, err, intents.ErrResolutionRejected)
			require.ErrorContains(t, err, "another OpenRails refund's")
			require.Equal(t, intents.StatusUnknownNeedsVerify, refundOperation(t, a, payment, "unseen", false).Status, "C is still owed")
			// B's verifier finds its own refund by key; then nothing at Stripe
			// is unrecorded and C is released to be refunded again.
			require.Equal(t, intents.StatusSucceeded, refundOperation(t, a, payment, "lost", true).Status)
			require.NoError(t, resolve(row.ID, intents.Resolution{NotExecuted: true, Actor: "operator", Reason: "Stripe lists no refund of C"}))
			read, err = a.alpha.Payments().Get(t.Context(), payment)
			require.NoError(t, err)
			require.Equal(t, decUSD(6_000_000), read.AmountRefunded, "A and B refunded; C's amount is refundable again")
		})
	})
	t.Run("OR-J20-S72/an-engine-stripe-renewal-read-back-refunded-renews-and-loses-only-its-access", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		due := *sub.CurrentPeriodEndsAt
		before := map[string]bool{}
		for _, effect := range p.effects(t) {
			before[effect.ID] = true
		}
		// The renewal reaches Stripe and its answer is lost; staff refund it
		// at Stripe before OpenRails reads it back.
		p.interruptPaymentResponses()
		row := executeEngineRenewal(t, a, sub)
		p.restorePaymentResponses()
		require.NotEqual(t, intents.StatusSucceeded, row.Status)
		var renewal string
		for _, effect := range p.effects(t) {
			if effect.Kind == "charge" && !before[effect.ID] {
				renewal = effect.ID
			}
		}
		require.NotEmpty(t, renewal)
		_, err := p.core.Refund(renewal, 1000)
		require.NoError(t, err)
		rt := internalengine.Graph(a.engine).Runtime
		require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
			row, err = rt.IntentRunner().VerifyByID(ctx, row.ID)
			return err
		}))
		require.Equal(t, intents.StatusSucceeded, row.Status)
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, current.Status, "a refund never cancels")
		require.Nil(t, current.CanceledAt)
		sameInstant(t, due, *current.CurrentPeriodStartsAt, "the refunded period renewed; the next stays scheduled")
		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:paid"}})
		require.NoError(t, err)
		require.False(t, access.Entitlements["membership:paid"], "the refunded payment's access goes by the default policy")
		charges, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID, Kind: billing.PaymentCharge})
		require.NoError(t, err)
		require.Len(t, charges.Items, 2)
	})
	t.Run("OR-J20-S213/a-stripe-refund-that-fails-after-it-settled-raises-one-repair-item-and-changes-nothing", func(t *testing.T) {
		a, p, invoice := purchasedSale(t)
		payment := *invoice.Payment.PaymentID
		var charge string
		for _, effect := range p.effects(t) {
			if effect.Kind == "charge" {
				charge = effect.ID
			}
		}
		require.NotEmpty(t, charge)
		p.core.SendWebhooksTo(a.server.URL+"/v1/webhooks/stripe/acct_e2e", "whsec_critical_fixture")
		owned := func() bool {
			access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: invoice.CustomerID, Entitlements: []string{"sale:owned"}})
			require.NoError(t, err)
			return access.Entitlements["sale:owned"]
		}
		// Staff refund the sale at Stripe; its notice revokes the access.
		settled, err := p.core.Refund(charge, 0)
		require.NoError(t, err)
		_, err = p.core.SendEvent(t.Context(), "refund.created", settled)
		require.NoError(t, err)
		read, err := a.alpha.Payments().Get(t.Context(), payment)
		require.NoError(t, err)
		require.Equal(t, decUSD(30_000_000), read.AmountRefunded)
		require.Len(t, read.Refunds, 1)
		reversal := read.Refunds[0].ID
		require.False(t, owned())

		// The refund fails at the bank; Stripe tells it twice.
		returned, err := p.core.ReturnRefund(settled["id"].(string))
		require.NoError(t, err)
		for _, kind := range []string{"refund.updated", "refund.failed", "refund.updated"} {
			_, err = p.core.SendEvent(t.Context(), kind, returned)
			require.NoError(t, err, "a returned refund never fails its notice")
		}
		read, err = a.alpha.Payments().Get(t.Context(), payment)
		require.NoError(t, err)
		require.Equal(t, decUSD(30_000_000), read.AmountRefunded, "no money record changes")
		got, err := a.alpha.Payments().Get(t.Context(), reversal)
		require.NoError(t, err)
		require.Equal(t, billing.PaymentSucceeded, got.Status)
		require.False(t, owned(), "no access record changes")
		items := incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", billing.IncidentOpen)
		require.Len(t, items, 1, "one item however many notices")
		item := items[0]
		require.Equal(t, "stripe_refund_returned:"+settled["id"].(string), item.ItemKey)
		require.Contains(t, *item.Action, settled["id"].(string))
		meta, ok := item.Evidence["metadata"].(map[string]any)
		require.True(t, ok, "%v", item.Evidence)
		require.Equal(t, settled["id"], meta["refund_id"])
		require.Equal(t, "failed", meta["status"])
		require.Equal(t, payment.String(), meta["payment_id"])
		require.Equal(t, reversal.String(), meta["reversal_id"])
		require.Equal(t, "30000000", meta["amount"])
		require.Equal(t, "USD", meta["currency"])
		require.Equal(t, true, meta["payment_access_revoked_by_refunds"])
		require.Equal(t, false, meta["units_withdrawn"])

		// A person corrects the book and resolves it; a late notice never
		// reopens it.
		_, err = invoke[*billing.Incident](t.Context(), a.remote(t, a.alpha.MerchantID(), a.aliceToken), "ResolveIncident", item.ID, billing.ResolveIncidentParams{Reason: "booked the returned refund by hand"})
		require.NoError(t, err)
		_, err = p.core.SendEvent(t.Context(), "refund.updated", returned)
		require.NoError(t, err)
		require.Empty(t, incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", billing.IncidentOpen), "a resolved repair stays resolved")
		require.Len(t, incidentsOf(t, a.alpha, incidents.LedgerUnbooked, "", billing.IncidentResolved), 1)
	})
	t.Run("OR-J20-S07/an-nmi-refund-nmi-refuses-is-released-not-held", func(t *testing.T) {
		for _, profile := range []string{"already-refunded", "gateway-refusal", "duplicate", "unparsed-4xx", "redirect", "rate-limited"} {
			t.Run(profile, func(t *testing.T) {
				a, p, payment := purchasedNMISale(t)
				if profile == "already-refunded" {
					p.core.Refund(p.core.LastSale().TransactionID, 500)
				} else {
					text := "Transaction was rejected by gateway"
					if profile == "duplicate" {
						text = "Duplicate transaction"
					}
					p.core.Intercept(nmiRefundRequest, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
						switch profile {
						case "unparsed-4xx":
							return answer(r, http.StatusBadRequest, ""), nil
						case "redirect":
							return answer(r, http.StatusTemporaryRedirect, `{"error_code":"E_GENERIC_ERROR","message":"Redirected"}`), nil
						case "rate-limited":
							return answer(r, http.StatusTooManyRequests, `{"error_code":"E_RATE_LIMIT","message":"Rate limited"}`), nil
						}
						return answer(r, http.StatusOK, `{"response":"3","response_code":"300","response_text":"`+text+`"}`), nil
					})
				}
				refund, err := a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Full: true, Reason: "Customer requested a refund"}, openrails.WithIdempotencyKey("refused"))
				row := refundOperation(t, a, payment, "refused", false)
				require.NotNil(t, row.LastFailureReason)
				reason := *row.LastFailureReason
				read, readErr := a.alpha.Payments().Get(t.Context(), payment)
				require.NoError(t, readErr)
				require.Equal(t, decUSD(0), read.AmountRefunded)
				if profile == "duplicate" || profile == "unparsed-4xx" || profile == "redirect" {
					require.NoError(t, err)
					require.Equal(t, billing.PaymentPending, refund.Status)
					require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
					payload, err := intents.DecodeRefundPayload(row)
					require.NoError(t, err)
					reservation, err := a.alpha.Payments().Get(t.Context(), billing.PaymentID(payload.ReservationID))
					require.NoError(t, err)
					require.Equal(t, billing.PaymentPending, reservation.Status)
					a.clock.Advance(time.Hour)
					row = refundOperation(t, a, payment, "refused", true)
					require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
					require.Equal(t, reason, *row.LastFailureReason)
					return
				}
				require.Error(t, err)
				code, ok := billing.ErrorCodeFrom(err)
				require.True(t, ok)
				require.Equal(t, billing.CodeRefundFailed, code)
				require.Equal(t, intents.StatusFailedTerminal, row.Status)
				require.Contains(t, reason, "nmi refund refused")
				var evidence struct {
					ResponseCode int  `json:"response_code"`
					StatusCode   int  `json:"status_code"`
					NoEffect     bool `json:"destructive_no_effect"`
				}
				require.NoError(t, json.Unmarshal(row.ResultEvidence, &evidence))
				require.True(t, evidence.NoEffect)
				if profile == "already-refunded" {
					require.Equal(t, http.StatusBadRequest, evidence.StatusCode)
				} else if profile == "rate-limited" {
					require.Equal(t, http.StatusTooManyRequests, evidence.StatusCode)
					require.Contains(t, reason, "NMI rate limited the refund and nothing was refunded")
					require.Contains(t, reason, "can be requested again")
				} else {
					require.Equal(t, 300, evidence.ResponseCode)
				}
				payload, err := intents.DecodeRefundPayload(row)
				require.NoError(t, err)
				reservation, err := a.alpha.Payments().Get(t.Context(), billing.PaymentID(payload.ReservationID))
				require.NoError(t, err)
				require.Equal(t, billing.PaymentFailed, reservation.Status)
				for _, reversal := range read.Refunds {
					require.NotEqual(t, billing.PaymentPending, reversal.Status)
				}
				p.core.ClearIntercepts()
				refund, err = a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Full: true, Reason: "Return the remainder"}, openrails.WithIdempotencyKey("remainder"))
				if profile == "already-refunded" {
					code, ok := billing.ErrorCodeFrom(err)
					require.True(t, ok)
					require.Equal(t, billing.CodeRefundFailed, code, "NMI's real balance decides; the failed attempt holds no amount")
				} else {
					require.NoError(t, err)
					require.Equal(t, decUSD(-5_000_000), refund.Amount)
					require.Equal(t, billing.PaymentSucceeded, refund.Status)
				}
				row = refundOperation(t, a, payment, "refused", false)
				require.Equal(t, reason, *row.LastFailureReason)
			})
		}
	})
	t.Run("OR-J20-S08/an-unresolved-nmi-refund-is-named-and-closed-by-the-operator", func(t *testing.T) {
		for _, profile := range []string{"lost-response", "lost-request"} {
			t.Run(profile, func(t *testing.T) {
				a, p, payment := purchasedNMISale(t)
				sale := p.core.LastSale()
				other := p.core.AddSale(nmimock.Sale{Vault: sale.Vault, Currency: "USD", Amount: "5.00", At: a.clock.Now()})
				foreignRefund := p.core.Refund(other.TransactionID, 500)
				if profile == "lost-request" {
					_, err := a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Amount: decUSD(1_000_000), Reason: "First partial refund"}, openrails.WithIdempotencyKey("recorded"))
					require.NoError(t, err)
				}
				p.core.Intercept(nmiRefundRequest, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
					if profile == "lost-request" {
						return nil, errors.New("connection lost before NMI received the request")
					}
					response := serve()
					require.NoError(t, response.Body.Close())
					return answer(r, http.StatusServiceUnavailable, ""), nil
				})
				refund, err := a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Full: true, Reason: "Customer requested a refund"}, openrails.WithIdempotencyKey("unknown"))
				require.NoError(t, err)
				require.Equal(t, billing.PaymentPending, refund.Status)
				p.core.ClearIntercepts()
				row := refundOperation(t, a, payment, "unknown", false)
				require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
				require.NotNil(t, row.LastFailureReason)
				reason := *row.LastFailureReason
				a.clock.Advance(time.Hour)
				row = refundOperation(t, a, payment, "unknown", true)
				require.Equal(t, intents.StatusUnknownNeedsVerify, row.Status)
				require.Equal(t, reason, *row.LastFailureReason)
				unsettled := incidentsOf(t, a.alpha, incidents.OperationUnsettled, intents.RefundUnresolved, "")
				require.Len(t, unsettled, 1)
				incident := unsettled[0]
				require.True(t, incident.NeedsPerson)
				require.Equal(t, row.ID.String(), incident.ItemKey)
				require.Equal(t, "high", incident.Severity)
				require.Contains(t, *incident.Action, "openrails intents resolve")
				if profile == "lost-response" {
					require.Contains(t, *incident.Action, "5.00 USD")
				} else {
					require.Contains(t, *incident.Action, "4.00 USD")
				}
				require.Equal(t, payment.String(), incident.Evidence["payment_id"])
				require.Equal(t, reason, incident.Evidence["reason"])
				rt := internalengine.Graph(a.engine).Runtime
				resolve := func(resolution intents.Resolution) error {
					return rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
						resolved, err := rt.IntentRunner().Resolve(ctx, row.ID, resolution)
						if err == nil {
							row = resolved
						}
						return err
					})
				}
				release := intents.Resolution{NotExecuted: true, Actor: "operator", Reason: "Checked NMI's refunds and attest release"}
				p.core.QueryUnavailable(true)
				require.ErrorIs(t, resolve(release), intents.ErrResolutionRejected)
				p.core.QueryUnavailable(false)
				if profile == "lost-response" {
					var realRefund string
					for _, recordedSale := range p.core.Sales() {
						if recordedSale.TransactionID == sale.TransactionID {
							realRefund = recordedSale.RefundIDs[0]
						}
					}
					require.NotEmpty(t, realRefund)
					err := resolve(release)
					require.ErrorIs(t, err, intents.ErrResolutionRejected)
					require.ErrorContains(t, err, realRefund)
					err = resolve(intents.Resolution{ProviderReference: foreignRefund, Actor: "operator", Reason: "Check a different sale on the same vault"})
					require.ErrorIs(t, err, intents.ErrResolutionRejected)
					require.ErrorContains(t, err, "is not a refund of transaction")
					require.NoError(t, resolve(intents.Resolution{ProviderReference: realRefund, Actor: "operator", Reason: "Found the exact refund at NMI"}))
					require.Equal(t, intents.StatusSucceeded, row.Status)
					read, err := a.alpha.Payments().Get(t.Context(), payment)
					require.NoError(t, err)
					require.Equal(t, decUSD(5_000_000), read.AmountRefunded)
				} else {
					err := resolve(release)
					require.ErrorIs(t, err, intents.ErrResolutionRejected, "NMI's search may lag the send")
					require.ErrorContains(t, err, "release it after")
					a.clock.Advance(nmirail.RefundReleaseWait - time.Hour)
					require.NoError(t, resolve(release))
					require.Equal(t, intents.StatusFailedTerminal, row.Status)
					require.Equal(t, "operator attested release; NMI shows no unrecorded refund of the sale", *row.LastFailureReason)
					var evidence struct {
						OperatorResolution struct {
							Actor string `json:"actor"`
						} `json:"operator_resolution"`
						NoEffect bool `json:"destructive_no_effect"`
					}
					require.NoError(t, json.Unmarshal(row.ResultEvidence, &evidence))
					require.Equal(t, "operator", evidence.OperatorResolution.Actor)
					require.True(t, evidence.NoEffect)
					reservation, err := a.alpha.Payments().Get(t.Context(), refund.ID)
					require.NoError(t, err)
					require.Equal(t, billing.PaymentFailed, reservation.Status)
					remaining, err := a.alpha.Payments().Refund(t.Context(), payment, billing.RefundPaymentParams{Full: true, Reason: "Refund the released remainder"}, openrails.WithIdempotencyKey("released-remainder"))
					require.NoError(t, err)
					require.Equal(t, decUSD(-4_000_000), remaining.Amount)
				}
				resolved := incidentsOf(t, a.alpha, incidents.OperationUnsettled, intents.RefundUnresolved, billing.IncidentResolved)
				require.Len(t, resolved, 1)
				require.Equal(t, incident.ID, resolved[0].ID)
				require.Empty(t, incidentsOf(t, a.alpha, incidents.OperationUnsettled, intents.RefundUnresolved, ""))
			})
		}
	})

	t.Run("OR-J20-S09/a-dashboard-refund-revokes-its-access-and-the-nmi-engine-membership-renews", func(t *testing.T) {
		for _, full := range []bool{true, false} {
			t.Run(map[bool]string{true: "full-refund", false: "partial-refund"}[full], func(t *testing.T) {
				a, p, sub := nmiEngineMembership(t)
				due := *sub.CurrentPeriodEndsAt
				access := func(want bool) {
					t.Helper()
					check, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"nmi:engine"}})
					require.NoError(t, err)
					require.Equal(t, want, check.Entitlements["nmi:engine"])
				}
				access(true)
				paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
				require.NoError(t, err)
				require.Len(t, paid.Items, 1)
				sale := p.core.LastSale()
				cents, amount := int64(1000), "10.00"
				if !full {
					cents, amount = 400, "4.00"
				}
				a.clock.Advance(time.Hour)
				refund := p.core.Refund(sale.TransactionID, cents)
				event := map[string]any{
					"event_id": "dashboard-refund", "event_type": "transaction.refund.success",
					"event_body": map[string]any{
						"transaction_id": refund, "amount": amount, "currency": "USD",
						"merchant":    map[string]string{"id": "critical-gateway"},
						"transaction": map[string]string{"transaction_id": sale.TransactionID},
					},
				}
				status, raw := nmiSignedDelivery(t, a, event, "dashboard-refund")
				require.Equal(t, http.StatusOK, status, raw)
				current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
				require.NoError(t, err)
				access(!full)
				require.Equal(t, billing.SubscriptionActive, current.Status, "a refund never cancels")
				require.Nil(t, current.EndedAt)
				require.Nil(t, current.CanceledAt)
				same(t, sub.CurrentPeriodEndsAt, current.CurrentPeriodEndsAt, "renewal stays scheduled")
				notifications := func() int {
					t.Helper()
					var count int
					require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "eventlog_events"}.Sanitize()+" WHERE merchant_id=$1 AND source='notification' AND subject_id=$2", a.alpha.MerchantID().UUID(), sub.CustomerID.UUID().String()).Scan(&count))
					return count
				}
				before := notifications()
				a.clock.Advance(time.Minute)
				event["event_id"] = "dashboard-refund-redelivered"
				status, raw = nmiSignedDelivery(t, a, event, "dashboard-refund-redelivered")
				require.Equal(t, http.StatusOK, status, raw)
				replayed, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
				require.NoError(t, err)
				same(t, current, replayed)
				require.Equal(t, before, notifications())
				payment, err := a.alpha.Payments().Get(t.Context(), paid.Items[0].ID)
				require.NoError(t, err)
				require.Len(t, payment.Refunds, 1)
				// The next period is charged and grants its own access.
				a.clock.advanceTo(due)
				runRegistered(t, startFleet(t, a.world), "openrails.billing_pass", 1)
				eventually(t, func() bool {
					renewed, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
					return err == nil && renewed.CurrentPeriodStartsAt.Equal(due)
				}, 20*time.Second, 20*time.Millisecond)
				charges, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID, Kind: billing.PaymentCharge})
				require.NoError(t, err)
				require.Len(t, charges.Items, 2, "the refunded membership renews")
				access(true)
			})
		}
	})

	t.Run("OR-J20-S225/a-full-refund-preserves-access-before-the-revocation", func(t *testing.T) {
		a, _, sub := nmiEngineMembershipFor(t, 14*24)
		armDestructive(t, a, true)
		paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
		require.NoError(t, err)
		require.Len(t, paid.Items, 1)
		payment := paid.Items[0]
		revokedAt := payment.CreatedAt.Add(10 * 24 * time.Hour)
		a.clock.advanceTo(revokedAt)

		params := billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"nmi:engine"}, Tenure: true}
		before, err := a.alpha.Entitlements().Check(t.Context(), params)
		require.NoError(t, err)
		require.True(t, before.Entitlements["nmi:engine"])
		require.Positive(t, before.Tenure["nmi:engine"])

		refund, err := a.alpha.Payments().Refund(t.Context(), payment.ID, billing.RefundPaymentParams{Full: true, Reason: "Refund membership"}, openrails.WithIdempotencyKey("refund-membership"))
		require.NoError(t, err)
		require.Equal(t, billing.PaymentSucceeded, refund.Status)

		params.At = payment.CreatedAt.Add(5 * 24 * time.Hour)
		historical, err := a.alpha.Entitlements().Check(t.Context(), params)
		require.NoError(t, err)
		require.True(t, historical.Entitlements["nmi:engine"])

		params.At = revokedAt
		atRevocation, err := a.alpha.Entitlements().Check(t.Context(), params)
		require.NoError(t, err)
		require.False(t, atRevocation.Entitlements["nmi:engine"])
		require.Equal(t, before.Tenure["nmi:engine"], atRevocation.Tenure["nmi:engine"])
	})

	t.Run("OR-J20-S10/an-nmi-void-revokes-only-the-period-its-sale-paid-for-and-the-membership-renews", func(t *testing.T) {
		for _, name := range []string{"late", "latest"} {
			t.Run(name, func(t *testing.T) {
				a, p, sub := nmiEngineMembership(t)
				access := func(want bool) {
					t.Helper()
					check, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"nmi:engine"}})
					require.NoError(t, err)
					require.Equal(t, want, check.Entitlements["nmi:engine"])
				}
				access(true)
				paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
				require.NoError(t, err)
				require.Len(t, paid.Items, 1)
				first := paid.Items[0]
				sale := p.core.LastSale()
				require.Equal(t, sale.TransactionID, first.TransactionID)
				if name == "late" {
					due := *sub.CurrentPeriodEndsAt
					a.clock.advanceTo(due)
					runRegistered(t, startFleet(t, a.world), "openrails.billing_pass", 1)
					eventually(t, func() bool {
						current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
						return err == nil && current.CurrentPeriodStartsAt.Equal(due)
					}, 20*time.Second, 20*time.Millisecond)
					paid, err = invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
					require.NoError(t, err)
					require.Len(t, paid.Items, 2)
					sub, err = a.alpha.Subscriptions().Get(t.Context(), sub.ID)
					require.NoError(t, err)
				}
				p.core.Void(sale.TransactionID)
				event := map[string]any{
					"event_id": "dashboard-void", "event_type": "transaction.void.success",
					"event_body": map[string]any{
						"transaction_id": sale.TransactionID, "amount": "10.00", "currency": "USD",
						"merchant": map[string]string{"id": "critical-gateway"},
					},
				}
				status, raw := nmiSignedDelivery(t, a, event, "dashboard-void")
				require.Equal(t, http.StatusOK, status, raw)
				current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
				require.NoError(t, err)
				access(name == "late")
				require.Equal(t, billing.SubscriptionActive, current.Status, "a void never cancels")
				require.Nil(t, current.EndedAt)
				require.Nil(t, current.CanceledAt)
				same(t, sub.CurrentPeriodEndsAt, current.CurrentPeriodEndsAt, "renewal stays scheduled")
				payment, err := a.alpha.Payments().Get(t.Context(), first.ID)
				require.NoError(t, err)
				require.Len(t, payment.Refunds, 1)
				require.Equal(t, first.Amount, payment.AmountRefunded)
				for _, other := range paid.Items {
					if other.ID == first.ID {
						continue
					}
					payment, err := a.alpha.Payments().Get(t.Context(), other.ID)
					require.NoError(t, err)
					require.Empty(t, payment.Refunds)
					require.Equal(t, decUSD(0), payment.AmountRefunded)
				}
			})
		}
	})

	t.Run("OR-J20-S70/a-dashboard-refund-lands-while-the-roster-cannot-be-read", func(t *testing.T) {
		a, p, invoice := purchasedSale(t)
		payment := *invoice.Payment.PaymentID
		var charge string
		for _, effect := range p.effects(t) {
			if effect.Kind == "charge" {
				charge = effect.ID
			}
		}
		require.NotEmpty(t, charge)
		// A book too large to read in one pass: the full read never gets past
		// the subscription roster.
		p.core.Intercept(func(r *http.Request) bool { return r.Method == http.MethodGet && r.URL.Path == "/v1/subscriptions" },
			func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
				return answer(r, http.StatusServiceUnavailable, `{"error":{"type":"api_error","message":"roster unavailable"}}`), nil
			})
		_, err := p.core.Refund(charge, 1000)
		require.NoError(t, err)
		a.clock.Advance(10 * time.Minute)
		fleet := quietFleet(t, a.world)
		// The full read cannot finish, so the refresh fails incomplete and
		// River would retry it.
		attempt := refreshAttempt(t, fleet, a.alpha.MerchantID().UUID())
		require.Equal(t, river.EventKindJobFailed, attempt.Kind)
		require.NotEmpty(t, attempt.Job.Errors)
		require.Contains(t, attempt.Job.Errors[len(attempt.Job.Errors)-1].Error, "incomplete")
		_, err = fleet.JobCancel(t.Context(), attempt.Job.ID)
		require.NoError(t, err)
		read, err := a.alpha.Payments().Get(t.Context(), payment)
		require.NoError(t, err)
		require.Equal(t, decUSD(10_000_000), read.AmountRefunded, "the reversals read records a refund the full read never reaches")
		require.Len(t, read.Refunds, 1)
		// The roster reads again: the full read finds the refund already recorded.
		p.core.ClearIntercepts()
		a.clock.Advance(10 * time.Minute)
		refreshMerchant(t, fleet, a.alpha.MerchantID().UUID())
		read, err = a.alpha.Payments().Get(t.Context(), payment)
		require.NoError(t, err)
		require.Equal(t, decUSD(10_000_000), read.AmountRefunded, "both reads record the refund once")
		require.Len(t, read.Refunds, 1)
	})
}
