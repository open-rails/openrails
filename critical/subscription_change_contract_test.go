//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/models"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantarchive"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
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
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(20_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)}})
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
		require.Equal(t, decUSD(0), preview.AmountDueNow)
		require.Equal(t, decUSD(20_000_000), preview.NextChargeAmount)
		same(t, sub.CurrentPeriodEndsAt, preview.NextChargeDate)
		// Staff are offered the plan with the staff change's own preview.
		options, err := invoke[*billing.ListPage[billing.SubscriptionChangeOption]](t.Context(), a.alpha, "ListSubscriptionChangeOptions", sub.ID)
		require.NoError(t, err)
		require.Len(t, options.Items, 1)
		require.Equal(t, price.ID, options.Items[0].Price.ID)
		same(t, *preview, options.Items[0].Preview)
		changed, err := invoke[*billing.SubscriptionChange](t.Context(), a.alpha, "ChangeSubscription", "scheduled-upgrade", sub.ID, params)
		require.NoError(t, err)
		require.Equal(t, preview.Effective, changed.Effective)
		require.Equal(t, preview.AmountDueNow, changed.AmountDueNow)
		require.Equal(t, preview.NextChargeAmount, changed.NextChargeAmount)
		repeat, err := invoke[*billing.SubscriptionChange](t.Context(), a.alpha, "ChangeSubscription", "scheduled-upgrade", sub.ID, params)
		require.NoError(t, err)
		same(t, changed, repeat)
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, sub.PriceID, current.PriceID)
		require.NotNil(t, current.ScheduledChange)
		require.Equal(t, price.ID, current.ScheduledChange.PriceID)
		require.Len(t, p.effects(t), 1)
		due := *sub.CurrentPeriodEndsAt
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		eventually(t, func() bool {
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
		require.Equal(t, decUSD(20_000_000), cycles.Items[0].Amount)
	})
	t.Run("OR-J18-S203/a-plan-change-is-refused-while-the-renewal-is-due-and-the-due-period-settles-at-its-old-price", func(t *testing.T) {
		a, p, sub := purchasedMembership(t, 7*24)
		enableLifecycleMaintenance(t, a)
		_, err := invoke[*billing.Product](t.Context(), a.alpha, "UpdateProduct", sub.ProductID, billing.UpdateProductParams{TierGroup: catalog.Value("membership-level"), TierRank: catalog.Value(2)})
		require.NoError(t, err)
		tier := func(key string, rank int, amount int64) *billing.Price {
			product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key, TierGroup: ptr("membership-level"), TierRank: rank, Entitlements: []string{"membership:" + key}})
			require.NoError(t, err)
			price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(amount), BillingIntervalHours: ptr(7 * 24), AccessDurationHours: ptr(7 * 24)}})
			require.NoError(t, err)
			return price
		}
		higher, lower := tier("higher", 3, 20_000_000), tier("lower", 1, 5_000_000)
		due := *sub.CurrentPeriodEndsAt
		path := "/v1/me/subscriptions/" + sub.ID.String() + "/change"
		change := func(price billing.PriceID, key string) billing.SubscriptionChange {
			t.Helper()
			status, raw := a.request(t, http.MethodPost, path, a.aliceToken, map[string]any{"price_id": price}, map[string]string{"Idempotency-Key": key})
			require.Equal(t, http.StatusOK, status, string(raw))
			var changed billing.SubscriptionChange
			require.NoError(t, json.Unmarshal(raw, &changed))
			require.Equal(t, "succeeded", changed.Status)
			return changed
		}

		// A downgrade made just before the period ends is answered the same
		// when its request is sent again after the end, and can be canceled.
		a.clock.advanceTo(due.Add(-time.Minute))
		scheduled := change(lower.ID, "early-downgrade")
		require.Equal(t, "period_end", scheduled.Effective)
		a.clock.advanceTo(due.Add(time.Minute))
		same(t, scheduled, change(lower.ID, "early-downgrade"))
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.NotNil(t, current.ScheduledChange)
		require.Equal(t, lower.ID, current.ScheduledChange.PriceID)
		require.Equal(t, "now", change(*sub.PriceID, "cancel-downgrade").Effective)
		current, err = a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Nil(t, current.ScheduledChange)

		p.core.SetDecline("4242", "insufficient_funds")
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		subscriptionState(t, a, sub.ID, "past_due")

		// While the period already due is unpaid, no change is scheduled
		// into it: staff, their preview and the customer's downgrade refuse.
		a.clock.Advance(time.Hour)
		refused := func(err error) {
			t.Helper()
			var refusal *billing.StatusError
			require.ErrorAs(t, err, &refusal)
			require.Equal(t, billing.CodeSubscriptionChangeRenewalDue, refusal.Code)
		}
		params := billing.ChangeSubscriptionParams{PriceID: &higher.ID, Reason: "Customer requested larger plan"}
		_, err = invoke[*billing.SubscriptionChangePreview](t.Context(), a.alpha, "PreviewSubscriptionChange", sub.ID, params)
		refused(err)
		_, err = invoke[*billing.SubscriptionChange](t.Context(), a.alpha, "ChangeSubscription", "past-due-change", sub.ID, params)
		refused(err)
		status, raw := a.request(t, http.MethodPost, path, a.aliceToken, map[string]any{"price_id": lower.ID}, map[string]string{"Idempotency-Key": "past-due-downgrade"})
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), billing.CodeSubscriptionChangeRenewalDue)
		current, err = a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Nil(t, current.ScheduledChange)

		// The retry collects the due period at the price it began under.
		p.core.SetDecline("4242", "")
		a.clock.Advance(23 * time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		renewalSettled(t, a, p, sub, due)

		// Settled, the change is scheduled and bills from the next period.
		changed, err := invoke[*billing.SubscriptionChange](t.Context(), a.alpha, "ChangeSubscription", "settled-change", sub.ID, params)
		require.NoError(t, err)
		require.Equal(t, "period_end", changed.Effective)
		current, err = a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		next := *current.CurrentPeriodEndsAt
		same(t, &next, changed.NextChargeDate)
		a.clock.advanceTo(next)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		eventually(t, func() bool {
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && *current.PriceID == higher.ID && current.CurrentPeriodStartsAt.Equal(next)
		}, 20*time.Second, 20*time.Millisecond)
		effects := p.effects(t)
		require.Len(t, effects, 3)
		require.EqualValues(t, 2000, effects[2].Amount)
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
		require.Equal(t, decUSD(15_000_000), preview.AmountDueNow)
		require.Equal(t, decUSD(20_000_000), preview.NextChargeAmount)
		p.core.SetDecline("4242", "auth")
		status, raw = a.request(t, http.MethodPost, path+"/change", a.aliceToken, body, map[string]string{"Idempotency-Key": "challenged-upgrade"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var waiting billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &waiting))
		require.Equal(t, "requires_action", waiting.Status)
		require.NotNil(t, waiting.NextAction)
		require.Len(t, p.effects(t), 1)
		status, raw = a.request(t, http.MethodPost, path+"/cancel", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		canceled, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.True(t, canceled.CancelAtPeriodEnd)
		intent, _, ok := strings.Cut(waiting.NextAction.Payload["client_secret"], "_secret_")
		require.True(t, ok)
		require.True(t, p.core.Authenticate(intent))
		status, raw = a.request(t, http.MethodPost, path+"/confirm", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		var changed billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &changed))
		require.Equal(t, "succeeded", changed.Status)
		require.Equal(t, price.ID, changed.PriceID)
		require.Nil(t, changed.NextChargeDate, "confirmed next_charge_date")
		require.Equal(t, decUSD(0), changed.NextChargeAmount, "confirmed next_charge_amount")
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
		require.Nil(t, replay.NextChargeDate, "replayed next_charge_date")
		require.Equal(t, decUSD(0), replay.NextChargeAmount, "replayed next_charge_amount")
		require.NotNil(t, changed.SubscriptionID)
		require.Equal(t, sub.ID, *changed.SubscriptionID, "the engine mutates the subscription in place")
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, price.ID, *current.PriceID)
		require.Equal(t, sub.CustomerID, current.CustomerID)
		require.Equal(t, billing.SubscriptionActive, current.Status)
		require.True(t, current.CancelAtPeriodEnd)
		require.Equal(t, ptr(billing.CancelTypeUser), current.CancelType)
		require.NotNil(t, canceled.CanceledAt)
		require.NotNil(t, current.CanceledAt)
		sameInstant(t, *canceled.CanceledAt, *current.CanceledAt)
		effects := p.effects(t)
		require.Len(t, effects, 2)
		require.ElementsMatch(t, []int64{1000, 1500}, []int64{effects[0].Amount, effects[1].Amount})
		events, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Types: []string{"payment.settled"}, Limit: 100})
		require.NoError(t, err)
		require.Len(t, events.Data, 2)
		upgraded, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
		require.NoError(t, err)
		require.Len(t, upgraded.Items, 2, "the purchase and the upgrade charge on the same subscription")
		for _, payment := range upgraded.Items {
			require.NotNil(t, payment.Card, "each charge names the card it charged")
			require.Equal(t, "visa", *payment.Card.Brand)
			require.Equal(t, "4242", *payment.Card.Last4)
		}
		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:higher"}})
		require.NoError(t, err)
		require.True(t, access.Entitlements["membership:higher"])
		due := *current.CurrentPeriodEndsAt
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		eventually(t, func() bool {
			ended, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && ended.Status == billing.SubscriptionEnded && ended.EndedAt != nil && ended.EndedAt.Equal(due)
		}, 20*time.Second, 20*time.Millisecond)
		require.Len(t, p.effects(t), 2, "the upgraded subscription does not renew")
		access, err = a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:higher"}})
		require.NoError(t, err)
		require.False(t, access.Entitlements["membership:higher"])

		// So does the charge for more seats.
		w, provider := newPaymentWorld(t)
		seats, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "team", DisplayName: "Team", Entitlements: []string{"team:member"}})
		require.NoError(t, err)
		seat, err := invoke[*billing.Price](t.Context(), w.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: seats.ID, Key: "team-day", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24), Quantity: &catalog.Quantity{Min: 1, Max: 5}}})
		require.NoError(t, err)
		invoice := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: seat.ID, Quantity: ptr(3)}}, ExpectedTotal: ptr(decUSD(30_000_000)), Reusable: ptr(true),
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
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT result_evidence->>'message' FROM "+pgx.Identifier{w.schema, "actions"}.Sanitize()+" WHERE merchant_id=$1 AND subscription_id=$2 AND payload->'terms'->'adds' IS NOT NULL", w.alpha.MerchantID().UUID(), team.UUID()).Scan(&message))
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
	t.Run("OR-J18-S12/an-upgrade-settling-after-its-cancel-ended-the-subscription-refunds-and-stays-ended", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		armDestructive(t, a, true)
		price := upgradePrice(t, a, sub)
		a.clock.Advance(12 * time.Hour)
		path := "/v1/me/subscriptions/" + sub.ID.String()
		p.core.SetDecline("4242", "auth")
		status, raw := a.request(t, http.MethodPost, path+"/change", a.aliceToken, map[string]any{"price_id": price.ID}, map[string]string{"Idempotency-Key": "challenged-upgrade"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var waiting billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &waiting))
		require.Equal(t, "requires_action", waiting.Status)
		require.NotNil(t, waiting.NextAction)
		intent, _, ok := strings.Cut(waiting.NextAction.Payload["client_secret"], "_secret_")
		require.True(t, ok)
		require.Len(t, p.effects(t), 1)
		status, raw = a.request(t, http.MethodPost, path+"/cancel", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		canceled, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.True(t, canceled.CancelAtPeriodEnd)

		p.unavailableEvidence(true)
		due := *canceled.CurrentPeriodEndsAt
		a.clock.advanceTo(due)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		eventually(t, func() bool {
			ended, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && ended.Status == billing.SubscriptionEnded
		}, 20*time.Second, 20*time.Millisecond)
		require.NoError(t, fleet.Stop(t.Context()))
		require.True(t, p.core.Authenticate(intent))
		p.unavailableEvidence(false)
		status, raw = a.request(t, http.MethodPost, path+"/confirm", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		var changed billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &changed))
		require.Equal(t, "succeeded", changed.Status)
		require.Nil(t, changed.NextChargeDate, "an ended subscription has no next charge")
		require.Equal(t, decUSD(0), changed.NextChargeAmount)

		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionEnded, current.Status)
		require.Equal(t, sub.PriceID, current.PriceID)
		require.Equal(t, ptr(billing.CancelTypeUser), current.CancelType)
		same(t, canceled.CurrentPeriodEndsAt, current.CurrentPeriodEndsAt)
		require.Equal(t, "Subscription ended before the upgrade settled; this charge is being refunded", changed.Message)
		require.Equal(t, decUSD(15_000_000), changed.AmountDueNow)
		effects := p.effects(t)
		require.Len(t, effects, 2)
		require.ElementsMatch(t, []int64{1000, 1500}, []int64{effects[0].Amount, effects[1].Amount})

		require.NotNil(t, changed.TransactionID)
		var paymentID uuid.UUID
		var review *string
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT id, metadata->>'refund_review' FROM "+pgx.Identifier{a.schema, "payments"}.Sanitize()+
			" WHERE merchant_id = $1 AND subscription_id = $2 AND transaction_id = $3", a.alpha.MerchantID().UUID(), sub.ID.UUID(), *changed.TransactionID).Scan(&paymentID, &review))
		require.Equal(t, ptr(subscriptions.LateChargeReview), review)
		var refundAmount int64
		var refundReason string
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT amount, payload->>'refund_reason' FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
			" WHERE merchant_id = $1 AND payment_id = $2 AND intent_type = 'refund'", a.alpha.MerchantID().UUID(), paymentID).Scan(&refundAmount, &refundReason))
		require.Equal(t, int64(15_000_000), refundAmount)
		require.Equal(t, string(billing.RefundChargedAfterCancel), refundReason)
		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:higher"}})
		require.NoError(t, err)
		require.False(t, access.Entitlements["membership:higher"])

		p.core.SetDecline("4242", "")
		require.NoError(t, fleet.Start(t.Context()))
		settle(t, fleet, "openrails.provider_operation")
		payment, err := a.alpha.Payments().Get(t.Context(), billing.PaymentID(paymentID))
		require.NoError(t, err)
		require.Equal(t, decUSD(refundAmount), payment.AmountRefunded)
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		ent := entitlements.NewEntitlementService(internalengine.Graph(a.engine).Runtime.DB, a.clock)
		require.NoError(t, ent.RecomputeCustomerAccess(ctx, sub.CustomerID.UUID()))
		access, err = a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:higher"}})
		require.NoError(t, err)
		require.False(t, access.Entitlements["membership:higher"])

		a.clock.Advance(3 * time.Hour)
		runRegistered(t, fleet, "openrails.merchant_health", 1)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		access, err = a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:higher"}})
		require.NoError(t, err)
		require.False(t, access.Entitlements["membership:higher"])

		a.clock.advanceTo(due.Add(25 * time.Hour))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		charges := slices.DeleteFunc(p.effects(t), func(effect providerEffect) bool { return effect.Kind != "charge" })
		require.Equal(t, effects, charges, "the ended subscription does not renew")
	})
	t.Run("OR-J18-S13/a-staff-revoke-during-an-unsettled-upgrade-records-and-refunds-its-charge", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		armDestructive(t, a, true)
		price := upgradePrice(t, a, sub)
		a.clock.Advance(12 * time.Hour)
		path := "/v1/me/subscriptions/" + sub.ID.String()
		p.core.SetDecline("4242", "auth")
		status, raw := a.request(t, http.MethodPost, path+"/change", a.aliceToken, map[string]any{"price_id": price.ID}, map[string]string{"Idempotency-Key": "challenged-upgrade"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var waiting billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &waiting))
		require.Equal(t, "requires_action", waiting.Status)
		require.NotNil(t, waiting.NextAction)
		intent, _, ok := strings.Cut(waiting.NextAction.Payload["client_secret"], "_secret_")
		require.True(t, ok)
		operationID := subscriptionOperation(t, a.world, subscriptions.TypeInitialMembership, sub.ID)

		a.clock.Advance(time.Minute)
		status, raw = a.request(t, http.MethodPost, "/v1/subscriptions/"+sub.ID.String()+"/cancel", a.alphaKey.Secret,
			map[string]any{"reason": "Cut access immediately", "revoke_access": true})
		require.Equal(t, http.StatusOK, status, string(raw))
		ended, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionEnded, ended.Status)

		require.True(t, p.core.Authenticate(intent))
		status, raw = a.request(t, http.MethodPost, path+"/confirm", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		var changed billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &changed))
		require.Equal(t, "succeeded", changed.Status)
		require.Equal(t, "Subscription ended before the upgrade settled; this charge is being refunded", changed.Message)
		require.NotNil(t, changed.TransactionID)
		mid := a.alpha.MerchantID()
		var paymentID uuid.UUID
		var review string
		var accessRevoked bool
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT id, metadata->>'refund_review', (metadata->>'refund_access_revoked')::boolean FROM "+pgx.Identifier{a.schema, "payments"}.Sanitize()+
			" WHERE merchant_id = $1 AND subscription_id = $2 AND transaction_id = $3", mid.UUID(), sub.ID.UUID(), *changed.TransactionID).Scan(&paymentID, &review, &accessRevoked))
		require.Equal(t, subscriptions.LateChargeReview, review)
		require.True(t, accessRevoked)
		var refundAmount int64
		var refundReason, refundStatus, operationStatus string
		actions := pgx.Identifier{a.schema, "actions"}.Sanitize()
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT amount, payload->>'refund_reason', status FROM "+actions+
			" WHERE merchant_id = $1 AND payment_id = $2 AND intent_type = 'refund'", mid.UUID(), paymentID).Scan(&refundAmount, &refundReason, &refundStatus))
		require.Equal(t, int64(15_000_000), refundAmount)
		require.Equal(t, string(billing.RefundChargedAfterCancel), refundReason)
		require.Equal(t, intents.StatusPending, refundStatus)
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT status FROM "+actions+" WHERE merchant_id = $1 AND id = $2", mid.UUID(), operationID).Scan(&operationStatus))
		require.Equal(t, intents.StatusSucceeded, operationStatus)
		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:higher"}})
		require.NoError(t, err)
		require.False(t, access.Entitlements["membership:higher"])

		p.core.SetDecline("4242", "")
		fleet := startFleet(t, a.world)
		settle(t, fleet, "openrails.provider_operation")
		payment, err := a.alpha.Payments().Get(t.Context(), billing.PaymentID(paymentID))
		require.NoError(t, err)
		require.Equal(t, decUSD(refundAmount), payment.AmountRefunded)
		ctx := merchant.WithID(t.Context(), mid)
		ent := entitlements.NewEntitlementService(internalengine.Graph(a.engine).Runtime.DB, a.clock)
		require.NoError(t, ent.RecomputeCustomerAccess(ctx, sub.CustomerID.UUID()))
		access, err = a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{"membership:higher"}})
		require.NoError(t, err)
		require.False(t, access.Entitlements["membership:higher"])
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionEnded, current.Status)
		require.Equal(t, sub.PriceID, current.PriceID)
		same(t, ended.CurrentPeriodEndsAt, current.CurrentPeriodEndsAt)

		require.NotNil(t, sub.PriceID)
		token := p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
		input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: *sub.PriceID}}, ExpectedTotal: ptr(decUSD(10_000_000)), Reusable: ptr(true), Payment: &billing.PaymentParams{Token: token}}
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "membership-repurchase"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		invoice := paidCheckoutInvoiceOf(t, a.alpha, raw)
		require.Equal(t, billing.InvoicePaid, invoice.Status)
		require.Len(t, invoice.Lines, 1)
		require.NotNil(t, invoice.Lines[0].SubscriptionID)
		require.NotEqual(t, sub.ID, *invoice.Lines[0].SubscriptionID)

		// Settling past the automatic refund window, the charge is the
		// merchant's to refund.
		again := *invoice.Lines[0].SubscriptionID
		path = "/v1/me/subscriptions/" + again.String()
		p.core.SetDecline("4242", "auth")
		status, raw = a.request(t, http.MethodPost, path+"/change", a.aliceToken, map[string]any{"price_id": price.ID}, map[string]string{"Idempotency-Key": "late-challenged-upgrade"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.NoError(t, json.Unmarshal(raw, &waiting))
		require.Equal(t, "requires_action", waiting.Status)
		intent, _, ok = strings.Cut(waiting.NextAction.Payload["client_secret"], "_secret_")
		require.True(t, ok)
		status, raw = a.request(t, http.MethodPost, "/v1/subscriptions/"+again.String()+"/cancel", a.alphaKey.Secret,
			map[string]any{"reason": "Cut access immediately", "revoke_access": true})
		require.Equal(t, http.StatusOK, status, string(raw))
		a.clock.Advance(intents.ChargeAfterCancelRefundWindow + time.Hour)
		require.True(t, p.core.Authenticate(intent))
		status, raw = a.request(t, http.MethodPost, path+"/confirm", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.NoError(t, json.Unmarshal(raw, &changed))
		require.Equal(t, "succeeded", changed.Status)
		require.Equal(t, "Subscription ended before the upgrade settled; the merchant will refund this charge", changed.Message)
		var refunds int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+actions+" a JOIN "+pgx.Identifier{a.schema, "payments"}.Sanitize()+
			" p ON p.merchant_id = a.merchant_id AND p.id = a.payment_id WHERE a.merchant_id = $1 AND p.transaction_id = $2 AND a.intent_type = 'refund'", mid.UUID(), *changed.TransactionID).Scan(&refunds))
		require.Zero(t, refunds, "no refund is queued")
	})
	t.Run("OR-J18-S04/admitted-renewal-fences-concurrent-customer-upgrade", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		price := upgradePrice(t, a, sub)
		gate := p.core.Hold(func(r *http.Request) bool { return r.Method == http.MethodPost && r.URL.Path == "/v1/payment_intents" }, stripemock.HoldRequest)
		defer gate.Release()
		due := *sub.CurrentPeriodEndsAt
		a.clock.advanceTo(due)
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
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: higher.ID, Key: "nmi-higher-weekly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(20_000_000), BillingIntervalHours: ptr(168), AccessDurationHours: ptr(168)}})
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
		sameInstant(t, due, *current.CurrentPeriodEndsAt, "the schedule keeps its billing date")
		require.Equal(t, "20.00", p.core.Schedule(*sub.RailSubscriptionID).Amount)
		// The proration pays the higher tier's last day: 20.00/7 down less 10.00/7 up.
		p.money(t, 2, 1000+142)
		windows, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), a.alpha, "ListEntitlementGrants", billing.EntitlementGrantListParams{CustomerIDs: []billing.CustomerID{sub.CustomerID}, ProductIDs: []billing.ProductID{higher.ID}})
		require.NoError(t, err)
		paid, grace := 0, 0
		for _, window := range windows.Items {
			switch window.SourceType {
			case billing.EntitlementGrantSourceSubscription:
				paid++
				sameInstant(t, upgradedAt, window.StartsAt)
				require.NotNil(t, window.EndsAt)
				sameInstant(t, due, *window.EndsAt, "the higher tier's paid access ends where the proration's period does")
			case billing.EntitlementGrantSourceGrace:
				grace++
				sameInstant(t, due, window.StartsAt, "renewal grace continues from the paid boundary")
			}
		}
		require.Equal(t, 1, paid)
		require.Equal(t, 1, grace)
		for _, sample := range []struct {
			key     string
			at      time.Time
			allowed bool
		}{{"nmi:higher", upgradedAt, true}, {"nmi:member", upgradedAt, false}, {"nmi:higher", due.Add(-time.Microsecond), true}} {
			access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: sub.CustomerID, Entitlements: []string{sample.key}, At: sample.at})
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
		inMicrosecond := func(w *world) { w.clock.Advance(time.Duration((1200 - w.clock.Now().Nanosecond()%1000) % 1000)) }
		a, _, sub := purchasedMembershipWith(t, 24, inMicrosecond)
		price := upgradePrice(t, a, sub)
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", a.aliceToken, map[string]any{"price_id": price.ID}, map[string]string{"Idempotency-Key": "upgrade-at-once"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var changed billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &changed))
		require.Equal(t, "succeeded", changed.Status, string(raw))
		require.NotNil(t, changed.SubscriptionID)
		require.Equal(t, sub.ID, *changed.SubscriptionID, "the engine mutates the subscription in place")
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, current.Status)
		require.Equal(t, price.ID, *current.PriceID)
		require.True(t, current.CurrentPeriodStartsAt.Before(*current.CurrentPeriodEndsAt), "the upgraded period ends after it starts")
	})
	t.Run("OR-J18-S09/a-partial-refund-that-keeps-access-shrinks-the-upgrade-credit", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		armDestructive(t, a, true)
		price := upgradePrice(t, a, sub)
		paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
		require.NoError(t, err)
		require.Len(t, paid.Items, 1)
		_, err = a.alpha.Payments().Refund(t.Context(), paid.Items[0].ID, billing.RefundPaymentParams{Amount: decUSD(6_000_000), Reason: "Goodwill"}, openrails.WithIdempotencyKey("goodwill-part"))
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
		require.Equal(t, decUSD(18_000_000), preview.AmountDueNow)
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
		armDestructive(t, a, true)
		due := *sub.CurrentPeriodEndsAt
		p.core.RenewSchedule(*sub.RailSubscriptionID, true)
		require.NoError(t, p.persist(t.Context()))
		fleet := quietFleet(t, a.world)
		// The rebill watch reads NMI's renewal a day on.
		a.clock.advanceTo(nextHour(due.Add(24*time.Hour + 20*time.Minute)))
		runPass(t, fleet)
		nmiRenewalReadback(t, a, p, sub)
		paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
		require.NoError(t, err)
		require.Len(t, paid.Items, 2)
		_, err = a.alpha.Payments().Refund(t.Context(), paid.Items[0].ID, billing.RefundPaymentParams{Amount: decUSD(6_000_000), Reason: "Goodwill"}, openrails.WithIdempotencyKey("renewal-goodwill-part"))
		require.NoError(t, err)
		_, err = invoke[*billing.Product](t.Context(), a.alpha, "UpdateProduct", sub.ProductID, billing.UpdateProductParams{TierGroup: catalog.Value("nmi-level"), TierRank: catalog.Value(1)})
		require.NoError(t, err)
		p.core.AddPlan(nmimock.Plan{ID: "weekly-plus", Name: "Weekly plus", Amount: "20.00", Days: 7})
		plus, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "nmi-plus", DisplayName: "NMI plus", TierGroup: ptr("nmi-level"), TierRank: 2, Entitlements: []string{"nmi:plus"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: plus.ID, Key: "nmi-weekly-plus", PSP: "nmi", PlanID: "weekly-plus", Currency: "USD"})
		require.NoError(t, err)
		a.clock.advanceTo(due.Add(84 * time.Hour))
		// Half the week is left: half the $20 plan less half the $4 kept.
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change/preview", a.aliceToken, map[string]any{"price_id": price.ID})
		require.Equal(t, http.StatusOK, status, string(raw))
		var preview billing.SubscriptionChangePreview
		require.NoError(t, json.Unmarshal(raw, &preview))
		require.Equal(t, "now", preview.Effective)
		require.Equal(t, decUSD(8_000_000), preview.AmountDueNow)
	})
	t.Run("OR-J18-S202/an-upgrade-recorded-for-a-successor-completes-late-on-its-membership-as-an-update", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		price := upgradePrice(t, a, sub)
		mid := a.alpha.MerchantID().UUID()
		mandates := pgx.Identifier{a.schema, "mandates"}.Sanitize()
		// Its card was reissued under another brand: renewals wait for consent.
		tag, err := a.pool.Exec(t.Context(), "UPDATE "+mandates+" SET status = 'requires_reconsent' WHERE merchant_id = $1 AND subscription_id = $2 AND status = 'active'", mid, sub.ID.UUID())
		require.NoError(t, err)
		require.EqualValues(t, 1, tag.RowsAffected())
		a.clock.Advance(12 * time.Hour)
		path := "/v1/me/subscriptions/" + sub.ID.String()
		body := map[string]any{"price_id": price.ID}
		p.core.SetDecline("4242", "auth")
		status, raw := a.request(t, http.MethodPost, path+"/change", a.aliceToken, body, map[string]string{"Idempotency-Key": "recorded-successor"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var waiting billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &waiting))
		require.Equal(t, "requires_action", waiting.Status)
		// Accepted before upgrades kept their membership, the operation names
		// the successor it would have created.
		successor := uuid.New()
		tag, err = a.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
			" SET payload = jsonb_set(payload, '{terms,subscription_id}', to_jsonb($3::text)) WHERE merchant_id = $1 AND subscription_id = $2 AND payload->'terms'->'replaces' IS NOT NULL",
			mid, sub.ID.UUID(), successor.String())
		require.NoError(t, err)
		require.EqualValues(t, 1, tag.RowsAffected())

		// The customer authenticates half an hour later.
		a.clock.Advance(30 * time.Minute)
		completed := a.clock.Now().UTC().Truncate(time.Microsecond)
		intent, _, ok := strings.Cut(waiting.NextAction.Payload["client_secret"], "_secret_")
		require.True(t, ok)
		require.True(t, p.core.Authenticate(intent))
		status, raw = a.request(t, http.MethodPost, path+"/confirm", a.aliceToken, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
		var changed billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &changed))
		require.Equal(t, "succeeded", changed.Status, string(raw))
		require.Equal(t, sub.ID, *changed.SubscriptionID, "the upgrade completes on its membership")
		status, raw = a.request(t, http.MethodPost, path+"/change", a.aliceToken, body, map[string]string{"Idempotency-Key": "recorded-successor"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var replay billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &replay))
		require.Equal(t, sub.ID, *replay.SubscriptionID)
		require.Len(t, p.effects(t), 2, "the purchase and the upgrade; the replay charges nothing")
		_, err = a.alpha.Subscriptions().Get(t.Context(), billing.SubscriptionID(successor))
		require.ErrorIs(t, err, billing.ErrNotFound, "no successor is created")
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, price.ID, *current.PriceID)

		// Written when it completed: an update, not a renewal.
		var updatedAt time.Time
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT updated_at FROM "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2", mid, sub.ID.UUID()).Scan(&updatedAt))
		sameInstant(t, completed, updatedAt)
		updated := eventsAbout(t, a.alpha, billing.HostEventSubscriptionUpdated, sub.ID.String())
		require.NotEmpty(t, updated)
		sameInstant(t, completed, updated[len(updated)-1].OccurredAt)
		require.Empty(t, eventsAbout(t, a.alpha, billing.HostEventSubscriptionRenewed, sub.ID.String()), "an upgrade is no renewal")

		// The customer's charge refreshed its mandate, so the next period renews.
		var mandate string
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT status FROM "+mandates+" WHERE merchant_id = $1 AND subscription_id = $2 AND status NOT IN ('revoked', 'ended')", mid, sub.ID.UUID()).Scan(&mandate))
		require.Equal(t, "active", mandate)
		rt := internalengine.Graph(a.engine).Runtime
		require.NoError(t, merchantarchive.Export(t.Context(), rt.DB, a.clock, a.alpha.MerchantID(), io.Discard))
		setWritePosture(t, a.world, "full", a.alpha.MerchantID())
		p.core.SetDecline("4242", "")
		fleet := startFleet(t, a.world)
		renewedAt(t, a, fleet, sub.ID, *current.CurrentPeriodEndsAt, *current.CurrentPeriodEndsAt)
		require.Len(t, eventsAbout(t, a.alpha, billing.HostEventSubscriptionRenewed, sub.ID.String()), 1)
	})
}

