//go:build integration

package critical_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/modules/ledger"
)

// An allowance with overage charge includes usage: what fits every one on
// its meter is free, and the meter's metered price rates the rest, paid as
// priced usage is (the wallet, then owed where the customer may owe). What
// is included is decided a quarter hour at a time, at folds and postings;
// views, sync answers, history and pending money compute it alike.

// claudeCode is Pro's included tokens: 100 each five hours from a first use
// and 250 each calendar week, at Pro's level; past either, a token costs 10.
const claudeCode = `schema_version: 1
meters:
  tokens: {event_type: completion, value_property: tokens, aggregation: sum}
allowances:
  five-hours: {meter: tokens, overage: charge, usage_period: {interval: "5 hours", anchor: first_use}, amount: "0", levels: [{entitlement: pro, amount: "100"}]}
  weekly: {meter: tokens, overage: charge, usage_period: {interval: "1 week"}, amount: "0", levels: [{entitlement: pro, amount: "250"}]}
products:
  pro: {display_name: Pro, entitlements: [pro]}
  api:
    display_name: API
    prices:
      tokens: {kind: metered, currency: USD, metered: {meter: tokens, pricing: {model: per_unit, per_unit: {unit_amount: '10'}}}}
`

// tokenUse is n tokens of a customer's completions.
func tokenUse(customer billing.CustomerID, id string, n int64) billing.UsageEvent {
	return billing.UsageEvent{CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD", EventType: "completion",
		Properties: billing.UsageProperties{"tokens": n}, Source: "critical", ID: id}
}

func tokensView(customer billing.CustomerID) billing.ViewParams {
	return billing.ViewParams{CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD", EventType: ptr("completion")}
}

// overageMonday is a Monday 09:00 UTC whose week ends in its month.
func overageMonday(w *world) time.Time {
	day := nextWeekday(w, time.Monday).Truncate(24 * time.Hour)
	for day.AddDate(0, 0, 7).Month() != day.Month() {
		day = day.AddDate(0, 0, 7)
	}
	return day.Add(9 * time.Hour)
}

// proCustomer holds Pro, with credits dollars in its wallet and, when limit
// is set, a credit line it may owe up to.
func proCustomer(t *testing.T, w *world, credits, limit int64) billing.CustomerID {
	t.Helper()
	customer := billing.CustomerID(uuid.New())
	fund(t, w.alpha, customer, "credits", credits)
	if limit > 0 {
		_, err := w.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{CreditLimits: []billing.CreditLimit{{Currency: "USD", Amount: limit}}})
		require.NoError(t, err)
	}
	grantAllowanceProduct(t, w.alpha, customer, "pro", 24*30)
	return customer
}

