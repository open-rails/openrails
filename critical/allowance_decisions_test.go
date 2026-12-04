//go:build integration

package critical_test

import (
	"math"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/stretchr/testify/require"
)

// tokenPlan has a first-use five hours and a first-use week of input tokens
// at pro's level, each on a meter of its own (two balances never share one).
const tokenPlan = `schema_version: 1
meters:
  input-tokens: {event_type: chat, value_property: input_tokens, aggregation: sum, dimensions: {model: model}}
  week-tokens: {event_type: chat, value_property: input_tokens, aggregation: sum, dimensions: {model: model}}
allowances:
  five_hour:
    amount: "0"
    levels: [{entitlement: pro, amount: "1000"}]
    meter: input-tokens
    usage_period: {interval: "5 hours", anchor: first_use}
    overrun: admit_while_positive
  weekly:
    amount: "0"
    levels: [{entitlement: pro, amount: "1500"}]
    meter: week-tokens
    usage_period: {interval: "1 week", anchor: first_use}
    overrun: admit_while_positive
products:
  pro: {display_name: Pro, entitlements: [pro]}
  chat:
    display_name: Chat
    prices:
      input-tokens:
        kind: metered
        currency: USD
        metered:
          meter: input-tokens
          pricing: {model: dynamic}
`

// unitPlan counts work units toward a first-use daily quota, plan's level,
// that admits only whole estimates.
const unitPlan = `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
allowances:
  quota:
    amount: "0"
    levels: [{entitlement: plan, amount: "100"}]
    meter: work
    usage_period: {interval: "1 day", anchor: first_use}
products:
  plan: {display_name: Plan, entitlements: [plan]}
  metered:
    display_name: Metered
    prices:
      work:
        kind: metered
        currency: USD
        metered:
          meter: work
          pricing: {model: dynamic}
`

// sharedTokenPlan counts only the selected input-token meter.
const sharedTokenPlan = `schema_version: 1
meters:
  input-tokens: {event_type: chat, value_property: input_tokens, aggregation: sum, dimensions: {model: model}}
  output-tokens: {event_type: chat, value_property: output_tokens, aggregation: sum, dimensions: {model: model}}
allowances:
  tokens:
    amount: "0"
    levels: [{entitlement: pro, amount: "100"}]
    meter: input-tokens
products:
  pro: {display_name: Pro, entitlements: [pro]}
  chat:
    display_name: Chat
    prices:
      input-tokens:
        kind: metered
        currency: USD
        metered:
          meter: input-tokens
          pricing: {model: dynamic}
`

func usageAdmission(customer billing.CustomerID, id, eventType string, properties billing.UsageProperties) billing.AdmitParams {
	return billing.AdmitParams{RequestID: id, CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD",
		Usage: &billing.UsageEstimate{EventType: eventType, Properties: properties}}
}

func chatAdmission(customer billing.CustomerID, id, model string, tokens int64) billing.AdmitParams {
	return usageAdmission(customer, id, "chat", billing.UsageProperties{"input_tokens": tokens, "model": model})
}

func chatUsage(model string, tokens int64) billing.CaptureUsage {
	return billing.CaptureUsage{Properties: billing.UsageProperties{"input_tokens": tokens, "model": model}}
}

