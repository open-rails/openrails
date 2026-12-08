//go:build integration

package critical_test

import (
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/retention"
)

// What an allowance with overage charge includes is judged at each use's
// instant: under the definition and catalog grants in force
// then, from a checkpoint older than any usage still arriving, and a gate
// prices a request against billing's own walk of the meter.

// goldWeekly is 250 tokens a week, 1,000 for gold holders; past it a token
// costs a tenth of a credit.
const goldWeekly = `schema_version: 1
meters:
  tokens: {event_type: completion, value_property: tokens, aggregation: sum}
allowances:
  weekly: {meter: tokens, overage: charge, usage_period: {interval: "1 week"}, amount: "250", levels: [{entitlement: gold, amount: "1000"}]}
products:
  gold: {display_name: Gold, entitlements: [gold]}
  credits:
    display_name: Credits
    credit_grant: {currency: CREDITS, from_payment: true, unit_price: 1 USD}
  api:
    display_name: API
    prices:
      tokens: {kind: metered, currency: CREDITS, metered: {meter: tokens, pricing: {model: per_unit, per_unit: {unit_amount: '0.1 CREDITS'}}}}
`

// editedWeekly is 1,000 tokens a week, and 1,000 prompts a week to holders
// of pro; past either, one costs a tenth of a credit.
const editedWeekly = `schema_version: 1
meters:
  tokens: {event_type: completion, value_property: tokens, aggregation: sum}
  prompts: {event_type: prompt, value_property: n, aggregation: sum}
allowances:
  weekly: {meter: tokens, overage: charge, usage_period: {interval: "1 week"}, amount: "1000"}
  prompts-weekly: {meter: prompts, overage: charge, usage_period: {interval: "1 week"}, amount: "0", levels: [{entitlement: pro, amount: "1000"}]}
products:
  pro: {display_name: Pro, entitlements: [pro]}
  credits:
    display_name: Credits
    credit_grant: {currency: CREDITS, from_payment: true, unit_price: 1 USD}
  api:
    display_name: API
    prices:
      tokens: {kind: metered, currency: CREDITS, metered: {meter: tokens, pricing: {model: per_unit, per_unit: {unit_amount: '0.1 CREDITS'}}}}
      prompts: {kind: metered, currency: CREDITS, metered: {meter: prompts, pricing: {model: per_unit, per_unit: {unit_amount: '0.1 CREDITS'}}}}
`

// guardedCatalog has a used meter and an unused one, each with a five-hour
// allowance with overage charge and a monthly refuse allowance.
const guardedCatalog = `schema_version: 1
meters:
  tokens: {event_type: completion, value_property: tokens, aggregation: sum}
  images: {event_type: image, value_property: n, aggregation: sum}
allowances:
  five-hours: {meter: tokens, overage: charge, usage_period: {interval: "5 hours"}, amount: "100"}
  monthly: {meter: tokens, usage_period: {interval: "1 month"}, amount: "1000000"}
  image-hours: {meter: images, overage: charge, usage_period: {interval: "5 hours"}, amount: "100"}
  image-month: {meter: images, usage_period: {interval: "1 month"}, amount: "1000000"}
products:
  credits:
    display_name: Credits
    credit_grant: {currency: CREDITS, from_payment: true, unit_price: 1 USD}
  api:
    display_name: API
    prices:
      tokens: {kind: metered, currency: CREDITS, metered: {meter: tokens, pricing: {model: per_unit, per_unit: {unit_amount: '0.1 CREDITS'}}}}
      images: {kind: metered, currency: CREDITS, metered: {meter: images, pricing: {model: per_unit, per_unit: {unit_amount: '0.1 CREDITS'}}}}
`

// promptUse is n of a customer's prompts, priced in credits.
func promptUse(customer billing.CustomerID, id string, n int64) billing.UsageEvent {
	return billing.UsageEvent{CustomerID: customer, Invoker: customer.String(), Currency: walletUnit, EventType: "prompt",
		Properties: billing.UsageProperties{"n": n}, Source: "critical", ID: id}
}

