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
// customer's base on each key, raised for a customer holding trusted or
// premium; downloads and uploads both qualify a customer holding both, in
// opposite orders.
const levelsCatalog = `schema_version: 1
meters:
  api-calls: {event_type: api-call, aggregation: count}
  votes: {event_type: vote, aggregation: count}
  downloads: {event_type: download, aggregation: count}
  uploads: {event_type: upload, aggregation: count}
allowances:
  api-calls-per-minute: {meter: api-calls, usage_period: {interval: "1 minute"}, amount: "10", levels: [{entitlement: trusted, amount: "100"}]}
  api-calls-per-hour: {meter: api-calls, usage_period: {interval: "1 hour"}, amount: "200", levels: [{entitlement: trusted, amount: "5000"}]}
  votes: {meter: votes, usage_period: {interval: "1 week"}, amount: "1", levels: [{entitlement: premium, amount: "10"}]}
  downloads: {meter: downloads, usage_period: {interval: "1 week"}, amount: "1", levels: [{entitlement: trusted, amount: "20"}, {entitlement: premium, amount: "5"}]}
  uploads: {meter: uploads, usage_period: {interval: "1 week"}, amount: "1", levels: [{entitlement: premium, amount: "5"}, {entitlement: trusted, amount: "20"}]}
products:
  trusted: {display_name: Trusted, entitlements: [trusted]}
  premium: {display_name: Premium, entitlements: [premium]}
`

// capacities are the customer's declared allowances' capacities, in whole
// units of their meters.
func capacities(t *testing.T, client *openrails.Client, customer billing.CustomerID) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	for _, line := range mustAllowances(t, client, customer) {
		if line.Allowance == catalog.BalanceAllowance {
			continue
		}
		capacity := parseQty(t, line.Capacity)
		require.Zero(t, capacity%catalog.Unit, line.Allowance)
		out[line.Allowance] = capacity / catalog.Unit
	}
	return out
}

// consumeOne consumes one event of eventType of the customer's under key.
func consumeOne(t *testing.T, client *openrails.Client, customer billing.CustomerID, key, eventType string) *billing.Reservation {
	t.Helper()
	out, err := invoke[*billing.Reservation](t.Context(), client, "CreateReservation", key, strict(customer, key, eventType))
	require.NoError(t, err)
	return out
}

// startOfHour moves the clock to the start of the next UTC hour and a
// second.
func startOfHour(w *world) time.Time {
	at := w.clock.Now().UTC().Truncate(time.Hour).Add(time.Hour + time.Second)
	w.clock.advanceTo(at)
	return at
}

