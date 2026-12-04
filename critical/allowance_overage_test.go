//go:build integration

package critical_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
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
// and 250 each calendar week, at Pro's level; past either, a token costs a
// tenth of a credit. Credits list at a dollar each.
const claudeCode = `schema_version: 1
meters:
  tokens: {event_type: completion, value_property: tokens, aggregation: sum}
allowances:
  five-hours: {meter: tokens, overage: charge, usage_period: {interval: "5 hours", anchor: first_use}, amount: "0", levels: [{entitlement: pro, amount: "100"}]}
  weekly: {meter: tokens, overage: charge, usage_period: {interval: "1 week"}, amount: "0", levels: [{entitlement: pro, amount: "250"}]}
products:
  pro: {display_name: Pro, entitlements: [pro]}
  credits:
    display_name: Credits
    credit_grant: {currency: CREDITS, from_payment: true, unit_price: 1 USD}
  api:
    display_name: API
    prices:
      tokens: {kind: metered, currency: CREDITS, metered: {meter: tokens, pricing: {model: per_unit, per_unit: {unit_amount: '0.1 CREDITS'}}}}
`

// tokenUse is n tokens of a customer's completions, priced in credits.
func tokenUse(customer billing.CustomerID, id string, n int64) billing.UsageEvent {
	return billing.UsageEvent{CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer, Currency: walletUnit, EventType: "completion",
		Properties: billing.UsageProperties{"tokens": n}, Source: "critical", ID: id}
}

func tokensView(customer billing.CustomerID) billing.ViewParams {
	return billing.ViewParams{CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer, Currency: walletUnit, EventType: ptr("completion")}
}

// tokensAdmission asks a gate for n tokens of a customer's, in credits.
func tokensAdmission(customer billing.CustomerID, id string, n int64) billing.AdmitParams {
	p := usageAdmission(customer, id, "completion", billing.UsageProperties{"tokens": n})
	p.Currency = walletUnit
	return p
}

// overageMonday is a Monday 09:00 UTC whose week ends in its month.
func overageMonday(w *world) time.Time {
	day := nextWeekday(w, time.Monday).Truncate(24 * time.Hour)
	for day.AddDate(0, 0, 7).Month() != day.Month() {
		day = day.AddDate(0, 0, 7)
	}
	return day.Add(9 * time.Hour)
}

// owingPolicy lets alpha's customers owe up to $5.
func owingPolicy(w *world) {
	m := cfgMerchant(w.cfg, "alpha")
	m.BillingPolicy = &billing.BillingPolicy{PolicyCurrency: "USD", BillingPolicyTerms: billing.BillingPolicyTerms{OutstandingCapAmount: ptr(int64(5_000_000))}}
	setCfgMerchant(&w.cfg, "alpha", m)
}

// proCustomer holds Pro, with credits in its wallet (native hundredths of a
// credit).
func proCustomer(t *testing.T, w *world, credits int64) billing.CustomerID {
	t.Helper()
	customer := billing.CustomerID(uuid.New())
	fund(t, w.alpha, customer, "credits", credits)
	grantAllowanceProduct(t, w.alpha, customer, "pro", 24*30)
	return customer
}

// pendingCredits is the customer's credit usage not yet posted.
func pendingCredits(t *testing.T, client *openrails.Client, customer billing.CustomerID) int64 {
	t.Helper()
	b, err := invoke[*billing.Wallet](t.Context(), client, "GetWallet", customer, billing.GetWalletParams{Currency: walletUnit})
	require.NoError(t, err)
	return b.PendingAmount
}

// creditUsageLines are a customer's usage invoices' metered lines in credits.
func creditUsageLines(t *testing.T, client *openrails.Client, customer billing.CustomerID) []meteredLine {
	t.Helper()
	var out []meteredLine
	for _, invoice := range periodUsageInvoices(t, client, customer) {
		if invoice.Currency == walletUnit {
			out = append(out, meteredLines(t, invoice)...)
		}
	}
	return out
}

