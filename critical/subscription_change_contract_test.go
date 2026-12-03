//go:build integration

package critical_test

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/require"
)

func upgradePrice(t *testing.T, a *authorityWorld, sub *billing.Subscription) *billing.Price {
	t.Helper()
	_, err := invoke[*billing.Product](t.Context(), a.alpha, "UpdateProduct", sub.ProductID, billing.UpdateProductParams{TierGroup: catalog.Value("membership-level"), TierRank: catalog.Value(1)})
	require.NoError(t, err)
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "higher-membership", DisplayName: "Higher membership", TierGroup: ptr("membership-level"), TierRank: 2, Entitlements: []string{"membership:higher"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 20_000_000, BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)}})
	require.NoError(t, err)
	return price
}

// stripeSeats is a provider-owned Stripe subscription billing three seats of
// Gold, ranked above Silver. Stripe's item quantity is the only record of
// its seats.
type stripeSeats struct {
	*authorityWorld
	stripe       *stripemock.Mock
	sub          *billing.Subscription
	gold, silver *billing.Price
	start, end   time.Time
}

func stripeSeatMembership(t *testing.T) *stripeSeats {
	t.Helper()
	var accounts *stripeAccounts
	a := newAuthorityWorld(t, func(w *world) {
		accounts = newStripeAccounts(t, w, "sk_test_seats")
		w.posture = "full"
		m := cfgMerchant(w.cfg, "alpha")
		m.PSPs = billing.PSPs{"seats": stripePSP("acct_seats", "sk_test_seats", false)}
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	s := &stripeSeats{authorityWorld: a, stripe: accounts.accounts["sk_test_seats"].core}
	prices := map[string]*billing.Price{}
	for rank, tier := range []string{"silver", "gold"} {
		s.stripe.AddProduct("prod_"+tier, tier)
		s.stripe.AddPrice(stripemock.Price{ID: "price_" + tier, Product: "prod_" + tier, Amount: int64(1000 * (rank + 1)), Interval: "month"})
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: tier, DisplayName: tier, TierGroup: ptr("seat-membership"), TierRank: rank + 1, Entitlements: []string{"member:" + tier}})
		require.NoError(t, err)
		prices[tier], err = invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "stripe-" + tier, PSP: "seats", PriceID: "price_" + tier})
		require.NoError(t, err)
	}
	s.gold, s.silver = prices["gold"], prices["silver"]
	s.start = a.clock.Now().Truncate(time.Second)
	s.end = s.start.AddDate(0, 1, 0)
	customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
	stripeCustomer := s.stripe.AddCustomer(a.alice.Email, "Seat member", nil)
	remote := s.stripe.AddSubscription(stripeCustomer, "pm_seats", "price_gold", 6000, s.start, s.end)
	s.stripe.SetQuantity(remote, 3)
	s.sub = importStripeMember(t, a, "seats", s.gold.ID, customer, stripeCustomer, "pm_seats", remote)
	require.Equal(t, billing.SubscriptionActive, s.sub.Status)
	return s
}

// phasesForm is the exact schedule a change at period end writes: Gold's
// three seats until the period ends, then next's three seats, released.
func (s *stripeSeats) phasesForm(next string, extra url.Values) url.Values {
	form := url.Values{
		"end_behavior": {"release"}, "proration_behavior": {"none"},
		"phases[0][items][0][price]": {"price_gold"}, "phases[0][items][0][quantity]": {"3"},
		"phases[0][start_date]": {strconv.FormatInt(s.start.Unix(), 10)}, "phases[0][end_date]": {strconv.FormatInt(s.end.Unix(), 10)},
		"phases[1][items][0][price]": {next}, "phases[1][items][0][quantity]": {"3"},
		"phases[1][duration][interval]": {"month"}, "phases[1][duration][interval_count]": {"1"},
	}
	maps.Copy(form, extra)
	return form
}

