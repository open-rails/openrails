//go:build integration

package critical_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/stretchr/testify/require"
)

// levelsCatalog is the declaration the levels scenarios read: every
// customer's base on each key, raised for a trusted customer (tier:) or one
// holding premium (entitlement:); downloads and uploads both qualify a
// trusted premium customer, in opposite orders.
const levelsCatalog = `schema_version: 1
meters:
  api-calls: {event_type: api-call, aggregation: count}
  votes: {event_type: vote, aggregation: count}
  downloads: {event_type: download, aggregation: count}
  uploads: {event_type: upload, aggregation: count}
allowances:
  api-calls-per-minute: {meter: api-calls, usage_period: {interval: "1 minute"}, amount: "10", levels: [{tier: trusted, amount: "100"}]}
  api-calls-per-hour: {meter: api-calls, usage_period: {interval: "1 hour"}, amount: "200", levels: [{tier: trusted, amount: "5000"}]}
  votes: {meter: votes, usage_period: {interval: "1 week"}, amount: "1", levels: [{entitlement: premium, amount: "10"}]}
  downloads: {meter: downloads, usage_period: {interval: "1 week"}, amount: "1", levels: [{tier: trusted, amount: "20"}, {entitlement: premium, amount: "5"}]}
  uploads: {meter: uploads, usage_period: {interval: "1 week"}, amount: "1", levels: [{entitlement: premium, amount: "5"}, {tier: trusted, amount: "20"}]}
products:
  premium: {display_name: Premium, entitlements: [premium]}
`

// trustedTiers declares the merchant's trust tiers, trusted below partner,
// each bound a policy.
func trustedTiers(w *world) {
	m := cfgMerchant(w.cfg, "alpha")
	m.BillingPolicies = []billing.BillingPolicy{{Name: "free"}, {Name: "trusted"}, {Name: "partner"}}
	m.BillingPolicyBindings = []billing.BillingPolicyBinding{{PolicyName: "free"}, {PolicyName: "trusted", Tier: "trusted"}, {PolicyName: "partner", Tier: "partner"}}
	m.TrustTiers = []billing.TrustTier{usdTier("trusted", 100_000_000, 0), usdTier("partner", 1_000_000_000, 0)}
	setCfgMerchant(&w.cfg, "alpha", m)
}

// capacities are the customer's lines' capacities, by allowance.
func capacities(t *testing.T, client *openrails.Client, customer billing.CustomerID) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	for _, line := range mustAllowances(t, client, customer) {
		out[line.Allowance] = line.Capacity
	}
	return out
}

// consumeOne consumes one event of eventType of the customer's under key.
func consumeOne(t *testing.T, client *openrails.Client, customer billing.CustomerID, key, eventType string) *billing.Consumption {
	t.Helper()
	out, err := invoke[*billing.Consumption](t.Context(), client, "Consume", key, strict(customer, key, eventType))
	require.NoError(t, err)
	return out
}

// tierOf funds the customer, opening its USD account, and assigns it tier
// there.
func tierOf(t *testing.T, w *world, customer billing.CustomerID, tier string) {
	t.Helper()
	fund(t, w.alpha, customer, "tier-"+customer.String(), 1)
	setCustomerTier(t, w, customer, "USD", tier)
}

// startOfHour moves the clock to the start of the next UTC hour and a
// second.
func startOfHour(w *world) time.Time {
	at := w.clock.Now().UTC().Truncate(time.Hour).Add(time.Hour + time.Second)
	w.clock.advanceTo(at)
	return at
}