func TestAllowanceOverage(t *testing.T) {
	t.Run("OR-J24-S197/pro-usage-within-five-hours-and-the-week-is-free-and-past-either-is-paid-from-credits-then-owed", func(t *testing.T) {
		w := newWorld(t, calendarMonths)
		monday := overageMonday(w)
		w.clock.advanceTo(monday)
		applyAllowances(t, w.alpha, claudeCode)
		customer := proCustomer(t, w, 1000, 500)
		at := func(d time.Duration) { w.clock.advanceTo(monday.Add(d)) }

		// Sixty of the five hours' hundred and the week's 250: free.
		settleUsage(t, w.alpha, newStream(), tokenUse(customer, "first", 60))
		balance(t, w.alpha, customer, 1000, 0, 1000)
		require.EqualValues(t, 40, customerAllowance(t, w.alpha, customer, "five-hours").Remaining)
		// Seventy more: forty fit the five hours, thirty are past them.
		at(30 * time.Minute)
		settleUsage(t, w.alpha, newStream(), tokenUse(customer, "second", 70))
		balance(t, w.alpha, customer, 700, 300, 1000)
		require.EqualValues(t, -30, customerAllowance(t, w.alpha, customer, "five-hours").Remaining, "what is past it continues")
		require.EqualValues(t, 120, customerAllowance(t, w.alpha, customer, "weekly").Remaining, "the week counts all of it")

		// Six hours on, a fresh five hours: ninety fit both.
		at(6 * time.Hour)
		settleUsage(t, w.alpha, newStream(), tokenUse(customer, "third", 90))
		balance(t, w.alpha, customer, 700, 300, 1000)
		// Fifty more: the five hours have ten.
		at(6*time.Hour + 15*time.Minute)
		settleUsage(t, w.alpha, newStream(), tokenUse(customer, "fourth", 50))
		balance(t, w.alpha, customer, 300, 700, 1000)
		// Another five hours on, the week is spent: forty are past it.
		at(12 * time.Hour)
		require.EqualValues(t, 100, customerAllowance(t, w.alpha, customer, "five-hours").Remaining)
		settleUsage(t, w.alpha, newStream(), tokenUse(customer, "fifth", 40))
		balance(t, w.alpha, customer, -100, 1100, 1000)

		// The month's posting bills the 110 tokens past the allowances: the
		// credits pay 1000, and 100 is owed.
		fleet := startFleet(t, w)
		nextMonth(w)
		postDays(t, fleet)
		invoices := periodUsageInvoices(t, w.alpha, customer)
		require.Len(t, invoices, 1)
		lines := meteredLines(t, invoices[0])
		require.Len(t, lines, 1)
		require.Equal(t, [3]any{"tokens", int64(110), int64(1100)}, [3]any{lines[0].meter, lines[0].quantity, lines[0].amount})
		require.EqualValues(t, 100, owed(t, w.alpha, customer))
		balance(t, w.alpha, customer, 0, 0, 0)
	})

	t.Run("OR-J24-S198/a-prepaid-customer-is-admitted-free-within-the-allowance-and-refused-once-its-credits-run-out-past-it", func(t *testing.T) {
		w := newWorld(t)
		w.clock.advanceTo(overageMonday(w))
		applyAllowances(t, w.alpha, claudeCode)
		customer := proCustomer(t, w, 300, 0)

		// A hundred tokens fit the five hours: the gate admits them free,
		// whatever they would cost.
		included := admitOne(t, w.alpha, usageAdmission(customer, "included", "completion", billing.UsageProperties{"tokens": 100}))
		require.True(t, included.Allowed(), "%+v", included.Refusal())
		included.capture(t, billing.CaptureUsage{Properties: billing.UsageProperties{"tokens": 100}})
		balance(t, w.alpha, customer, 300, 0, 300)

		// Past them, tokens are paid from the credits until they run out.
		paid := admitOne(t, w.alpha, usageAdmission(customer, "paid", "completion", billing.UsageProperties{"tokens": 20}))
		require.True(t, paid.Allowed(), "%+v", paid.Refusal())
		paid.capture(t, billing.CaptureUsage{Properties: billing.UsageProperties{"tokens": 20}})
		balance(t, w.alpha, customer, 100, 200, 300)
		requireDenied(t, admitOne(t, w.alpha, usageAdmission(customer, "beyond", "completion", billing.UsageProperties{"tokens": 20})), billing.DenyInsufficientBalance)
		require.True(t, admitOne(t, w.alpha, usageAdmission(customer, "within", "completion", billing.UsageProperties{"tokens": 10})).Allowed(), "what the credits still cover")
	})

	t.Run("OR-J24-S199/a-refuse-rate-limit-on-the-meter-refuses-while-the-included-allowance-has-room", func(t *testing.T) {
		w := newWorld(t)
		w.clock.advanceTo(overageMonday(w))
		applyAllowances(t, w.alpha, claudeCode)
		_, err := invoke[*billing.Allowance](t.Context(), w.alpha, "SetAllowance", "per-minute", billing.SetAllowanceParams{Meter: "tokens", Amount: "30",
			UsagePeriod: &catalog.UsagePeriod{Interval: "1 minute"}})
		require.NoError(t, err)
		customer := proCustomer(t, w, 1000, 0)
		require.EqualValues(t, 100, customerAllowance(t, w.alpha, customer, "five-hours").Remaining)

		requireAllowanceExhausted(t, admitOne(t, w.alpha, usageAdmission(customer, "burst", "completion", billing.UsageProperties{"tokens": 40})), "per-minute")
		fits := admitOne(t, w.alpha, usageAdmission(customer, "fits", "completion", billing.UsageProperties{"tokens": 25}))
		require.True(t, fits.Allowed(), "%+v", fits.Refusal())
		fits.capture(t, billing.CaptureUsage{Properties: billing.UsageProperties{"tokens": 25}})
		requireAllowanceExhausted(t, admitOne(t, w.alpha, usageAdmission(customer, "again", "completion", billing.UsageProperties{"tokens": 10})), "per-minute")
		balance(t, w.alpha, customer, 1000, 0, 1000)
		require.EqualValues(t, 75, customerAllowance(t, w.alpha, customer, "five-hours").Remaining)
	})

	t.Run("OR-J24-S200/a-view-a-sync-answer-and-the-history-show-what-is-included-and-what-is-paid-as-the-posting-bills-it", func(t *testing.T) {
		w := newWorld(t, calendarMonths)
		w.clock.advanceTo(overageMonday(w))
		applyAllowances(t, w.alpha, claudeCode)
		customer := proCustomer(t, w, 1000, 0)
		settleUsage(t, w.alpha, newStream(), tokenUse(customer, "burst", 130))

		// The sync's view: the five hours are 30 past; the week has 120; the
		// balance has the thirty's 300 spent.
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{tokensView(customer)}})
		require.Nil(t, out.AllowanceSets[0].Refusal)
		view := viewOf(t, out, customer)
		five := lineOf(t, view, "five-hours")
		require.Equal(t, catalog.OverageCharge, five.Overage)
		require.EqualValues(t, -30, five.Remaining)
		require.EqualValues(t, 120, lineOf(t, view, "weekly").Remaining)
		require.Equal(t, catalog.OverageRefuse, lineOf(t, view, catalog.BalanceAllowance).Overage)
		require.EqualValues(t, 300, lineOf(t, view, catalog.BalanceAllowance).Used)
		require.EqualValues(t, 700, lineOf(t, view, catalog.BalanceAllowance).Remaining)
		require.EqualValues(t, -30, customerAllowance(t, w.alpha, customer, "five-hours").Remaining)
		balance(t, w.alpha, customer, 700, 300, 1000)

		// The usage report prices the 130 tokens at what they cost: 300.
		report, err := invoke[*billing.Usage](t.Context(), w.alpha, "GetUsage", customer, billing.GetUsageParams{Currency: "USD", GroupBy: billing.UsageByEventType,
			From: w.clock.Now().Add(-time.Hour), To: w.clock.Now().Add(time.Hour)})
		require.NoError(t, err)
		require.Equal(t, []billing.UsageRow{{Key: "completion", EventCount: 1, Amount: 300}}, report.Rows)

		// The posting bills the same thirty tokens.
		fleet := startFleet(t, w)
		nextMonth(w)
		postDays(t, fleet)
		invoices := periodUsageInvoices(t, w.alpha, customer)
		require.Len(t, invoices, 1)
		lines := meteredLines(t, invoices[0])
		require.Len(t, lines, 1)
		require.Equal(t, [2]int64{30, 300}, [2]int64{lines[0].quantity, lines[0].amount})
		balance(t, w.alpha, customer, 700, 0, 700)
	})

	t.Run("OR-J24-S201/a-quarter-hour-a-fold-decided-stays-decided-and-usage-reaching-it-later-is-priced", func(t *testing.T) {
		w := newWorld(t)
		monday := overageMonday(w)
		w.clock.advanceTo(monday)
		applyAllowances(t, w.alpha, claudeCode)
		customer := proCustomer(t, w, 1000, 0)
		settleUsage(t, w.alpha, newStream(), tokenUse(customer, "early", 60))

		// The five hours close; the fold job decides the morning's quarter
		// hours with them, once.
		w.clock.advanceTo(monday.Add(5*time.Hour + ledger.AllowanceFoldDelay + time.Minute))
		fleet := startFleet(t, w)
		for range 2 {
			runRegistered(t, fleet, "openrails.allowance_folds", 1)
		}
		var included, marks int64
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT coalesce(sum(included), 0)::bigint FROM "+booksTable(w, "usage_totals")+
			" WHERE merchant_id = $1 AND customer_id = $2", w.alpha.MerchantID().UUID(), customer.UUID()).Scan(&included))
		require.EqualValues(t, 60, included, "decided once")
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+booksTable(w, "included_usage_marks")+
			" WHERE merchant_id = $1 AND customer_id = $2", w.alpha.MerchantID().UUID(), customer.UUID()).Scan(&marks))
		require.EqualValues(t, 2, marks, "where each allowance on the meter stands")

		// A late report of the morning, which the five hours had room for:
		// its quarter hour is decided, so it is priced.
		late := tokenUse(customer, "late", 30)
		late.Timestamp = monday.Add(time.Minute)
		settleUsage(t, w.alpha, newStream(), late)
		balance(t, w.alpha, customer, 700, 300, 1000)
		// A use now opens a new five hours, which includes it.
		settleUsage(t, w.alpha, newStream(), tokenUse(customer, "now", 50))
		balance(t, w.alpha, customer, 700, 300, 1000)
	})

	t.Run("OR-J24-S202/an-allowance-with-overage-charge-names-a-meter-resets-in-fixed-windows-and-carries-no-overage", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alpha, claudeCode)
		week := &catalog.UsagePeriod{Interval: "1 week"}
		for key, params := range map[string]billing.SetAllowanceParams{
			"credit":    {Amount: "10 CREDITS", UsagePeriod: week, Overage: catalog.OverageCharge},
			"rolling":   {Meter: "tokens", Amount: "10", UsagePeriod: &catalog.UsagePeriod{Interval: "1 hour", Kind: catalog.PeriodRolling}, Overage: catalog.OverageCharge},
			"carried":   {Meter: "tokens", Amount: "10", UsagePeriod: week, Overage: catalog.OverageCharge, PreserveOverageAtReset: true},
			"overrun":   {Meter: "tokens", Amount: "10", UsagePeriod: week, Overage: catalog.OverageCharge, Overrun: catalog.OverrunAdmitWhilePositive},
			"rated-cap": {Meter: catalog.RatedSpendMeter, Amount: "10 USD", UsagePeriod: week, Overage: catalog.OverageCharge},
		} {
			_, err := invoke[*billing.Allowance](t.Context(), a.alpha, "SetAllowance", key, params)
			require.Error(t, err, key)
		}
		// A short calendar window with overage charge is a balance, never a
		// counter.
		hourly, err := invoke[*billing.Allowance](t.Context(), a.alpha, "SetAllowance", "hourly", billing.SetAllowanceParams{Meter: "tokens", Amount: "10",
			UsagePeriod: &catalog.UsagePeriod{Interval: "1 hour"}, Overage: catalog.OverageCharge})
		require.NoError(t, err)
		require.Equal(t, catalog.OverageCharge, hourly.Overage)
		status, raw := a.request(t, http.MethodGet, "/v1/catalog/allowances/hourly", a.alphaKey.Secret, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Contains(t, string(raw), `"overage":"charge"`)

		// A metered price includes nothing: the field is gone.
		_, err = catalog.ParseApplicationYAML([]byte("schema_version: 1\nproducts:\n  p: {display_name: P, prices: {u: {kind: metered, currency: USD, metered: {meter: tokens, included: 5, pricing: {model: dynamic}}}}}\n"))
		require.ErrorContains(t, err, "included is gone")
	})
}
