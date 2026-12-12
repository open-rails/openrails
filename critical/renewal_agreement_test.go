//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/reconcile/converge"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"
)

// renewedAt runs one due pass at at and waits for sub's period to start at due.
func renewedAt(t *testing.T, a *authorityWorld, fleet *river.Client[pgx.Tx], sub billing.SubscriptionID, at, due time.Time) *billing.Subscription {
	t.Helper()
	a.clock.advanceTo(at)
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	eventually(t, func() bool {
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub)
		return err == nil && current.CurrentPeriodStartsAt != nil && current.CurrentPeriodStartsAt.Equal(due)
	}, 20*time.Second, 20*time.Millisecond, "the renewal at %s settles", due)
	current, err := a.alpha.Subscriptions().Get(t.Context(), sub)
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
	t.Run("OR-J14-S06/each-paid-period-renews-once-from-its-subscription", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		due := *sub.CurrentPeriodEndsAt
		intents := pgx.Identifier{a.schema, "actions"}.Sanitize()
		// A second paid sale at the same boundary, a second collection of the
		// same purchase: the renewal bills the subscription's price version for
		// its seats, whatever its operations.
		tag, err := a.pool.Exec(t.Context(), "INSERT INTO "+intents+` (merchant_id, rail, intent_type, subscription_id, payment_id, price_id, payload, idempotency_key, status,
			attempts, next_attempt_at, origin, origin_reason, actor, result_evidence, executed_at, psp_id, card_vault_id, subject, credential,
			customer_id, invoice_id, amount, currency)
			SELECT merchant_id, rail, intent_type, subscription_id, payment_id, price_id, payload, 'critical:second-agreement', status,
			attempts, next_attempt_at, origin, origin_reason, actor, result_evidence, executed_at, psp_id, card_vault_id, subject, credential,
			customer_id, invoice_id, amount, currency
			FROM `+intents+" WHERE merchant_id = $1 AND intent_type = 'card_sale' AND status = 'succeeded'", a.alpha.MerchantID().UUID())
		require.NoError(t, err)
		require.EqualValues(t, 1, tag.RowsAffected())
		fleet := startFleet(t, a.world)
		current := renewedAt(t, a, fleet, sub.ID, due, due)
		require.EqualValues(t, 1000, lastCharge(t, p, 2), "one charge for the period")
		require.Empty(t, incidentsOf(t, a.alpha, incidents.RenewalStalled, incidents.RenewalRefused, ""), "a paid period renews")
		renewedAt(t, a, fleet, sub.ID, *current.CurrentPeriodEndsAt, *current.CurrentPeriodEndsAt)
		require.EqualValues(t, 1000, lastCharge(t, p, 3))

		// An upgrade's subscription renews at its own price.
		price := upgradePrice(t, a, sub)
		a.clock.Advance(12 * time.Hour)
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", a.aliceToken, map[string]any{"price_id": price.ID}, map[string]string{"Idempotency-Key": "agreement-upgrade"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var changed billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &changed))
		require.Equal(t, "succeeded", changed.Status, string(raw))
		require.NotNil(t, changed.SubscriptionID)
		require.Equal(t, sub.ID, *changed.SubscriptionID, "the engine mutates the subscription in place")
		lastCharge(t, p, 4)
		upgraded, err := a.alpha.Subscriptions().Get(t.Context(), *changed.SubscriptionID)
		require.NoError(t, err)
		upgraded = renewedAt(t, a, fleet, upgraded.ID, *upgraded.CurrentPeriodEndsAt, *upgraded.CurrentPeriodEndsAt)
		require.Equal(t, price.ID, *upgraded.PriceID)
		require.EqualValues(t, 2000, lastCharge(t, p, 5))
		cycles, err := invoke[*billing.ListPage[billing.Renewal]](t.Context(), a.alpha, "ListRenewals", billing.RenewalListParams{SubscriptionID: upgraded.ID})
		require.NoError(t, err)
		require.Len(t, cycles.Items, 3, "two renewals before upgrade plus one after on the same subscription")
		require.Equal(t, "collected", cycles.Items[0].Outcome)
		require.Equal(t, decUSD(20_000_000), cycles.Items[0].Amount)

		// Seats added mid-period change the invoice's agreement, not replace it.
		w, provider := newPaymentWorld(t)
		team, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "team", DisplayName: "Team", Entitlements: []string{"team:member"}})
		require.NoError(t, err)
		seat, err := invoke[*billing.Price](t.Context(), w.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: team.ID, Key: "team-day", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24), Quantity: &catalog.Quantity{Min: 1, Max: 5}}})
		require.NoError(t, err)
		invoice := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: seat.ID, Quantity: ptr(1)}}, ExpectedTotal: ptr(decUSD(10_000_000)), Reusable: ptr(true),
			Payment: &billing.PaymentParams{Token: provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
		status, raw = w.request(t, http.MethodPost, "/v1/me/checkout-sessions", w.aliceToken, invoice, map[string]string{"Idempotency-Key": "team-purchase"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		bought := paidCheckoutInvoice(t, w, raw)
		require.Equal(t, billing.InvoicePaid, bought.Status, string(raw))
		member, err := w.alpha.Subscriptions().Get(t.Context(), *bought.Lines[0].SubscriptionID)
		require.NoError(t, err)
		w.clock.Advance(12 * time.Hour)
		status, raw = w.request(t, http.MethodPost, "/v1/me/subscriptions/"+member.ID.String()+"/change", w.aliceToken, map[string]any{"quantity": 2}, map[string]string{"Idempotency-Key": "more-seats"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var added billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &added))
		require.Equal(t, "succeeded", added.Status, string(raw))
		lastCharge(t, provider, 2)
		w.clock.advanceTo(*member.CurrentPeriodEndsAt)
		seats := startFleet(t, w.world)
		renewed := renewedAt(t, w, seats, member.ID, *member.CurrentPeriodEndsAt, *member.CurrentPeriodEndsAt)
		require.Equal(t, 2, *renewed.Quantity)
		require.EqualValues(t, 2000, lastCharge(t, provider, 3))
	})

	t.Run("OR-J14-S74/seats-renew-at-their-purchased-unit-price", func(t *testing.T) {
		w, provider, member := boughtSeats(t, 3)
		// The invoice's sale is the agreement: $10 a seat, not $30.
		w.clock.advanceTo(*member.CurrentPeriodEndsAt)
		fleet := startFleet(t, w.world)
		renewed := renewedAt(t, w, fleet, member.ID, *member.CurrentPeriodEndsAt, *member.CurrentPeriodEndsAt)
		require.Equal(t, ptr(3), renewed.Quantity)
		require.EqualValues(t, 3_000, lastCharge(t, provider, 2), "the first renewal sends the same 3000 cents")
		cycles, err := invoke[*billing.ListPage[billing.Renewal]](t.Context(), w.alpha, "ListRenewals", billing.RenewalListParams{SubscriptionID: member.ID})
		require.NoError(t, err)
		require.Len(t, cycles.Items, 1)
		require.Equal(t, "collected", cycles.Items[0].Outcome)
		require.Equal(t, decUSD(30_000_000), cycles.Items[0].Amount)
		bills, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), w.alpha, "ListInvoices", billing.InvoiceListParams{SubscriptionID: member.ID, Origin: billing.InvoiceOriginSubscription})
		require.NoError(t, err)
		require.Len(t, bills.Items, 1)
		require.Equal(t, decUSD(30_000_000), bills.Items[0].Total)
		require.Len(t, bills.Items[0].Lines, 1)
		require.Equal(t, ptr(3), bills.Items[0].Lines[0].Quantity)
		require.Equal(t, decUSD(10_000_000), bills.Items[0].Lines[0].UnitAmount)

		// That renewal's collection, the next agreement, keeps the seat price.
		renewedAt(t, w, fleet, member.ID, *renewed.CurrentPeriodEndsAt, *renewed.CurrentPeriodEndsAt)
		require.EqualValues(t, 3_000, lastCharge(t, provider, 3))
	})

	t.Run("OR-J14-S75/a-seat-upgrade-renews-at-its-new-unit-price", func(t *testing.T) {
		w, provider, member := boughtSeats(t, 3)
		_, err := invoke[*billing.Product](t.Context(), w.alpha, "UpdateProduct", member.ProductID, billing.UpdateProductParams{TierGroup: catalog.Value("team-level"), TierRank: catalog.Value(1)})
		require.NoError(t, err)
		plus, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "team-plus", DisplayName: "Team Plus", TierGroup: ptr("team-level"), TierRank: 2, Entitlements: []string{"team:plus"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), w.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: plus.ID, Key: "team-plus-day", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(20_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24), Quantity: &catalog.Quantity{Min: 1, Max: 5}}})
		require.NoError(t, err)
		w.clock.Advance(12 * time.Hour)
		status, raw := w.request(t, http.MethodPost, "/v1/me/subscriptions/"+member.ID.String()+"/change", w.aliceToken, map[string]any{"price_id": price.ID}, map[string]string{"Idempotency-Key": "seat-upgrade"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var changed billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &changed))
		require.Equal(t, "succeeded", changed.Status, string(raw))
		require.NotNil(t, changed.SubscriptionID)
		require.EqualValues(t, 4_500, lastCharge(t, provider, 2), "three $20 seats less the unused half of three $10 seats")
		upgraded, err := w.alpha.Subscriptions().Get(t.Context(), *changed.SubscriptionID)
		require.NoError(t, err)
		require.Equal(t, ptr(3), upgraded.Quantity)

		// The upgrade's membership is the agreement: three seats at $20.
		w.clock.advanceTo(*upgraded.CurrentPeriodEndsAt)
		fleet := startFleet(t, w.world)
		renewed := renewedAt(t, w, fleet, upgraded.ID, *upgraded.CurrentPeriodEndsAt, *upgraded.CurrentPeriodEndsAt)
		require.Equal(t, price.ID, *renewed.PriceID)
		require.Equal(t, ptr(3), renewed.Quantity)
		require.EqualValues(t, 6_000, lastCharge(t, provider, 3))
		cycles, err := invoke[*billing.ListPage[billing.Renewal]](t.Context(), w.alpha, "ListRenewals", billing.RenewalListParams{SubscriptionID: upgraded.ID})
		require.NoError(t, err)
		require.Len(t, cycles.Items, 1)
		require.Equal(t, "collected", cycles.Items[0].Outcome)
		require.Equal(t, decUSD(60_000_000), cycles.Items[0].Amount)
	})

	t.Run("OR-J14-S205/an-hourly-renewal-a-late-pass-misses-renews-within-its-grace-and-catches-up-and-an-operator-charges-or-ends-what-elapsed", func(t *testing.T) {
		a, p, sub := purchasedMembership(t, 1)
		due := *sub.CurrentPeriodEndsAt
		fleet := quietFleet(t, a.world)
		periodStartsAt := func(at time.Time) {
			t.Helper()
			eventually(t, func() bool {
				current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
				return err == nil && current.CurrentPeriodStartsAt != nil && current.CurrentPeriodStartsAt.Equal(at)
			}, 20*time.Second, 20*time.Millisecond, "the period starting %s is collected", at)
		}
		// The first pass after the due comes past the hour, inside the 2h grace
		// that kept the member's access through it: that period is collected,
		// then the one already due, without waiting for another pass.
		a.clock.advanceTo(due.Add(time.Hour + 5*time.Minute))
		require.False(t, runPass(t, fleet))
		periodStartsAt(due.Add(time.Hour))
		require.EqualValues(t, 1000, lastCharge(t, p, 3), "one charge for each due period")
		require.Empty(t, incidentsOf(t, a.alpha, incidents.RenewalStalled, incidents.RenewalRefused, ""))

		// Caught up, a later single missed pass is late once again, not stalled.
		a.clock.advanceTo(due.Add(3*time.Hour + 5*time.Minute))
		require.False(t, runPass(t, fleet))
		periodStartsAt(due.Add(3 * time.Hour))
		require.EqualValues(t, 1000, lastCharge(t, p, 5))
		require.Empty(t, incidentsOf(t, a.alpha, incidents.RenewalStalled, incidents.RenewalRefused, ""))
		cycles, err := invoke[*billing.ListPage[billing.Renewal]](t.Context(), a.alpha, "ListRenewals", billing.RenewalListParams{SubscriptionID: sub.ID})
		require.NoError(t, err)
		require.Len(t, cycles.Items, 4, "each due period once")

		// Past its grace a period is old debt: nothing is charged.
		next := due.Add(4 * time.Hour)
		a.clock.advanceTo(next.Add(2*time.Hour + time.Minute))
		require.False(t, runPass(t, fleet))
		stalled := incidentsOf(t, a.alpha, incidents.RenewalStalled, incidents.RenewalRefused, "")
		require.Len(t, stalled, 1)
		require.NotNil(t, stalled[0].Action)
		require.NotContains(t, *stalled[0].Action, "keeps access")
		require.Contains(t, incidentItems(t, a.alpha, stalled[0].ID), sub.ID.UUID().String())
		require.Len(t, p.effects(t), 5)
		// Each later pass refuses it again into the same incident and item.
		a.clock.advanceTo(next.Add(3*time.Hour + time.Minute))
		require.False(t, runPass(t, fleet))
		again := incidentsOf(t, a.alpha, incidents.RenewalStalled, incidents.RenewalRefused, "")
		require.Len(t, again, 1)
		require.Equal(t, stalled[0].ID, again[0].ID)
		require.Equal(t, []string{sub.ID.UUID().String()}, incidentItems(t, a.alpha, again[0].ID))
		require.Len(t, p.effects(t), 5)
		after, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		sameInstant(t, next, *after.CurrentPeriodEndsAt)

		staff := consoleStaff(t, a, "renewal-recovery", billing.MerchantConfigManage, billing.MerchantCustomerManage)
		require.NoError(t, fleet.QueuePause(t.Context(), queueBilling, nil))
		now := a.clock.Now()
		params := billing.IncidentActionParams{Reason: "resume billing from today", Expect: ptr(1)}
		status, raw := actOn(t, a, staff, stalled[0].ID, incidents.ActionChargeFromNow, params)
		require.Equal(t, http.StatusOK, status, string(raw))
		var approved billing.IncidentActionResult
		require.NoError(t, json.Unmarshal(raw, &approved))
		require.Len(t, approved.Done, 1)
		require.Equal(t, billing.IncidentActionCompleted, approved.Done[0].Outcome)
		require.Empty(t, approved.Done[0].Operations)
		reanchored, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		sameInstant(t, now, *reanchored.CurrentPeriodEndsAt)
		sameInstant(t, now.Add(-time.Hour), *reanchored.CurrentPeriodStartsAt)
		kept, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:paid"}})
		require.NoError(t, err)
		require.True(t, kept.Entitlements["membership:paid"], "the approval keeps the member's access while the charge is due")
		require.Len(t, p.effects(t), 5, "approval itself sends nothing")
		facts, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Types: []string{string(billing.HostEventSubscriptionRenewed)}, Limit: 100})
		require.NoError(t, err)
		require.Len(t, facts.Data, 4, "approval itself records no paid renewal")

		require.NoError(t, fleet.QueueResume(t.Context(), queueBilling, nil))
		require.False(t, runPass(t, fleet))
		periodStartsAt(now)
		renewed, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		sameInstant(t, now.Add(time.Hour), *renewed.CurrentPeriodEndsAt)
		require.EqualValues(t, 1000, lastCharge(t, p, 6))
		require.Empty(t, incidentItems(t, a.alpha, stalled[0].ID))
		require.Empty(t, incidentsOf(t, a.alpha, incidents.RenewalStalled, incidents.RenewalRefused, ""))

		params.Expect, params.Items = nil, []string{sub.ID.UUID().String()}
		status, raw = actOn(t, a, staff, stalled[0].ID, incidents.ActionChargeFromNow, params)
		require.Equal(t, http.StatusConflict, status, "the resolved incident takes no second approval: %s", raw)
		require.False(t, runPass(t, fleet))
		require.Len(t, p.effects(t), 6)

		b, p2, other := purchasedMembership(t, 1)
		fleet2 := quietFleet(t, b.world)
		b.clock.advanceTo(other.CurrentPeriodEndsAt.Add(3 * time.Hour))
		require.False(t, runPass(t, fleet2))
		stuck := incidentsOf(t, b.alpha, incidents.RenewalStalled, incidents.RenewalRefused, "")
		require.Len(t, stuck, 1)
		accessParams := billing.CheckEntitlementsParams{CustomerID: other.CustomerID, Entitlements: []string{"membership:paid"}}
		access, err := b.alpha.Entitlements().Check(t.Context(), accessParams)
		require.NoError(t, err)
		require.True(t, access.Entitlements["membership:paid"], "the stalled renewal keeps access")
		staleKey := uuid.NewString()
		raised(t, b, incidents.Incident{Type: incidents.RenewalStalled, Subject: incidents.RenewalRefused}, incidents.Item{Key: staleKey})
		staff = consoleStaff(t, b, "renewal-recovery", billing.MerchantConfigManage, billing.MerchantCustomerManage)
		params = billing.IncidentActionParams{Reason: "end the elapsed renewal", Expect: ptr(1)}
		status, raw = actOn(t, b, staff, stuck[0].ID, incidents.ActionEndSubscription, params)
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"expected_count_mismatch"`)
		require.Contains(t, string(raw), `"count":2`)
		require.Equal(t, billing.SubscriptionActive, statusOf(t, b.alpha, other.ID))

		params.Expect = ptr(2)
		status, raw = actOn(t, b, staff, stuck[0].ID, incidents.ActionEndSubscription, params)
		require.Equal(t, http.StatusOK, status, string(raw))
		var ended billing.IncidentActionResult
		require.NoError(t, json.Unmarshal(raw, &ended))
		require.Len(t, ended.Done, 2)
		outcomes := map[string]billing.IncidentActionOutcome{}
		for _, d := range ended.Done {
			outcomes[d.Key] = d.Outcome
			require.Empty(t, d.Operations)
		}
		require.Equal(t, billing.IncidentActionCompleted, outcomes[other.ID.UUID().String()])
		require.Equal(t, billing.IncidentActionSkipped, outcomes[staleKey])
		canceled, err := b.alpha.Subscriptions().Get(t.Context(), other.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionEnded, canceled.Status)
		require.Nil(t, canceled.DunningState)
		require.NotNil(t, canceled.EndReason)
		require.Equal(t, billing.EndReasonMerchant, *canceled.EndReason)
		sameInstant(t, b.clock.Now(), *canceled.EndedAt)
		access, err = b.alpha.Entitlements().Check(t.Context(), accessParams)
		require.NoError(t, err)
		require.False(t, access.Entitlements["membership:paid"])
		require.Len(t, p2.effects(t), 1)

		t.Run("end-skips-a-renewal-staged-before-the-cancel-lock", func(t *testing.T) {
			a, p, sub := purchasedMembership(t, 1)
			fleet := quietFleet(t, a.world)
			due := *sub.CurrentPeriodEndsAt
			a.clock.advanceTo(due.Add(3 * time.Hour))
			require.False(t, runPass(t, fleet))
			stalled := incidentsOf(t, a.alpha, incidents.RenewalStalled, incidents.RenewalRefused, "")
			require.Len(t, stalled, 1)
			require.NoError(t, fleet.QueuePause(t.Context(), queueBilling, nil))
			staff := consoleStaff(t, a, "renewal-recovery", billing.MerchantConfigManage, billing.MerchantCustomerManage)

			actions := pgx.Identifier{a.schema, "actions"}.Sanitize()
			t.Cleanup(failpoint.Set(func(ctx context.Context, site failpoint.Site) error {
				if site.Point != failpoint.BeforeLock || site.Kind != string(destructive.CancelSubscription) || site.Subscription != sub.ID.UUID() {
					return nil
				}
				_, err := a.pool.Exec(ctx, "INSERT INTO "+actions+` (merchant_id, rail, psp_id, subscription_id, customer_id, intent_type, payload, idempotency_key, status, next_attempt_at, origin)
					VALUES ($1, $2, $3, $4, $5, 'subscription_collection', jsonb_build_object('previous_period_end', $6::timestamptz, 'attempt', 1), 'critical:staged-renewal', 'pending', $7, 'system')`,
					a.alpha.MerchantID().UUID(), sub.Rail, sub.PSPID.UUID(), sub.ID.UUID(), sub.CustomerID.UUID(), due, a.clock.Now())
				return err
			}))
			status, raw := actOn(t, a, staff, stalled[0].ID, incidents.ActionEndSubscription, billing.IncidentActionParams{
				Reason: "end the elapsed renewal", Items: []string{sub.ID.UUID().String()},
			})
			require.Equal(t, http.StatusOK, status, string(raw))
			var result billing.IncidentActionResult
			require.NoError(t, json.Unmarshal(raw, &result))
			require.Len(t, result.Done, 1)
			require.Equal(t, billing.IncidentActionSkipped, result.Done[0].Outcome, string(raw))
			require.NotNil(t, result.Done[0].Detail)
			require.Contains(t, *result.Done[0].Detail, "still being collected")
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			require.NoError(t, err)
			require.Equal(t, billing.SubscriptionActive, current.Status)
			require.Nil(t, current.CanceledAt)
			access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:paid"}})
			require.NoError(t, err)
			require.True(t, access.Entitlements["membership:paid"])
			require.Len(t, p.effects(t), 1)
		})

		t.Run("end-completes-during-an-external-tax-outage", func(t *testing.T) {
			calc := &mockExternalTaxCalculator{calcFn: (&recordingJurisdictionTaxCalculator{}).Calculate}
			a, _, sub := purchasedMembershipWith(t, 1, func(w *world) {
				w.cfg.Merchants[0].Tax = &billing.TaxSettings{Mode: billing.TaxModeExternal, FallbackOnError: billing.TaxFallbackFailClosed}
				w.deps.TaxCalculator = calc
			})
			fleet := quietFleet(t, a.world)
			a.clock.advanceTo(sub.CurrentPeriodEndsAt.Add(3 * time.Hour))
			require.False(t, runPass(t, fleet))
			stalled := incidentsOf(t, a.alpha, incidents.RenewalStalled, incidents.RenewalRefused, "")
			require.Len(t, stalled, 1)
			staff := consoleStaff(t, a, "renewal-recovery", billing.MerchantConfigManage, billing.MerchantCustomerManage)

			calc.failCalc.Store(true)
			status, raw := actOn(t, a, staff, stalled[0].ID, incidents.ActionEndSubscription, billing.IncidentActionParams{
				Reason: "end the elapsed renewal", Items: []string{sub.ID.UUID().String()},
			})
			require.Equal(t, http.StatusOK, status, string(raw))
			var result billing.IncidentActionResult
			require.NoError(t, json.Unmarshal(raw, &result))
			require.Len(t, result.Done, 1)
			require.Equal(t, billing.IncidentActionCompleted, result.Done[0].Outcome)
			require.Equal(t, billing.SubscriptionEnded, statusOf(t, a.alpha, sub.ID))
		})
	})
}

// boughtSeats is alice buying seats of a $10-a-seat daily team price in a
// checkout with a kept card; the engine renews it.
func boughtSeats(t *testing.T, seats int) (*authorityWorld, *providerLedger, *billing.Subscription) {
	t.Helper()
	w, provider := newPaymentWorld(t)
	team, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "team", DisplayName: "Team", Entitlements: []string{"team:member"}})
	require.NoError(t, err)
	seat, err := invoke[*billing.Price](t.Context(), w.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: team.ID, Key: "team-day", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24), Quantity: &catalog.Quantity{Min: 1, Max: 5}}})
	require.NoError(t, err)
	total := int64(seats) * 10_000_000
	in := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: seat.ID, Quantity: ptr(seats)}}, ExpectedTotal: ptr(decUSD(total)), Reusable: ptr(true),
		Payment: &billing.PaymentParams{Token: provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
	status, raw := w.request(t, http.MethodPost, "/v1/me/checkout-sessions", w.aliceToken, in, map[string]string{"Idempotency-Key": "team-seats"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	checkout := readCheckout(t, raw)
	require.Equal(t, billing.CheckoutSessionComplete, checkout.Status, string(raw))
	require.NotNil(t, checkout.InvoiceID)
	bought, err := w.alpha.Invoices().Get(t.Context(), *checkout.InvoiceID)
	require.NoError(t, err)
	require.Equal(t, billing.InvoicePaid, bought.Status)
	require.Equal(t, decUSD(total), bought.Total)
	require.Len(t, bought.Lines, 1)
	require.Equal(t, ptr(seats), bought.Lines[0].Quantity)
	require.Equal(t, decUSD(10_000_000), bought.Lines[0].UnitAmount)
	require.EqualValues(t, int64(seats)*1_000, lastCharge(t, provider, 1), "each $10 seat is sent as 1000 cents")
	require.NotNil(t, bought.Lines[0].SubscriptionID)
	member, err := w.alpha.Subscriptions().Get(t.Context(), *bought.Lines[0].SubscriptionID)
	require.NoError(t, err)
	require.Equal(t, ptr(seats), member.Quantity)
	return w, provider, member
}

func TestSubscriptionGrantRevocations(t *testing.T) {
	endedPeriodsKept := func(t *testing.T, upgrade bool) {
		a, _, sub := purchasedMembership(t)
		fleet := startFleet(t, a.world)
		for range 2 {
			sub = renewedAt(t, a, fleet, sub.ID, *sub.CurrentPeriodEndsAt, *sub.CurrentPeriodEndsAt)
		}
		require.NoError(t, fleet.Stop(t.Context()))
		if upgrade {
			a.clock.Advance(12 * time.Hour)
			price := upgradePrice(t, a, sub)
			status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", a.aliceToken, map[string]any{"price_id": price.ID}, map[string]string{"Idempotency-Key": "past-period-upgrade"})
			require.Equal(t, http.StatusOK, status, string(raw))
			var changed billing.SubscriptionChange
			require.NoError(t, json.Unmarshal(raw, &changed))
			require.Equal(t, "succeeded", changed.Status, changed.Message)
		} else {
			// The last ended period ends exactly at the revoke instant.
			canceled, err := a.alpha.Subscriptions().Cancel(t.Context(), sub.ID, billing.CancelSubscriptionParams{Reason: "End membership access immediately", RevokeAccess: true})
			require.NoError(t, err)
			require.Equal(t, billing.SubscriptionEnded, canceled.Status)
		}
		database, err := producerDB(a.pool, a.schema)
		require.NoError(t, err)
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		rows, err := a.pool.Query(ctx, "SELECT granted_ends_at, revoked_at, deleted_at FROM "+pgx.Identifier{a.schema, "product_access"}.Sanitize()+
			" WHERE merchant_id=$1 AND customer_id=$2 AND source_type='subscription' AND source_id=$3 AND product_id=$4",
			a.alpha.MerchantID().UUID(), sub.CustomerID.UUID(), sub.ID.UUID().String(), sub.ProductID.UUID())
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
				require.True(t, a.clock.Now().Truncate(time.Microsecond).Equal(*revokedAt))
			}
		}
		require.NoError(t, rows.Err())
		require.Equal(t, 2, ended)
		require.Equal(t, 1, revoked)
		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:paid"}})
		require.NoError(t, err)
		require.False(t, access.Entitlements["membership:paid"])
		_, err = converge.NewConvergeEngine(database, a.clock).Converge(ctx, converge.Scope{Merchant: a.alpha.MerchantID()})
		require.NoError(t, err)
		require.Empty(t, incidentsOf(t, a.alpha, incidents.AccessUnjustified, "", ""))
	}
	t.Run("OR-J18-S08/upgrade-leaves-ended-paid-periods-unrevoked", func(t *testing.T) { endedPeriodsKept(t, true) })
	t.Run("OR-J17-S16/admin-revoke-leaves-ended-paid-periods-unrevoked", func(t *testing.T) { endedPeriodsKept(t, false) })
}
