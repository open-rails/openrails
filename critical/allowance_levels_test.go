//go:build integration

package critical_test

import (
	"encoding/json"
	"fmt"
	"net/http"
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