func TestAllowanceOverage(t *testing.T) {
	const u = catalog.Unit
	t.Run("OR-J24-S203/pro-usage-within-five-hours-and-the-week-is-free-and-past-either-is-paid-from-credits-then-owed", func(t *testing.T) {
		w := newWorld(t, calendarMonths, owingPolicy)
		monday := overageMonday(w)
		w.clock.advanceTo(monday)
		applyAllowances(t, w.alpha, claudeCode)
		customer := proCustomer(t, w, 1000)
		at := func(d time.Duration) { w.clock.advanceTo(monday.Add(d)) }

		// Sixty of the five hours' hundred and the week's 250: free.
		settleUsage(t, w.alpha, newStream(), tokenUse(customer, "first", 60))
		walletBalance(t, w.alpha, customer, 1000, 0, 1000)
		require.EqualValues(t, 40*u, customerAllowance(t, w.alpha, customer, "five-hours").Remaining)
		// Seventy more: forty fit the five hours, thirty are past them.
		at(30 * time.Minute)
		settleUsage(t, w.alpha, newStream(), tokenUse(customer, "second", 70))
		walletBalance(t, w.alpha, customer, 700, 300, 1000)
		require.EqualValues(t, -30*u, customerAllowance(t, w.alpha, customer, "five-hours").Remaining, "what is past it continues")
		require.EqualValues(t, 120*u, customerAllowance(t, w.alpha, customer, "weekly").Remaining, "the week counts all of it")

		// Six hours on, a fresh five hours: ninety fit both.
		at(6 * time.Hour)
		settleUsage(t, w.alpha, newStream(), tokenUse(customer, "third", 90))
		walletBalance(t, w.alpha, customer, 700, 300, 1000)
		// Fifty more: the five hours have ten.
		at(6*time.Hour + 15*time.Minute)
		settleUsage(t, w.alpha, newStream(), tokenUse(customer, "fourth", 50))
		walletBalance(t, w.alpha, customer, 300, 700, 1000)
		// Another five hours on, the week is spent: forty are past it.
		at(12 * time.Hour)
		require.EqualValues(t, 100*u, customerAllowance(t, w.alpha, customer, "five-hours").Remaining)
		settleUsage(t, w.alpha, newStream(), tokenUse(customer, "fifth", 40))
		require.EqualValues(t, 1100, pendingCredits(t, w.alpha, customer), "the 110 tokens past the allowances")

		// The month's posting bills the 110 tokens: the credits pay ten, and
		// the one credit past them is bought on account at its dollar.
		fleet := startFleet(t, w)
		nextMonth(w)
		postDays(t, fleet)
		lines := creditUsageLines(t, w.alpha, customer)
		require.Len(t, lines, 1)
		require.Equal(t, [3]any{"tokens", 110 * u, int64(1100)}, [3]any{lines[0].meter, lines[0].quantity, lines[0].amount})
		require.EqualValues(t, 1_000_000, owed(t, w.alpha, customer), "a credit's dollar owed")
		walletBalance(t, w.alpha, customer, 0, 0, 0)
	})

	t.Run("OR-J24-S204/a-prepaid-customer-is-admitted-free-within-the-allowance-and-refused-once-its-credits-run-out-past-it", func(t *testing.T) {
		w := newWorld(t)
		w.clock.advanceTo(overageMonday(w))
		applyAllowances(t, w.alpha, claudeCode)
		customer := proCustomer(t, w, 300)

		// A hundred tokens fit the five hours: the gate admits them free,
		// whatever they would cost.
		included := admitOne(t, w.alpha, tokensAdmission(customer, "included", 100))
		require.True(t, included.Allowed(), "%+v", included.Refusal())
		included.capture(t, billing.CaptureUsage{Properties: billing.UsageProperties{"tokens": 100}})
		walletBalance(t, w.alpha, customer, 300, 0, 300)

		// Past them, tokens are paid from the credits until they run out:
		// nothing lets the customer owe.
		paid := admitOne(t, w.alpha, tokensAdmission(customer, "paid", 20))
		require.True(t, paid.Allowed(), "%+v", paid.Refusal())
		paid.capture(t, billing.CaptureUsage{Properties: billing.UsageProperties{"tokens": 20}})
		walletBalance(t, w.alpha, customer, 100, 200, 300)
		requireDenied(t, admitOne(t, w.alpha, tokensAdmission(customer, "beyond", 20)), billing.DenyInsufficientBalance)
		require.True(t, admitOne(t, w.alpha, tokensAdmission(customer, "within", 10)).Allowed(), "what the credits still cover")
	})

	t.Run("OR-J24-S205/a-refuse-rate-limit-on-the-meter-refuses-while-the-included-allowance-has-room", func(t *testing.T) {
		w := newWorld(t)
		w.clock.advanceTo(overageMonday(w))
		applyAllowances(t, w.alpha, claudeCode)
		_, err := invoke[*billing.Allowance](t.Context(), w.alpha, "SetAllowance", "per-minute", billing.SetAllowanceParams{Meter: "tokens", Amount: "30",
			UsagePeriod: &catalog.UsagePeriod{Interval: "1 minute"}})
		require.NoError(t, err)
		customer := proCustomer(t, w, 1000)
		require.EqualValues(t, 100*u, customerAllowance(t, w.alpha, customer, "five-hours").Remaining)

		// Forty tokens fit the five hours, free, and not the minute.
		requireAllowanceExhausted(t, admitOne(t, w.alpha, tokensAdmission(customer, "burst", 40)), "per-minute")
		fits := admitOne(t, w.alpha, tokensAdmission(customer, "fits", 25))
		require.True(t, fits.Allowed(), "%+v", fits.Refusal())
		fits.release(t)
		walletBalance(t, w.alpha, customer, 1000, 0, 1000)
		require.EqualValues(t, 100*u, customerAllowance(t, w.alpha, customer, "five-hours").Remaining, "the refused request took nothing")
	})

	t.Run("OR-J24-S206/a-view-a-sync-answer-and-the-history-show-what-is-included-and-what-is-paid-as-the-posting-bills-it", func(t *testing.T) {
		w := newWorld(t, calendarMonths)
		w.clock.advanceTo(overageMonday(w))
		applyAllowances(t, w.alpha, claudeCode)
		customer := proCustomer(t, w, 1000)
		settleUsage(t, w.alpha, newStream(), tokenUse(customer, "burst", 130))

		// The sync's view: the five hours are 30 past; the week has 120; the
		// credits have the thirty's 300 spent.
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{tokensView(customer)}})
		require.Nil(t, out.AllowanceSets[0].Refusal)
		view := viewOf(t, out, customer)
		five := lineOf(t, view, "five-hours")
		require.Equal(t, catalog.OverageCharge, five.Overage)
		require.EqualValues(t, -30*u, five.Remaining)
		require.EqualValues(t, 120*u, lineOf(t, view, "weekly").Remaining)
		require.Equal(t, catalog.OverageRefuse, lineOf(t, view, catalog.BalanceAllowance).Overage)
		require.EqualValues(t, 300, lineOf(t, view, catalog.BalanceAllowance).Used)
		require.EqualValues(t, 700, lineOf(t, view, catalog.BalanceAllowance).Remaining)
		require.EqualValues(t, -30*u, customerAllowance(t, w.alpha, customer, "five-hours").Remaining)
		walletBalance(t, w.alpha, customer, 700, 300, 1000)

		// The usage report prices the 130 tokens at what they cost: 300.
		report, err := invoke[*billing.Usage](t.Context(), w.alpha, "GetUsage", customer, billing.GetUsageParams{Currency: walletUnit, GroupBy: billing.UsageByEventType,
			From: w.clock.Now().Add(-time.Hour), To: w.clock.Now().Add(time.Hour)})
		require.NoError(t, err)
		require.Equal(t, []billing.UsageRow{{Key: "completion", EventCount: 1, Amount: 300}}, report.Rows)

		// The posting bills the same thirty tokens.
		fleet := startFleet(t, w)
		nextMonth(w)
		postDays(t, fleet)
		lines := creditUsageLines(t, w.alpha, customer)
		require.Len(t, lines, 1)
		require.Equal(t, [2]int64{30 * u, 300}, [2]int64{lines[0].quantity, lines[0].amount})
		walletBalance(t, w.alpha, customer, 700, 0, 700)
	})

	t.Run("OR-J24-S207/a-quarter-hour-a-fold-decided-stays-decided-and-usage-reaching-it-later-is-priced", func(t *testing.T) {
		w := newWorld(t)
		monday := overageMonday(w)
		w.clock.advanceTo(monday)
		applyAllowances(t, w.alpha, claudeCode)
		customer := proCustomer(t, w, 1000)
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
		require.EqualValues(t, 60*u, included, "decided once")
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+booksTable(w, "included_usage_marks")+
			" WHERE merchant_id = $1 AND customer_id = $2", w.alpha.MerchantID().UUID(), customer.UUID()).Scan(&marks))
		require.EqualValues(t, 2, marks, "where each allowance on the meter stands")

		// A late report of the morning, which the five hours had room for:
		// its quarter hour is decided, so it is priced.
		late := tokenUse(customer, "late", 30)
		late.Timestamp = monday.Add(time.Minute)
		settleUsage(t, w.alpha, newStream(), late)
		walletBalance(t, w.alpha, customer, 700, 300, 1000)
		// A use now opens a new five hours, which includes it.
		settleUsage(t, w.alpha, newStream(), tokenUse(customer, "now", 50))
		walletBalance(t, w.alpha, customer, 700, 300, 1000)
	})

	t.Run("OR-J24-S208/an-allowance-with-overage-charge-names-a-meter-resets-in-fixed-windows-and-carries-no-overage", func(t *testing.T) {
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
			require.ErrorIs(t, err, billing.ErrInvalid, key)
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
