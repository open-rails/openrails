//go:build integration

package critical_test

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	embedded "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/ledger"
)

// An allowance with overage charge includes usage: what fits every one on
// its meter is free, and the meter's metered price rates the rest, paid as
// priced usage is (the wallet, then owed where the customer may owe). Each
// use is judged at its own instant, in the window the allowance places it
// in, against the amount the customer held then: when folds and postings
// ran never changes a bill. Views, sync answers, history, pending money and
// postings compute it alike.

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
	return billing.UsageEvent{CustomerID: customer, Invoker: customer.String(), Currency: walletUnit, EventType: "completion",
		Properties: billing.UsageProperties{"tokens": n}, Source: "critical", ID: id}
}

func tokensView(customer billing.CustomerID) billing.ViewParams {
	return billing.ViewParams{CustomerID: customer, Invoker: customer.String(), Currency: walletUnit, EventType: ptr("completion")}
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

// owingPolicy caps at $5 what alpha's customers may owe where usage terms
// let them owe at all.
func owingPolicy(w *world) {
	m := cfgMerchant(w.cfg, "alpha")
	m.UsageBilling.Currencies[0].CreditLimit = decUSD(5_000_000)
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
	return parseCredits(t, b.PendingAmount)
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

// incidentStoreBehind is the incident a store holding less than what posted
// raises.
const incidentStoreBehind = "usage.store_behind_postings"

// billNow posts a customer's usage in a currency and issues it at once, as
// an explicit close does.
func billNow(t *testing.T, w *world, customer billing.CustomerID, currency string) {
	t.Helper()
	_, err := embedded.Graph(w.engine).Runtime.LedgerService.BillUsageNow(merchant.WithID(t.Context(), w.alpha.MerchantID()), customer.UUID(), currency, w.clock.Now())
	require.NoError(t, err)
}

// twoModels is Pro's 100 tokens each five hours from a first use, on a
// meter whose price has a line per model, each a tenth of a credit a token.
const twoModels = `schema_version: 1
meters:
  tokens: {event_type: completion, value_property: tokens, aggregation: sum, dimensions: {model: model}}
allowances:
  five-hours: {meter: tokens, overage: charge, usage_period: {interval: "5 hours", anchor: first_use}, amount: "0", levels: [{entitlement: pro, amount: "100"}]}
products:
  pro: {display_name: Pro, entitlements: [pro]}
  credits:
    display_name: Credits
    credit_grant: {currency: CREDITS, from_payment: true, unit_price: 1 USD}
  api:
    display_name: API
    prices:
      tokens: {kind: metered, currency: CREDITS, metered: {meter: tokens, pricing: {model: per_unit, per_unit: {matrix: {dimension: model, cells: {small: {unit_amount: '0.1 CREDITS'}, large: {unit_amount: '0.1 CREDITS'}}}}}}}
`

// modelUse is n tokens of a customer's completions on a model.
func modelUse(customer billing.CustomerID, id, model string, n int64) billing.UsageEvent {
	e := tokenUse(customer, id, n)
	e.Properties["model"] = model
	return e
}

func TestAllowanceOverage(t *testing.T) {
	const u = catalog.Unit
	t.Run("OR-J24-S203/pro-usage-within-five-hours-and-the-week-is-free-and-past-either-is-paid-from-credits-then-owed", func(t *testing.T) {
		// Alice can owe in USD: the merchant's dollar usage terms collect from
		// her card up to $5, and she also holds $10 of closed-loop USD billing
		// credits. Tokens beyond Pro's included allowances cost $0.10 each:
		// billing credits offset the first $10 and $1 spills into arrears.
		a, _, customer := usageBillingAccountAt(t, false, 12*time.Hour, calendarMonths, owingPolicy)
		w := a.world
		monday := overageMonday(w)
		w.clock.advanceTo(monday)
		const usdCatalog = `schema_version: 1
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
      tokens: {kind: metered, currency: USD, metered: {meter: tokens, pricing: {model: per_unit, per_unit: {unit_amount: '0.1 USD'}}}}
`
		applyAllowances(t, w.alpha, usdCatalog)
		_, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: customer, Currency: "USD", Amount: decUSD(10_000_000), Source: "critical", SourceID: "usd-credits"}})
		require.NoError(t, err)
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*30)
		at := func(d time.Duration) { w.clock.advanceTo(monday.Add(d)) }
		usdTokenUse := func(id string, n int64) billing.UsageEvent {
			ev := tokenUse(customer, id, n)
			ev.Currency = "USD"
			return ev
		}
		usdWallet := func() *billing.Wallet {
			t.Helper()
			bal, err := invoke[*billing.Wallet](t.Context(), w.alpha, "GetWallet", customer, billing.GetWalletParams{Currency: "USD"})
			require.NoError(t, err)
			return bal
		}

		// Sixty of the five hours' hundred and the week's 250: free.
		settleUsage(t, w.alpha, newStream(), usdTokenUse("first", 60))
		require.Equal(t, decUSD(10_000_000), usdWallet().AvailableAmount)
		require.Equal(t, decQty(40*u), customerAllowance(t, w.alpha, customer, "five-hours").Remaining)
		// Seventy more: forty fit the five hours, thirty are past them ($3).
		at(30 * time.Minute)
		settleUsage(t, w.alpha, newStream(), usdTokenUse("second", 70))
		require.Equal(t, decUSD(7_000_000), usdWallet().AvailableAmount)
		require.Equal(t, decQty(-30*u), customerAllowance(t, w.alpha, customer, "five-hours").Remaining, "what is past it continues")
		require.Equal(t, decQty(120*u), customerAllowance(t, w.alpha, customer, "weekly").Remaining, "the week counts all of it")

		// Six hours on, a fresh five hours: ninety fit both.
		at(6 * time.Hour)
		settleUsage(t, w.alpha, newStream(), usdTokenUse("third", 90))
		require.Equal(t, decUSD(7_000_000), usdWallet().AvailableAmount)
		// Fifty more: the five hours have ten; forty cost $4.
		at(6*time.Hour + 15*time.Minute)
		settleUsage(t, w.alpha, newStream(), usdTokenUse("fourth", 50))
		require.Equal(t, decUSD(3_000_000), usdWallet().AvailableAmount)
		// Another five hours on, the week is spent: forty are past it ($4).
		at(12 * time.Hour)
		require.Equal(t, decQty(100*u), customerAllowance(t, w.alpha, customer, "five-hours").Remaining)
		settleUsage(t, w.alpha, newStream(), usdTokenUse("fifth", 40))
		bal := usdWallet()
		require.Equal(t, decUSD(11_000_000), bal.PendingAmount, "the 110 tokens past the allowances ($11)")
		require.Equal(t, decUSD(0), bal.AvailableAmount, "available never goes negative")
		require.NotNil(t, bal.Receivable)
		require.Equal(t, decUSD(1_000_000), bal.Receivable.EstimatedUnbilledDue, "$1 spillover beyond $10 billing credits")

		// The month's posting bills the 110 tokens: USD billing credits pay $10,
		// and the $1 remainder posts onto the USD receivable.
		fleet := quietFleet(t, w)
		nextMonth(w)
		postDays(t, fleet)
		require.EqualValues(t, 1_000_000, owed(t, w.alpha, customer), "dollar remainder owed after billing credits")
		bal = usdWallet()
		require.Equal(t, decUSD(0), bal.Balance)
		require.Equal(t, decUSD(0), bal.AvailableAmount)
	})

	t.Run("OR-J24-S204/a-prepaid-customer-is-admitted-free-within-the-allowance-and-refused-once-its-credits-run-out-past-it", func(t *testing.T) {
		// A gate admits on the wall clock: the world's stays at it, so Pro is
		// held when the gate's usage counts.
		w := newWorld(t)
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
		require.Equal(t, decQty(100*u), customerAllowance(t, w.alpha, customer, "five-hours").Remaining)

		// Forty tokens fit the five hours, free, and not the minute.
		requireAllowanceExhausted(t, admitOne(t, w.alpha, tokensAdmission(customer, "burst", 40)), "per-minute")
		fits := admitOne(t, w.alpha, tokensAdmission(customer, "fits", 25))
		require.True(t, fits.Allowed(), "%+v", fits.Refusal())
		fits.release(t)
		walletBalance(t, w.alpha, customer, 1000, 0, 1000)
		require.Equal(t, decQty(100*u), customerAllowance(t, w.alpha, customer, "five-hours").Remaining, "the refused request took nothing")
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
		require.Equal(t, decQty(-30*u), five.Remaining)
		require.Equal(t, decQty(120*u), lineOf(t, view, "weekly").Remaining)
		require.Equal(t, catalog.OverageRefuse, lineOf(t, view, catalog.BalanceAllowance).Overage)
		require.Equal(t, decCredits(300), lineOf(t, view, catalog.BalanceAllowance).Used)
		require.Equal(t, decCredits(700), lineOf(t, view, catalog.BalanceAllowance).Remaining)
		require.Equal(t, decQty(-30*u), customerAllowance(t, w.alpha, customer, "five-hours").Remaining)
		walletBalance(t, w.alpha, customer, 700, 300, 1000)

		// The usage report prices the 130 tokens at what they cost: 300.
		report, err := invoke[*billing.Usage](t.Context(), w.alpha, "GetUsage", customer, billing.GetUsageParams{Currency: walletUnit, GroupBy: billing.UsageByEventType,
			From: w.clock.Now().Add(-time.Hour), To: w.clock.Now().Add(time.Hour)})
		require.NoError(t, err)
		require.Equal(t, []billing.UsageRow{{Key: "completion", EventCount: 1, Amount: decCredits(300)}}, report.Rows)

		// The posting bills the same thirty tokens.
		fleet := startFleet(t, w)
		nextMonth(w)
		postDays(t, fleet)
		lines := creditUsageLines(t, w.alpha, customer)
		require.Len(t, lines, 1)
		require.Equal(t, [2]int64{30 * u, 300}, [2]int64{lines[0].quantity, lines[0].amount})
		walletBalance(t, w.alpha, customer, 700, 0, 700)
	})

	t.Run("OR-J24-S207/late-usage-its-own-window-had-room-for-is-free-and-counts-in-it-after-the-fold-and-a-posting", func(t *testing.T) {
		w := newWorld(t)
		monday := overageMonday(w)
		w.clock.advanceTo(monday)
		applyAllowances(t, w.alpha, claudeCode)
		customer := proCustomer(t, w, 1000)
		settleUsage(t, w.alpha, newStream(), tokenUse(customer, "early", 60))

		// The five hours close: the fold job folds them, and a posting bills
		// what the customer used, before the late reports arrive.
		w.clock.advanceTo(monday.Add(5*time.Hour + ledger.AllowanceFoldDelay + time.Minute))
		fleet := startFleet(t, w)
		runRegistered(t, fleet, "openrails.allowance_folds", 1)
		billNow(t, w, customer, walletUnit)
		walletBalance(t, w.alpha, customer, 1000, 0, 1000)

		// A late report of the morning: its five hours had room for it, so
		// it is free, and the week counts it.
		late := tokenUse(customer, "late", 30)
		late.Timestamp = monday.Add(time.Minute)
		settleUsage(t, w.alpha, newStream(), late)
		walletBalance(t, w.alpha, customer, 1000, 0, 1000)
		require.Equal(t, decQty(160*u), customerAllowance(t, w.alpha, customer, "weekly").Remaining)
		// It counts in its five hours: of a second late report, ten fit and
		// ten are past them.
		later := tokenUse(customer, "later", 20)
		later.Timestamp = monday.Add(2 * time.Minute)
		settleUsage(t, w.alpha, newStream(), later)
		walletBalance(t, w.alpha, customer, 900, 100, 1000)
		// A use now opens a new five hours, which includes it.
		settleUsage(t, w.alpha, newStream(), tokenUse(customer, "now", 50))
		walletBalance(t, w.alpha, customer, 900, 100, 1000)

		billNow(t, w, customer, walletUnit)
		lines := creditUsageLines(t, w.alpha, customer)
		require.Len(t, lines, 1)
		require.Equal(t, [2]int64{10 * u, 100}, [2]int64{lines[0].quantity, lines[0].amount})
		walletBalance(t, w.alpha, customer, 900, 0, 900)
	})

	t.Run("OR-J24-S208/an-allowance-with-overage-charge-names-a-meter-resets-in-fixed-windows-and-carries-no-overage-or-rollover", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alpha, claudeCode)
		week := &catalog.UsagePeriod{Interval: "1 week"}
		for key, params := range map[string]billing.SetAllowanceParams{
			"credit":    {Amount: "10 CREDITS", UsagePeriod: week, Overage: catalog.OverageCharge},
			"rolling":   {Meter: "tokens", Amount: "10", UsagePeriod: &catalog.UsagePeriod{Interval: "1 hour", Kind: catalog.PeriodRolling}, Overage: catalog.OverageCharge},
			"carried":   {Meter: "tokens", Amount: "10", UsagePeriod: week, Overage: catalog.OverageCharge, PreserveOverageAtReset: true},
			"overrun":   {Meter: "tokens", Amount: "10", UsagePeriod: week, Overage: catalog.OverageCharge, Overrun: catalog.OverrunAdmitWhilePositive},
			"rated-cap": {Meter: catalog.RatedSpendMeter, Amount: "10 USD", UsagePeriod: week, Overage: catalog.OverageCharge},
			"lifetime":  {Meter: "tokens", Amount: "10", Overage: catalog.OverageCharge},
			"rolled":    {Meter: "tokens", Amount: "10", UsagePeriod: week, Overage: catalog.OverageCharge, MaxRolloverAmount: "20"},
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
	t.Run("OR-J24-S218/usage-before-pro-is-judged-at-the-amount-then-held-and-pro-frees-none-of-it", func(t *testing.T) {
		w := newWorld(t)
		monday := overageMonday(w)
		w.clock.advanceTo(monday)
		applyAllowances(t, w.alpha, claudeCode)
		customer := billing.CustomerID(uuid.New())
		fund(t, w.alpha, customer, "credits", 10_000)
		fleet := startFleet(t, w)

		// Two weeks of 300 tokens without Pro: no allowance gives the
		// customer any, so all of it is paid. The first week is billed before
		// the second is used.
		settleUsage(t, w.alpha, newStream(), tokenUse(customer, "week-1", 300))
		walletBalance(t, w.alpha, customer, 7000, 3000, 10_000)
		billNow(t, w, customer, walletUnit)
		w.clock.advanceTo(monday.AddDate(0, 0, 7))
		settleUsage(t, w.alpha, newStream(), tokenUse(customer, "week-2", 300))
		walletBalance(t, w.alpha, customer, 4000, 3000, 7000)

		// A week on, the customer takes Pro: its allowances apply from then,
		// so neither week is freed, and what Pro includes is free.
		w.clock.advanceTo(monday.AddDate(0, 0, 14))
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*30)
		walletBalance(t, w.alpha, customer, 4000, 3000, 7000)
		settleUsage(t, w.alpha, newStream(), tokenUse(customer, "with-pro", 50))
		walletBalance(t, w.alpha, customer, 4000, 3000, 7000)
		runRegistered(t, fleet, "openrails.allowance_folds", 1)
		billNow(t, w, customer, walletUnit)
		walletBalance(t, w.alpha, customer, 4000, 0, 4000)

		var quantity, amount int64
		for _, l := range creditUsageLines(t, w.alpha, customer) {
			quantity, amount = quantity+l.quantity, amount+l.amount
		}
		require.Equal(t, [2]int64{600 * u, 6000}, [2]int64{quantity, amount}, "both weeks billed whole")
		require.Empty(t, incidentsOf(t, w.alpha, incidentStoreBehind, "", billing.IncidentOpen), "the store holds all that posted")
	})

	t.Run("OR-J24-S219/five-hours-opened-at-14-20-hold-19-16-and-19-21-opens-the-next-alike-in-the-gate-the-allowance-and-billing", func(t *testing.T) {
		w := newWorld(t)
		monday := overageMonday(w)
		w.clock.advanceTo(monday)
		applyAllowances(t, w.alpha, claudeCode)
		customer := proCustomer(t, w, 1000)
		opened := monday.Add(5*time.Hour + 20*time.Minute)
		w.clock.advanceTo(opened)
		settleUsage(t, w.alpha, newStream(), tokenUse(customer, "opens", 60))
		fiveHours := func() billing.ViewAllowance {
			t.Helper()
			out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{tokensView(customer)}})
			return lineOf(t, viewOf(t, out, customer), "five-hours")
		}

		// 19:16 falls in the five hours the 14:20 use opened, which end at
		// 19:20: twenty of its sixty are past them.
		w.clock.advanceTo(opened.Add(4*time.Hour + 56*time.Minute))
		settleUsage(t, w.alpha, newStream(), tokenUse(customer, "inside", 60))
		five := fiveHours()
		require.Equal(t, decQty(-20*u), five.Remaining)
		sameInstant(t, opened, *five.WindowStartsAt)
		sameInstant(t, opened.Add(5*time.Hour), *five.WindowEndsAt)
		require.Equal(t, decQty(-20*u), customerAllowance(t, w.alpha, customer, "five-hours").Remaining)
		walletBalance(t, w.alpha, customer, 800, 200, 1000)

		// 19:21 opens the next five hours, which include its thirty.
		w.clock.advanceTo(opened.Add(5*time.Hour + time.Minute))
		settleUsage(t, w.alpha, newStream(), tokenUse(customer, "next", 30))
		five = fiveHours()
		require.Equal(t, decQty(70*u), five.Remaining)
		sameInstant(t, opened.Add(5*time.Hour), *five.WindowStartsAt)
		require.Equal(t, decQty(70*u), customerAllowance(t, w.alpha, customer, "five-hours").Remaining)
		walletBalance(t, w.alpha, customer, 800, 200, 1000)

		// The posting bills the twenty.
		billNow(t, w, customer, walletUnit)
		lines := creditUsageLines(t, w.alpha, customer)
		require.Len(t, lines, 1)
		require.Equal(t, [2]int64{20 * u, 200}, [2]int64{lines[0].quantity, lines[0].amount})
		walletBalance(t, w.alpha, customer, 800, 0, 800)
	})

	t.Run("OR-J24-S223/a-posted-line-late-usage-leaves-above-what-is-owed-is-reported-overbilled-once-and-the-meters-other-lines-bill-that-much-less", func(t *testing.T) {
		w := newWorld(t)
		monday := overageMonday(w)
		w.clock.advanceTo(monday.Add(-5 * time.Minute))
		applyAllowances(t, w.alpha, twoModels)
		customer := proCustomer(t, w, 1000)
		at := func(d time.Duration) { w.clock.advanceTo(monday.Add(d)) }

		// 10:00 opens five hours with 100 small tokens; 14:30's 50 large are
		// past them, and a posting bills them.
		at(time.Hour)
		settleUsage(t, w.alpha, newStream(), modelUse(customer, "small", "small", 100))
		at(5*time.Hour + 30*time.Minute)
		settleUsage(t, w.alpha, newStream(), modelUse(customer, "large", "large", 50))
		walletBalance(t, w.alpha, customer, 500, 500, 1000)
		at(5*time.Hour + 31*time.Minute)
		billNow(t, w, customer, walletUnit)
		walletBalance(t, w.alpha, customer, 500, 0, 500)

		// A late report of 9:00 opens the five hours there: 10 of the small
		// tokens are past them, and the large ones open new ones, free. The
		// small line bills its 10 less, nothing; the large line stays billed,
		// 40 tokens past what is owed, reported once.
		late := modelUse(customer, "late", "small", 10)
		late.Timestamp = monday
		settleUsage(t, w.alpha, newStream(), late)
		walletBalance(t, w.alpha, customer, 500, 0, 500)
		for range 2 {
			billNow(t, w, customer, walletUnit)
		}
		lines := creditUsageLines(t, w.alpha, customer)
		require.Len(t, lines, 1)
		require.Equal(t, [2]int64{50 * u, 500}, [2]int64{lines[0].quantity, lines[0].amount})
		overbilled := incidentsOf(t, w.alpha, "usage.overbilled", customer.String(), billing.IncidentOpen)
		require.Len(t, overbilled, 1)
		require.Equal(t, "medium", overbilled[0].Severity)
		evidence, ok := overbilled[0].Evidence["lines"].([]any)
		require.True(t, ok, "%+v", overbilled[0].Evidence)
		require.Len(t, evidence, 1)
		line, ok := evidence[0].(map[string]any)
		require.True(t, ok)
		require.Equal(t, [4]any{"large", strconv.FormatInt(50*u, 10), "0", strconv.FormatInt(40*u, 10)},
			[4]any{line["cell"], line["posted_quantity"], line["owed_quantity"], line["overbilled_quantity"]})
	})

}
