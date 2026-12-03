//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/reconcile/converge"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"
)

// renewedAt runs one due pass at at and waits for sub's period to start at due.
func renewedAt(t *testing.T, a *authorityWorld, fleet *river.Client[pgx.Tx], sub billing.SubscriptionID, at, due time.Time) *billing.Subscription {
	t.Helper()
	a.clock.Advance(at.Sub(a.clock.Now()))
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	require.Eventually(t, func() bool {
		current, err := a.alpha.GetSubscription(t.Context(), sub)
		return err == nil && current.CurrentPeriodStartsAt != nil && current.CurrentPeriodStartsAt.Equal(due)
	}, 20*time.Second, 20*time.Millisecond, "the renewal at %s settles", due)
	current, err := a.alpha.GetSubscription(t.Context(), sub)
	require.NoError(t, err)
	return current
}

func lastCharge(t *testing.T, p *providerLedger, count int) int64 {
	t.Helper()
	effects := p.effects(t)
	require.Len(t, effects, count)
	require.Equal(t, "charge", effects[count-1].Kind)
	return effects[count-1].Amount
}

func TestRenewalAgreements(t *testing.T) {
	t.Run("OR-J14-S06/each-paid-agreement-renews-once-and-two-refuse", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		due := *sub.CurrentPeriodEndsAt
		intents := pgx.Identifier{a.schema, "provider_intents"}.Sanitize()
		// A second paid agreement at the same boundary: the invoice's sale, twice,
		// a second collection of the same purchase.
		tag, err := a.pool.Exec(t.Context(), "INSERT INTO "+intents+` (merchant_id, rail, intent_type, subscription_id, payment_id, price_id, payload, idempotency_key, status,
			attempts, next_attempt_at, origin, origin_reason, actor, result_evidence, executed_at, psp_id, custodian_id, subject, credential,
			customer_id, invoice_id, checkout_session_id, amount, currency, bound_at)
			SELECT merchant_id, rail, intent_type, subscription_id, payment_id, price_id, payload, 'critical:second-agreement', status,
			attempts, next_attempt_at, origin, origin_reason, actor, result_evidence, executed_at, psp_id, custodian_id, subject, credential,
			customer_id, invoice_id, checkout_session_id, amount, currency, bound_at
			FROM `+intents+" WHERE merchant_id = $1 AND intent_type = 'nmi_sale' AND status = 'succeeded'", a.alpha.MerchantID().UUID())
		require.NoError(t, err)
		require.EqualValues(t, 1, tag.RowsAffected())
		a.clock.Advance(due.Sub(a.clock.Now()))
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		refused := func() []billing.Finding {
			findings, err := a.alpha.ListFindings(t.Context(), billing.FindingListParams{Type: "life.due_pass.refused"})
			require.NoError(t, err)
			return findings.Items
		}
		require.Len(t, refused(), 1, "an ambiguous agreement authorizes no charge")
		require.Equal(t, sub.ID.UUID().String(), refused()[0].SubjectKey)
		require.Contains(t, refused()[0].Evidence["error"], "engine paid agreement is missing or ambiguous")
		current, err := a.alpha.GetSubscription(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, due, *current.CurrentPeriodEndsAt)
		require.Len(t, p.effects(t), 1)

		// The invoice's sale alone renews the first period.
		_, err = a.pool.Exec(t.Context(), "DELETE FROM "+intents+" WHERE merchant_id = $1 AND idempotency_key = 'critical:second-agreement'", a.alpha.MerchantID().UUID())
		require.NoError(t, err)
		// The next pass takes it again; the period still starts at the boundary.
		current = renewedAt(t, a, fleet, sub.ID, due.Add(2*time.Minute), due)
		require.EqualValues(t, 1000, lastCharge(t, p, 2))
		require.Empty(t, refused(), "the refusal closes once the renewal is admitted")
		// That renewal's collection is the next period's agreement.
		renewedAt(t, a, fleet, sub.ID, *current.CurrentPeriodEndsAt, *current.CurrentPeriodEndsAt)
		require.EqualValues(t, 1000, lastCharge(t, p, 3))

		// An upgrade's initial membership is its subscription's agreement.
		price := upgradePrice(t, a, sub)
		a.clock.Advance(12 * time.Hour)
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", a.aliceToken, map[string]any{"price_id": price.ID}, map[string]string{"Idempotency-Key": "agreement-upgrade"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var changed billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &changed))
		require.Equal(t, "succeeded", changed.Status, string(raw))
		require.NotNil(t, changed.SubscriptionID)
		require.NotEqual(t, sub.ID, *changed.SubscriptionID)
		lastCharge(t, p, 4)
		upgraded, err := a.alpha.GetSubscription(t.Context(), *changed.SubscriptionID)
		require.NoError(t, err)
		upgraded = renewedAt(t, a, fleet, upgraded.ID, *upgraded.CurrentPeriodEndsAt, *upgraded.CurrentPeriodEndsAt)
		require.Equal(t, price.ID, *upgraded.PriceID)
		require.EqualValues(t, 2000, lastCharge(t, p, 5))
		cycles, err := a.alpha.ListRenewals(t.Context(), billing.RenewalListParams{SubscriptionID: upgraded.ID})
		require.NoError(t, err)
		require.Len(t, cycles.Items, 1)
		require.Equal(t, "collected", cycles.Items[0].Outcome)
		require.EqualValues(t, 20_000_000, cycles.Items[0].Amount)

		// Seats added mid-period change the invoice's agreement, not replace it.
		w, provider := newPaymentWorld(t, func(w *world) { w.clock.Advance(-30 * 24 * time.Hour) })
		team, err := w.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "team", DisplayName: "Team", Entitlements: []string{"team:member"}})
		require.NoError(t, err)
		seat, err := w.alpha.CreatePrice(t.Context(), billing.CreatePriceParams{ProductID: team.ID, Key: "team-day", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 10_000_000, BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24), Quantity: &catalog.Quantity{Min: 1, Max: 5}}})
		require.NoError(t, err)
		invoice := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: seat.ID, Quantity: ptr(1)}}, ExpectedTotal: ptr(int64(10_000_000)), Reusable: ptr(true),
			Payment: &billing.PaymentParams{Token: provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
		status, raw = w.request(t, http.MethodPost, "/v1/me/checkout-sessions", w.aliceToken, invoice, map[string]string{"Idempotency-Key": "team-purchase"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		bought := paidCheckoutInvoice(t, w, raw)
		require.Equal(t, billing.InvoicePaid, bought.Status, string(raw))
		member, err := w.alpha.GetSubscription(t.Context(), *bought.Lines[0].SubscriptionID)
		require.NoError(t, err)
		w.clock.Advance(12 * time.Hour)
		status, raw = w.request(t, http.MethodPost, "/v1/me/subscriptions/"+member.ID.String()+"/change", w.aliceToken, map[string]any{"quantity": 2}, map[string]string{"Idempotency-Key": "more-seats"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var added billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &added))
		require.Equal(t, "succeeded", added.Status, string(raw))
		lastCharge(t, provider, 2)
		w.clock.Advance(member.CurrentPeriodEndsAt.Sub(w.clock.Now()))
		seats := startFleet(t, w.world)
		renewed := renewedAt(t, w, seats, member.ID, *member.CurrentPeriodEndsAt, *member.CurrentPeriodEndsAt)
		require.Equal(t, 2, *renewed.Quantity)
		require.EqualValues(t, 2000, lastCharge(t, provider, 3))
	})

	t.Run("OR-J14-S74/seats-renew-at-their-purchased-unit-price", func(t *testing.T) {
		w, provider, member := boughtSeats(t, 3)
		// The invoice's sale is the agreement: $10 a seat, not $30.
		w.clock.Advance(member.CurrentPeriodEndsAt.Sub(w.clock.Now()))
		fleet := startFleet(t, w.world)
		renewed := renewedAt(t, w, fleet, member.ID, *member.CurrentPeriodEndsAt, *member.CurrentPeriodEndsAt)
		require.Equal(t, ptr(3), renewed.Quantity)
		require.EqualValues(t, 3_000, lastCharge(t, provider, 2), "the first renewal sends the same 3000 cents")
		cycles, err := w.alpha.ListRenewals(t.Context(), billing.RenewalListParams{SubscriptionID: member.ID})
		require.NoError(t, err)
		require.Len(t, cycles.Items, 1)
		require.Equal(t, "collected", cycles.Items[0].Outcome)
		require.EqualValues(t, 30_000_000, cycles.Items[0].Amount)
		bills, err := w.alpha.ListInvoices(t.Context(), billing.InvoiceListParams{SubscriptionID: member.ID, Origin: billing.InvoiceOriginSubscription})
		require.NoError(t, err)
		require.Len(t, bills.Items, 1)
		require.EqualValues(t, 30_000_000, bills.Items[0].Total)
		require.Len(t, bills.Items[0].Lines, 1)
		require.Equal(t, ptr(3), bills.Items[0].Lines[0].Quantity)
		require.EqualValues(t, 10_000_000, bills.Items[0].Lines[0].UnitAmount)

		// That renewal's collection, the next agreement, keeps the seat price.
		renewedAt(t, w, fleet, member.ID, *renewed.CurrentPeriodEndsAt, *renewed.CurrentPeriodEndsAt)
		require.EqualValues(t, 3_000, lastCharge(t, provider, 3))
	})

	t.Run("OR-J14-S75/a-seat-upgrade-renews-at-its-new-unit-price", func(t *testing.T) {
		w, provider, member := boughtSeats(t, 3)
		_, err := w.alpha.UpdateProduct(t.Context(), member.ProductID, billing.UpdateProductParams{TierGroup: catalog.Value("team-level"), TierRank: catalog.Value(1)})
		require.NoError(t, err)
		plus, err := w.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "team-plus", DisplayName: "Team Plus", TierGroup: ptr("team-level"), TierRank: 2, Entitlements: []string{"team:plus"}})
		require.NoError(t, err)
		price, err := w.alpha.CreatePrice(t.Context(), billing.CreatePriceParams{ProductID: plus.ID, Key: "team-plus-day", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 20_000_000, BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24), Quantity: &catalog.Quantity{Min: 1, Max: 5}}})
		require.NoError(t, err)
		w.clock.Advance(12 * time.Hour)
		status, raw := w.request(t, http.MethodPost, "/v1/me/subscriptions/"+member.ID.String()+"/change", w.aliceToken, map[string]any{"price_id": price.ID}, map[string]string{"Idempotency-Key": "seat-upgrade"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var changed billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &changed))
		require.Equal(t, "succeeded", changed.Status, string(raw))
		require.NotNil(t, changed.SubscriptionID)
		require.EqualValues(t, 4_500, lastCharge(t, provider, 2), "three $20 seats less the unused half of three $10 seats")
		upgraded, err := w.alpha.GetSubscription(t.Context(), *changed.SubscriptionID)
		require.NoError(t, err)
		require.Equal(t, ptr(3), upgraded.Quantity)

		// The upgrade's membership is the agreement: three seats at $20.
		w.clock.Advance(upgraded.CurrentPeriodEndsAt.Sub(w.clock.Now()))
		fleet := startFleet(t, w.world)
		renewed := renewedAt(t, w, fleet, upgraded.ID, *upgraded.CurrentPeriodEndsAt, *upgraded.CurrentPeriodEndsAt)
		require.Equal(t, price.ID, *renewed.PriceID)
		require.Equal(t, ptr(3), renewed.Quantity)
		require.EqualValues(t, 6_000, lastCharge(t, provider, 3))
		cycles, err := w.alpha.ListRenewals(t.Context(), billing.RenewalListParams{SubscriptionID: upgraded.ID})
		require.NoError(t, err)
		require.Len(t, cycles.Items, 1)
		require.Equal(t, "collected", cycles.Items[0].Outcome)
		require.EqualValues(t, 60_000_000, cycles.Items[0].Amount)
	})
}

