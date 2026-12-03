//go:build integration

package critical_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/require"
)

func TestEnrollmentContracts(t *testing.T) {
	t.Run("OR-J13-S02/concurrent-signup-key-creates-one-membership-and-charge", func(t *testing.T) {
		a, p := newPaymentWorld(t, func(w *world) { w.clock.Advance(-30 * 24 * time.Hour) })
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "concurrent-member", DisplayName: "Concurrent member", Entitlements: []string{"concurrent:member"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 10_000_000, BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)}})
		require.NoError(t, err)
		token := p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
		input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(int64(10_000_000)), Reusable: ptr(true), Payment: &billing.PaymentParams{Token: token}}
		type response struct {
			status int
			raw    []byte
			err    error
		}
		begin := make(chan struct{})
		answers := make(chan response, 2)
		for range 2 {
			go func() {
				<-begin
				status, raw, err := a.do(t.Context(), http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "one-membership"})
				answers <- response{status, raw, err}
			}()
		}
		close(begin)
		var accepted []billing.CheckoutSession
		for range 2 {
			r := <-answers
			require.NoError(t, r.err)
			if r.status == http.StatusConflict {
				var refused struct {
					Error struct {
						Code string `json:"code"`
					} `json:"error"`
				}
				require.NoError(t, json.Unmarshal(r.raw, &refused))
				require.Contains(t, []string{"idempotency_key_in_use", "payment_in_progress"}, refused.Error.Code, string(r.raw))
				continue
			}
			require.Contains(t, []int{http.StatusCreated, http.StatusOK}, r.status, string(r.raw))
			session := readCheckout(t, r.raw)
			if session.Status == billing.CheckoutSessionOpen {
				require.Equal(t, billing.PaymentIntentProcessing, session.Payment.Status)
				require.Nil(t, session.InvoiceID)
			} else {
				require.Equal(t, billing.CheckoutSessionComplete, session.Status)
				require.NotNil(t, session.InvoiceID)
			}
			accepted = append(accepted, session)
		}
		require.NotEmpty(t, accepted)
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "one-membership"})
		require.Equal(t, http.StatusOK, status, string(raw))
		replay := readCheckout(t, raw)
		paid := paidCheckoutInvoice(t, a, raw)
		for _, session := range accepted {
			require.Equal(t, replay.ID, session.ID)
			if session.InvoiceID != nil {
				require.Equal(t, paid.ID, *session.InvoiceID)
			}
		}
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		invoices, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Len(t, invoices.Items, 1)
		require.Equal(t, paid.ID, invoices.Items[0].ID)
		subscriptions, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), a.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Len(t, subscriptions.Items, 1)
		require.Equal(t, billing.SubscriptionActive, subscriptions.Items[0].Status)
		require.Len(t, p.effects(t), 1)
		require.EqualValues(t, 1000, p.effects(t)[0].Amount)
		events, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Types: []string{"payment.settled", "invoice.paid"}, Limit: 100})
		require.NoError(t, err)
		require.Len(t, events.Events, 2)
	})
	t.Run("OR-J13-S03/imported-paid-introduction-retains-first-and-recurring-terms", func(t *testing.T) {
		for _, introDays := range []int{2, 14} {
			t.Run(fmt.Sprintf("intro-%d-days-to-seven", introDays), func(t *testing.T) {
				a, p := newNMIWorld(t)
				p.core.AddPlan(nmimock.Plan{ID: "intro-weekly", Name: "Weekly after introduction", Amount: "10.00", Days: max(7, introDays)})
				product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "imported-intro", DisplayName: "Imported introduction", Entitlements: []string{"intro:member"}})
				require.NoError(t, err)
				price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "intro-weekly", PSP: "nmi", PlanID: "intro-weekly", Currency: "USD"})
				require.NoError(t, err)
				// A legacy introduction may be longer than the accepted recurring
				// interval. Catalog metadata is no authority to rewrite that agreement.
				p.core.AddPlan(nmimock.Plan{ID: "intro-weekly", Name: "Weekly after introduction", Amount: "10.00", Days: 7})
				start, due := a.clock.Now(), a.clock.Now().Add(time.Duration(introDays)*24*time.Hour)
				customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
				book := billing.DeclaredBilling{AsOf: start, DefaultPSP: billing.PSPRef{Key: "nmi"}}
				// NMI charged the $2 introduction, then bills $10 a week from due.
				schedule, _ := nmiMember(t, p, &book, price.ID, customer, "intro-membership", func(s *nmimock.Schedule) {
					s.Plan, s.Amount, s.NextBilling = "intro-weekly", "2.00", due
				})
				p.core.EditSchedule(schedule, func(s *nmimock.Schedule) { s.Amount = "10.00" })
				require.NoError(t, p.persist(t.Context()))
				landBook(t, a.alpha, book)
				settleImport(t, a.world)
				subs, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), a.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: customer})
				require.NoError(t, err)
				require.Len(t, subs.Items, 1)
				sub, err := a.alpha.Subscriptions().Get(t.Context(), subs.Items[0].ID)
				require.NoError(t, err)
				require.Equal(t, billing.SubscriptionActive, sub.Status, "NMI's read settles the introduction")
				require.NotNil(t, sub.CurrentPeriodStartsAt)
				require.NotNil(t, sub.CurrentPeriodEndsAt)
				require.Equal(t, start, *sub.CurrentPeriodStartsAt)
				require.Equal(t, due, *sub.CurrentPeriodEndsAt)
				payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customer})
				require.NoError(t, err)
				require.Len(t, payments.Items, 1)
				require.EqualValues(t, 2_000_000, payments.Items[0].Amount)
				p.money(t, 1, 200)
				p.core.AddScheduleSale(schedule, due)
				p.core.EditSchedule(schedule, func(s *nmimock.Schedule) {
					s.NextBilling = due.Add(7 * 24 * time.Hour)
					if introDays > 7 {
						// The provider has deferred a later debit. That future
						// roster date is not payment for a second interval.
						s.NextBilling = due.Add(14 * 24 * time.Hour)
					}
				})
				require.NoError(t, p.persist(t.Context()))
				a.clock.Advance(due.Sub(a.clock.Now()) + 25*time.Hour)
				fleet := startFleet(t, a.world)
				runRegistered(t, fleet, "openrails.billing_pass", 2)
				var observed *billing.Subscription
				require.Eventually(t, func() bool {
					observed, err = a.alpha.Subscriptions().Get(t.Context(), sub.ID)
					return err == nil && observed.CurrentPeriodStartsAt.Equal(due)
				}, 20*time.Second, 20*time.Millisecond, "the verifier's read of the overdue renewal records NMI's charge")
				t.Logf("intro %d days: settled public period %s through %s; accepted recurring end %s", introDays, observed.CurrentPeriodStartsAt.Format(time.RFC3339), observed.CurrentPeriodEndsAt.Format(time.RFC3339), due.Add(7*24*time.Hour).Format(time.RFC3339))
				history, err := invoke[*billing.ListPage[billing.Renewal]](t.Context(), a.alpha, "ListRenewals", billing.RenewalListParams{SubscriptionID: sub.ID})
				require.NoError(t, err)
				require.Len(t, history.Items, 1)
				require.EqualValues(t, 10_000_000, history.Items[0].Amount)
				require.Equal(t, "collected", history.Items[0].Outcome)
				require.Eventually(t, func() bool {
					read, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
					return err == nil && read.CurrentPeriodEndsAt.Equal(due.Add(7*24*time.Hour))
				}, 20*time.Second, 20*time.Millisecond)
				payments, err = invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customer})
				require.NoError(t, err)
				require.Len(t, payments.Items, 2)
				require.ElementsMatch(t, []int64{2_000_000, 10_000_000}, []int64{payments.Items[0].Amount, payments.Items[1].Amount})
				p.money(t, 2, 1200)
			})
		}
	})
	t.Run("OR-J13-S04/trial-price-is-explicitly-unavailable-to-new-checkout", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "retained-trial", DisplayName: "Retained trial"})
		require.NoError(t, err)
		for _, amount := range []int64{0, 2_000_000} {
			price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "trial", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 10_000_000, BillingIntervalHours: ptr(168), TrialUnitAmount: &amount, TrialDurationHours: ptr(48)}})
			require.NoError(t, err)
			token := p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
			input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: &amount, Reusable: ptr(true), Payment: &billing.PaymentParams{Token: token}}
			status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "unsupported-trial-" + price.ID.String()})
			require.Equal(t, http.StatusUnprocessableEntity, status, string(raw))
			require.Contains(t, string(raw), "line_unavailable")
			require.Empty(t, p.effects(t))
		}
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		subs, err := invoke[*billing.ListPage[billing.Subscription]](t.Context(), a.alpha, "ListSubscriptions", billing.SubscriptionListParams{CustomerID: customer})
		require.NoError(t, err)
		require.Empty(t, subs.Items)
		facts, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Types: []string{"payment.settled", "invoice.paid"}, Limit: 100})
		require.NoError(t, err)
		require.Empty(t, facts.Events)
	})
}
