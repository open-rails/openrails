//go:build integration

package critical_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/stripemock"
)

// membershipOnCard is alice's membership of hours bought with card.
func membershipOnCard(t *testing.T, a *authorityWorld, p *providerLedger, hours int, card stripemock.Card) *billing.Subscription {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "membership", DisplayName: "Membership", Entitlements: []string{"membership:paid"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "membership-term", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 10_000_000, BillingIntervalHours: ptr(hours), AccessDurationHours: ptr(hours)}})
	require.NoError(t, err)
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(int64(10_000_000)), Reusable: ptr(true),
		Payment: &billing.PaymentParams{Token: p.core.NewPaymentMethod(card)}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "membership-on-card"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, a, raw)
	require.Equal(t, billing.InvoicePaid, invoice.Status)
	require.NotNil(t, invoice.Lines[0].SubscriptionID)
	sub, err := a.alpha.Subscriptions().Get(t.Context(), *invoice.Lines[0].SubscriptionID)
	require.NoError(t, err)
	return sub
}

func TestExpiringCard(t *testing.T) {
	// A 45-day term bought on the first of a month three months back, on a
	// card whose month ends before the renewal, in the next month: every
	// instant stays in the past.
	const hours = 45 * 24
	monthStart := func(w *world) {
		now := w.clock.Now()
		first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, -3, 0)
		w.clock.Advance(first.Sub(now))
	}
	expiring := func(a *authorityWorld) stripemock.Card {
		now := a.clock.Now()
		return stripemock.Card{Brand: "visa", Last4: "4242", ExpMonth: int(now.Month()), ExpYear: now.Year()}
	}
	t.Run("OR-J12-S31/a-card-expiring-before-its-renewal-asks-its-member-a-week-before", func(t *testing.T) {
		t.Run("expiring", func(t *testing.T) {
			a, p := newPaymentWorld(t, monthStart)
			sub := membershipOnCard(t, a, p, hours, expiring(a))
			fleet := startFleet(t, a.world)
			a.clock.Advance(sub.CurrentPeriodEndsAt.Add(-8 * 24 * time.Hour).Sub(a.clock.Now()))
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			require.Zero(t, noticeCount(t, a, "payment_method_update_required"), "eight days out the updaters still have their turn")
			a.clock.Advance(24 * time.Hour)
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			require.Eventually(t, func() bool { return noticeCount(t, a, "payment_method_update_required") == 1 }, 20*time.Second, 20*time.Millisecond,
				"a week before the renewal the card still expires before it: its member is asked")
			a.clock.Advance(24 * time.Hour)
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			require.Equal(t, 1, noticeCount(t, a, "payment_method_update_required"), "once a paid period")
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			require.NoError(t, err)
			require.Equal(t, billing.SubscriptionActive, current.Status, "a notice changes nothing of the subscription")
		})
		t.Run("valid-through-the-renewal", func(t *testing.T) {
			a, p := newPaymentWorld(t, monthStart)
			sub := membershipOnCard(t, a, p, hours, stripemock.Card{Brand: "visa", Last4: "4242"})
			fleet := startFleet(t, a.world)
			a.clock.Advance(sub.CurrentPeriodEndsAt.Add(-6 * 24 * time.Hour).Sub(a.clock.Now()))
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			require.Zero(t, noticeCount(t, a, "payment_method_update_required"))
		})
	})
}
