//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/invoices/usage"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/psphealth"
	"github.com/open-rails/openrails/internal/stripemock"
)

// stripeUsageBillingWorld builds a usage-billed Stripe customer with a saved
// Stripe card set as default (carrying an active unscheduled mandate) and a
// $30 USD credit line billed on the 25th, at $10/unit.
func stripeUsageBillingWorld(t *testing.T, configure ...func(*world)) (*authorityWorld, *providerLedger, billing.CustomerID, billing.PaymentMethod) {
	t.Helper()
	changes := append([]func(*world){func(w *world) {
		w.clock.advanceTo(dayOfMonth(w.clock.Now(), 24).Add(12 * time.Hour))
		m := cfgMerchant(w.cfg, "alpha")
		m.UsageBilling = &billing.UsageBillingSettings{
			BillingDay: 25,
			Currencies: []billing.UsageBillingCurrency{{
				Currency:             "USD",
				CreditLimit:          money("30 USD"),
				MinimumInvoiceAmount: money("1 USD"),
				DelinquencyGraceDays: ptr(0),
				DelinquencyFloor:     ptr(catalog.Decimal("0")),
			}},
		}
		setCfgMerchant(&w.cfg, "alpha", m)
	}}, configure...)
	a, p := newPaymentWorld(t, changes...)
	usageMeter(t, a.alpha, 10_000_000)
	customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
	psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
	require.NoError(t, err)
	require.Len(t, psps.Items, 1)
	status, raw := a.request(t, http.MethodPost, "/v1/me/payment-methods", a.aliceToken, billing.CreatePaymentMethodParams{
		PSPID: psps.Items[0].ID,
		Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"}),
	})
	require.Equal(t, http.StatusCreated, status, string(raw))
	var saved billing.PaymentMethod
	require.NoError(t, json.Unmarshal(raw, &saved))
	setDefaultCard(t, a, a.aliceToken, saved.ID)
	return a, p, customer, saved
}