// reservation is a host-stated amount of compute (meterForCapture).
func reservation(customer billing.CustomerID, id string, amount int64) billing.AdmitParams {
	return billing.AdmitParams{RequestID: id, CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD", EstimatedAmount: amount}
}

// computeUsage is a reservation's usage: it charges the stated amount.
var computeUsage = billing.CaptureUsage{EventType: "compute", Properties: billing.UsageProperties{"units": 1}}

// decided is one request a gate of its own decided on a view it read for
// it. An admitted request's usage holds, on the balance and its allowance
// windows, are reported before admitOne returns.
type decided struct {
	g *openrails.Gate
	*openrails.Ticket
}

func admitOne(t *testing.T, client *openrails.Client, p billing.AdmitParams) decided {
	t.Helper()
	g := newGate(t, client, openrails.GateDeps{})
	ticket, err := g.Admit(t.Context(), p)
	require.NoError(t, err)
	if ticket.Allowed() {
		holdsReported()
	}
	return decided{g, ticket}
}

// capture captures the request's usage and returns once it settled.
func (d decided) capture(t *testing.T, u billing.CaptureUsage) {
	t.Helper()
	require.NoError(t, d.Capture(t.Context(), new(u)))
	gateFlush(t, d.g)
}

// release gives the request's take back and returns once its usage hold is
// gone.
func (d decided) release(t *testing.T) {
	t.Helper()
	require.NoError(t, d.Release(t.Context()))
	holdsReported()
}

// holdsReported waits for an active gate's usage holds to catch up: it
// reports a ticket once a sync has passed it, and it syncs every interval.
func holdsReported() { time.Sleep(2*allowances.SyncInterval + 500*time.Millisecond) }

func requireAllowanceExhausted(t *testing.T, d decided, limit string) *billing.Refusal {
	t.Helper()
	require.False(t, d.Allowed())
	refusal := d.Refusal()
	require.NotNil(t, refusal)
	require.Equal(t, billing.DenyAllowanceExhausted, refusal.DenyCode)
	require.NotNil(t, refusal.Allowance)
	require.Equal(t, limit, *refusal.Allowance)
	return refusal
}

func requireDenied(t *testing.T, d decided, code billing.DenyCode) *billing.Refusal {
	t.Helper()
	require.False(t, d.Allowed())
	refusal := d.Refusal()
	require.NotNil(t, refusal)
	require.Equal(t, code, refusal.DenyCode)
	return refusal
}

// setTierSpendAllowance caps rated spend in unit at capacity (native units)
// per reset for customers at or above tier: the base for the default tier,
// else none at the base and a tier level.
func setTierSpendAllowance(t *testing.T, client *openrails.Client, key, tier, unit string, capacity int64, reset catalog.UsagePeriod) {
	t.Helper()
	units, ok := catalog.Currency(unit).Units()
	require.True(t, ok, unit)
	params := billing.SetAllowanceParams{Meter: catalog.RatedSpendMeter, Amount: catalog.FormatAllowanceAmount(capacity, unit, units.Decimals), UsagePeriod: &reset}
	if tier != "free" {
		params.Amount = catalog.FormatAllowanceAmount(0, unit, units.Decimals)
		params.Levels = []catalog.AllowanceLevel{{Tier: &tier, Amount: catalog.FormatAllowanceAmount(capacity, unit, units.Decimals)}}
	}
	_, err := invoke[*billing.Allowance](t.Context(), client, "SetAllowance", key, params)
	require.NoError(t, err)
}

// grantTierKeys grants boolean entitlement keys to a trust tier's customers,
// beside the keys the tier holds already.
func grantTierKeys(t *testing.T, client *openrails.Client, tier string, keys ...string) {
	t.Helper()
	doc, err := invoke[*catalog.Application](t.Context(), client, "GetCatalogDocument")
	require.NoError(t, err)
	granted := append(slices.Clone(doc.TierEntitlements[tier]), keys...)
	slices.Sort(granted)
	receipt, err := declare(t, client, &catalog.Application{SchemaVersion: catalog.ApplicationSchemaVersion,
		TierEntitlements: map[string][]string{tier: slices.Compact(granted)}})
	require.NoError(t, err)
	require.Empty(t, receipt.Failed)
}

func fund(t *testing.T, client *openrails.Client, customer billing.CustomerID, id string, amount int64) {
	t.Helper()
	_, err := client.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: amount, Source: "critical", SourceID: id}})
	require.NoError(t, err)
}