func TestAllowanceLevels(t *testing.T) {
	t.Run("OR-J23-S97/a-trusted-customer-holding-premium-gets-its-level-on-each-key", func(t *testing.T) {
		w := newWorld(t, trustedTiers)
		applyAllowances(t, w.alpha, levelsCatalog)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "premium", 24*30)
		tierOf(t, w, customer, "trusted")
		got := capacities(t, w.alpha, customer)
		require.EqualValues(t, 100, got["api-calls-per-minute"], "the trusted level: a hundred calls a minute")
		require.EqualValues(t, 5000, got["api-calls-per-hour"], "five thousand an hour")
		require.EqualValues(t, 10, got["votes"], "premium's level: ten votes a week")

		// A partner is at or above trusted in the merchant's order: the
		// trusted level qualifies it too.
		partner := billing.CustomerID(uuid.New())
		tierOf(t, w, partner, "partner")
		require.EqualValues(t, 100, capacities(t, w.alpha, partner)["api-calls-per-minute"])

		// The level binds: the hundred-and-first call of a minute is refused.
		startOfHour(w)
		for i := range 100 {
			require.Nil(t, consumeOne(t, w.alpha, customer, fmt.Sprintf("call-%d", i), "api-call").Refusal, "call %d", i)
		}
		refused := consumeOne(t, w.alpha, customer, "call-100", "api-call").Refusal
		require.NotNil(t, refused)
		require.Equal(t, ptr("api-calls-per-minute"), refused.Allowance)
		for i := range 10 {
			require.Nil(t, consumeOne(t, w.alpha, customer, fmt.Sprintf("vote-%d", i), "vote").Refusal, "vote %d", i)
		}
		require.Equal(t, ptr("votes"), consumeOne(t, w.alpha, customer, "vote-10", "vote").Refusal.Allowance)
	})

	t.Run("OR-J23-S98/a-tier-level-and-an-entitlement-level-both-qualify-and-the-later-wins", func(t *testing.T) {
		w := newWorld(t, trustedTiers)
		applyAllowances(t, w.alpha, levelsCatalog)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "premium", 24*30)
		tierOf(t, w, customer, "trusted")
		got := capacities(t, w.alpha, customer)
		require.EqualValues(t, 5, got["downloads"], "premium's level is listed after trusted's: neither the larger twenty nor the sum")
		require.EqualValues(t, 20, got["uploads"], "trusted's level is listed after premium's")
		for i := range 5 {
			require.Nil(t, consumeOne(t, w.alpha, customer, fmt.Sprintf("download-%d", i), "download").Refusal, "download %d", i)
		}
		require.Equal(t, ptr("downloads"), consumeOne(t, w.alpha, customer, "download-5", "download").Refusal.Allowance)

		// Each level alone gives its own amount.
		premiumOnly, trustedOnly := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, premiumOnly, "premium", 24*30)
		tierOf(t, w, trustedOnly, "trusted")
		require.EqualValues(t, 5, capacities(t, w.alpha, premiumOnly)["uploads"])
		require.EqualValues(t, 20, capacities(t, w.alpha, trustedOnly)["downloads"])
	})

	t.Run("OR-J23-S99/leaving-the-tier-or-losing-premium-falls-back-to-the-base", func(t *testing.T) {
		w := newWorld(t, trustedTiers)
		applyAllowances(t, w.alpha, levelsCatalog)
		customer := billing.CustomerID(uuid.New())
		grant := grantAllowanceProduct(t, w.alpha, customer, "premium", 24*30)
		tierOf(t, w, customer, "trusted")
		require.Nil(t, consumeOne(t, w.alpha, customer, "vote-1", "vote").Refusal)
		require.EqualValues(t, 10, capacities(t, w.alpha, customer)["votes"])

		// Losing premium: the base's one vote, and the week's vote counts
		// against it.
		require.NoError(t, w.alpha.Access().Revoke(t.Context(), grant.ID, billing.RevokeProductAccessParams{Reason: "plan ended"}))
		votes := customerAllowance(t, w.alpha, customer, "votes")
		require.EqualValues(t, 1, votes.Capacity)
		require.EqualValues(t, 1, votes.Used)
		require.Zero(t, votes.Remaining)
		require.Equal(t, billing.DenyAllowanceExhausted, consumeOne(t, w.alpha, customer, "vote-2", "vote").Refusal.DenyCode)

		// Leaving the tier: the base's ten a minute and two hundred an hour.
		setCustomerTier(t, w, customer, "USD", "free")
		got := capacities(t, w.alpha, customer)
		require.EqualValues(t, 10, got["api-calls-per-minute"])
		require.EqualValues(t, 200, got["api-calls-per-hour"])
		require.EqualValues(t, 1, got["downloads"])
		require.EqualValues(t, 1, got["uploads"])
		startOfHour(w)
		for i := range 10 {
			require.Nil(t, consumeOne(t, w.alpha, customer, fmt.Sprintf("call-%d", i), "api-call").Refusal, "call %d", i)
		}
		require.Equal(t, ptr("api-calls-per-minute"), consumeOne(t, w.alpha, customer, "call-10", "api-call").Refusal.Allowance)
	})

	t.Run("OR-J23-S100/two-keys-on-one-meter-both-bind-each-at-its-own-bound", func(t *testing.T) {
		w := newWorld(t, trustedTiers)
		applyAllowances(t, w.alpha, levelsCatalog)
		customer := billing.CustomerID(uuid.New())
		hour := startOfHour(w)
		// Ten in the minute, then the minute's own bound refuses.
		for i := range 10 {
			require.Nil(t, consumeOne(t, w.alpha, customer, fmt.Sprintf("first-minute-%d", i), "api-call").Refusal, "call %d", i)
		}
		minute := consumeOne(t, w.alpha, customer, "first-minute-10", "api-call").Refusal
		require.NotNil(t, minute)
		require.Equal(t, ptr("api-calls-per-minute"), minute.Allowance)
		same(t, ptr(hour.Truncate(time.Minute).Add(time.Minute)), minute.ResetsAt, "the calendar minute's end")

		// Ten a minute for twenty minutes fills the hour's two hundred: the
		// next minute has room, and the hour refuses.
		for m := 1; m < 20; m++ {
			w.clock.advanceTo(hour.Add(time.Duration(m) * time.Minute))
			for i := range 10 {
				require.Nil(t, consumeOne(t, w.alpha, customer, fmt.Sprintf("minute-%d-%d", m, i), "api-call").Refusal, "minute %d call %d", m, i)
			}
		}
		w.clock.advanceTo(hour.Add(20 * time.Minute))
		lines := capacities(t, w.alpha, customer)
		require.EqualValues(t, 10, lines["api-calls-per-minute"])
		require.EqualValues(t, 200, lines["api-calls-per-hour"])
		require.Zero(t, customerAllowance(t, w.alpha, customer, "api-calls-per-minute").Used, "a new minute")
		require.EqualValues(t, 200, customerAllowance(t, w.alpha, customer, "api-calls-per-hour").Used)
		hourly := consumeOne(t, w.alpha, customer, "past-the-hour", "api-call").Refusal
		require.NotNil(t, hourly)
		require.Equal(t, ptr("api-calls-per-hour"), hourly.Allowance)
		same(t, ptr(hour.Truncate(time.Hour).Add(time.Hour)), hourly.ResetsAt, "the calendar hour's end")
	})

	t.Run("OR-J23-S101/a-meter-allowance-declaring-unit-and-a-credit-allowance-in-a-real-currency-are-refused", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alphaRemote, levelsCatalog)
		for document, refusal := range map[string]string{
			"schema_version: 1\nmeters:\n  votes: {event_type: vote, aggregation: count}\nallowances:\n  tally: {meter: votes, unit: votes, amount: \"1\"}\n": "unit is gone",
			"schema_version: 1\nallowances:\n  api-credits: {amount: \"10 USD\", usage_period: {interval: \"1 month\"}}\n":                                    "declare a unit",
		} {
			_, err := catalog.ParseApplicationYAML([]byte(document))
			require.ErrorContains(t, err, refusal, document)
		}
		status, raw := a.request(t, http.MethodPost, "/v1/catalog/apply", a.alphaKey.Secret, json.RawMessage(`{"schema_version": 1,
			"allowances": {"tally": {"meter": "votes", "unit": "votes", "amount": "1"}}}`))
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), "unit is gone")
		status, raw = a.request(t, http.MethodPut, "/v1/catalog/allowances/tally", a.alphaKey.Secret, json.RawMessage(`{"meter": "votes", "unit": "votes", "amount": "1"}`))
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		_, err := invoke[*billing.Allowance](t.Context(), a.alphaRemote, "SetAllowance", "api-credits", billing.SetAllowanceParams{Amount: "10 USD",
			UsagePeriod: &catalog.UsagePeriod{Interval: "1 month"}})
		require.Contains(t, requireCode(t, err, billing.CodeInvalidParam).Message, "declare a unit")
		for _, key := range []string{"tally", "api-credits"} {
			_, err := invoke[*billing.Allowance](t.Context(), a.alphaRemote, "GetAllowance", key)
			requireCode(t, err, billing.CodeAllowanceNotFound)
		}
	})

	t.Run("OR-J23-S102/an-interval-of-1m-is-refused-and-1-minute-accepted", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alphaRemote, levelsCatalog)
		_, err := catalog.ParseApplicationYAML([]byte("schema_version: 1\nmeters:\n  votes: {event_type: vote, aggregation: count}\nallowances:\n  burst: {meter: votes, amount: \"1\", usage_period: {interval: \"1m\"}}\n"))
		require.ErrorContains(t, err, "ambiguous")
		_, err = invoke[*billing.Allowance](t.Context(), a.alphaRemote, "SetAllowance", "burst", billing.SetAllowanceParams{Meter: "api-calls", Amount: "5",
			UsagePeriod: &catalog.UsagePeriod{Interval: "1m"}})
		require.Contains(t, requireCode(t, err, billing.CodeInvalidParam).Message, "ambiguous")
		_, err = invoke[*billing.Allowance](t.Context(), a.alphaRemote, "GetAllowance", "burst")
		requireCode(t, err, billing.CodeAllowanceNotFound)

		burst, err := invoke[*billing.Allowance](t.Context(), a.alphaRemote, "SetAllowance", "burst", billing.SetAllowanceParams{Meter: "api-calls", Amount: "5",
			UsagePeriod: &catalog.UsagePeriod{Interval: "1 minute"}})
		require.NoError(t, err)
		require.Equal(t, &catalog.UsagePeriod{Interval: "1 minute", Anchor: catalog.AnchorCalendar, Kind: catalog.PeriodFixed}, burst.UsagePeriod)
		hourly, err := invoke[*billing.Allowance](t.Context(), a.alphaRemote, "SetAllowance", "hourly", billing.SetAllowanceParams{Meter: "api-calls", Amount: "5",
			UsagePeriod: &catalog.UsagePeriod{Interval: "60 minutes"}})
		require.NoError(t, err)
		require.Equal(t, "1 hour", hourly.UsagePeriod.Interval, "an interval reads back in its largest whole unit")
	})
}