// boughtSeats is alice buying seats of a $10-a-seat daily team price in a
// checkout with a kept card; the engine renews it.
func boughtSeats(t *testing.T, seats int) (*authorityWorld, *providerLedger, *billing.Subscription) {
	t.Helper()
	w, provider := newPaymentWorld(t, func(w *world) { w.clock.Advance(-30 * 24 * time.Hour) })
	team, err := w.alpha.CreateProduct(t.Context(), billing.CreateProductParams{Key: "team", DisplayName: "Team", Entitlements: []string{"team:member"}})
	require.NoError(t, err)
	seat, err := w.alpha.CreatePrice(t.Context(), billing.CreatePriceParams{ProductID: team.ID, Key: "team-day", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 10_000_000, BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24), Quantity: &catalog.Quantity{Min: 1, Max: 5}}})
	require.NoError(t, err)
	total := int64(seats) * 10_000_000
	in := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: seat.ID, Quantity: ptr(seats)}}, ExpectedTotal: ptr(total), Reusable: ptr(true),
		Payment: &billing.PaymentParams{Token: provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
	status, raw := w.request(t, http.MethodPost, "/v1/me/checkout-sessions", w.aliceToken, in, map[string]string{"Idempotency-Key": "team-seats"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	checkout := readCheckout(t, raw)
	require.Equal(t, billing.CheckoutSessionComplete, checkout.Status, string(raw))
	require.NotNil(t, checkout.InvoiceID)
	bought, err := w.alpha.GetInvoice(t.Context(), *checkout.InvoiceID)
	require.NoError(t, err)
	require.Equal(t, billing.InvoicePaid, bought.Status)
	require.EqualValues(t, total, bought.Total)
	require.Len(t, bought.Lines, 1)
	require.Equal(t, ptr(seats), bought.Lines[0].Quantity)
	require.EqualValues(t, 10_000_000, bought.Lines[0].UnitAmount)
	require.EqualValues(t, int64(seats)*1_000, lastCharge(t, provider, 1), "each $10 seat is sent as 1000 cents")
	require.NotNil(t, bought.Lines[0].SubscriptionID)
	member, err := w.alpha.GetSubscription(t.Context(), *bought.Lines[0].SubscriptionID)
	require.NoError(t, err)
	require.Equal(t, ptr(seats), member.Quantity)
	return w, provider, member
}

func TestSubscriptionGrantRevocations(t *testing.T) {
	for _, tc := range []struct {
		name    string
		upgrade bool
	}{
		{"OR-J18-S08/upgrade-leaves-ended-paid-periods-unrevoked", true},
		{"OR-J17-S16/admin-revoke-leaves-ended-paid-periods-unrevoked", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, sub := purchasedMembership(t)
			fleet := startFleet(t, a.world)
			for range 2 {
				sub = renewedAt(t, a, fleet, sub.ID, *sub.CurrentPeriodEndsAt, *sub.CurrentPeriodEndsAt)
			}
			require.NoError(t, fleet.Stop(t.Context()))
			if tc.upgrade {
				a.clock.Advance(12 * time.Hour)
				price := upgradePrice(t, a, sub)
				status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", a.aliceToken, map[string]any{"price_id": price.ID}, map[string]string{"Idempotency-Key": "past-period-upgrade"})
				require.Equal(t, http.StatusOK, status, string(raw))
				var changed billing.SubscriptionChange
				require.NoError(t, json.Unmarshal(raw, &changed))
				require.Equal(t, "succeeded", changed.Status, changed.Message)
			} else {
				// The last ended period ends exactly at the revoke instant.
				canceled, err := a.alpha.CancelSubscription(t.Context(), sub.ID, billing.CancelSubscriptionParams{Reason: "End membership access immediately", RevokeAccess: true})
				require.NoError(t, err)
				require.Equal(t, billing.SubscriptionCanceled, canceled.Status)
			}
			database, err := producerDB(a.pool, a.schema)
			require.NoError(t, err)
			ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
			rows, err := a.pool.Query(ctx, "SELECT granted_ends_at, revoked_at, deleted_at FROM "+pgx.Identifier{a.schema, "product_access"}.Sanitize()+
				" WHERE merchant_id=$1 AND customer_id=$2 AND source_type='subscription' AND source_id=$3", a.alpha.MerchantID().UUID(), sub.CustomerID.UUID(), sub.ID.UUID().String())
			require.NoError(t, err)
			ended, revoked := 0, 0
			for rows.Next() {
				var granted, revokedAt, deletedAt *time.Time
				require.NoError(t, rows.Scan(&granted, &revokedAt, &deletedAt))
				require.NotNil(t, granted)
				require.Nil(t, deletedAt, "every paid period keeps its window")
				if !granted.After(a.clock.Now()) {
					ended++
					require.Nil(t, revokedAt, "an ended paid period stays unrevoked")
				} else {
					revoked++
					require.NotNil(t, revokedAt)
					require.True(t, a.clock.Now().Equal(*revokedAt))
				}
			}
			require.NoError(t, rows.Err())
			require.Equal(t, 2, ended)
			require.Equal(t, 1, revoked)
			access, err := a.alpha.CheckEntitlements(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:paid"}})
			require.NoError(t, err)
			require.False(t, access.Entitlements["membership:paid"])
			_, err = converge.NewConvergeEngine(database, a.clock).Converge(ctx, converge.Scope{Merchant: a.alpha.MerchantID()})
			require.NoError(t, err)
			findings, err := a.alpha.ListFindings(t.Context(), billing.FindingListParams{Type: "derive.grant_effect.mismatch"})
			require.NoError(t, err)
			require.Empty(t, findings.Items)
		})
	}
}