func TestAllowanceLevels(t *testing.T) {
	t.Run("OR-J23-S117/entitlement-levels-raise-each-key-and-the-later-level-wins", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, levelsCatalog)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "premium", 24*30)
		grantAllowanceProduct(t, w.alpha, customer, "trusted", 24*30)
		got := capacities(t, w.alpha, customer)
		require.EqualValues(t, 100, got["api-calls-per-minute"], "the trusted level: a hundred calls a minute")
		require.EqualValues(t, 5000, got["api-calls-per-hour"], "five thousand an hour")
		require.EqualValues(t, 10, got["votes"], "premium's level: ten votes a week")
		require.EqualValues(t, 5, got["downloads"], "premium's level is listed after trusted's: neither the larger twenty nor the sum")
		require.EqualValues(t, 20, got["uploads"], "trusted's level is listed after premium's")

		// The level binds: the hundred-and-first call of a minute is refused.
		startOfWindow(w, customer, "1 minute")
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

	t.Run("OR-J23-S119/losing-an-entitlement-falls-back-to-the-base", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, levelsCatalog)
		customer := billing.CustomerID(uuid.New())
		premium := grantAllowanceProduct(t, w.alpha, customer, "premium", 24*30)
		trusted := grantAllowanceProduct(t, w.alpha, customer, "trusted", 24*30)
		require.Nil(t, consumeOne(t, w.alpha, customer, "vote-1", "vote").Refusal)
		require.EqualValues(t, 10, capacities(t, w.alpha, customer)["votes"])

		// Losing premium: the base's one vote, and the week's vote counts
		// against it.
		{
			_, err := w.alpha.Entitlements().Revoke(t.Context(), premium.ID, billing.RevokeEntitlementGrantParams{Reason: "plan ended"})
			require.NoError(t, err)
		}
		votes := customerAllowance(t, w.alpha, customer, "votes")
		require.Equal(t, catalog.Decimal("1"), votes.Capacity)
		require.Equal(t, catalog.Decimal("1"), votes.Used)
		require.Equal(t, catalog.Decimal("0"), votes.Remaining)
		require.Equal(t, billing.DenyAllowanceExhausted, consumeOne(t, w.alpha, customer, "vote-2", "vote").Refusal.DenyCode)

		// Losing trusted: the base's ten a minute and two hundred an hour.
		{
			_, err := w.alpha.Entitlements().Revoke(t.Context(), trusted.ID, billing.RevokeEntitlementGrantParams{Reason: "plan ended"})
			require.NoError(t, err)
		}
		got := capacities(t, w.alpha, customer)
		require.EqualValues(t, 10, got["api-calls-per-minute"])
		require.EqualValues(t, 200, got["api-calls-per-hour"])
		require.EqualValues(t, 1, got["downloads"])
		require.EqualValues(t, 1, got["uploads"])
		startOfWindow(w, customer, "1 minute")
		for i := range 10 {
			require.Nil(t, consumeOne(t, w.alpha, customer, fmt.Sprintf("call-%d", i), "api-call").Refusal, "call %d", i)
		}
		require.Equal(t, ptr("api-calls-per-minute"), consumeOne(t, w.alpha, customer, "call-10", "api-call").Refusal.Allowance)
	})

	t.Run("OR-J23-S120/two-keys-on-one-meter-both-bind-each-at-its-own-bound", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, levelsCatalog)
		customer := billing.CustomerID(uuid.New())
		// A second into the customer's hour; its minutes turn at their own
		// second, one between each of the instants a minute apart below.
		hour := startOfWindow(w, customer, "1 hour").Add(time.Second)
		// Ten in the minute, then the minute's own bound refuses.
		for i := range 10 {
			require.Nil(t, consumeOne(t, w.alpha, customer, fmt.Sprintf("first-minute-%d", i), "api-call").Refusal, "call %d", i)
		}
		minute := consumeOne(t, w.alpha, customer, "first-minute-10", "api-call").Refusal
		require.NotNil(t, minute)
		require.Equal(t, ptr("api-calls-per-minute"), minute.Allowance)
		_, minuteEnd := customerWindow(t, customer, "1 minute", hour)
		same(t, ptr(minuteEnd), minute.ResetsAt, "the customer's minute's end")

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
		require.Equal(t, catalog.Decimal("0"), customerAllowance(t, w.alpha, customer, "api-calls-per-minute").Used, "a new minute")
		require.Equal(t, catalog.Decimal("200"), customerAllowance(t, w.alpha, customer, "api-calls-per-hour").Used)
		hourly := consumeOne(t, w.alpha, customer, "past-the-hour", "api-call").Refusal
		require.NotNil(t, hourly)
		require.Equal(t, ptr("api-calls-per-hour"), hourly.Allowance)
		same(t, ptr(hour.Add(time.Hour-time.Second)), hourly.ResetsAt, "the customer's hour's end")
	})

	t.Run("OR-J23-S121/a-meter-allowance-declaring-unit-is-refused-and-a-credit-allowance-in-a-real-currency-is-declared", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alphaRemote, levelsCatalog)
		_, err := catalog.ParseApplicationYAML([]byte("schema_version: 1\nmeters:\n  votes: {event_type: vote, aggregation: count}\nallowances:\n  tally: {meter: votes, unit: votes, amount: \"1\"}\n"))
		require.ErrorContains(t, err, "unit is gone")
		_, err = catalog.ParseApplicationYAML([]byte("schema_version: 1\nallowances:\n  api-credits: {amount: \"10 USD\", usage_period: {interval: \"1 month\"}}\n"))
		require.NoError(t, err, "credit in dollars is an allowance's")
		status, raw := a.request(t, http.MethodPost, "/v1/catalog/apply", a.alphaKey.Secret, json.RawMessage(`{"schema_version": 1,
			"allowances": {"tally": {"meter": "votes", "unit": "votes", "amount": "1"}}}`))
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), "unit is gone")
		status, raw = a.request(t, http.MethodPut, "/v1/allowances/tally", a.alphaKey.Secret, json.RawMessage(`{"meter": "votes", "unit": "votes", "amount": "1"}`))
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		_, err = invoke[*billing.Allowance](t.Context(), a.alphaRemote, "GetAllowance", "tally")
		requireCode(t, err, billing.CodeResourceNotFound)
		_, err = invoke[*billing.Allowance](t.Context(), a.alphaRemote, "SetAllowance", "api-credits", billing.SetAllowanceParams{Amount: "10 USD",
			UsagePeriod: &catalog.UsagePeriod{Interval: "1 month"}})
		require.NoError(t, err)
		credit, err := invoke[*billing.Allowance](t.Context(), a.alphaRemote, "GetAllowance", "api-credits")
		require.NoError(t, err)
		require.EqualValues(t, "10 USD", credit.Amount)
	})

	t.Run("OR-J23-S122/an-interval-of-1m-is-refused-and-1-minute-accepted", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alphaRemote, levelsCatalog)
		_, err := catalog.ParseApplicationYAML([]byte("schema_version: 1\nmeters:\n  votes: {event_type: vote, aggregation: count}\nallowances:\n  burst: {meter: votes, amount: \"1\", usage_period: {interval: \"1m\"}}\n"))
		require.ErrorContains(t, err, "ambiguous")
		_, err = invoke[*billing.Allowance](t.Context(), a.alphaRemote, "SetAllowance", "burst", billing.SetAllowanceParams{Meter: "api-calls", Amount: "5",
			UsagePeriod: &catalog.UsagePeriod{Interval: "1m"}})
		require.Contains(t, requireCode(t, err, billing.CodeInvalidParam).Message, "ambiguous")
		_, err = invoke[*billing.Allowance](t.Context(), a.alphaRemote, "GetAllowance", "burst")
		requireCode(t, err, billing.CodeResourceNotFound)

		burst, err := invoke[*billing.Allowance](t.Context(), a.alphaRemote, "SetAllowance", "burst", billing.SetAllowanceParams{Meter: "api-calls", Amount: "5",
			UsagePeriod: &catalog.UsagePeriod{Interval: "1 minute"}})
		require.NoError(t, err)
		require.Equal(t, &catalog.UsagePeriod{Interval: "1 minute", Kind: catalog.PeriodFixed}, burst.UsagePeriod)
		hourly, err := invoke[*billing.Allowance](t.Context(), a.alphaRemote, "SetAllowance", "hourly", billing.SetAllowanceParams{Meter: "api-calls", Amount: "5",
			UsagePeriod: &catalog.UsagePeriod{Interval: "60 minutes"}})
		require.NoError(t, err)
		require.Equal(t, "1 hour", hourly.UsagePeriod.Interval, "an interval reads back in its largest whole unit")
	})
}