// billedCredits are a customer's usage invoices' metered credit lines,
// summed: the quantity and amount billed.
func billedCredits(t *testing.T, w *world, customer billing.CustomerID) [2]int64 {
	t.Helper()
	var out [2]int64
	for _, l := range creditUsageLines(t, w.alpha, customer) {
		out[0], out[1] = out[0]+l.quantity, out[1]+l.amount
	}
	return out
}

func TestAllowanceChargeHistory(t *testing.T) {
	t.Run("OR-J24-S224/usage-a-gate-admitted-before-the-ingest-window-is-refused-though-its-timestamp-is-within-it", func(t *testing.T) {
		w := newWorld(t)
		w.clock.advanceTo(overageMonday(w))
		applyAllowances(t, w.alpha, claudeCode)
		customer := proCustomer(t, w, 1000)
		now := w.clock.Now()
		old := tokenUse(customer, "admitted-long-ago", 10)
		old.Timestamp, old.AdmittedAt = now.Add(-time.Hour), ptr(now.Add(-retention.UsageIngestWindow-time.Hour))
		inside := tokenUse(customer, "admitted-inside", 10)
		inside.Timestamp, inside.AdmittedAt = now.Add(-time.Hour), ptr(now.Add(-retention.UsageIngestWindow+time.Hour))
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{SessionID: newStream(), Events: []billing.UsageEvent{old, inside}})
		require.Len(t, out.Refused, 1, "only the usage admitted before the window")
		refused := refusedItem(t, out, 0)
		require.Equal(t, http.StatusBadRequest, refused.Status)
		require.Equal(t, billing.CodeInvalidParam, refused.Error.Code)
		require.Equal(t, "events[0].admitted_at", *refused.Error.Param)
		require.Equal(t, "admitted_at must be within the last 35 days", refused.Error.Message)
	})

	t.Run("OR-J24-S225/months-of-charged-usage-are-read-from-a-checkpoint-older-than-the-ingest-window-and-bill-alike", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, claudeCode)
		customer := billing.CustomerID(uuid.New())
		fund(t, w.alpha, customer, "credits", 100_000)
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*7*11)
		// Nine hours into the customer's next week.
		start := nextReset(t, w, customer, "1 week").Add(9 * time.Hour)
		// Only the folds below run: River's clock is the world's, so a
		// leader change in the jumps would queue a billing pass that posts
		// the early weeks.
		fleet := quietFleet(t, w)

		// Nine weeks of four uses of 80 tokens six hours apart: each fits its
		// five hours, and the fourth only 10 of the week's 250, so 70 are paid.
		// The last weeks lie past the replay horizon of a stream minted at the
		// wall, so each stream is minted at the world's clock.
		const weeks = 9
		for week := range weeks {
			for i := range 4 {
				w.clock.advanceTo(start.AddDate(0, 0, 7*week).Add(time.Duration(6*i) * time.Hour))
				settleUsage(t, w.alpha, streamMintedAt(w.clock.Now()), tokenUse(customer, fmt.Sprintf("week-%d-%d", week, i), 80))
			}
			w.clock.advanceTo(start.AddDate(0, 0, 7*week+1).Add(8 * time.Hour))
			runRegistered(t, fleet, "openrails.allowance_folds", 1)
		}

		// The fold job moved the meter's checkpoint to the midnight a day
		// before the oldest usage intake still takes.
		now := w.clock.Now()
		checkpoint := now.Add(-retention.UsageIngestWindow - ledger.UsageReadLag - retention.Day).Truncate(retention.Day)
		var at time.Time
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT checkpoint_at FROM "+booksTable(w, "allowance_charge_checkpoints")+
			" WHERE merchant_id = $1 AND customer_id = $2 AND meter_key = 'tokens'", w.alpha.MerchantID().UUID(), customer.UUID()).Scan(&at))
		sameInstant(t, checkpoint, at)

		// The pending read walks the meter from the checkpoint, and bills the
		// nine weeks' 630 tokens, those before it included.
		from := storeNow(t, w)
		walletBalance(t, w.alpha, customer, 100_000-6300, 6300, 100_000)
		to := storeNow(t, w)
		storeExec(t, w, "SYSTEM FLUSH LOGS")
		reads := storeRows(t, w, fmt.Sprintf(`SELECT query FROM system.query_log
WHERE type = 'QueryFinish' AND query_kind = 'Select' AND has(tables, '%[1]s.limit_usage') AND position(query, 'charge:tokens') > 0
  AND event_time_microseconds BETWEEN toDateTime64('%[2]s', 6, 'UTC') AND toDateTime64('%[3]s', 6, 'UTC')`, w.schema, from.Format(clickHouseTime), to.Format(clickHouseTime)))
		require.NotEmpty(t, reads, "the pending read walks the charged meter")
		for _, r := range reads {
			require.Contains(t, r[0], "toInt64("+strconv.FormatInt(checkpoint.UnixMicro(), 10)+")", "the walk starts at the checkpoint")
		}
	})

	t.Run("OR-J24-S226/an-entitlement-includes-usage-from-when-it-was-held-losing-it-re-judges-nothing-and-gaining-it-frees-nothing-before", func(t *testing.T) {
		w := newWorld(t)
		monday := overageMonday(w)
		w.clock.advanceTo(monday)
		applyAllowances(t, w.alpha, goldWeekly)
		at := func(d time.Duration) { w.clock.advanceTo(monday.Add(d)) }
		// Their weeks start on Sunday: Monday's hours lie in one of each.
		lost, gained := phaseTwin(sundayMorning), phaseTwin(sundayMorning)
		fund(t, w.alpha, lost, "credits", 10_000)
		fund(t, w.alpha, gained, "credits", 10_000)
		lostGrant := grantAllowanceProduct(t, w.alpha, lost, "gold", 24*7)

		// At gold, 800 of the week's 1,000 are free; without it, 150 of 400
		// are past the week's 250.
		at(time.Hour)
		settleUsage(t, w.alpha, newStream(), tokenUse(lost, "at-gold", 800))
		settleUsage(t, w.alpha, newStream(), tokenUse(gained, "below-gold", 400))
		walletBalance(t, w.alpha, lost, 10_000, 0, 10_000)
		walletBalance(t, w.alpha, gained, 8_500, 1_500, 10_000)

		// One loses gold and the other gains it: the 800 stay free and the
		// 150 stay paid. Of 100 more at 250, all are past the week's; of 400
		// more at 1,000, all fit the 600 left.
		at(2 * time.Hour)
		{
			_, err := w.alpha.Entitlements().Revoke(t.Context(), lostGrant.ID, billing.RevokeEntitlementGrantParams{Reason: "ended"})
			require.NoError(t, err)
		}
		grantAllowanceProduct(t, w.alpha, gained, "gold", 24*7)
		at(3 * time.Hour)
		settleUsage(t, w.alpha, newStream(), tokenUse(lost, "after-gold", 100))
		settleUsage(t, w.alpha, newStream(), tokenUse(gained, "at-gold", 400))
		walletBalance(t, w.alpha, lost, 9_000, 1_000, 10_000)
		walletBalance(t, w.alpha, gained, 8_500, 1_500, 10_000)

		billNow(t, w, lost, walletUnit)
		billNow(t, w, gained, walletUnit)
		require.Equal(t, [2]int64{qty("100"), 1_000}, billedCredits(t, w, lost))
		require.Equal(t, [2]int64{qty("150"), 1_500}, billedCredits(t, w, gained))
	})

	t.Run("OR-J24-S227/an-allowance-edit-or-a-catalog-grant-applies-from-when-it-was-made-never-to-usage-before", func(t *testing.T) {
		w := newWorld(t)
		monday := overageMonday(w)
		w.clock.advanceTo(monday)
		applyAllowances(t, w.alpha, editedWeekly)
		at := func(d time.Duration) { w.clock.advanceTo(monday.Add(d)) }
		// Their weeks start on Sunday: Monday's hours lie in one of each.
		lowered, raised, granted := phaseTwin(sundayMorning), phaseTwin(sundayMorning), phaseTwin(sundayMorning)
		for _, c := range []billing.CustomerID{lowered, raised, granted} {
			fund(t, w.alpha, c, "credits", 10_000)
		}
		setWeekly := func(amount catalog.AllowanceAmount) {
			t.Helper()
			_, err := invoke[*billing.Allowance](t.Context(), w.alpha, "SetAllowance", "weekly", billing.SetAllowanceParams{Meter: "tokens", Amount: amount,
				UsagePeriod: &catalog.UsagePeriod{Interval: "1 week"}, Overage: catalog.OverageCharge})
			require.NoError(t, err)
		}

		// 800 tokens fit the week's 1,000, and 300 prompts nothing gives.
		at(time.Hour)
		settleUsage(t, w.alpha, newStream(), tokenUse(lowered, "at-1000", 800))
		settleUsage(t, w.alpha, newStream(), promptUse(granted, "before-grant", 300))
		walletBalance(t, w.alpha, lowered, 10_000, 0, 10_000)
		walletBalance(t, w.alpha, granted, 7_000, 3_000, 10_000)

		// The week falls to 250 and everyone gets pro: the 800 stay free and
		// the 300 prompts stay paid. 100 tokens more are past 250; another
		// customer's 400 pay 150.
		at(2 * time.Hour)
		setWeekly("250")
		applyAllowances(t, w.alpha, "schema_version: 1\ndefault_entitlements: [pro]\n")
		at(3 * time.Hour)
		settleUsage(t, w.alpha, newStream(), tokenUse(lowered, "at-250", 100))
		settleUsage(t, w.alpha, newStream(), tokenUse(raised, "at-250", 400))
		settleUsage(t, w.alpha, newStream(), promptUse(granted, "with-grant", 300))
		walletBalance(t, w.alpha, lowered, 9_000, 1_000, 10_000)
		walletBalance(t, w.alpha, raised, 8_500, 1_500, 10_000)
		walletBalance(t, w.alpha, granted, 7_000, 3_000, 10_000)

		// The week rises to 1,000 again: what was paid stays paid, and 400
		// more fit the 600 left of it.
		at(4 * time.Hour)
		setWeekly("1000")
		at(5 * time.Hour)
		settleUsage(t, w.alpha, newStream(), tokenUse(raised, "at-1000", 400))
		walletBalance(t, w.alpha, raised, 8_500, 1_500, 10_000)

		for _, c := range []billing.CustomerID{lowered, raised, granted} {
			billNow(t, w, c, walletUnit)
		}
		require.Equal(t, [2]int64{qty("100"), 1_000}, billedCredits(t, w, lowered))
		require.Equal(t, [2]int64{qty("150"), 1_500}, billedCredits(t, w, raised))
		require.Equal(t, [2]int64{qty("300"), 3_000}, billedCredits(t, w, granted))
	})

	t.Run("OR-J24-S228/a-sync-answer-prices-a-request-against-billings-own-walk-and-a-posting-leaves-nothing-overbilled", func(t *testing.T) {
		w := newWorld(t)
		customer, straddled := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		// The customer's five hours from start, in one of its weeks.
		start := overageStart(t, customer, w.clock.Now().Add(2*time.Hour))
		at := func(d time.Duration) { w.clock.advanceTo(start.Add(d)) }
		at(-88*time.Minute + 30*time.Second)
		applyAllowances(t, w.alpha, claudeCode)
		fund(t, w.alpha, customer, "credits", 1_000)
		fund(t, w.alpha, straddled, "credits", 1_000)
		// The other customer holds Pro for three hours, ending 92 minutes
		// and 30 seconds into the customer's five hours.
		grantAllowanceProduct(t, w.alpha, straddled, "pro", 3)
		fiveHours := func(c billing.CustomerID) billing.ViewAllowance {
			t.Helper()
			out := syncUsage(t, w.alpha, billing.SyncUsageParams{SessionID: newStream(), Views: []billing.ViewParams{tokensView(c)}})
			return lineOf(t, viewOf(t, out, c), "five-hours")
		}

		// 50 tokens at the start before Pro: no allowance gives any, so all
		// are paid, and the five hours count them.
		at(0)
		settleUsage(t, w.alpha, newStream(), tokenUse(customer, "before-pro", 50))
		walletBalance(t, w.alpha, customer, 500, 500, 1_000)

		// Pro an hour in: half an hour later the sync answer gives the five
		// hours Pro's 100 less the 50 used, as billing judges a use then.
		at(time.Hour)
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*30)
		at(90 * time.Minute)
		five := fiveHours(customer)
		require.Equal(t, [3]catalog.Decimal{"100", "50", "50"}, [3]catalog.Decimal{five.Capacity, five.Used, five.Remaining})
		sameInstant(t, start, *five.WindowStartsAt)
		sameInstant(t, start.Add(5*time.Hour), *five.WindowEndsAt)

		// 100 tokens then: the 50 the answer left are free, 50 paid.
		settleUsage(t, w.alpha, newStream(), tokenUse(customer, "with-pro", 100))
		walletBalance(t, w.alpha, customer, 0, 1_000, 1_000)
		require.Equal(t, decQty(-qty("50")), fiveHours(customer).Remaining)

		// The other's Pro ended inside the minute's bucket a use ten seconds
		// later falls in: billing judges it at the most Pro gave in it, and
		// the answer gives that, in that customer's own five hours.
		at(92*time.Minute + 40*time.Second)
		straddle := fiveHours(straddled)
		own, _ := customerWindow(t, straddled, "5 hours", w.clock.Now())
		sameInstant(t, own, *straddle.WindowStartsAt)
		require.Equal(t, [2]catalog.Decimal{"100", "100"}, [2]catalog.Decimal{straddle.Capacity, straddle.Remaining})
		settleUsage(t, w.alpha, newStream(), tokenUse(straddled, "straddles", 30))
		walletBalance(t, w.alpha, straddled, 1_000, 0, 1_000)

		// A posting three hours in bills the 100 tokens paid; once the five
		// hours close and fold, another bills nothing more and nothing is
		// overbilled.
		at(3 * time.Hour)
		billNow(t, w, customer, walletUnit)
		at(5*time.Hour + ledger.AllowanceFoldDelay + time.Minute)
		runRegistered(t, startFleet(t, w), "openrails.allowance_folds", 1)
		billNow(t, w, customer, walletUnit)
		require.Equal(t, [2]int64{qty("100"), 1_000}, billedCredits(t, w, customer))
		walletBalance(t, w.alpha, customer, 0, 0, 0)
		require.Empty(t, incidentsOf(t, w.alpha, "usage.overbilled", customer.String(), billing.IncidentOpen))
	})

	t.Run("OR-J24-S229/the-same-usage-bills-alike-whether-a-fold-or-a-posting-ran-before-it-arrived", func(t *testing.T) {
		w := newWorld(t)
		// Four customers with one phase share five hours from start: two take
		// Pro an hour in after 50 tokens at the start and use 100 half an
		// hour later; one's usage posts three hours in. Two hold Pro and use
		// 100 an hour in and 50 five and a half hours in, and a report of 10
		// dated at the start reaches one before the five hours' fold and the
		// other after it.
		posted := billing.CustomerID(uuid.New())
		unposted, before, after := phaseTwin(posted), phaseTwin(posted), phaseTwin(posted)
		start := overageStart(t, posted, w.clock.Now().Add(time.Hour))
		at := func(d time.Duration) { w.clock.advanceTo(start.Add(d)) }
		at(-time.Hour)
		applyAllowances(t, w.alpha, claudeCode)
		for _, c := range []billing.CustomerID{posted, unposted, before, after} {
			fund(t, w.alpha, c, "credits", 10_000)
		}
		for _, c := range []billing.CustomerID{before, after} {
			grantAllowanceProduct(t, w.alpha, c, "pro", 24*30)
		}
		lateReport := func(c billing.CustomerID) {
			t.Helper()
			e := tokenUse(c, "dated-start", 10)
			e.Timestamp = start
			settleUsage(t, w.alpha, newStream(), e)
		}

		at(0)
		for _, c := range []billing.CustomerID{posted, unposted} {
			settleUsage(t, w.alpha, newStream(), tokenUse(c, "before-pro", 50))
		}
		at(time.Hour)
		for _, c := range []billing.CustomerID{posted, unposted} {
			grantAllowanceProduct(t, w.alpha, c, "pro", 24*30)
		}
		for _, c := range []billing.CustomerID{before, after} {
			settleUsage(t, w.alpha, newStream(), tokenUse(c, "hour-in", 100))
		}
		at(90 * time.Minute)
		for _, c := range []billing.CustomerID{posted, unposted} {
			settleUsage(t, w.alpha, newStream(), tokenUse(c, "with-pro", 100))
		}
		at(3 * time.Hour)
		billNow(t, w, posted, walletUnit)
		at(5*time.Hour + 30*time.Minute)
		for _, c := range []billing.CustomerID{before, after} {
			settleUsage(t, w.alpha, newStream(), tokenUse(c, "next-five-hours", 50))
		}
		at(6*time.Hour + time.Minute)
		lateReport(before)
		at(6*time.Hour + ledger.AllowanceFoldDelay + time.Minute)
		runRegistered(t, startFleet(t, w), "openrails.allowance_folds", 1)
		at(6*time.Hour + ledger.AllowanceFoldDelay + 5*time.Minute)
		lateReport(after)
		for _, c := range []billing.CustomerID{posted, unposted, before, after} {
			billNow(t, w, c, walletUnit)
		}

		// The same five hours for all four: before Pro, the 50 are paid and
		// 50 of the 100 fit; with Pro, the late 10 and 90 of the 100 fit, and
		// the 50 five and a half hours in fall in the next five hours.
		require.Equal(t, [2]int64{qty("100"), 1_000}, billedCredits(t, w, posted))
		require.Equal(t, [2]int64{qty("100"), 1_000}, billedCredits(t, w, unposted), "a posting changes nothing")
		require.Equal(t, [2]int64{qty("10"), 100}, billedCredits(t, w, before))
		require.Equal(t, [2]int64{qty("10"), 100}, billedCredits(t, w, after), "a fold changes nothing")
		for _, c := range []billing.CustomerID{posted, unposted, before, after} {
			require.Empty(t, incidentsOf(t, w.alpha, "usage.overbilled", c.String(), billing.IncidentOpen), c.String())
		}
	})

	t.Run("OR-J24-S230/an-allowance-that-counted-usage-keeps-its-usage-period-and-overage", func(t *testing.T) {
		w := newWorld(t)
		w.clock.advanceTo(overageMonday(w))
		applyAllowances(t, w.alpha, guardedCatalog)
		customer := billing.CustomerID(uuid.New())
		fund(t, w.alpha, customer, "credits", 10_000)
		settleUsage(t, w.alpha, newStream(), tokenUse(customer, "used", 10))
		set := func(key, meter, interval string, overage catalog.Overage) error {
			t.Helper()
			amount := catalog.AllowanceAmount("100")
			if key == "monthly" || key == "image-month" {
				amount = "1000000"
			}
			_, err := invoke[*billing.Allowance](t.Context(), w.alpha, "SetAllowance", key, billing.SetAllowanceParams{Meter: meter, Amount: amount,
				UsagePeriod: &catalog.UsagePeriod{Interval: interval}, Overage: overage})
			return err
		}

		// Billing would judge the used meter's usage again under each edit.
		requireCode(t, set("five-hours", "tokens", "6 hours", catalog.OverageCharge), billing.CodeResourceConflict)
		requireCode(t, set("five-hours", "tokens", "5 hours", catalog.OverageRefuse), billing.CodeResourceConflict)
		requireCode(t, set("monthly", "tokens", "1 week", catalog.OverageRefuse), billing.CodeResourceConflict)
		requireCode(t, set("monthly", "tokens", "1 month", catalog.OverageCharge), billing.CodeResourceConflict)

		// The unused meter's allowances change freely.
		require.NoError(t, set("image-hours", "images", "6 hours", catalog.OverageCharge))
		require.NoError(t, set("image-hours", "images", "6 hours", catalog.OverageRefuse))
		require.NoError(t, set("image-month", "images", "1 month", catalog.OverageCharge))
	})
}