// vipTiers declares the merchant's trust tiers, trusted below vip, each
// bound a policy.
func vipTiers(w *world) {
	m := cfgMerchant(w.cfg, "alpha")
	m.BillingPolicies = []billing.BillingPolicy{{Name: "free"}, {Name: "trusted"}, {Name: "vip"}}
	m.BillingPolicyBindings = []billing.BillingPolicyBinding{{PolicyName: "free"}, {PolicyName: "trusted", Tier: "trusted"}, {PolicyName: "vip", Tier: "vip"}}
	m.TrustTiers = []billing.TrustTier{usdTier("trusted", 100_000_000, 0), usdTier("vip", 1_000_000_000, 0)}
	setCfgMerchant(&w.cfg, "alpha", m)
}

// spendCapSales is tieredSales with a base of base on the monthly quota.
func spendCapSales(t *testing.T, base string, tiers ...billing.TrustTier) *sales {
	t.Helper()
	s := newSales(t, func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		m.BillingPolicies = []billing.BillingPolicy{{Name: "starter"}, {Name: "graduated"}}
		m.BillingPolicyBindings = []billing.BillingPolicyBinding{{PolicyName: "starter"}}
		for _, tier := range tiers {
			m.BillingPolicyBindings = append(m.BillingPolicyBindings, billing.BillingPolicyBinding{PolicyName: "graduated", Tier: tier.Name})
		}
		m.TrustTiers = tiers
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	document := fmt.Sprintf("schema_version: 1\nallowances:\n  quota: {meter: rated-spend, amount: %q, usage_period: {interval: \"1 month\"}, levels: [", base)
	for i, tier := range tiers {
		if i > 0 {
			document += ", "
		}
		document += fmt.Sprintf("{tier: %s, amount: \"50 USD\"}", tier.Name)
	}
	applyAllowances(t, s.a.alpha, document+"]}\n")
	for _, c := range []billing.CustomerID{alice(s), bob(s)} {
		fund(t, s.a.alpha, c, "funded-"+c.String(), 1_000_000_000)
	}
	return s
}

func TestAllowanceBounds(t *testing.T) {
	t.Run("OR-J23-S103/a-level-names-a-declared-tier-and-an-undeclared-tier-outranks-none", func(t *testing.T) {
		w := newWorld(t, vipTiers)
		applyAllowances(t, w.alpha, `schema_version: 1
meters:
  api-calls: {event_type: api-call, aggregation: count}
allowances:
  perks: {meter: api-calls, usage_period: {interval: "1 week"}, amount: "1", levels: [{tier: vip, amount: "50"}]}
`)
		// A tier the merchant does not declare, staff-assigned, is no vip.
		partner, vip := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		tierOf(t, w, partner, "partner")
		tierOf(t, w, vip, "vip")
		require.EqualValues(t, 1, capacities(t, w.alpha, partner)["perks"], "an undeclared tier ranks above no declared level")
		require.EqualValues(t, 50, capacities(t, w.alpha, vip)["perks"])

		// A level naming an undeclared tier is refused, by a document and by
		// SetAllowance alike.
		app, err := catalog.ParseApplicationYAML([]byte("schema_version: 1\nallowances:\n  ghostly: {meter: api-calls, amount: \"1\", levels: [{tier: ghost, amount: \"9\"}]}\n"))
		require.NoError(t, err)
		receipt, err := declare(t, w.alpha, app)
		require.True(t, err != nil || len(receipt.Failed) > 0, "a level of an undeclared tier applies nothing")
		_, err = invoke[*billing.Allowance](t.Context(), w.alpha, "SetAllowance", "ghostly", billing.SetAllowanceParams{Meter: "api-calls", Amount: "1",
			Levels: []catalog.AllowanceLevel{{Tier: ptr("ghost"), Amount: "9"}}})
		require.Contains(t, requireCode(t, err, billing.CodeInvalidParam).Message, "trust_tiers")
		_, err = invoke[*billing.Allowance](t.Context(), w.alpha, "GetAllowance", "ghostly")
		requireCode(t, err, billing.CodeAllowanceNotFound)
	})

	t.Run("OR-J23-S104/a-spend-caps-tier-level-reads-the-tier-in-its-own-currency", func(t *testing.T) {
		s := tieredSales(t, usdTier("gold", 1_000_000_000_000_000, 0))
		customer := alice(s)
		setCustomerTier(t, s.a.world, customer, "EUR", "gold")
		requireGraduated(t, s, customer, "eur-gold", false)
		setCustomerTier(t, s.a.world, customer, "USD", "gold")
		requireGraduated(t, s, customer, "usd-gold", true)
	})

	t.Run("OR-J23-S105/an-allowance-whose-amount-is-0-refuses-what-it-counts", func(t *testing.T) {
		w := newWorld(t, trustedTiers)
		applyAllowances(t, w.alpha, `schema_version: 1
meters:
  api-calls: {event_type: api-call, aggregation: count}
allowances:
  api-calls-per-day: {meter: api-calls, usage_period: {interval: "1 day"}, amount: "0", levels: [{tier: trusted, amount: "1000"}]}
  api-calls-per-minute: {meter: api-calls, usage_period: {interval: "1 minute"}, amount: "10"}
`)
		untrusted, trusted := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		tierOf(t, w, trusted, "trusted")
		line := customerAllowance(t, w.alpha, untrusted, "api-calls-per-day")
		require.Zero(t, line.Capacity, "it binds at 0, never lifting the bound")
		refused := consumeOne(t, w.alpha, untrusted, "untrusted-call", "api-call").Refusal
		require.NotNil(t, refused, "the minute's room does not admit what the day refuses")
		require.Equal(t, billing.DenyAllowanceNotGranted, refused.DenyCode)
		require.Equal(t, ptr("api-calls-per-day"), refused.Allowance)
		require.Nil(t, consumeOne(t, w.alpha, trusted, "trusted-call", "api-call").Refusal)
	})

	t.Run("OR-J23-S106/a-spend-cap-of-0-refuses-spend-below-its-level", func(t *testing.T) {
		s := spendCapSales(t, "0 USD", usdTier("gold", 1_000_000_000_000_000, 0))
		refused := requireDenied(t, admitOne(t, s.a.alpha, reservation(alice(s), "below-the-level", 1_000_000)), billing.DenyAllowanceNotGranted)
		require.Equal(t, ptr("quota"), refused.Allowance)
		setCustomerTier(t, s.a.world, bob(s), "USD", "gold")
		d := admitOne(t, s.a.alpha, reservation(bob(s), "at-the-level", 1_000_000))
		require.True(t, d.Allowed(), "the gold level's fifty dollars admit it")
		d.release(t)
	})

	t.Run("OR-J23-S107/set-allowance-validates-as-a-document-does", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alpha, "schema_version: 1\nmeters:\n  votes: {event_type: vote, aggregation: count}\n")
		many := make([]map[string]string, catalog.MaxAllowanceLevels+1)
		for i := range many {
			many[i] = map[string]string{"entitlement": fmt.Sprintf("key-%d", i), "amount": "1"}
		}
		for name, body := range map[string]any{
			"a level naming neither tier nor entitlement": map[string]any{"meter": "votes", "amount": "1", "levels": []any{map[string]string{"amount": "5"}}},
			"a repeated qualifier": map[string]any{"meter": "votes", "amount": "1", "levels": []any{
				map[string]string{"entitlement": "premium", "amount": "5"}, map[string]string{"entitlement": "premium", "amount": "6"}}},
			"too many levels": map[string]any{"meter": "votes", "amount": "1", "levels": many},
			"a level in another currency": map[string]any{"meter": "rated-spend", "amount": "100 USD", "levels": []any{
				map[string]string{"entitlement": "premium", "amount": "1000 EUR"}}},
		} {
			status, raw := a.request(t, http.MethodPut, "/v1/catalog/allowances/refused", a.alphaKey.Secret, body)
			require.Equal(t, http.StatusBadRequest, status, "%s: %s", name, raw)
		}
		_, err := invoke[*billing.Allowance](t.Context(), a.alpha, "GetAllowance", "refused")
		requireCode(t, err, billing.CodeAllowanceNotFound)
	})

	t.Run("OR-J23-S108/concurrent-exact-consumptions-take-a-days-last-unit-once", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, `schema_version: 1
meters:
  votes: {event_type: vote, aggregation: count}
allowances:
  votes-daily: {meter: votes, usage_period: {interval: "1 day"}, amount: "3"}
`)
		customer := billing.CustomerID(uuid.New())
		require.Nil(t, consumeOne(t, w.alpha, customer, "first", "vote").Refusal)
		require.Nil(t, consumeOne(t, w.alpha, customer, "second", "vote").Refusal)
		const racers = 8
		results := make([]*billing.Consumption, racers)
		errs := make([]error, racers)
		var wg sync.WaitGroup
		for i := range racers {
			wg.Go(func() {
				key := fmt.Sprintf("racer-%d", i)
				results[i], errs[i] = invoke[*billing.Consumption](t.Context(), w.alpha, "Consume", key, strict(customer, key, "vote"))
			})
		}
		wg.Wait()
		taken := 0
		for i := range racers {
			require.NoError(t, errs[i])
			if results[i].Refusal == nil {
				taken++
				continue
			}
			require.Equal(t, billing.DenyAllowanceExhausted, results[i].Refusal.DenyCode)
		}
		require.Equal(t, 1, taken, "the last unit is taken once")
		require.EqualValues(t, 3, customerAllowance(t, w.alpha, customer, "votes-daily").Used)
	})

	t.Run("OR-J23-S109/a-retried-strict-consumption-of-a-counter-takes-once-and-reverses", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alpha, `schema_version: 1
meters:
  votes: {event_type: vote, aggregation: count}
allowances:
  votes-daily: {meter: votes, usage_period: {interval: "1 day"}, amount: "3"}
`)
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		first, err := invoke[*billing.Consumption](t.Context(), a.alphaRemote, "Consume", "retried", strict(customer, "retried", "vote"))
		require.NoError(t, err)
		require.Nil(t, first.Refusal)
		again, err := invoke[*billing.Consumption](t.Context(), a.alphaRemote, "Consume", "retried", strict(customer, "retried", "vote"))
		require.NoError(t, err)
		require.Equal(t, first.ID, again.ID, "a retry answers the consumption it made")
		require.EqualValues(t, 1, customerAllowance(t, a.alpha, customer, "votes-daily").Used, "and takes nothing again")
		reversed, err := invoke[*billing.Consumption](t.Context(), a.alphaRemote, "ReverseConsumption", first.ID)
		require.NoError(t, err)
		require.NotNil(t, reversed.ReversedAt)
		require.Zero(t, customerAllowance(t, a.alpha, customer, "votes-daily").Used, "the reversal gives the unit back")
		_, err = invoke[*billing.Consumption](t.Context(), a.alphaRemote, "ReverseConsumption", first.ID)
		require.NoError(t, err)
		require.Zero(t, customerAllowance(t, a.alpha, customer, "votes-daily").Used, "once")
	})

	t.Run("OR-J23-S110/two-keys-on-one-counter-count-a-consumption-once", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, `schema_version: 1
meters:
  calls: {event_type: call, aggregation: count}
allowances:
  minute-small: {meter: calls, usage_period: {interval: "1 minute"}, amount: "5"}
  minute-large: {meter: calls, usage_period: {interval: "1 minute"}, amount: "50"}
`)
		customer := billing.CustomerID(uuid.New())
		startOfHour(w)
		require.Nil(t, consumeOne(t, w.alpha, customer, "one", "call").Refusal)
		require.EqualValues(t, 1, customerAllowance(t, w.alpha, customer, "minute-small").Used)
		require.EqualValues(t, 1, customerAllowance(t, w.alpha, customer, "minute-large").Used)
		for i := range 4 {
			require.Nil(t, consumeOne(t, w.alpha, customer, fmt.Sprintf("more-%d", i), "call").Refusal)
		}
		require.Equal(t, ptr("minute-small"), consumeOne(t, w.alpha, customer, "sixth", "call").Refusal.Allowance, "each key checks its own amount")
	})

	t.Run("OR-J23-S111/an-undeclared-assigned-tier-never-lowers-the-declared-tier-earned", func(t *testing.T) {
		s := tieredSales(t, usdTier("builder", 10_000_000, 0))
		s.buy(t, "earned")
		requireTrust(t, s, alice(s), "builder", billing.TrustLevelRule, 10_000_000)
		requireGraduated(t, s, alice(s), "earned", true)
		setCustomerTier(t, s.a.world, alice(s), "USD", "special")
		requireTrust(t, s, alice(s), "special", billing.TrustLevelExplicit, 10_000_000)
		requireGraduated(t, s, alice(s), "assigned", true)
	})

	t.Run("OR-J23-S112/a-trust-tier-a-level-names-stays-declared", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		settings := func(tiers []billing.TrustTier, bindings []billing.BillingPolicyBinding) error {
			_, err := a.alphaRemote.Merchant().Update(t.Context(), billing.UpdateMerchantConfigurationParams{MerchantSettings: &billing.MerchantSettings{
				BillingPolicies: []billing.BillingPolicy{{Name: "free"}, {Name: "trusted"}}, BillingPolicyBindings: bindings, TrustTiers: tiers}})
			return err
		}
		require.NoError(t, settings([]billing.TrustTier{usdTier("trusted", 100_000_000, 0)},
			[]billing.BillingPolicyBinding{{PolicyName: "free"}, {PolicyName: "trusted", Tier: "trusted"}}))
		applyAllowances(t, a.alpha, "schema_version: 1\nmeters:\n  calls: {event_type: call, aggregation: count}\n")
		_, err := invoke[*billing.Allowance](t.Context(), a.alphaRemote, "SetAllowance", "calls", billing.SetAllowanceParams{Meter: "calls", Amount: "10",
			Levels: []catalog.AllowanceLevel{{Tier: ptr("trusted"), Amount: "100"}}, UsagePeriod: &catalog.UsagePeriod{Interval: "1 minute"}})
		require.NoError(t, err)
		refusal := requireCode(t, settings([]billing.TrustTier{}, []billing.BillingPolicyBinding{{PolicyName: "free"}}), billing.CodeInvalidParam)
		require.Equal(t, "settings.trust_tiers", *refusal.Param)
		require.Contains(t, refusal.Message, "calls")

		// Once no level names it, it goes.
		_, err = invoke[*billing.Allowance](t.Context(), a.alphaRemote, "SetAllowance", "calls", billing.SetAllowanceParams{Meter: "calls", Amount: "10",
			UsagePeriod: &catalog.UsagePeriod{Interval: "1 minute"}})
		require.NoError(t, err)
		require.NoError(t, settings([]billing.TrustTier{}, []billing.BillingPolicyBinding{{PolicyName: "free"}}))
	})

	t.Run("OR-J23-S113/reversing-a-rate-counters-take-gives-nothing-back", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, `schema_version: 1
meters:
  calls: {event_type: call, aggregation: count}
allowances:
  pace: {meter: calls, usage_period: {interval: "1 minute", kind: rate}, amount: "10"}
`)
		customer := billing.CustomerID(uuid.New())
		start := startOfHour(w)
		first := consumeOne(t, w.alpha, customer, "call-0", "call")
		for i := 1; i < 10; i++ {
			require.Nil(t, consumeOne(t, w.alpha, customer, fmt.Sprintf("call-%d", i), "call").Refusal, "call %d", i)
		}
		// 59 seconds drain all but a sixth of a unit; nine more fill it again.
		w.clock.advanceTo(start.Add(59 * time.Second))
		for i := range 9 {
			require.Nil(t, consumeOne(t, w.alpha, customer, fmt.Sprintf("late-%d", i), "call").Refusal, "late call %d", i)
		}
		_, err := invoke[*billing.Consumption](t.Context(), w.alpha, "ReverseConsumption", first.ID)
		require.NoError(t, err)
		require.Equal(t, map[string]int64{"calls": 0}, reversalUnits(t, w, first.ID), "the drained unit is not given back")
		require.Equal(t, ptr("pace"), consumeOne(t, w.alpha, customer, "after-reverse", "call").Refusal.Allowance, "nor admitted again")
	})

	t.Run("OR-J23-S114/a-reversal-gives-back-to-the-counter-its-take-recorded", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, `schema_version: 1
meters:
  calls: {event_type: call, aggregation: count}
allowances:
  calls-window: {meter: calls, usage_period: {interval: "1 minute"}, amount: "5"}
`)
		customer := billing.CustomerID(uuid.New())
		startOfHour(w)
		first := consumeOne(t, w.alpha, customer, "minute", "call")
		require.Nil(t, first.Refusal)
		// The window becomes an hour: another counter, which the next call takes.
		_, err := invoke[*billing.Allowance](t.Context(), w.alpha, "SetAllowance", "calls-window", billing.SetAllowanceParams{Meter: "calls", Amount: "5",
			UsagePeriod: &catalog.UsagePeriod{Interval: "1 hour"}})
		require.NoError(t, err)
		require.Nil(t, consumeOne(t, w.alpha, customer, "hour", "call").Refusal)
		require.EqualValues(t, 1, customerAllowance(t, w.alpha, customer, "calls-window").Used)
		_, err = invoke[*billing.Consumption](t.Context(), w.alpha, "ReverseConsumption", first.ID)
		require.NoError(t, err)
		require.EqualValues(t, 1, customerAllowance(t, w.alpha, customer, "calls-window").Used, "the minute's take goes back to the minute, not the hour")
	})

	t.Run("OR-J23-S115/a-reversal-after-its-window-turned-gives-back-nothing", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, `schema_version: 1
meters:
  votes: {event_type: vote, aggregation: count}
allowances:
  votes-daily: {meter: votes, usage_period: {interval: "1 day"}, amount: "3"}
`)
		customer := billing.CustomerID(uuid.New())
		yesterday := consumeOne(t, w.alpha, customer, "yesterday", "vote")
		require.Nil(t, yesterday.Refusal)
		w.clock.advanceTo(w.clock.Now().UTC().Truncate(24 * time.Hour).Add(25 * time.Hour))
		require.Nil(t, consumeOne(t, w.alpha, customer, "today", "vote").Refusal)
		_, err := invoke[*billing.Consumption](t.Context(), w.alpha, "ReverseConsumption", yesterday.ID)
		require.NoError(t, err)
		require.Equal(t, map[string]int64{"votes": 0}, reversalUnits(t, w, yesterday.ID), "the day it was taken in has ended")
		require.EqualValues(t, 1, customerAllowance(t, w.alpha, customer, "votes-daily").Used, "today's count stands")
	})

	t.Run("OR-J23-S116/an-undeclared-assigned-tier-keeps-the-earned-tiers-entitlements", func(t *testing.T) {
		s := tieredSales(t, usdTier("builder", 10_000_000, 0))
		applyAllowances(t, s.a.alpha, "schema_version: 1\ntier_entitlements: {builder: ['site:builder']}\n")
		holds := func() bool {
			t.Helper()
			out, err := s.a.alpha.Access().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: alice(s), Entitlements: []string{"site:builder"}})
			require.NoError(t, err)
			return out.Entitlements["site:builder"]
		}
		require.False(t, holds())
		s.buy(t, "earned")
		requireTrust(t, s, alice(s), "builder", billing.TrustLevelRule, 10_000_000)
		require.True(t, holds())
		setCustomerTier(t, s.a.world, alice(s), "USD", "special")
		requireTrust(t, s, alice(s), "special", billing.TrustLevelExplicit, 10_000_000)
		require.True(t, holds(), "an undeclared assignment never lowers what the earned tier grants")
	})
}