func TestAllowanceBounds(t *testing.T) {
	t.Run("OR-J23-S105/an-allowance-whose-amount-is-0-refuses-what-it-counts", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, `schema_version: 1
meters:
  api-calls: {event_type: api-call, aggregation: count}
allowances:
  api-calls-per-day: {meter: api-calls, usage_period: {interval: "1 day"}, amount: "0", levels: [{entitlement: trusted, amount: "1000"}]}
  api-calls-per-minute: {meter: api-calls, usage_period: {interval: "1 minute"}, amount: "10"}
products:
  trusted: {display_name: Trusted, entitlements: [trusted]}
`)
		untrusted, trusted := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, trusted, "trusted", 24*30)
		line := customerAllowance(t, w.alpha, untrusted, "api-calls-per-day")
		require.Equal(t, catalog.Decimal("0"), line.Capacity, "it binds at 0, never lifting the bound")
		refused := consumeOne(t, w.alpha, untrusted, "untrusted-call", "api-call").Refusal
		require.NotNil(t, refused, "the minute's room does not admit what the day refuses")
		require.Equal(t, billing.DenyAllowanceNotGranted, refused.DenyCode)
		require.Equal(t, ptr("api-calls-per-day"), refused.Allowance)
		require.Nil(t, consumeOne(t, w.alpha, trusted, "trusted-call", "api-call").Refusal)
	})

	t.Run("OR-J23-S106/a-spend-cap-of-0-refuses-spend-below-its-level", func(t *testing.T) {
		w := newWorld(t)
		usageMeter(t, w.alpha, 100)
		applyAllowances(t, w.alpha, `schema_version: 1
allowances:
  quota: {meter: rated-spend, amount: "0 USD", usage_period: {interval: "1 month"}, levels: [{entitlement: gold, amount: "50 USD"}]}
products:
  gold: {display_name: Gold, entitlements: [gold]}
`)
		a, b := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		onCredit(t, w.alpha, a, b)
		refused := requireDenied(t, admitOne(t, w.alpha, reservation(a, "below-the-level", amount("1 USD"))), billing.DenyAllowanceNotGranted)
		require.Equal(t, ptr("quota"), refused.Allowance)
		grantAllowanceProduct(t, w.alpha, b, "gold", 24*30)
		d := admitOne(t, w.alpha, reservation(b, "at-the-level", amount("1 USD")))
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
			"a level naming no entitlement": map[string]any{"meter": "votes", "amount": "1", "levels": []any{map[string]string{"amount": "5"}}},
			"a repeated qualifier": map[string]any{"meter": "votes", "amount": "1", "levels": []any{
				map[string]string{"entitlement": "premium", "amount": "5"}, map[string]string{"entitlement": "premium", "amount": "6"}}},
			"too many levels": map[string]any{"meter": "votes", "amount": "1", "levels": many},
			"a level in another currency": map[string]any{"meter": "rated-spend", "amount": "100 USD", "levels": []any{
				map[string]string{"entitlement": "premium", "amount": "1000 EUR"}}},
		} {
			status, raw := a.request(t, http.MethodPut, "/v1/allowances/refused", a.alphaKey.Secret, body)
			require.Equal(t, http.StatusBadRequest, status, "%s: %s", name, raw)
		}
		_, err := invoke[*billing.Allowance](t.Context(), a.alpha, "GetAllowance", "refused")
		requireCode(t, err, billing.CodeResourceNotFound)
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
		results := make([]*billing.Reservation, racers)
		errs := make([]error, racers)
		var wg sync.WaitGroup
		for i := range racers {
			wg.Go(func() {
				key := fmt.Sprintf("racer-%d", i)
				results[i], errs[i] = invoke[*billing.Reservation](t.Context(), w.alpha, "CreateReservation", key, strict(customer, key, "vote"))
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
		require.Equal(t, catalog.Decimal("3"), customerAllowance(t, w.alpha, customer, "votes-daily").Used)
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
		first, err := invoke[*billing.Reservation](t.Context(), a.alphaRemote, "CreateReservation", "retried", strict(customer, "retried", "vote"))
		require.NoError(t, err)
		require.Nil(t, first.Refusal)
		again, err := invoke[*billing.Reservation](t.Context(), a.alphaRemote, "CreateReservation", "retried", strict(customer, "retried", "vote"))
		require.NoError(t, err)
		require.Equal(t, first.ID, again.ID, "a retry answers the consumption it made")
		require.Equal(t, catalog.Decimal("1"), customerAllowance(t, a.alpha, customer, "votes-daily").Used, "and takes nothing again")
		reversed, err := invoke[*billing.Reservation](t.Context(), a.alphaRemote, "ReverseReservation", first.ID)
		require.NoError(t, err)
		require.NotNil(t, reversed.ReversedAt)
		require.Equal(t, catalog.Decimal("0"), customerAllowance(t, a.alpha, customer, "votes-daily").Used, "the reversal gives the unit back")
		_, err = invoke[*billing.Reservation](t.Context(), a.alphaRemote, "ReverseReservation", first.ID)
		require.NoError(t, err)
		require.Equal(t, catalog.Decimal("0"), customerAllowance(t, a.alpha, customer, "votes-daily").Used, "once")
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
		startOfWindow(w, customer, "1 minute")
		require.Nil(t, consumeOne(t, w.alpha, customer, "one", "call").Refusal)
		require.Equal(t, catalog.Decimal("1"), customerAllowance(t, w.alpha, customer, "minute-small").Used)
		require.Equal(t, catalog.Decimal("1"), customerAllowance(t, w.alpha, customer, "minute-large").Used)
		for i := range 4 {
			require.Nil(t, consumeOne(t, w.alpha, customer, fmt.Sprintf("more-%d", i), "call").Refusal)
		}
		require.Equal(t, ptr("minute-small"), consumeOne(t, w.alpha, customer, "sixth", "call").Refusal.Allowance, "each key checks its own amount")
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
		_, err := invoke[*billing.Reservation](t.Context(), w.alpha, "ReverseReservation", first.ID)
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
		startOfWindow(w, customer, "1 minute")
		first := consumeOne(t, w.alpha, customer, "minute", "call")
		require.Nil(t, first.Refusal)
		// The window becomes an hour: another counter, which the next call takes.
		_, err := invoke[*billing.Allowance](t.Context(), w.alpha, "SetAllowance", "calls-window", billing.SetAllowanceParams{Meter: "calls", Amount: "5",
			UsagePeriod: &catalog.UsagePeriod{Interval: "1 hour"}})
		require.NoError(t, err)
		require.Nil(t, consumeOne(t, w.alpha, customer, "hour", "call").Refusal)
		require.Equal(t, catalog.Decimal("1"), customerAllowance(t, w.alpha, customer, "calls-window").Used)
		_, err = invoke[*billing.Reservation](t.Context(), w.alpha, "ReverseReservation", first.ID)
		require.NoError(t, err)
		require.Equal(t, catalog.Decimal("1"), customerAllowance(t, w.alpha, customer, "calls-window").Used, "the minute's take goes back to the minute, not the hour")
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
		w.clock.advanceTo(nextReset(t, w, customer, "1 day").Add(time.Hour))
		require.Nil(t, consumeOne(t, w.alpha, customer, "today", "vote").Refusal)
		_, err := invoke[*billing.Reservation](t.Context(), w.alpha, "ReverseReservation", yesterday.ID)
		require.NoError(t, err)
		require.Equal(t, map[string]int64{"votes": 0}, reversalUnits(t, w, yesterday.ID), "the day it was taken in has ended")
		require.Equal(t, catalog.Decimal("1"), customerAllowance(t, w.alpha, customer, "votes-daily").Used, "today's count stands")
	})
}