func TestEngineInPlaceUpgrades(t *testing.T) {
	t.Run("fixed-day in-place upgrade clears pending change, switches access, records adjustment invoice, and replays idempotently", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		alice := customerOf(a.alice)
		higher := upgradePrice(t, a, sub)
		// Add a lower tier in the same group and schedule a downgrade first so we verify the immediate upgrade clears it.
		lowerProd, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "lower-membership", DisplayName: "Lower membership", TierGroup: ptr("membership-level"), TierRank: 0, Entitlements: []string{"membership:lower"}})
		require.NoError(t, err)
		lowerPrice, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: lowerProd.ID, Key: "lower-day", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(5_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)}})
		require.NoError(t, err)
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", a.aliceToken, map[string]any{"price_id": lowerPrice.ID}, map[string]string{"Idempotency-Key": "schedule-down-before-up"})
		require.Equal(t, http.StatusOK, status, string(raw))
		scheduled, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.NotNil(t, scheduled.ScheduledChange)

		a.clock.Advance(12 * time.Hour)
		upgradedAt := a.clock.Now().Truncate(time.Microsecond)
		status, raw = a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", a.aliceToken, map[string]any{"price_id": higher.ID}, map[string]string{"Idempotency-Key": "inplace-fixed-up"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var changed billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &changed))
		require.Equal(t, "succeeded", changed.Status, string(raw))
		require.NotNil(t, changed.SubscriptionID)
		require.Equal(t, sub.ID, *changed.SubscriptionID)

		// Same subscription mutated in place; stale pending change cleared.
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, current.Status)
		require.Equal(t, higher.ID, *current.PriceID)
		require.Equal(t, higher.ProductID, current.ProductID)
		require.Nil(t, current.ScheduledChange, "stale pending downgrade must be cleared")
		sameInstant(t, upgradedAt, *current.CurrentPeriodStartsAt)
		sameInstant(t, upgradedAt.Add(24*time.Hour), *current.CurrentPeriodEndsAt)

		// Entitlements switched atomically.
		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: alice, Entitlements: []string{"membership:paid", "membership:higher"}})
		require.NoError(t, err)
		require.False(t, access.Entitlements["membership:paid"])
		require.True(t, access.Entitlements["membership:higher"])

		// Adjustment invoice linked to the existing SubscriptionID.
		bills, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{SubscriptionID: sub.ID})
		require.NoError(t, err)
		foundUpgradeInv := false
		for _, inv := range bills.Items {
			if inv.Source != nil && inv.Source.Kind == "accepted_upgrade" {
				foundUpgradeInv = true
				require.Equal(t, billing.InvoicePaid, inv.Status)
				require.Equal(t, decUSD(15_000_000), inv.Total)
			}
		}
		require.True(t, foundUpgradeInv, "expected accepted_upgrade adjustment invoice on existing subscription")

		// Idempotent replay: same result, no extra charge, no duplicate MRR movement.
		chargesBefore := len(p.effects(t))
		movesBefore := mrrMoves(t, a.world, a.alpha, alice)
		status, raw = a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", a.aliceToken, map[string]any{"price_id": higher.ID}, map[string]string{"Idempotency-Key": "inplace-fixed-up"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var replay billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &replay))
		require.Equal(t, changed.SubscriptionID, replay.SubscriptionID)
		require.Equal(t, "succeeded", replay.Status)
		require.Len(t, p.effects(t), chargesBefore, "replay must not re-charge")
		require.Equal(t, len(movesBefore), len(mrrMoves(t, a.world, a.alpha, alice)), "replay must not duplicate mrr_log movements")
	})

	t.Run("declined upgrade attempt leaves existing subscription untouched", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		alice := customerOf(a.alice)
		higher := upgradePrice(t, a, sub)
		movesBefore := mrrMoves(t, a.world, a.alpha, alice)
		a.clock.Advance(12 * time.Hour)
		p.core.SetDecline("4242", "insufficient_funds")

		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", a.aliceToken, map[string]any{"price_id": higher.ID}, map[string]string{"Idempotency-Key": "inplace-declined"})
		require.Equal(t, http.StatusPaymentRequired, status, string(raw))

		// Original subscription, entitlements, and MRR are completely untouched.
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, billing.SubscriptionActive, current.Status)
		require.Equal(t, sub.PriceID, current.PriceID)
		require.Equal(t, sub.ProductID, current.ProductID)
		sameInstant(t, *sub.CurrentPeriodStartsAt, *current.CurrentPeriodStartsAt)
		sameInstant(t, *sub.CurrentPeriodEndsAt, *current.CurrentPeriodEndsAt)

		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: alice, Entitlements: []string{"membership:paid", "membership:higher"}})
		require.NoError(t, err)
		require.True(t, access.Entitlements["membership:paid"])
		require.False(t, access.Entitlements["membership:higher"])
		require.Equal(t, len(movesBefore), len(mrrMoves(t, a.world, a.alpha, alice)))
	})

	t.Run("zero-charge exact-price immediate upgrade mutates in place without provider charge", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		alice := customerOf(a.alice)
		_, err := invoke[*billing.Product](t.Context(), a.alpha, "UpdateProduct", sub.ProductID, billing.UpdateProductParams{TierGroup: catalog.Value("exact-level"), TierRank: catalog.Value(1)})
		require.NoError(t, err)
		// Same $10 price on a higher-ranked tier at the exact start of the period -> credit == $10, charge == $0.
		plus, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "exact-plus", DisplayName: "Exact Plus", TierGroup: ptr("exact-level"), TierRank: 2, Entitlements: []string{"exact:plus"}})
		require.NoError(t, err)
		plusPrice, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: plus.ID, Key: "exact-plus-day", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)}})
		require.NoError(t, err)

		chargesBefore := len(p.effects(t))
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", a.aliceToken, map[string]any{"price_id": plusPrice.ID}, map[string]string{"Idempotency-Key": "inplace-zero-charge"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var changed billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &changed))
		require.Equal(t, "succeeded", changed.Status, string(raw))
		require.NotNil(t, changed.SubscriptionID)
		require.Equal(t, sub.ID, *changed.SubscriptionID)
		require.Equal(t, decUSD(0), changed.AmountDueNow)
		require.Len(t, p.effects(t), chargesBefore, "zero-charge upgrade sends no provider charge")

		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, plusPrice.ID, *current.PriceID)
		require.Equal(t, plus.ID, current.ProductID)

		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: alice, Entitlements: []string{"membership:paid", "exact:plus"}})
		require.NoError(t, err)
		require.False(t, access.Entitlements["membership:paid"])
		require.True(t, access.Entitlements["exact:plus"])

		// Retry with the exact same Idempotency-Key replays 200 OK without duplicating invoices or MRR.
		invoicesBefore, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{SubscriptionID: sub.ID})
		require.NoError(t, err)
		movesBefore := mrrMoves(t, a.world, a.alpha, alice)
		status, raw = a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", a.aliceToken, map[string]any{"price_id": plusPrice.ID}, map[string]string{"Idempotency-Key": "inplace-zero-charge"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var replay billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &replay))
		require.Equal(t, "succeeded", replay.Status)
		require.NotNil(t, replay.SubscriptionID)
		require.Equal(t, sub.ID, *replay.SubscriptionID)
		require.Equal(t, plusPrice.ID, replay.PriceID)
		require.Equal(t, decUSD(0), replay.AmountDueNow)
		require.Len(t, p.effects(t), chargesBefore)
		invoicesAfter, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{SubscriptionID: sub.ID})
		require.NoError(t, err)
		require.Len(t, invoicesAfter.Items, len(invoicesBefore.Items), "zero-charge replay must not duplicate invoices")
		require.Equal(t, len(movesBefore), len(mrrMoves(t, a.world, a.alpha, alice)), "zero-charge replay must not duplicate MRR movements")

		// Reusing the same Idempotency-Key for a different target price must fail with idempotency conflict.
		top, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "exact-top", DisplayName: "Exact Top", TierGroup: ptr("exact-level"), TierRank: 3, Entitlements: []string{"exact:top"}})
		require.NoError(t, err)
		topPrice, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: top.ID, Key: "exact-top-day", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(30_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)}})
		require.NoError(t, err)
		status, raw = a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", a.aliceToken, map[string]any{"price_id": topPrice.ID}, map[string]string{"Idempotency-Key": "inplace-zero-charge"})
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), string(billing.CodeSubscriptionChangeIdempotencyConflict))
	})

	t.Run("renewal followed by in-place upgrade passes merchantarchive validation and supports replay after later renewal", func(t *testing.T) {
		a, _, sub := purchasedMembership(t)
		fleet := startFleet(t, a.world)
		// First renew the engine subscription so subscription_collection intents exist on sub.ID.
		sub = renewedAt(t, a, fleet, sub.ID, *sub.CurrentPeriodEndsAt, *sub.CurrentPeriodEndsAt)
		higher := upgradePrice(t, a, sub)
		a.clock.Advance(12 * time.Hour)

		// Upgrade in place on the same sub.ID after the renewal.
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", a.aliceToken, map[string]any{"price_id": higher.ID}, map[string]string{"Idempotency-Key": "archive-after-renewal-up"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var changed billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &changed))
		require.Equal(t, "succeeded", changed.Status, string(raw))
		require.Equal(t, sub.ID, *changed.SubscriptionID)

		// Load the accepted upgrade intent terms before a subsequent renewal mutates sub again.
		rt := internalengine.Graph(a.engine).Runtime
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		var intentID uuid.UUID
		require.NoError(t, a.pool.QueryRow(ctx, "SELECT id FROM "+pgx.Identifier{a.schema, "actions"}.Sanitize()+
			" WHERE merchant_id=$1 AND subscription_id=$2 AND intent_type='initial_membership' ORDER BY created_at DESC LIMIT 1",
			a.alpha.MerchantID().UUID(), sub.ID.UUID()).Scan(&intentID))
		intentRow, err := rt.IntentRunner().Store.Get(ctx, intentID)
		require.NoError(t, err)
		upgradePayload, err := subscriptions.DecodeInitialMembershipPayload(intentRow)
		require.NoError(t, err)

		// Before the second renewal, verify CountUnpaidEngineRenewalAccess recognizes the accepted_upgrade grant after a prior renewal.
		unpaid, err := rt.DB.Gen(ctx).CountUnpaidEngineRenewalAccess(ctx, a.alpha.MerchantID().UUID())
		require.NoError(t, err)
		require.Zero(t, unpaid, "accepted_upgrade grant after renewal must not be flagged as unpaid renewal access")

		// Advance and renew the upgraded subscription so sub.CurrentPeriodEndsAt moves forward.
		upgraded, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		renewed := renewedAt(t, a, fleet, sub.ID, *upgraded.CurrentPeriodEndsAt, *upgraded.CurrentPeriodEndsAt)
		require.NoError(t, fleet.Stop(t.Context()))

		// Replay UpgradeEngineInPlaceTx(terms1) AFTER the subsequent renewal: must stay idempotent without touching renewed state.
		var txID string
		require.NoError(t, a.pool.QueryRow(ctx, "SELECT transaction_id FROM "+pgx.Identifier{a.schema, "payments"}.Sanitize()+
			" WHERE merchant_id=$1 AND id=$2", a.alpha.MerchantID().UUID(), upgradePayload.Terms.PaymentID).Scan(&txID))
		err = rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			d := rt.DB.NewWithPgxTx(tx)
			_, err := rt.SubscriptionLifecycleService.UpgradeEngineInPlaceTx(ctx, d, upgradePayload.Terms, models.Rail(intentRow.Rail), txID, upgradePayload.Instrument.Custodian, "", nil, nil)
			return err
		})
		require.NoError(t, err, "replaying UpgradeEngineInPlaceTx after a subsequent renewal must be idempotent")

		afterReplay, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		sameInstant(t, *renewed.CurrentPeriodStartsAt, *afterReplay.CurrentPeriodStartsAt)
		sameInstant(t, *renewed.CurrentPeriodEndsAt, *afterReplay.CurrentPeriodEndsAt)
		if exportErr := merchantarchive.Export(t.Context(), rt.DB, a.clock, a.alpha.MerchantID(), io.Discard); exportErr != nil {
			require.NoError(t, exportErr, "unwrapped cause: %v", errors.Unwrap(exportErr))
		}
	})

	t.Run("calendar-month in-place upgrade with explicit 30-day access on 28-day Feb keeps full 720h window and passes archive validation", func(t *testing.T) {
		jan15 := time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC)
		jan31 := time.Date(2027, 1, 31, 12, 0, 0, 0, time.UTC)
		feb28 := time.Date(2027, 2, 28, 12, 0, 0, 0, time.UTC)

		a, p := newPaymentWorld(t, func(w *world) { w.clock.advanceTo(jan15) })
		basicProd, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "cal-exp-basic", DisplayName: "Cal Exp Basic", TierGroup: ptr("cal-exp-tiers"), TierRank: 1, Entitlements: []string{"calexp:basic"}})
		require.NoError(t, err)
		basicPrice, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: basicProd.ID, Key: "cal-exp-basic-mo", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(31_000_000), BillingIntervalMonths: ptr(1)}})
		require.NoError(t, err)
		proProd, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "cal-exp-pro", DisplayName: "Cal Exp Pro", TierGroup: ptr("cal-exp-tiers"), TierRank: 2, Entitlements: []string{"calexp:pro"}})
		require.NoError(t, err)
		proPrice, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: proProd.ID, Key: "cal-exp-pro-mo", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(40_000_000), BillingIntervalMonths: ptr(1), AccessDurationHours: ptr(720)}})
		require.NoError(t, err)

		sub := buyAs(t, a, p, a.aliceToken, basicPrice.ID, 31_000_000, "cal-exp-buy")
		a.clock.advanceTo(jan31)

		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", a.aliceToken, map[string]any{"price_id": proPrice.ID}, map[string]string{"Idempotency-Key": "cal-exp-up"})
		require.Equal(t, http.StatusOK, status, string(raw))

		upgraded, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		sameInstant(t, jan31, *upgraded.CurrentPeriodStartsAt)
		sameInstant(t, feb28, *upgraded.CurrentPeriodEndsAt)

		// Access window must be the full 720h (Mar 2 12:00), NOT clamped to Feb 28!
		windows, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), a.alpha, "ListEntitlementGrants", billing.EntitlementGrantListParams{CustomerIDs: []billing.CustomerID{sub.CustomerID}, ProductIDs: []billing.ProductID{proProd.ID}})
		require.NoError(t, err)
		require.Len(t, windows.Items, 1)
		sameInstant(t, jan31, windows.Items[0].StartsAt)
		require.NotNil(t, windows.Items[0].EndsAt)
		sameInstant(t, jan31.Add(720*time.Hour), *windows.Items[0].EndsAt)

		// Archive export must validate cleanly without complaining about access mismatch.
		rt := internalengine.Graph(a.engine).Runtime
		require.NoError(t, merchantarchive.Export(t.Context(), rt.DB, a.clock, a.alpha.MerchantID(), io.Discard))
	})

	t.Run("calendar-month in-place upgrade re-anchors billing cycle and renews on clamped anchor", func(t *testing.T) {
		jan15 := time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC)
		jan31 := time.Date(2027, 1, 31, 12, 0, 0, 0, time.UTC)
		feb28 := time.Date(2027, 2, 28, 12, 0, 0, 0, time.UTC)
		mar31 := time.Date(2027, 3, 31, 12, 0, 0, 0, time.UTC)

		a, p := newPaymentWorld(t, func(w *world) { w.clock.advanceTo(jan15) })
		alice := customerOf(a.alice)
		basicProd, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "cal-basic", DisplayName: "Cal Basic", TierGroup: ptr("cal-tiers"), TierRank: 1, Entitlements: []string{"cal:basic"}})
		require.NoError(t, err)
		basicPrice, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: basicProd.ID, Key: "cal-basic-mo", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(31_000_000), BillingIntervalMonths: ptr(1)}})
		require.NoError(t, err)
		proProd, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "cal-pro", DisplayName: "Cal Pro", TierGroup: ptr("cal-tiers"), TierRank: 2, Entitlements: []string{"cal:pro"}})
		require.NoError(t, err)
		proPrice, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: proProd.ID, Key: "cal-pro-mo", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(40_000_000), BillingIntervalMonths: ptr(1)}})
		require.NoError(t, err)

		sub := buyAs(t, a, p, a.aliceToken, basicPrice.ID, 31_000_000, "cal-buy")
		a.clock.advanceTo(jan31)

		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/change", a.aliceToken, map[string]any{"price_id": proPrice.ID}, map[string]string{"Idempotency-Key": "cal-inplace-up"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var changed billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &changed))
		require.Equal(t, "succeeded", changed.Status, string(raw))
		require.NotNil(t, changed.SubscriptionID)
		require.Equal(t, sub.ID, *changed.SubscriptionID)

		upgraded, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, proPrice.ID, *upgraded.PriceID)
		sameInstant(t, jan31, *upgraded.CurrentPeriodStartsAt)
		sameInstant(t, feb28, *upgraded.CurrentPeriodEndsAt)

		access, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: alice, Entitlements: []string{"cal:basic", "cal:pro"}})
		require.NoError(t, err)
		require.False(t, access.Entitlements["cal:basic"])
		require.True(t, access.Entitlements["cal:pro"])

		// Renewal at Feb 28 recovers the Jan 31 upgrade anchor and advances to Mar 31 (not Mar 15 or Mar 28!).
		fleet := startFleet(t, a.world)
		renewed := renewedAt(t, a, fleet, sub.ID, feb28, feb28)
		require.Equal(t, proPrice.ID, *renewed.PriceID)
		sameInstant(t, feb28, *renewed.CurrentPeriodStartsAt)
		sameInstant(t, mar31, *renewed.CurrentPeriodEndsAt)
	})
}