func TestSubscriptionChangeContracts(t *testing.T) {
	t.Run("OR-J18-S01/staff-preview-and-scheduled-change-agree-at-renewal", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		price := upgradePrice(t, a, sub)
		params := billing.ChangeSubscriptionParams{PriceID: &price.ID, Reason: "Customer requested larger plan"}
		preview, err := invoke[*billing.SubscriptionChangePreview](t.Context(), a.alpha, "PreviewSubscriptionChange", sub.ID, params)
		require.NoError(t, err)
		require.Equal(t, "period_end", preview.Effective)
		require.EqualValues(t, 0, preview.AmountDueNow)
		require.EqualValues(t, 20_000_000, preview.NextChargeAmount)
		require.Equal(t, sub.CurrentPeriodEndsAt, preview.NextChargeDate)
		// Staff are offered the plan with the staff change's own preview.
		options, err := invoke[*billing.ListPage[billing.SubscriptionChangeOption]](t.Context(), a.alpha, "ListSubscriptionChangeOptions", sub.ID)
		require.NoError(t, err)
		require.Len(t, options.Items, 1)
		require.Equal(t, price.ID, options.Items[0].Price.ID)
		require.Equal(t, *preview, options.Items[0].Preview)
		changed, err := invoke[*billing.SubscriptionChange](t.Context(), a.alpha, "ChangeSubscription", "scheduled-upgrade", sub.ID, params)
		require.NoError(t, err)
		require.Equal(t, preview.Effective, changed.Effective)
		require.Equal(t, preview.AmountDueNow, changed.AmountDueNow)
		require.Equal(t, preview.NextChargeAmount, changed.NextChargeAmount)
		repeat, err := invoke[*billing.SubscriptionChange](t.Context(), a.alpha, "ChangeSubscription", "scheduled-upgrade", sub.ID, params)
		require.NoError(t, err)
		require.Equal(t, changed, repeat)
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, sub.PriceID, current.PriceID)
		require.NotNil(t, current.ScheduledChange)
		require.Equal(t, price.ID, current.ScheduledChange.PriceID)
		require.Len(t, p.effects(t), 1)
		due := *sub.CurrentPeriodEndsAt
		a.clock.Advance(due.Sub(a.clock.Now()))
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		require.Eventually(t, func() bool {
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && *current.PriceID == price.ID && current.CurrentPeriodStartsAt.Equal(due)
		}, 20*time.Second, 20*time.Millisecond)
		current, err = a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Nil(t, current.ScheduledChange)
		effects := p.effects(t)
		require.Len(t, effects, 2)
		require.ElementsMatch(t, []int64{1000, 2000}, []int64{effects[0].Amount, effects[1].Amount})
		cycles, err := invoke[*billing.ListPage[billing.Renewal]](t.Context(), a.alpha, "ListRenewals", billing.RenewalListParams{SubscriptionID: sub.ID})
		require.NoError(t, err)
		require.Len(t, cycles.Items, 1)
		require.EqualValues(t, 20_000_000, cycles.Items[0].Amount)
	})
	t.Run("OR-J18-S02/unsupported-seats-and-retired-preview-target-refuse-without-charge", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		_, err := invoke[*billing.SubscriptionChangePreview](t.Context(), a.alpha, "PreviewSubscriptionChange", sub.ID, billing.ChangeSubscriptionParams{Quantity: ptr(2)})
		require.Error(t, err)
		var refusal *billing.StatusError
		require.ErrorAs(t, err, &refusal)
		require.Equal(t, billing.CodeQuantityNotAllowed, refusal.Code)
		price := upgradePrice(t, a, sub)
		params := billing.ChangeSubscriptionParams{PriceID: &price.ID, Reason: "Attempt stale target"}
		_, err = invoke[*billing.SubscriptionChangePreview](t.Context(), a.alpha, "PreviewSubscriptionChange", sub.ID, params)
		require.NoError(t, err)
		_, err = invoke[*billing.Product](t.Context(), a.alpha, "UpdateProduct", price.ProductID, billing.UpdateProductParams{Archived: catalog.Value(true)})
		require.NoError(t, err)
		_, err = invoke[*billing.SubscriptionChange](t.Context(), a.alpha, "ChangeSubscription", "stale-preview", sub.ID, params)
		require.Error(t, err)
		require.ErrorAs(t, err, &refusal)
		require.Equal(t, billing.CodeSubscriptionChangeTargetInactive, refusal.Code)
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, sub.PriceID, current.PriceID)
		require.Nil(t, current.ScheduledChange)
		require.Len(t, p.effects(t), 1)
	})
	t.Run("OR-J18-S03/strong-customer-action-settles-one-prorated-upgrade", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		price := upgradePrice(t, a, sub)
		a.clock.Advance(12 * time.Hour)
		path := "/v1/me/subscriptions/" + sub.ID.String()
		body := map[string]any{"price_id": price.ID}
		status, raw := a.request(t, http.MethodPost, path+"/change/preview", a.aliceToken, body)
		require.Equal(t, http.StatusOK, status, string(raw))
		var preview billing.SubscriptionChangePreview
		require.NoError(t, json.Unmarshal(raw, &preview))
		require.Equal(t, "now", preview.Effective)
		require.EqualValues(t, 15_000_000, preview.AmountDueNow)
		require.EqualValues(t, 20_000_000, preview.NextChargeAmount)
		p.core.SetDecline("4242", "auth")
		status, raw = a.request(t, http.MethodPost, path+"/change", a.aliceToken, body, map[string]string{"Idempotency-Key": "challenged-upgrade"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var waiting billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &waiting))
		require.Equal(t, "requires_action", waiting.Status)
		require.NotNil(t, waiting.NextAction)
		require.Len(t, p.effects(t), 1)
		intent, _, ok := strings.Cut(waiting.NextAction.Payload["client_secret"], "_secret_")
		require.True(t, ok)
		require.True(t, p.core.Authenticate(intent))
		status, raw = a.request(t, http.MethodPost, path+"/confirm", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		var changed billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &changed))
		require.Equal(t, "succeeded", changed.Status)
		require.Equal(t, price.ID, changed.PriceID)
		// Confirm only names a currently unresolved change. After settlement
		// there is nothing to confirm; replay the original accepted key to
		// retrieve its retained result, without another charge.
		status, raw = a.request(t, http.MethodPost, path+"/confirm", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), "resource_conflict")
		status, raw = a.request(t, http.MethodPost, path+"/change", a.aliceToken, body, map[string]string{"Idempotency-Key": "challenged-upgrade"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var replay billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &replay))
		require.Equal(t, changed.PriceID, replay.PriceID)
		require.Equal(t, changed.TransactionID, replay.TransactionID)
		require.NotNil(t, changed.SubscriptionID)
		require.NotEqual(t, sub.ID, *changed.SubscriptionID)
		current, err := a.alpha.Subscriptions().Get(t.Context(), *changed.SubscriptionID)
		require.NoError(t, err)
		require.Equal(t, price.ID, *current.PriceID)
		require.Equal(t, sub.CustomerID, current.CustomerID)
		require.Equal(t, billing.SubscriptionActive, current.Status)
		prior, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionCanceled, prior.Status)
		effects := p.effects(t)
		require.Len(t, effects, 2)
		require.ElementsMatch(t, []int64{1000, 1500}, []int64{effects[0].Amount, effects[1].Amount})
		events, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Types: []string{"payment.settled"}, Limit: 100})
		require.NoError(t, err)
		require.Len(t, events.Events, 2)
		upgraded, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: *changed.SubscriptionID})
		require.NoError(t, err)
		require.Len(t, upgraded.Items, 1)
		require.NotNil(t, upgraded.Items[0].Card, "the upgrade charge names the card it charged")
		require.Equal(t, "visa", *upgraded.Items[0].Card.Brand)
		require.Equal(t, "4242", *upgraded.Items[0].Card.Last4)

		// So does the charge for more seats.
		w, provider := newPaymentWorld(t, func(w *world) { w.clock.Advance(-30 * 24 * time.Hour) })
		seats, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "team", DisplayName: "Team", Entitlements: []string{"team:member"}})
		require.NoError(t, err)
		seat, err := invoke[*billing.Price](t.Context(), w.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: seats.ID, Key: "team-day", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 10_000_000, BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24), Quantity: &catalog.Quantity{Min: 1, Max: 5}}})
		require.NoError(t, err)
		invoice := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: seat.ID, Quantity: ptr(3)}}, ExpectedTotal: ptr(int64(30_000_000)), Reusable: ptr(true),
			Payment: &billing.PaymentParams{Token: provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
		status, raw = w.request(t, http.MethodPost, "/v1/me/checkout-sessions", w.aliceToken, invoice, map[string]string{"Idempotency-Key": "team-purchase"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		bought := paidCheckoutInvoice(t, w, raw)
		require.Equal(t, billing.InvoicePaid, bought.Status, string(raw))
		team := *bought.Lines[0].SubscriptionID
		w.clock.Advance(12 * time.Hour)
		status, raw = w.request(t, http.MethodPost, "/v1/me/subscriptions/"+team.String()+"/change", w.aliceToken, map[string]any{"quantity": 5}, map[string]string{"Idempotency-Key": "more-seats"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var added billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &added))
		require.Equal(t, "succeeded", added.Status, string(raw))
		require.Equal(t, "Now 5 seats", added.Message)
		var message string
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT result_evidence->>'message' FROM "+pgx.Identifier{w.schema, "provider_intents"}.Sanitize()+" WHERE merchant_id=$1 AND subscription_id=$2 AND payload->'terms'->'adds' IS NOT NULL", w.alpha.MerchantID().UUID(), team.UUID()).Scan(&message))
		require.Equal(t, "Now 5 seats", message)
		status, raw = w.request(t, http.MethodPost, "/v1/me/subscriptions/"+team.String()+"/change", w.aliceToken, map[string]any{"quantity": 5}, map[string]string{"Idempotency-Key": "more-seats"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.NoError(t, json.Unmarshal(raw, &added))
		require.Equal(t, "Now 5 seats", added.Message)
		charged, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), w.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: team})
		require.NoError(t, err)
		require.Len(t, charged.Items, 2, "the purchase and the added seats")
		for _, payment := range charged.Items {
			require.NotNil(t, payment.Card, "each charge names the card it charged")
			require.Equal(t, "4242", *payment.Card.Last4)
		}
	})
	t.Run("OR-J18-S04/admitted-renewal-fences-concurrent-customer-upgrade", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		price := upgradePrice(t, a, sub)
		gate := p.core.Hold(func(r *http.Request) bool { return r.Method == http.MethodPost && r.URL.Path == "/v1/payment_intents" }, stripemock.HoldRequest)
		defer gate.Release()
		due := *sub.CurrentPeriodEndsAt
		a.clock.Advance(due.Sub(a.clock.Now()))
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		select {
		case <-gate.Arrived():
		case <-time.After(15 * time.Second):
			t.Fatal("renewal was not admitted before the competing change")
		}
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", a.aliceToken, map[string]any{"price_id": price.ID}, map[string]string{"Idempotency-Key": "competing-upgrade"})
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), billing.CodeSubscriptionChangeRenewalDue)
		gate.Release()
		renewalSettled(t, a, p, sub, due)
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, sub.PriceID, current.PriceID)
		require.Nil(t, current.ScheduledChange)
	})
	t.Run("OR-J18-S05/late-in-place-upgrade-holds-the-new-tier-only-to-the-paid-boundary", func(t *testing.T) {
		a, p, sub := nmiMembershipWithAccess(t, catalog.Value(168), func(s *nmimock.Schedule) { s.Plan, s.Custom = "", true })
		_, err := invoke[*billing.Product](t.Context(), a.alpha, "UpdateProduct", sub.ProductID, billing.UpdateProductParams{TierGroup: catalog.Value("nmi-level"), TierRank: catalog.Value(1)})
		require.NoError(t, err)
		higher, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "nmi-higher", DisplayName: "Higher NMI membership", TierGroup: ptr("nmi-level"), TierRank: 2, Entitlements: []string{"nmi:higher"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: higher.ID, Key: "nmi-higher-weekly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 20_000_000, BillingIntervalHours: ptr(168), AccessDurationHours: ptr(168)}})
		require.NoError(t, err)
		due := *sub.CurrentPeriodEndsAt
		a.clock.Advance(6 * 24 * time.Hour)
		upgradedAt := a.clock.Now()
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", a.aliceToken, map[string]any{"price_id": price.ID}, map[string]string{"Idempotency-Key": "late-nmi-upgrade"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var changed billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &changed))
		require.Equal(t, "succeeded", changed.Status, string(raw))
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, price.ID, *current.PriceID)
		require.Equal(t, due, *current.CurrentPeriodEndsAt, "the schedule keeps its billing date")
		require.Equal(t, "20.00", p.core.Schedule(*sub.RailSubscriptionID).Amount)
		// The proration pays the higher tier's last day: 20.00/7 down less 10.00/7 up.
		p.money(t, 2, 1000+142)
		windows, err := invoke[*billing.ListPage[billing.ProductAccessGrant]](t.Context(), a.alpha, "ListProductAccess", billing.ProductAccessListParams{CustomerIDs: []billing.CustomerID{sub.CustomerID}, ProductIDs: []billing.ProductID{higher.ID}})
		require.NoError(t, err)
		paid, grace := 0, 0
		for _, window := range windows.Items {
			switch window.SourceType {
			case billing.ProductAccessSourceSubscription:
				paid++
				require.Equal(t, upgradedAt, window.StartsAt)
				require.NotNil(t, window.EndsAt)
				require.Equal(t, due, *window.EndsAt, "the higher tier's paid access ends where the proration's period does")
			case billing.ProductAccessSourceGrace:
				grace++
				require.Equal(t, due, window.StartsAt, "renewal grace continues from the paid boundary")
			}
		}
		require.Equal(t, 1, paid)
		require.Equal(t, 1, grace)
		for _, sample := range []struct {
			key     string
			at      time.Time
			allowed bool
		}{{"nmi:higher", upgradedAt, true}, {"nmi:member", upgradedAt, false}, {"nmi:higher", due.Add(-time.Microsecond), true}} {
			access, err := a.alpha.Access().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{sample.key}, At: sample.at})
			require.NoError(t, err)
			require.Equal(t, sample.allowed, access.Entitlements[sample.key], "%s at %s", sample.key, sample.at)
		}
	})
	t.Run("OR-J18-S06/stripe-downgrade-keeps-the-subscriptions-seats", func(t *testing.T) {
		s := stripeSeatMembership(t)
		changed, err := invoke[*billing.SubscriptionChange](t.Context(), s.alpha, "ChangeSubscription", "three-seat-downgrade", s.sub.ID, billing.ChangeSubscriptionParams{PriceID: &s.silver.ID, Reason: "Customer asked for the smaller plan"})
		require.NoError(t, err)
		require.Equal(t, "succeeded", changed.Status, changed.Message)
		require.Equal(t, "period_end", changed.Effective)
		remote := *s.sub.RailSubscriptionID
		creates := s.stripe.Submitted("/v1/subscription_schedules")
		require.Len(t, creates, 1)
		key, ok := strings.CutSuffix(creates[0].IdempotencyKey, ":schedule")
		require.True(t, ok, creates[0].IdempotencyKey)
		require.Equal(t, url.Values{"from_subscription": {remote}}, creates[0].Form)
		schedule, _ := s.stripe.Subscription(remote)["schedule"].(string)
		require.NotEmpty(t, schedule)
		writes := s.stripe.Submitted("/v1/subscription_schedules/" + schedule)
		require.Len(t, writes, 1)
		require.Equal(t, key+":phases", writes[0].IdempotencyKey)
		require.Equal(t, s.phasesForm("price_silver", url.Values{"metadata[openrails_tier_change]": {key}}), writes[0].Form, "Silver bills the same three seats from the switch")
		current, err := s.alpha.Subscriptions().Get(t.Context(), s.sub.ID)
		require.NoError(t, err)
		require.Equal(t, s.gold.ID, *current.PriceID)
		require.NotNil(t, current.ScheduledChange)
		require.Equal(t, s.silver.ID, current.ScheduledChange.PriceID)
	})
	t.Run("OR-J18-S07/an-upgrade-in-the-microsecond-the-membership-started-ends-its-period-validly", func(t *testing.T) {
		// The purchase and the upgrade land 200ns into one microsecond, which
		// the stored period start loses.
		inMicrosecond := func(w *world) { w.clock.Advance(200 - time.Duration(w.clock.Now().Nanosecond()%1000)) }
		a, _, sub := purchasedMembershipWith(t, 24, inMicrosecond)
		price := upgradePrice(t, a, sub)
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", a.aliceToken, map[string]any{"price_id": price.ID}, map[string]string{"Idempotency-Key": "upgrade-at-once"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var changed billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &changed))
		require.Equal(t, "succeeded", changed.Status, string(raw))
		require.NotNil(t, changed.SubscriptionID)
		current, err := a.alpha.Subscriptions().Get(t.Context(), *changed.SubscriptionID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, current.Status)
		prior, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionCanceled, prior.Status)
		require.True(t, prior.CurrentPeriodStartsAt.Before(*prior.CurrentPeriodEndsAt), "the superseded period ends after it starts")
	})
	t.Run("OR-J18-S09/a-partial-refund-that-keeps-access-shrinks-the-upgrade-credit", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		price := upgradePrice(t, a, sub)
		paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
		require.NoError(t, err)
		require.Len(t, paid.Items, 1)
		_, err = a.alpha.Payments().Refund(t.Context(), "goodwill-part", paid.Items[0].ID, billing.RefundPaymentParams{Amount: 6_000_000, Reason: "Goodwill"})
		require.NoError(t, err)
		kept, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, kept.Status, "the refund keeps access")
		a.clock.Advance(12 * time.Hour)
		// Half the day is left of the $4 kept: $2 credit, not half the $10 list price.
		path := "/v1/me/subscriptions/" + sub.ID.String()
		body := map[string]any{"price_id": price.ID}
		status, raw := a.request(t, http.MethodPost, path+"/change/preview", a.aliceToken, body)
		require.Equal(t, http.StatusOK, status, string(raw))
		var preview billing.SubscriptionChangePreview
		require.NoError(t, json.Unmarshal(raw, &preview))
		require.EqualValues(t, 18_000_000, preview.AmountDueNow)
		status, raw = a.request(t, http.MethodPost, path+"/change", a.aliceToken, body, map[string]string{"Idempotency-Key": "upgrade-after-refund"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var changed billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &changed))
		require.Equal(t, "succeeded", changed.Status, string(raw))
		var charges []int64
		for _, effect := range p.effects(t) {
			if effect.Kind == "charge" {
				charges = append(charges, effect.Amount)
			}
		}
		require.Equal(t, []int64{1000, 1800}, charges)
	})
	t.Run("OR-J18-S10/a-partial-refund-of-an-nmi-run-renewal-shrinks-the-legacy-upgrade-credit", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		due := *sub.CurrentPeriodEndsAt
		p.core.RenewSchedule(*sub.RailSubscriptionID, true)
		require.NoError(t, p.persist(t.Context()))
		fleet := quietFleet(t, a.world)
		// The rebill watch reads NMI's renewal a day on.
		advanceTo(a.world, nextHour(due.Add(24*time.Hour+20*time.Minute)))
		runPass(t, fleet)
		nmiRenewalReadback(t, a, p, sub)
		paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
		require.NoError(t, err)
		require.Len(t, paid.Items, 2)
		_, err = a.alpha.Payments().Refund(t.Context(), "renewal-goodwill-part", paid.Items[0].ID, billing.RefundPaymentParams{Amount: 6_000_000, Reason: "Goodwill"})
		require.NoError(t, err)
		_, err = invoke[*billing.Product](t.Context(), a.alpha, "UpdateProduct", sub.ProductID, billing.UpdateProductParams{TierGroup: catalog.Value("nmi-level"), TierRank: catalog.Value(1)})
		require.NoError(t, err)
		p.core.AddPlan(nmimock.Plan{ID: "weekly-plus", Name: "Weekly plus", Amount: "20.00", Days: 7})
		plus, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "nmi-plus", DisplayName: "NMI plus", TierGroup: ptr("nmi-level"), TierRank: 2, Entitlements: []string{"nmi:plus"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: plus.ID, Key: "nmi-weekly-plus", PSP: "nmi", PlanID: "weekly-plus", Currency: "USD"})
		require.NoError(t, err)
		advanceTo(a.world, due.Add(84*time.Hour))
		// Half the week is left: half the $20 plan less half the $4 kept.
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change/preview", a.aliceToken, map[string]any{"price_id": price.ID})
		require.Equal(t, http.StatusOK, status, string(raw))
		var preview billing.SubscriptionChangePreview
		require.NoError(t, json.Unmarshal(raw, &preview))
		require.Equal(t, "now", preview.Effective)
		require.EqualValues(t, 8_000_000, preview.AmountDueNow)
	})
}