func TestStripeInvoiceCollectionEnginePI(t *testing.T) {
	t.Run("OR-J26-S88", func(t *testing.T) {
		t.Run("engine-payment-intent-settles-without-stripe-invoicing", func(t *testing.T) {
			a, p, customer, _ := stripeUsageBillingWorld(t)
			oneUsage(t, a.alpha, usageInput(customer, "stripe-pi-usage", 3))
			a.clock.Advance(time.Second)
			fleet := startFleet(t, a.world)
			runUsageDue(t, fleet)

			eventually(t, func() bool {
				return oneUsageInvoice(t, a, customer).Status == billing.InvoicePaid
			}, 20*time.Second, 20*time.Millisecond, "Stripe usage invoice must settle via Engine PaymentIntent")

			inv := oneUsageInvoice(t, a, customer)
			require.Equal(t, billing.InvoicePaid, inv.Status)
			require.Equal(t, decUSD(30_000_000), inv.Usage.AmountPaid)
			require.Equal(t, decUSD(0), inv.Usage.AmountDue)

			// Verify Engine PaymentIntent path was used and ZERO Stripe Invoices were created.
			pis := p.core.Submitted("/v1/payment_intents")
			require.Len(t, pis, 1)
			require.Equal(t, "3000", pis[0].Form.Get("amount"))
			require.Equal(t, "usd", pis[0].Form.Get("currency"))
			require.Equal(t, "true", pis[0].Form.Get("off_session"))
			require.Equal(t, "true", pis[0].Form.Get("confirm"))
			require.NotEmpty(t, pis[0].Form.Get("metadata[openrails_engine_operation]"))
			require.NotEmpty(t, pis[0].Form.Get("metadata[openrails_agreement]"))
			require.Empty(t, p.core.Submitted("/v1/invoices"), "Stripe Invoicing must not be called")
			require.Empty(t, p.core.Submitted("/v1/invoiceitems"), "Stripe InvoiceItems must not be called")
			require.Empty(t, p.core.Unexpected())

			// Verify qualified_receipt uses stripe_engine (not legacy stripe) and
			// operation ID / Stripe Idempotency-Key are obligation-derived.
			var actionID uuid.UUID
			var pspID uuid.UUID
			var idempKey string
			var evidence []byte
			require.NoError(t, a.pool.QueryRow(t.Context(),
				"SELECT id, psp_id, idempotency_key, result_evidence FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
					" WHERE merchant_id=$1 AND intent_type=$2 ORDER BY created_at DESC LIMIT 1",
				a.alpha.MerchantID().UUID(), intents.TypeInvoiceCollection).Scan(&actionID, &pspID, &idempKey, &evidence))
			expectedOpID := intents.InvoiceCollectionOperationID(a.alpha.MerchantID().UUID(), pspID, inv.ID.UUID(), idempKey)
			require.Equal(t, expectedOpID, actionID, "invoice_collection action ID must be obligation-derived")
			require.Equal(t, actionID.String(), pis[0].Form.Get("metadata[openrails_engine_operation]"))
			require.Equal(t, "engine:"+expectedOpID.String(), pis[0].IdempotencyKey)
			var ev struct {
				QualifiedReceipt struct {
					StripeEngine *struct {
						PaymentIntentID string `json:"payment_intent_id"`
						ChargeID        string `json:"charge_id"`
					} `json:"stripe_engine"`
					Stripe any `json:"stripe"`
				} `json:"qualified_receipt"`
			}
			require.NoError(t, json.Unmarshal(evidence, &ev))
			require.NotNil(t, ev.QualifiedReceipt.StripeEngine)
			require.True(t, strings.HasPrefix(ev.QualifiedReceipt.StripeEngine.PaymentIntentID, "pi_"))
			require.True(t, strings.HasPrefix(ev.QualifiedReceipt.StripeEngine.ChargeID, "ch_"))
			require.Nil(t, ev.QualifiedReceipt.Stripe)
			require.Len(t, p.effects(t), 1)
			require.EqualValues(t, 3000, p.effects(t)[0].Amount)
		})

		t.Run("decline-cancels-pi-duns-and-retries", func(t *testing.T) {
			a, p, customer, _ := stripeUsageBillingWorld(t)
			p.core.SetDecline("4242", "insufficient_funds")
			oneUsage(t, a.alpha, usageInput(customer, "stripe-pi-decline", 3))
			a.clock.Advance(time.Second)
			fleet := startFleet(t, a.world)
			runUsageDue(t, fleet)

			// Wait for the first attempt to decline, cancel the PI, and schedule retry.
			var firstActionID uuid.UUID
			var firstStatus string
			var firstEvidence []byte
			eventually(t, func() bool {
				err := a.pool.QueryRow(t.Context(),
					"SELECT id, status, result_evidence FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
						" WHERE merchant_id=$1 AND intent_type=$2 ORDER BY created_at ASC LIMIT 1",
					a.alpha.MerchantID().UUID(), intents.TypeInvoiceCollection).Scan(&firstActionID, &firstStatus, &firstEvidence)
				return err == nil && firstStatus == intents.StatusFailedTerminal
			}, 20*time.Second, 20*time.Millisecond, "declined Stripe PI must cancel and finalize as failed_terminal")

			// Verify the declined PI was canceled and refusal custody sealed.
			pis := p.core.Submitted("/v1/payment_intents")
			require.Len(t, pis, 1)
			var declEv struct {
				Declined    bool   `json:"declined"`
				FailureCode string `json:"failure_code"`
				PI          string `json:"stripe_payment_intent_id"`
			}
			require.NoError(t, json.Unmarshal(firstEvidence, &declEv))
			require.True(t, declEv.Declined)
			require.Equal(t, "insufficient_funds", declEv.FailureCode)
			require.True(t, strings.HasPrefix(declEv.PI, "pi_"))
			cancels := p.core.Submitted("/v1/payment_intents/" + declEv.PI + "/cancel")
			require.Len(t, cancels, 1, "declined PI must be canceled before releasing the invoice")
			require.Empty(t, p.effects(t))

			inv := oneUsageInvoice(t, a, customer)
			require.Equal(t, billing.InvoiceOpen, inv.Status)
			c := mustInvoiceCase(t, a.world, inv.ID.UUID())
			require.NotNil(t, c.declines)
			require.Equal(t, 1, *c.declines)
			require.NotNil(t, c.next)

			// Advance to retry time, clear decline, and verify retry succeeds via a second Engine PI.
			p.core.SetDecline("4242", "")
			a.clock.advanceTo(*c.next)
			runUsageDue(t, fleet)
			eventually(t, func() bool {
				return oneUsageInvoice(t, a, customer).Status == billing.InvoicePaid
			}, 20*time.Second, 20*time.Millisecond, "scheduled retry must succeed")
			require.Len(t, p.core.Submitted("/v1/payment_intents"), 2)
			retryPIs := p.core.Submitted("/v1/payment_intents")
			require.NotEqual(t, retryPIs[0].IdempotencyKey, retryPIs[1].IdempotencyKey, "retry after terminal decline must derive a distinct Stripe idempotency key")
			require.Empty(t, p.core.Submitted("/v1/invoices"))
			require.Empty(t, p.core.Unexpected())
			require.Len(t, p.effects(t), 1)
			require.EqualValues(t, 3000, p.effects(t)[0].Amount)
		})

		t.Run("three-ds-challenge-awaits-customer-and-confirms", func(t *testing.T) {
			a, p, customer, _ := stripeUsageBillingWorld(t)
			p.core.SetDecline("4242", "auth")
			oneUsage(t, a.alpha, usageInput(customer, "stripe-pi-3ds", 3))
			a.clock.Advance(time.Second)
			fleet := startFleet(t, a.world)
			runUsageDue(t, fleet)

			// Wait for the usage invoice to enter requires_action awaiting customer 3DS.
			var inv billing.Invoice
			eventually(t, func() bool {
				inv = oneUsageInvoice(t, a, customer)
				return inv.Status == billing.InvoiceOpen && inv.Payment.Status == billing.PaymentIntentRequiresAction
			}, 20*time.Second, 20*time.Millisecond, "3DS challenge must move usage invoice to requires_action")
			require.Empty(t, p.effects(t))
			require.True(t, factEmitted(t, a.alpha, "payment_authentication_required", customer))

			// Customer reads their invoice and receives the Stripe authenticate next_action.
			status, raw := a.request(t, http.MethodGet, "/v1/me/invoices/"+inv.ID.String(), a.aliceToken, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			var meInv billing.Invoice
			require.NoError(t, json.Unmarshal(raw, &meInv))
			require.Equal(t, billing.PaymentIntentRequiresAction, meInv.Payment.Status)
			require.NotNil(t, meInv.Payment.NextAction)
			require.Equal(t, "authenticate", meInv.Payment.NextAction.Type)
			piID := meInv.Payment.NextAction.Payload["payment_intent_id"]
			secret := meInv.Payment.NextAction.Payload["client_secret"]
			require.True(t, strings.HasPrefix(piID, "pi_"))
			require.True(t, strings.HasPrefix(secret, piID+"_secret_"))

			// Customer completes 3DS at Stripe, then confirms the invoice.
			require.True(t, p.core.Authenticate(piID))
			status, raw = a.request(t, http.MethodPost, "/v1/me/invoices/"+inv.ID.String()+"/confirm", a.aliceToken, map[string]any{})
			require.Equal(t, http.StatusOK, status, string(raw))
			var confirmed billing.Invoice
			require.NoError(t, json.Unmarshal(raw, &confirmed))
			require.Equal(t, billing.InvoicePaid, confirmed.Status)
			require.Equal(t, decUSD(30_000_000), confirmed.Usage.AmountPaid)
			require.Equal(t, decUSD(0), confirmed.Usage.AmountDue)
			require.Len(t, p.core.Submitted("/v1/payment_intents"), 1, "confirmation must settle the original PI, never create a second")
			require.Empty(t, p.core.Submitted("/v1/invoices"))
			require.Empty(t, p.core.Unexpected())
			require.Len(t, p.effects(t), 1)
			require.EqualValues(t, 3000, p.effects(t)[0].Amount)
		})
	})

	t.Run("OR-J26-S89", func(t *testing.T) {
		stage := func(t *testing.T) (*failoverHarness, *checkout.InvoiceCollectionHandler, gen.BillingAction, context.Context) {
			t.Helper()
			h := newFailoverHarness(t, func(w *world) {
				w.clock.advanceTo(dayOfMonth(w.clock.Now(), 24).Add(12 * time.Hour))
			})
			a := h.a
			_, err := a.alphaRemote.Merchant().Update(t.Context(), billing.UpdateMerchantConfigurationParams{
				MerchantSettings: &billing.MerchantSettings{
					UsageBilling: &billing.UsageBillingSettings{
						BillingDay: 25,
						Currencies: []billing.UsageBillingCurrency{{
							Currency: "USD", CreditLimit: money("30 USD"), MinimumInvoiceAmount: money("1 USD"),
							DelinquencyGraceDays: ptr(0), DelinquencyFloor: ptr(catalog.Decimal("0")),
						}},
					},
					PSPRouting: &[]billing.PSPRoutingRule{{Prefer: []string{"nmi-primary", "nmi-backup"}}},
					PaymentFailover: &billing.PaymentFailoverSettings{
						Enabled: true, MaxHops: ptr(1), AllowMIT: true, FailoverPSPKeys: []string{"nmi-backup"},
						CircuitBreaker: &billing.PSPCircuitBreakerSettings{Enabled: true},
					},
				},
			})
			require.NoError(t, err)
			for _, psp := range []*billing.PSP{h.pspPrimary, h.pspBackup} {
				key := "usage-card-" + psp.Key
				price := oneTimePrice(t, a, key, amount("5 USD"))
				status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
					Lines: []billing.LineParams{{PriceID: price}}, ExpectedTotal: ptr(decUSD(5_000_000)), Reusable: ptr(true),
					Payment: &billing.PaymentParams{Token: h.vendor.collect(merchantBTTenant), PSPID: &psp.ID, BillingDetails: billedTo("US", "10001")},
				}, map[string]string{"Idempotency-Key": key})
				require.Equal(t, http.StatusCreated, status, string(raw))
				require.Equal(t, billing.CheckoutSessionComplete, readCheckout(t, raw).Status)
			}
			status, raw := a.request(t, http.MethodGet, "/v1/me/payment-methods", a.aliceToken, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			var methods billing.ListPage[billing.PaymentMethod]
			require.NoError(t, json.Unmarshal(raw, &methods))
			require.Len(t, methods.Items, 1)
			setDefaultCard(t, a, a.aliceToken, methods.Items[0].ID)

			usageMeter(t, a.alpha, 10_000_000)
			setControl(t, a.world, "writes", "readonly", a.alpha.MerchantID())
			customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
			oneUsage(t, a.alpha, usageInput(customer, "unavailable-psp", 3))
			a.clock.Advance(time.Second)
			fleet := quietFleet(t, a.world)
			runUsageDue(t, fleet)
			var opID uuid.UUID
			eventually(t, func() bool {
				err := a.pool.QueryRow(t.Context(), "SELECT id FROM "+booksTable(a.world, "actions")+
					" WHERE merchant_id=$1 AND intent_type=$2 AND status=$3",
					a.alpha.MerchantID().UUID(), intents.TypeInvoiceCollection, intents.StatusPending).Scan(&opID)
				return err == nil
			}, 20*time.Second, 20*time.Millisecond, "readonly must stage an unsubmitted invoice collection")
			require.NoError(t, fleet.StopAndCancel(t.Context()))
			setControl(t, a.world, "writes", "full", a.alpha.MerchantID())

			runtime := internalengine.Graph(a.engine).Runtime
			ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
			claimed, ok, err := intents.NewStore(runtime.DB).ClaimNowByID(ctx, opID, a.clock.Now(), time.Minute)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, ptr(h.pspPrimary.ID.UUID()), claimed.PspID)
			require.NotNil(t, claimed.FailoverGroupID)
			payload, err := intents.DecodeInvoiceCollectionPayload(claimed)
			require.NoError(t, err)
			require.True(t, payload.Instrument.Proxied())
			handler := checkout.NewInvoiceCollectionHandler(runtime.DB, runtime.MoneyCharger, runtime.CollectionResolver, runtime.Invoices, runtime.Posture(), a.clock)
			handler.Breaker = runtime.Collector.Breaker()
			handler.PSPDisarmed = runtime.PSPPostureDisarmed
			relevance, err := handler.CheckRelevance(ctx, claimed)
			require.NoError(t, err)
			require.True(t, relevance.Applicable)
			return h, handler, claimed, ctx
		}

		t.Run("unavailable-psp-cannot-cascade-after-invoice-amount-changes", func(t *testing.T) {
			h, handler, claimed, ctx := stage(t)
			handler.Breaker.RecordFailure(ctx, claimed.MerchantID, *claimed.PspID, psphealth.DefaultBreakerConfig(), 0, true)
			// A partial payment lands after relevance was checked.
			_, err := h.a.pool.Exec(ctx, "UPDATE "+booksTable(h.a.world, "invoices")+" SET amount_paid=amount_paid+$2 WHERE id=$1", *claimed.InvoiceID, usd)
			require.NoError(t, err)

			outcome := handler.Execute(ctx, claimed)
			group, err := intents.NewStore(handler.DB).ListByFailoverGroup(ctx, *claimed.FailoverGroupID)
			require.NoError(t, err)
			require.Len(t, group, 1, "the old amount cannot be handed to the backup PSP")
			require.Equal(t, intents.OutcomeTerminal, outcome.Class, outcome.Reason)
			require.Equal(t, intents.NonexecutionPSPUnavailable, outcome.Evidence["not_executed_code"])
			replay := handler.Verify(ctx, claimed)
			require.Equal(t, outcome.Class, replay.Class)
			require.Equal(t, outcome.Reason, replay.Reason)
			require.Equal(t, outcome.Evidence, replay.Evidence)
			require.Equal(t, 1, saleAttemptCount(h.nmiPrimary))
			require.Equal(t, 1, saleAttemptCount(h.nmiBackup))
		})

		t.Run("unavailable-psp-parks-behind-another-live-payment", func(t *testing.T) {
			h, handler, claimed, ctx := stage(t)
			store := intents.NewStore(handler.DB)
			p, err := intents.DecodeInvoiceCollectionPayload(claimed)
			require.NoError(t, err)
			p.PaymentID = uuid.New()
			owner, err := store.Enqueue(ctx, intents.EnqueueParams{
				MerchantID: claimed.MerchantID, Provider: claimed.Rail, IntentType: claimed.IntentType,
				CustomerID: claimed.CustomerID, InvoiceID: claimed.InvoiceID, PaymentMethodID: claimed.PaymentMethodID,
				Amount: claimed.Amount, Currency: p.Currency, PspID: *claimed.PspID, Payload: p,
				IdempotencyKey: "concurrent-invoice-payment", NextAttemptAt: h.a.clock.Now(), Origin: intents.OriginSystem,
			})
			require.NoError(t, err)
			require.NoError(t, handler.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				d := handler.DB.NewWithPgxTx(tx)
				row, err := d.Gen(ctx).LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: claimed.MerchantID, ID: p.InvoiceID})
				if err != nil {
					return err
				}
				return usage.StartCollection(ctx, d, row, owner.ID, *claimed.PspID, p.PaymentMethodID, p.Amount, h.a.clock.Now())
			}))
			handler.Breaker.RecordFailure(ctx, claimed.MerchantID, *claimed.PspID, psphealth.DefaultBreakerConfig(), 0, true)

			outcome := handler.Execute(ctx, claimed)
			group, err := store.ListByFailoverGroup(ctx, *claimed.FailoverGroupID)
			require.NoError(t, err)
			require.Len(t, group, 1, "the invoice already has a live payment")
			require.Equal(t, intents.OutcomeParked, outcome.Class, outcome.Reason)
			require.Equal(t, intents.StatusInFlight, group[0].Status)
			row, err := handler.DB.Gen(ctx).GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: claimed.MerchantID, ID: p.InvoiceID})
			require.NoError(t, err)
			require.Equal(t, &owner.ID, row.CollectionActionID)
			require.Equal(t, string(billing.PaymentIntentProcessing), row.PaymentStatus)
			require.Equal(t, 1, saleAttemptCount(h.nmiPrimary))
			require.Equal(t, 1, saleAttemptCount(h.nmiBackup))

			evidence := map[string]any{"not_executed": true, "declined": false, "not_executed_code": "instrument_changed", "failure_message": "frozen instrument changed"}
			terminal := intents.TerminalWithEvidence("frozen instrument changed", evidence)
			require.NoError(t, handler.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				return intents.NewStore(handler.DB.NewWithPgxTx(tx)).CompleteInvoiceCollection(ctx, claimed, terminal, h.a.clock.Now())
			}))
			for _, replay := range []intents.Outcome{handler.Verify(ctx, claimed), handler.Execute(ctx, claimed)} {
				require.Equal(t, terminal.Class, replay.Class, replay.Reason)
				require.Equal(t, terminal.Reason, replay.Reason)
				require.Equal(t, evidence, replay.Evidence)
			}
			require.Equal(t, 1, saleAttemptCount(h.nmiPrimary))
			require.Equal(t, 1, saleAttemptCount(h.nmiBackup))
		})

		t.Run("unavailable-psp-verifies-a-concurrent-submission", func(t *testing.T) {
			h, handler, claimed, ctx := stage(t)
			breaker := handler.Breaker
			breaker.RecordFailure(ctx, claimed.MerchantID, *claimed.PspID, psphealth.DefaultBreakerConfig(), 0, true)
			h.a.clock.advanceTo(breaker.Status(ctx, claimed.MerchantID, *claimed.PspID).OpenUntil)

			// Pause the first worker after it loads its unsubmitted snapshot.
			reading, resume := make(chan struct{}), make(chan struct{})
			resumeRead := sync.OnceFunc(func() { close(resume) })
			var firstRead atomic.Bool
			h.nmiPrimary.Intercept(func(r *http.Request) bool {
				return strings.HasSuffix(r.URL.Path, "/query.php")
			}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
				if firstRead.CompareAndSwap(false, true) {
					close(reading)
					select {
					case <-resume:
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
				}
				return serve(), nil
			})
			send := h.nmiPrimary.Hold(func(r *http.Request) bool {
				return strings.HasSuffix(r.URL.Path, "/transact.php")
			}, nmimock.HoldRequest)
			var workers sync.WaitGroup
			defer workers.Wait()
			defer send.Release()
			defer resumeRead()
			stale, active := make(chan intents.Outcome, 1), make(chan intents.Outcome, 1)
			workers.Go(func() { stale <- handler.Execute(ctx, claimed) })
			select {
			case <-reading:
			case <-time.After(10 * time.Second):
				t.Fatal("first worker did not reach the history read")
			}
			// Recovery found the action still unsent and made it claimable again.
			store := intents.NewStore(handler.DB)
			require.NoError(t, store.MarkFailedRetryable(ctx, claimed, h.a.clock.Now(), "unsubmitted action recovered"))
			reclaimed, ok, err := store.ClaimNowByID(ctx, claimed.ID, h.a.clock.Now(), time.Minute)
			require.NoError(t, err)
			require.True(t, ok)
			require.Greater(t, reclaimed.ClaimToken, claimed.ClaimToken)
			workers.Go(func() { active <- handler.Execute(ctx, reclaimed) })
			select {
			case <-send.Arrived():
			case <-time.After(10 * time.Second):
				t.Fatal("second worker did not fence and dispatch")
			}

			fenced, err := store.Get(ctx, claimed.ID)
			require.NoError(t, err)
			require.NotEmpty(t, intents.EvidenceString(fenced, "submitted_at"))
			resumeRead()
			outcome := <-stale
			require.Equal(t, intents.OutcomeAmbiguous, outcome.Class)
			require.Equal(t, "no exact provider receipt; no automatic resend", outcome.Reason)
			group, err := store.ListByFailoverGroup(ctx, *claimed.FailoverGroupID)
			require.NoError(t, err)
			require.Len(t, group, 1)
			require.Equal(t, intents.StatusInFlight, group[0].Status)
			send.Release()
			outcome = <-active
			require.Equal(t, intents.OutcomeSucceeded, outcome.Class, outcome.Reason)
			require.Equal(t, 2, saleAttemptCount(h.nmiPrimary), "only the original provider received the invoice payment")
			require.Equal(t, 1, saleAttemptCount(h.nmiBackup))
		})

		t.Run("unavailable-psp-leaves-a-reclaimed-action-to-its-new-owner", func(t *testing.T) {
			h, handler, claimed, ctx := stage(t)
			breaker := handler.Breaker
			breaker.RecordFailure(ctx, claimed.MerchantID, *claimed.PspID, psphealth.DefaultBreakerConfig(), 0, true)
			h.a.clock.advanceTo(breaker.Status(ctx, claimed.MerchantID, *claimed.PspID).OpenUntil)

			// Pause the first worker after it loads its unsubmitted snapshot.
			reading, resume := make(chan struct{}), make(chan struct{})
			resumeRead := sync.OnceFunc(func() { close(resume) })
			var firstRead atomic.Bool
			h.nmiPrimary.Intercept(func(r *http.Request) bool {
				return strings.HasSuffix(r.URL.Path, "/query.php")
			}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
				if firstRead.CompareAndSwap(false, true) {
					close(reading)
					select {
					case <-resume:
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
				}
				return serve(), nil
			})
			var workers sync.WaitGroup
			defer workers.Wait()
			defer resumeRead()
			stale := make(chan intents.Outcome, 1)
			workers.Go(func() { stale <- handler.Execute(ctx, claimed) })
			select {
			case <-reading:
			case <-time.After(10 * time.Second):
				t.Fatal("first worker did not reach the history read")
			}
			// Recovery made the unsent action claimable and another worker
			// claimed it; it has not fenced yet. The breaker reopens before the
			// first worker resumes, so that worker sees the PSP unavailable.
			store := intents.NewStore(handler.DB)
			require.NoError(t, store.MarkFailedRetryable(ctx, claimed, h.a.clock.Now(), "unsubmitted action recovered"))
			reclaimed, ok, err := store.ClaimNowByID(ctx, claimed.ID, h.a.clock.Now(), time.Minute)
			require.NoError(t, err)
			require.True(t, ok)
			require.Greater(t, reclaimed.ClaimToken, claimed.ClaimToken)
			breaker.RecordFailure(ctx, claimed.MerchantID, *claimed.PspID, psphealth.DefaultBreakerConfig(), 0, true)
			require.False(t, breaker.Status(ctx, claimed.MerchantID, *claimed.PspID).OpenUntil.Before(h.a.clock.Now()))

			resumeRead()
			outcome := <-stale
			// The claim-fenced completion refuses the stale worker, rolling back
			// its backup choice with it.
			require.NotEqual(t, intents.OutcomeTerminal, outcome.Class, outcome.Reason)
			require.NotEqual(t, intents.OutcomeSucceeded, outcome.Class, outcome.Reason)
			group, err := store.ListByFailoverGroup(ctx, *claimed.FailoverGroupID)
			require.NoError(t, err)
			require.Len(t, group, 1, "a stale worker must not queue a backup payment")
			require.Equal(t, intents.StatusInFlight, group[0].Status)
			require.Equal(t, reclaimed.ClaimToken, group[0].ClaimToken)
			require.Equal(t, 1, saleAttemptCount(h.nmiPrimary))
			require.Equal(t, 1, saleAttemptCount(h.nmiBackup))
		})
		t.Run("spent-budget-rolls-back-the-first-submission-fence", func(t *testing.T) {
			profile := newStatementProfile()
			a, p, customer, method := stripeUsageBillingWorld(t, profile.traced(t))
			setControl(t, a.world, "writes", "readonly", a.alpha.MerchantID())
			oneUsage(t, a.alpha, usageInput(customer, "stripe-first-fence-budget", 3))
			a.clock.Advance(time.Second)
			fleet := quietFleet(t, a.world)
			runUsageDue(t, fleet)

			var opID, invoiceID, pspID uuid.UUID
			eventually(t, func() bool {
				err := a.pool.QueryRow(t.Context(), "SELECT id, invoice_id, psp_id FROM "+booksTable(a.world, "actions")+
					" WHERE merchant_id=$1 AND intent_type=$2 AND status=$3 AND result_evidence->>'submitted_at' IS NULL",
					a.alpha.MerchantID().UUID(), intents.TypeInvoiceCollection, intents.StatusPending).Scan(&opID, &invoiceID, &pspID)
				return err == nil
			}, 20*time.Second, 20*time.Millisecond, "readonly must stage an unsubmitted Stripe invoice collection")
			require.NoError(t, fleet.StopAndCancel(t.Context()))
			for range 10 {
				seedInvoiceAuthorization(t, a.world, billing.InvoiceID(invoiceID), method.ID, billing.PSPID(pspID), billing.RailStripe,
					a.clock.Now().Add(-time.Minute), map[string]any{"released_unconfirmed": true})
			}
			setControl(t, a.world, "writes", "full", a.alpha.MerchantID())

			runner := internalengine.Graph(a.engine).Runtime.IntentRunner()
			ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
			stats, _ := profile.measure(func() {
				attempt, err := runner.ExecuteNowByID(ctx, opID)
				require.NoError(t, err)
				require.Equal(t, intents.StatusFailedTerminal, attempt.Status)
				require.Equal(t, ptr("card authorization retry budget spent"), attempt.LastFailureReason)
				require.Empty(t, intents.EvidenceString(attempt, "submitted_at"))
			})
			require.Equal(t, 1, stats["RecordActionProgressIfAbsent"].n, "the budget must reject the send after the fence write")
			require.Empty(t, p.core.Submitted("/v1/payment_intents"))
		})

		t.Run("lost-post-resends-under-obligation-key-and-refuses-early-release-on-skewed-ahead-clock", func(t *testing.T) {
			a, p, customer, method := stripeUsageBillingWorld(t)
			runner := internalengine.Graph(a.engine).Runtime.IntentRunner()
			ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())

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
						Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"api_error","message":"lost usage POST"}}`)),
					}, nil
				}
				return serve(), nil
			})

			oneUsage(t, a.alpha, usageInput(customer, "stripe-p6-resend", 3))
			a.clock.Advance(time.Second)
			fleet := startFleet(t, a.world)
			runUsageDue(t, fleet)

			var opID, pspID uuid.UUID
			var idempKey string
			eventually(t, func() bool {
				var status string
				err := a.pool.QueryRow(t.Context(),
					"SELECT id, psp_id, idempotency_key, status FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
						" WHERE merchant_id=$1 AND intent_type=$2 ORDER BY created_at DESC LIMIT 1",
					a.alpha.MerchantID().UUID(), intents.TypeInvoiceCollection).Scan(&opID, &pspID, &idempKey, &status)
				return err == nil && status == intents.StatusUnknownNeedsVerify
			}, 20*time.Second, 20*time.Millisecond, "lost usage POST must land in unknown_needs_verify")
			require.NoError(t, fleet.StopAndCancel(t.Context()))

			inv := oneUsageInvoice(t, a, customer)
			expectedOpID := intents.InvoiceCollectionOperationID(a.alpha.MerchantID().UUID(), pspID, inv.ID.UUID(), idempKey)
			require.Equal(t, expectedOpID, opID)

			// Skewed replayer clock +25h ahead while DB clock is still inside 24h:
			// operator --not-executed must still be refused until DB clock passes 24h.
			a.clock.Advance(25 * time.Hour)
			_, err := runner.Resolve(ctx, opID, intents.Resolution{NotExecuted: true, Actor: "operator", Reason: "Skewed app clock claims 25h elapsed"})
			require.ErrorIs(t, err, intents.ErrResolutionRejected, "skewed app clock ahead of DB time must not allow premature --not-executed release")

			for range 10 {
				seedInvoiceAuthorization(t, a.world, inv.ID, method.ID, billing.PSPID(pspID), billing.RailStripe,
					a.clock.Now().Add(-time.Minute), map[string]any{"released_unconfirmed": true})
			}

			// Verify arms resend and Execute resends with the exact same obligation key.
			armed, err := runner.VerifyByID(ctx, opID)
			require.NoError(t, err)
			require.Equal(t, intents.StatusFailedRetryable, armed.Status)
			settled, err := runner.ExecuteNowByID(ctx, opID)
			require.NoError(t, err)
			require.Equal(t, intents.StatusSucceeded, settled.Status)

			keysMu.Lock()
			keys := append([]string(nil), seenKeys...)
			keysMu.Unlock()
			require.Len(t, keys, 2)
			require.Equal(t, "engine:"+expectedOpID.String(), keys[0])
			require.Equal(t, keys[0], keys[1], "resend must reuse the exact obligation-derived Stripe idempotency key")
			require.Equal(t, billing.InvoicePaid, oneUsageInvoice(t, a, customer).Status)
		})

		t.Run("skewed-behind-replayer-clock-cannot-replay-past-db-24h-retention", func(t *testing.T) {
			a, p, customer, _ := stripeUsageBillingWorld(t)
			runner := internalengine.Graph(a.engine).Runtime.IntentRunner()
			ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())

			p.core.Intercept(stripePaymentIntentPosts, func(r *http.Request, _ func() *http.Response) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Request:    r,
					Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"api_error","message":"lost usage POST 2"}}`)),
				}, nil
			})
			oneUsage(t, a.alpha, usageInput(customer, "stripe-p6-expired", 3))
			a.clock.Advance(time.Second)
			fleet := startFleet(t, a.world)
			runUsageDue(t, fleet)

			var opID uuid.UUID
			eventually(t, func() bool {
				var status string
				err := a.pool.QueryRow(t.Context(),
					"SELECT id, status FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
						" WHERE merchant_id=$1 AND intent_type=$2 ORDER BY created_at DESC LIMIT 1",
					a.alpha.MerchantID().UUID(), intents.TypeInvoiceCollection).Scan(&opID, &status)
				return err == nil && status == intents.StatusUnknownNeedsVerify
			}, 20*time.Second, 20*time.Millisecond, "lost usage POST must land in unknown_needs_verify")
			require.NoError(t, fleet.StopAndCancel(t.Context()))

			// Clear intercept so any illegal resend would create a PaymentIntent.
			p.core.ClearIntercepts()

			// Advance app clock by 22h (past 5m settle delay, well inside 24h on the
			// skewed replayer's app clock — simulating a replayer clock >2h behind)
			// while DB clock has passed 24h05m.
			a.clock.Advance(22 * time.Hour)
			ageSubmission(t, a.world, opID, 24*time.Hour+5*time.Minute)

			pastWindow, err := runner.VerifyByID(ctx, opID)
			require.NoError(t, err)
			require.Equal(t, intents.StatusUnknownNeedsVerify, pastWindow.Status, "skewed replayer clock behind DB time must never arm resend past Stripe's 24h DB retention")
			require.Empty(t, intents.EvidenceString(pastWindow, "resend_armed"))
			require.Empty(t, p.effects(t), "no PaymentIntent may be created past DB-clock 24h retention")
		})
	})
}