func TestAllowanceDecisions(t *testing.T) {
	t.Run("OR-J23-S52/absurd-usage-units-are-refused-and-absurd-usage-holds-clamped-to-the-bound", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, unitPlan)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "plan", 24)
		const most, bound = int64(math.MaxInt64), billing.MaxUsageValue
		// A usage hold past the bound claims that much, on an allowance and
		// the balance alike: a hold lasts a moment, so the sync takes it rather
		// than failing every customer the gate serves, and a view still answers.
		for _, amount := range []int64{most, bound} {
			syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Holds: []billing.UsageHold{{CustomerID: customer, Allowance: "quota", Unit: "work", Amount: amount},
				{CustomerID: customer, Allowance: catalog.BalanceAllowance, Unit: "USD", Amount: amount}}})
		}
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{workView(customer)}})
		require.LessOrEqual(t, lineOf(t, viewOf(t, out, customer), "quota").Remaining, int64(0), "the usage holds fill the limit")
		require.EqualValues(t, 2*bound, lineOf(t, viewOf(t, out, customer), catalog.BalanceAllowance).Held, "each balance hold claims at most the bound")

		// A usage item counting more than billing.MaxUsageValue toward an allowance is
		// refused alone; the next settles.
		other := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, other, "plan", 24)
		work := func(id string, units int64) billing.UsageEvent {
			return billing.UsageEvent{CustomerID: other, Invoker: other.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD",
				EventType: "work", Properties: billing.UsageProperties{"units": units}, Amount: ptr(int64(0)), Source: "critical", ID: id}
		}
		out = syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Events: []billing.UsageEvent{work("most", most), work("one", 1)}})
		require.Len(t, out.Refused, 1)
		require.Equal(t, 0, out.Refused[0].Index)
		require.Equal(t, billing.CodeInvalidParam, out.Refused[0].Error.Code)
		require.EqualValues(t, catalog.Unit, customerAllowance(t, w.alpha, other, "quota").Used, "only the item within the bound counts")
	})
	t.Run("OR-J23-S53/a-rated-spend-window-reads-the-same-spend-however-often-the-store-has-run-the-read", func(t *testing.T) {
		w := newWorld(t)
		setTierSpendAllowance(t, w.alpha, "monthly", "free", "USD", 5000, catalog.UsagePeriod{Interval: "1 month"})
		usageMeter(t, w.alpha, 100)
		customer := billing.CustomerID(uuid.New())
		onCredit(t, w.alpha, customer)
		settleUsage(t, w.alpha, newStream(), usageInput(customer, "priced", 5))
		// ClickHouse compiles an expression from its fourth run: the reads
		// after that price the same spend. (A metered entitlement reads its
		// balance in PostgreSQL, not the store.)
		for range 5 {
			monthly := customerAllowance(t, w.alpha, customer, "monthly")
			require.EqualValues(t, 500, monthly.Used)
			require.EqualValues(t, 4500, monthly.Remaining)
		}
	})
	t.Run("OR-J23-S13/a-first-use-cap-lets-the-crossing-request-finish-and-refuses-the-next-until-it-resets", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, tokenPlan)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*30)
		require.Nil(t, customerAllowance(t, w.alpha, customer, "five_hour").WindowStartsAt, "no use, no session")

		first := admitOne(t, w.alpha, chatAdmission(customer, "first", "large", 500))
		require.True(t, first.Allowed(), "the initial 500 tokens fit")
		first.capture(t, chatUsage("large", 500))
		five := customerAllowance(t, w.alpha, customer, "five_hour")
		require.NotNil(t, five.WindowStartsAt, "first use opens the session")
		require.True(t, five.WindowStartsAt.Add(5*time.Hour).Equal(*five.ResetsAt))
		require.EqualValues(t, 500*catalog.Unit, five.Used)
		require.EqualValues(t, 500*catalog.Unit, five.Remaining)
		weekly := customerAllowance(t, w.alpha, customer, "weekly")
		require.NotNil(t, weekly.WindowStartsAt, "the weekly window is anchored at the first use")
		require.EqualValues(t, 1000*catalog.Unit, weekly.Remaining)

		second := admitOne(t, w.alpha, chatAdmission(customer, "second", "small", 400))
		require.True(t, second.Allowed())
		second.capture(t, chatUsage("small", 400))
		require.EqualValues(t, 100*catalog.Unit, customerAllowance(t, w.alpha, customer, "five_hour").Remaining)

		// The session has 100 left: the crossing request is admitted while
		// any capacity remains and settles in full.
		crossing := admitOne(t, w.alpha, chatAdmission(customer, "crossing", "large", 500))
		require.True(t, crossing.Allowed(), "admit_while_positive admits while any capacity remains")
		crossing.capture(t, chatUsage("large", 500))
		five = customerAllowance(t, w.alpha, customer, "five_hour")
		require.EqualValues(t, 1400*catalog.Unit, five.Used, "never clamped")
		require.EqualValues(t, -400*catalog.Unit, five.Remaining)
		require.EqualValues(t, 100*catalog.Unit, customerAllowance(t, w.alpha, customer, "weekly").Remaining)

		next := admitOne(t, w.alpha, chatAdmission(customer, "next", "small", 10))
		refusal := requireAllowanceExhausted(t, next, "five_hour")
		require.NotNil(t, refusal.ResetsAt)
		require.True(t, five.ResetsAt.Equal(*refusal.ResetsAt), "the session resets five hours after its first use")
		require.NotNil(t, refusal.RetryAfterSeconds)
		require.Positive(t, *refusal.RetryAfterSeconds)
		require.EqualValues(t, 1400*catalog.Unit, customerAllowance(t, w.alpha, customer, "five_hour").Used, "a refusal takes nothing")
	})

	t.Run("OR-J23-S35/a-product-allowance-counts-only-its-selected-meter", func(t *testing.T) {
		w := newAuthorityWorld(t).world
		applyAllowances(t, w.alpha, sharedTokenPlan)
		declared, err := invoke[*billing.Allowance](t.Context(), w.alpha, "GetAllowance", "tokens")
		require.NoError(t, err)
		require.Equal(t, ptr("input-tokens"), declared.Meter)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "pro", 48)
		g := newGate(t, w.alpha, openrails.GateDeps{})
		request := func(id string, input, output int64) billing.AdmitParams {
			p := usageAdmission(customer, id, "chat", billing.UsageProperties{"input_tokens": input, "output_tokens": output})
			p.Usage.Amount = ptr(int64(0))
			return p
		}
		first := gateAdmit(t, g, request("first", 60, 1000))
		require.NoError(t, first.Capture(t.Context(), new(billing.CaptureUsage{Properties: billing.UsageProperties{"input_tokens": 60, "output_tokens": 1000}})))
		gateFlush(t, g)
		line := customerAllowance(t, w.alpha, customer, "tokens")
		require.EqualValues(t, 60*catalog.Unit, line.Used)
		require.EqualValues(t, 40*catalog.Unit, line.Remaining)
		refused, err := g.Admit(t.Context(), request("too-many", 41, 0))
		require.NoError(t, err)
		require.False(t, refused.Allowed())
		require.Equal(t, billing.DenyAllowanceExhausted, refused.Refusal().DenyCode)
		second := gateAdmit(t, g, request("exact", 40, 500))
		require.NoError(t, second.Capture(t.Context(), new(billing.CaptureUsage{Properties: billing.UsageProperties{"input_tokens": 40, "output_tokens": 500}})))
		gateFlush(t, g)
		require.EqualValues(t, 100*catalog.Unit, customerAllowance(t, w.alpha, customer, "tokens").Used)
	})

	t.Run("OR-J23-S14/a-request-past-the-balance-or-a-monthly-spend-cap-takes-from-neither", func(t *testing.T) {
		w := newWorld(t)
		setTierSpendAllowance(t, w.alpha, "monthly", "free", "USD", 5000, catalog.UsagePeriod{Interval: "1 month"})
		meterForCaptureIn(t, w, "USD")
		usd := func(amount int64) billing.CreditLimit { return billing.CreditLimit{Currency: "USD", Amount: amount} }
		customer := billing.CustomerID(uuid.New())
		creditLines(t, w.alpha, customer, usd(8000))

		// An open ticket holds the credit line and the spend window alike;
		// nothing is pending or owed until its usage settles.
		a := admitOne(t, w.alpha, reservation(customer, "a", 4000))
		require.True(t, a.Allowed())
		balance(t, w.alpha, customer, 0, 0, 0)
		line := customerAllowance(t, w.alpha, customer, "balance")
		require.Equal(t, "USD", line.Unit)
		same(t, billing.CustomerAllowance{CustomerID: customer, Allowance: "balance", Unit: "USD", Capacity: 8000, Held: 4000, Remaining: 4000}, line,
			"balance is an allowance: the credit line, what is spent, what gates hold and what remains")

		refusal := requireAllowanceExhausted(t, admitOne(t, w.alpha, reservation(customer, "b", 2000)), "monthly")
		require.NotNil(t, refusal.RetryAfterSeconds)
		require.Positive(t, *refusal.RetryAfterSeconds)
		balance(t, w.alpha, customer, 0, 0, 0)

		c := admitOne(t, w.alpha, reservation(customer, "c", 1000))
		require.True(t, c.Allowed(), "the window has exactly 1000 left")
		c.release(t)
		balance(t, w.alpha, customer, 0, 0, 0)

		// The capture is pending on the line and settles in the window.
		a.capture(t, computeUsage)
		balance(t, w.alpha, customer, -4000, 4000, 0)
		requireAllowanceExhausted(t, admitOne(t, w.alpha, reservation(customer, "d", 1500)), "monthly")
		require.True(t, admitOne(t, w.alpha, reservation(customer, "e", 1000)).Allowed(), "4000 settled leaves 1000 in the window")

		// The line refuses while the window has room: the window takes nothing.
		thin := billing.CustomerID(uuid.New())
		creditLines(t, w.alpha, thin, usd(500))
		requireDenied(t, admitOne(t, w.alpha, reservation(thin, "x", 800)), billing.DenyInsufficientCredit)
		balance(t, w.alpha, thin, 0, 0, 0)
		require.True(t, admitOne(t, w.alpha, reservation(thin, "y", 500)).Allowed())
		creditLines(t, w.alpha, thin, usd(5000))
		require.True(t, admitOne(t, w.alpha, reservation(thin, "z", 4500)).Allowed(), "the refused 800 took nothing from the window")
		creditLines(t, w.alpha, thin, usd(6000))
		requireAllowanceExhausted(t, admitOne(t, w.alpha, reservation(thin, "q", 1)), "monthly")
		balance(t, w.alpha, thin, 0, 0, 0)
	})

	t.Run("OR-J23-S16/an-overrun-settles-past-capacity-and-refuses-until-a-refill", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, unitPlan)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "plan", 24)
		work := func(id string, n int64) billing.AdmitParams {
			p := usageAdmission(customer, id, "work", billing.UsageProperties{"units": n})
			p.Usage.Amount = ptr(int64(0))
			return p
		}
		units := func(n int64) billing.CaptureUsage {
			return billing.CaptureUsage{Properties: billing.UsageProperties{"units": n}}
		}

		estimate := admitOne(t, w.alpha, work("estimate", 60))
		require.True(t, estimate.Allowed())
		estimate.capture(t, units(130))
		quota := customerAllowance(t, w.alpha, customer, "quota")
		require.EqualValues(t, 130*catalog.Unit, quota.Used, "usage above its estimate settles in full")
		require.EqualValues(t, -30*catalog.Unit, quota.Remaining)
		requireAllowanceExhausted(t, admitOne(t, w.alpha, work("refused", 1)), "quota")

		// Increasing the product allowance makes room in the same window.
		setProductQuotaCapacity(t, w.alpha, "quota", 150)
		refilled := admitOne(t, w.alpha, work("after-catalog-edit", 10))
		require.True(t, refilled.Allowed())
		refilled.capture(t, units(40))
		quota = customerAllowance(t, w.alpha, customer, "quota")
		require.EqualValues(t, 170*catalog.Unit, quota.Used)
		require.EqualValues(t, 150*catalog.Unit, quota.Capacity)
		requireAllowanceExhausted(t, admitOne(t, w.alpha, work("refused-again", 1)), "quota")

		// Reaching capacity is recorded nowhere: no measure counts it.
		schema, err := invoke[*billing.MetricsSchema](t.Context(), w.alpha, "GetMetricsSchema")
		require.NoError(t, err)
		for _, m := range schema.Measures {
			require.NotEqual(t, "allowances_exhausted", m.Name)
		}
		for _, d := range schema.Dimensions {
			require.NotEqual(t, "allowance", d.Name)
		}
		_, err = invoke[*billing.MetricsResult](t.Context(), w.alpha, "QueryMetrics", billing.QueryMetricsParams{Measures: []string{"allowances_exhausted"}, Range: &billing.MetricsRange{Last: "30d"}})
		require.Equal(t, "unknown_measure", metricRefusals(t, err)["measures[0]"]["code"])
	})

	t.Run("OR-J23-S17/a-delegated-invoker-is-refused-and-takes-nothing", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, unitPlan)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "plan", 24)
		fund(t, w.alpha, customer, "funded", 1000)
		work := func(id string) billing.AdmitParams {
			p := usageAdmission(customer, id, "work", billing.UsageProperties{"units": 5})
			p.Usage.Amount = ptr(int64(0))
			return p
		}
		delegated := func(p billing.AdmitParams) billing.AdmitParams {
			p.Invoker, p.InvokerType = "agent:"+uuid.NewString(), billing.InvokerTypeDelegated
			return p
		}
		for _, p := range []billing.AdmitParams{delegated(walletReservation(customer, "money", 100)), delegated(work("units"))} {
			requireDenied(t, admitOne(t, w.alpha, p), billing.DenyDelegatedSpendNotAllowed)
		}
		walletBalance(t, w.alpha, customer, 1000, 0, 1000)
		quota := customerAllowance(t, w.alpha, customer, "quota")
		require.Nil(t, quota.WindowStartsAt, "a refused request opens no window")
		require.Zero(t, quota.Held)
		own := admitOne(t, w.alpha, work("own"))
		require.True(t, own.Allowed(), "the customer's own credential is admitted")
	})

	t.Run("OR-J23-S18/invokers-share-the-customers-tier-allowance", func(t *testing.T) {
		w := newWorld(t)
		meterForCaptureIn(t, w, "USD")
		setGoldSpendAllowances(t, w)
		customer := billing.CustomerID(uuid.New())
		onCredit(t, w.alpha, customer)
		key := func(p billing.AdmitParams, invoker string) billing.AdmitParams {
			p.Invoker = invoker
			return p
		}
		require.True(t, admitOne(t, w.alpha, key(reservation(customer, "key-one", 600), "apiKey:one")).Allowed())
		requireAllowanceExhausted(t, admitOne(t, w.alpha, key(reservation(customer, "key-two", 600), "apiKey:two")), "monthly")
		require.True(t, admitOne(t, w.alpha, key(reservation(customer, "key-two-small", 400), "apiKey:two")).Allowed())
		// Open tickets hold their windows. Nothing is pending or owed before capture.
		balance(t, w.alpha, customer, 0, 0, 0)
	})

	t.Run("OR-J23-S33/rated-spend-from-usd-and-eur-shares-one-metered-allowance", func(t *testing.T) {
		w := newWorld(t, goldTrust, func(w *world) {
			w.deps.FXTransport = fixedFX(t, map[[2]string]float64{{"eur", "usd"}: 1.25, {"usd", "eur"}: 0.8})
		})
		setTierSpendAllowance(t, w.alpha, "hourly", "free", "USD", 100_000_000, catalog.UsagePeriod{Interval: "1 hour", Kind: catalog.PeriodRolling})
		_, price := usageMeter(t, w.alpha, 10_000_000)
		price.Currency = "EUR"
		_, err := setMeterAndPrice(t.Context(), w.alpha, "euro-compute",
			billing.SetMeterParams{EventType: "euro-compute", ValueProperty: "units", Aggregation: catalog.AggregationSum}, price)
		require.NoError(t, err)
		// A credit line in each currency, before the tier opens EUR's
		// account: only the spend cap refuses below.
		customer := billing.CustomerID(uuid.New())
		creditLines(t, w.alpha, customer, billing.CreditLimit{Currency: "USD", Amount: 300_000_000}, billing.CreditLimit{Currency: "EUR", Amount: 300_000_000})
		setCustomerTier(t, w, customer, "EUR", "gold")
		_, err = invoke[*billing.Allowance](t.Context(), w.alpha, "SetAllowance", "requests", billing.SetAllowanceParams{
			Meter: "euro-compute", Amount: "10", Levels: []catalog.AllowanceLevel{{Tier: ptr("gold"), Amount: "20"}},
			UsagePeriod: &catalog.UsagePeriod{Interval: "1 hour", Kind: catalog.PeriodRolling},
		})
		require.NoError(t, err)
		euro := usageInput(customer, "euro", 4)
		euro.Currency, euro.EventType = "EUR", "euro-compute"
		settleUsage(t, w.alpha, newStream(), usageInput(customer, "dollar", 5), euro)
		require.EqualValues(t, 100_000_000, customerAllowance(t, w.alpha, customer, "hourly").Used,
			"50 USD and 40 EUR at 1.25 settle in the USD tier's limit")
		// The EUR tier reaches the gold level, whatever the request's
		// currency: the customer's highest tier in any currency.
		requests := customerAllowance(t, w.alpha, customer, "requests")
		require.EqualValues(t, 4*catalog.Unit, requests.Used)
		require.EqualValues(t, 20*catalog.Unit, requests.Capacity)
		more := reservation(customer, "over", 1)
		requireAllowanceExhausted(t, admitOne(t, w.alpha, more), "hourly")
		more.Currency = "EUR"
		requireAllowanceExhausted(t, admitOne(t, w.alpha, more), "hourly")
	})

	t.Run("OR-J23-S75/rated-spend-counts-what-usage-cost-in-every-reset-to-the-instant", func(t *testing.T) {
		t.Run("a-fixed-window-tiled-from-the-epoch-counts-its-priced-usage-and-a-first-use-window-is-refused", func(t *testing.T) {
			w := newWorld(t)
			setTierSpendAllowance(t, w.alpha, "hour", "free", "USD", 500, catalog.UsagePeriod{Interval: "1 hour", Anchor: catalog.AnchorSubscription})
			usageMeter(t, w.alpha, 100)
			customer := billing.CustomerID(uuid.New())
			onCredit(t, w.alpha, customer)
			settleUsage(t, w.alpha, newStream(), usageInput(customer, "in-the-hour", 5))
			hour := customerAllowance(t, w.alpha, customer, "hour")
			require.EqualValues(t, 500, hour.Used)
			epoch := time.Unix(0, 0).UTC()
			same(t, ptr(epoch.Add(w.clock.Now().Sub(epoch)/time.Hour*time.Hour)), hour.WindowStartsAt)
			requireAllowanceExhausted(t, admitOne(t, w.alpha, reservation(customer, "over", 100)), "hour")
			// Rated spend keeps no window start of its own: no first-use window.
			for _, reset := range []catalog.UsagePeriod{{Interval: "1 hour", Kind: "session"}, {Interval: "1 hour", Anchor: catalog.AnchorFirstUse}} {
				_, err := invoke[*billing.Allowance](t.Context(), w.alpha, "SetAllowance", "session", billing.SetAllowanceParams{Meter: catalog.RatedSpendMeter, Amount: "0.0005 USD", UsagePeriod: &reset})
				requireCode(t, err, billing.CodeInvalidParam)
			}
		})
		t.Run("a-rate-limit-drains-as-time-passes", func(t *testing.T) {
			w := newWorld(t)
			setTierSpendAllowance(t, w.alpha, "rate", "free", "USD", 600, catalog.UsagePeriod{Interval: "1 hour", Kind: catalog.PeriodRate})
			usageMeter(t, w.alpha, 100)
			customer := billing.CustomerID(uuid.New())
			onCredit(t, w.alpha, customer)
			settleUsage(t, w.alpha, newStream(), usageInput(customer, "at-the-rate", 6))
			require.EqualValues(t, 600, customerAllowance(t, w.alpha, customer, "rate").Used)
			// Half a window on, about half has drained.
			w.clock.Advance(30 * time.Minute)
			used := customerAllowance(t, w.alpha, customer, "rate").Used
			require.Greater(t, used, int64(250))
			require.Less(t, used, int64(350))
		})
		t.Run("a-five-minute-rolling-window-forgets-what-left-it-within-a-quarter-hour", func(t *testing.T) {
			w := newWorld(t)
			quarter := w.clock.Now().UTC().Truncate(15 * time.Minute).Add(15 * time.Minute)
			w.clock.advanceTo(quarter.Add(time.Minute))
			setTierSpendAllowance(t, w.alpha, "rolling", "free", "USD", 500, catalog.UsagePeriod{Interval: "5 minutes", Kind: catalog.PeriodRolling})
			usageMeter(t, w.alpha, 100)
			customer := billing.CustomerID(uuid.New())
			onCredit(t, w.alpha, customer)
			settleUsage(t, w.alpha, newStream(), usageInput(customer, "in-the-window", 5))
			require.EqualValues(t, 500, customerAllowance(t, w.alpha, customer, "rolling").Used)
			w.clock.advanceTo(quarter.Add(8 * time.Minute))
			require.Zero(t, customerAllowance(t, w.alpha, customer, "rolling").Used, "the usage left the window, within its quarter hour")
		})
	})

	t.Run("OR-J23-S42/credit-and-metered-spend-ceilings-are-independent", func(t *testing.T) {
		// The policy caps arrears at $20. The tier's meter caps spend at $15
		// an hour. A view exposes both ceilings. Invoices are sent, not
		// charged, so what is owed stays owed.
		a, _, customer := usageBillingWorld(t, true, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.BillingPolicy = &billing.BillingPolicy{PolicyCurrency: "USD", BillingPolicyTerms: billing.BillingPolicyTerms{OutstandingCapAmount: ptr(int64(20_000_000)),
				BadSpendWindows: &[]billing.BudgetWindow{{Key: "grace", WindowSeconds: 3600, Limit: 1, Currency: "USD"}}}}
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		setTierSpendAllowance(t, a.alpha, "hourly", "free", "USD", 15_000_000, catalog.UsagePeriod{Interval: "1 hour", Kind: catalog.PeriodRolling})
		view := func() (*billing.AllowanceSet, billing.ViewAllowance) {
			t.Helper()
			out := syncUsage(t, a.alpha, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{computeView(customer)}})
			set := out.AllowanceSets[0]
			require.Nil(t, set.Refusal)
			require.Contains(t, set.Allowances, "hourly")
			return set, lineOf(t, viewOf(t, out, customer), "hourly")
		}
		set, window := view()
		require.EqualValues(t, 20_000_000, set.CreditLine, "the policy's cap, not the terms' line")
		require.Equal(t, billing.DenyInsufficientCredit, set.BalanceDenyCode)
		require.EqualValues(t, 15_000_000, window.Remaining)

		// $20 owed takes the whole line: a failure past its grace, owed once
		// its window posts.
		failed := usageInput(customer, "owed", 0)
		failed.Outcome, failed.Amount = billing.UsageFailed, ptr(int64(20_000_001))
		settleUsage(t, a.alpha, newStream(), failed)
		require.Zero(t, owed(t, a.alpha, customer), "pending until a posting")
		postUsageMonth(t, a.world, startFleet(t, a.world))
		require.EqualValues(t, 20_000_000, owed(t, a.alpha, customer))
		set, _ = view()
		require.Zero(t, set.CreditLine)
		require.Equal(t, billing.DenyOutstandingCapReached, set.BalanceDenyCode)

		// The customer's own $40 overrides the cap.
		_, err := a.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{CreditLimits: []billing.CreditLimit{{Currency: "USD", Amount: 40_000_000}}})
		require.NoError(t, err)
		set, window = view()
		require.EqualValues(t, 20_000_000, set.CreditLine, "$40 less the $20 owed")
		require.Equal(t, billing.DenyInsufficientCredit, set.BalanceDenyCode)

		// Another gate's $20 of open requests fills the window while the line
		// has room.
		syncUsage(t, a.alpha, billing.SyncUsageParams{StreamID: newStream(),
			Holds: []billing.UsageHold{{CustomerID: customer, Allowance: window.Allowance, Unit: window.Unit, Amount: 20_000_000}}})
		set, window = view()
		require.EqualValues(t, 20_000_000, window.Held)
		require.LessOrEqual(t, window.Remaining, int64(0), "the window refuses")
		require.EqualValues(t, 20_000_000, set.CreditLine)
	})
}

// walletReservation is reservation in walletUnit.
func walletReservation(customer billing.CustomerID, id string, amount int64) billing.AdmitParams {
	p := reservation(customer, id, amount)
	p.Currency = walletUnit
	return p
}
