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

// tokenPlan has a session and a weekly allowance of input tokens, each on a
// meter of its own (on one meter only the larger would apply).
const tokenPlan = `schema_version: 1
meters:
  input-tokens: {event_type: chat, value_property: input_tokens, aggregation: sum, dimensions: {model: model}}
  week-tokens: {event_type: chat, value_property: input_tokens, aggregation: sum, dimensions: {model: model}}
entitlements:
  five_hour:
    issue_after_reset: {amount: '1000'}
    meter: input-tokens
    unit: usage_units
    usage_period: {kind: session, window_seconds: 18000}
    overrun: admit_while_positive
  weekly:
    issue_after_reset: {amount: '1500'}
    meter: week-tokens
    unit: usage_units
    usage_period: {kind: fixed, window_seconds: 604800, anchor: first_use}
    overrun: admit_while_positive
products:
  pro: {display_name: Pro, entitlements: [five_hour, weekly]}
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

// unitPlan counts work units toward a daily quota that admits only whole
// estimates.
const unitPlan = `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
entitlements:
  quota:
    issue_after_reset: {amount: '100'}
    meter: work
    unit: units
    usage_period: {kind: fixed, window_seconds: 86400, anchor: first_use}
products:
  plan: {display_name: Plan, entitlements: [quota]}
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
entitlements:
  tokens:
    issue_after_reset: {amount: '100'}
    meter: input-tokens
    unit: usage_units
    usage_period: {kind: lifetime}
products:
  pro: {display_name: Pro, entitlements: [tokens]}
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

func usageAdmission(customer billing.CustomerID, id, eventType string, dims map[string]int64, meta map[string]any) billing.AdmitParams {
	return billing.AdmitParams{RequestID: id, CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD",
		Usage: &billing.UsageEstimate{EventType: eventType, Dimensions: dims, Metadata: meta}}
}

func chatAdmission(customer billing.CustomerID, id, model string, tokens int64) billing.AdmitParams {
	return usageAdmission(customer, id, "chat", map[string]int64{"input_tokens": tokens}, map[string]any{"model": model})
}

func chatUsage(model string, tokens int64) billing.CaptureUsage {
	return billing.CaptureUsage{Dimensions: map[string]int64{"input_tokens": tokens}, Metadata: map[string]any{"model": model}}
}

// reservation is a host-stated amount of compute (meterForCapture).
func reservation(customer billing.CustomerID, id string, amount int64) billing.AdmitParams {
	return billing.AdmitParams{RequestID: id, CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD", EstimatedAmount: amount}
}

// computeUsage is a reservation's usage: it charges the stated amount.
var computeUsage = billing.CaptureUsage{EventType: "compute", Dimensions: map[string]int64{"units": 1}}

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

func setTierSpendAllowance(t *testing.T, client *openrails.Client, key, tier, unit string, capacity int64, reset catalog.UsagePeriod) {
	t.Helper()
	_, err := invoke[*billing.Allowance](t.Context(), client, "SetAllowance", key, billing.SetAllowanceParams{
		Meter: catalog.RatedSpendMeter, Unit: unit, IssueAfterReset: catalog.IssueAfterReset{Amount: catalog.AllowanceAmount(capacity)}, UsagePeriod: reset,
	})
	require.NoError(t, err)
	grantTierKeys(t, client, tier, key)
}

// grantTierKeys grants keys to a trust tier's customers, beside the keys the
// tier holds already.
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

// grantDefaultKeys grants keys to every customer, beside the keys every
// customer holds already.
func grantDefaultKeys(t *testing.T, client *openrails.Client, keys ...string) {
	t.Helper()
	doc, err := invoke[*catalog.Application](t.Context(), client, "GetCatalogDocument")
	require.NoError(t, err)
	granted := append(slices.Clone(doc.DefaultEntitlements.Value), keys...)
	slices.Sort(granted)
	receipt, err := declare(t, client, &catalog.Application{SchemaVersion: catalog.ApplicationSchemaVersion,
		DefaultEntitlements: catalog.Value(slices.Compact(granted))})
	require.NoError(t, err)
	require.Empty(t, receipt.Failed)
}

func fund(t *testing.T, client *openrails.Client, customer billing.CustomerID, id string, amount int64) {
	t.Helper()
	_, err := client.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: "USD", Amount: amount, Source: "critical", SourceID: id}})
	require.NoError(t, err)
}

func TestAllowanceDecisions(t *testing.T) {
	t.Run("OR-J23-S52/absurd-usage-units-are-refused-and-absurd-usage-holds-clamped-to-the-bound", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, unitPlan)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "plan", 24)
		const most, bound = int64(math.MaxInt64), int64(1) << 53 // allowances.MaxUnits
		// A usage hold past allowances.MaxUnits claims that much, on an allowance and
		// the balance alike: a hold lasts a moment, so the sync takes it rather
		// than failing every customer the gate serves, and a view still answers.
		for _, amount := range []int64{most, bound} {
			syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Holds: []billing.UsageHold{{CustomerID: customer, Allowance: "quota", Unit: "units", Amount: amount},
				{CustomerID: customer, Allowance: catalog.BalanceAllowance, Unit: "USD", Amount: amount}}})
		}
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{workView(customer)}})
		require.LessOrEqual(t, lineOf(t, viewOf(t, out, customer), "quota").Remaining, int64(0), "the usage holds fill the limit")
		require.EqualValues(t, 2*bound, lineOf(t, viewOf(t, out, customer), catalog.BalanceAllowance).Held, "each balance hold claims at most the bound")

		// A usage item counting more than allowances.MaxUnits toward an allowance is
		// refused alone; the next settles.
		other := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, other, "plan", 24)
		work := func(id string, units int64) billing.UsageItem {
			return billing.UsageItem{CustomerID: other, Invoker: other.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD",
				EventType: "work", Dimensions: map[string]int64{"units": units}, Amount: ptr(int64(0)), Source: "critical", SourceID: id}
		}
		out = syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Usage: numbered(1, work("most", most), work("one", 1))})
		require.Len(t, out.Usage.Refused, 1)
		require.EqualValues(t, 1, out.Usage.Refused[0].N)
		require.Equal(t, billing.CodeInvalidParam, out.Usage.Refused[0].Error.Code)
		require.EqualValues(t, 1, customerAllowance(t, w.alpha, other, "quota").Used, "only the item within the bound counts")
	})
	t.Run("OR-J23-S53/a-rated-spend-window-reads-the-same-spend-however-often-the-store-has-run-the-read", func(t *testing.T) {
		w := newWorld(t)
		setTierSpendAllowance(t, w.alpha, "monthly", "free", "USD", 5000, catalog.UsagePeriod{Kind: catalog.PeriodMonth})
		usageMeter(t, w.alpha, 100)
		customer, _ := fundedCustomer(t, w)
		settleUsage(t, w.alpha, newStream(), numbered(1, usageInput(customer, "priced", 5))...)
		// ClickHouse compiles an expression from its fourth run: the reads
		// after that price the same spend. (A metered entitlement reads its
		// balance in PostgreSQL, not the store.)
		for range 5 {
			monthly := customerAllowance(t, w.alpha, customer, "monthly")
			require.EqualValues(t, 500, monthly.Used)
			require.EqualValues(t, 4500, monthly.Remaining)
		}
	})
	t.Run("OR-J23-S13/a-session-cap-lets-the-crossing-request-finish-and-refuses-the-next-until-it-resets", func(t *testing.T) {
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
		require.EqualValues(t, 500, five.Used)
		require.EqualValues(t, 500, five.Remaining)
		weekly := customerAllowance(t, w.alpha, customer, "weekly")
		require.NotNil(t, weekly.WindowStartsAt, "the weekly window is anchored at the first use")
		require.EqualValues(t, 1000, weekly.Remaining)

		second := admitOne(t, w.alpha, chatAdmission(customer, "second", "small", 400))
		require.True(t, second.Allowed())
		second.capture(t, chatUsage("small", 400))
		require.EqualValues(t, 100, customerAllowance(t, w.alpha, customer, "five_hour").Remaining)

		// The session has 100 left: the crossing request is admitted while
		// any capacity remains and settles in full.
		crossing := admitOne(t, w.alpha, chatAdmission(customer, "crossing", "large", 500))
		require.True(t, crossing.Allowed(), "admit_while_positive admits while any capacity remains")
		crossing.capture(t, chatUsage("large", 500))
		five = customerAllowance(t, w.alpha, customer, "five_hour")
		require.EqualValues(t, 1400, five.Used, "never clamped")
		require.EqualValues(t, -400, five.Remaining)
		require.EqualValues(t, 100, customerAllowance(t, w.alpha, customer, "weekly").Remaining)

		next := admitOne(t, w.alpha, chatAdmission(customer, "next", "small", 10))
		refusal := requireAllowanceExhausted(t, next, "five_hour")
		require.NotNil(t, refusal.ResetsAt)
		require.True(t, five.ResetsAt.Equal(*refusal.ResetsAt), "the session resets five hours after its first use")
		require.NotNil(t, refusal.RetryAfterSeconds)
		require.Positive(t, *refusal.RetryAfterSeconds)
		require.EqualValues(t, 1400, customerAllowance(t, w.alpha, customer, "five_hour").Used, "a refusal takes nothing")
	})

	t.Run("OR-J23-S35/a-product-allowance-counts-only-its-selected-meter", func(t *testing.T) {
		w := newAuthorityWorld(t).world
		applyAllowances(t, w.alpha, sharedTokenPlan)
		declared, err := invoke[*billing.Allowance](t.Context(), w.alpha, "GetAllowance", "tokens")
		require.NoError(t, err)
		require.Equal(t, "input-tokens", declared.Meter)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "pro", 48)
		g := newGate(t, w.alpha, openrails.GateDeps{})
		request := func(id string, input, output int64) billing.AdmitParams {
			p := usageAdmission(customer, id, "chat", map[string]int64{"input_tokens": input, "output_tokens": output}, nil)
			p.Usage.Amount = ptr(int64(0))
			return p
		}
		first := gateAdmit(t, g, request("first", 60, 1000))
		require.NoError(t, first.Capture(t.Context(), new(billing.CaptureUsage{Dimensions: map[string]int64{"input_tokens": 60, "output_tokens": 1000}})))
		gateFlush(t, g)
		line := customerAllowance(t, w.alpha, customer, "tokens")
		require.EqualValues(t, 60, line.Used)
		require.EqualValues(t, 40, line.Remaining)
		refused, err := g.Admit(t.Context(), request("too-many", 41, 0))
		require.NoError(t, err)
		require.False(t, refused.Allowed())
		require.Equal(t, billing.DenyAllowanceExhausted, refused.Refusal().DenyCode)
		second := gateAdmit(t, g, request("exact", 40, 500))
		require.NoError(t, second.Capture(t.Context(), new(billing.CaptureUsage{Dimensions: map[string]int64{"input_tokens": 40, "output_tokens": 500}})))
		gateFlush(t, g)
		require.EqualValues(t, 100, customerAllowance(t, w.alpha, customer, "tokens").Used)
	})

	t.Run("OR-J23-S14/a-request-past-the-balance-or-a-monthly-spend-cap-takes-from-neither", func(t *testing.T) {
		w := newWorld(t)
		setTierSpendAllowance(t, w.alpha, "monthly", "free", "USD", 5000, catalog.UsagePeriod{Kind: catalog.PeriodMonth})
		meterForCapture(t, w)
		customer := billing.CustomerID(uuid.New())
		fund(t, w.alpha, customer, "funded", 8000)

		// An open ticket holds the balance and the spend window alike; the
		// balance's money moves only once its usage settles.
		a := admitOne(t, w.alpha, reservation(customer, "a", 4000))
		require.True(t, a.Allowed())
		balance(t, w.alpha, customer, 8000, 0, 8000)
		line := customerAllowance(t, w.alpha, customer, "balance")
		require.Equal(t, "USD", line.Unit)
		same(t, billing.CustomerAllowance{CustomerID: customer, Allowance: "balance", Unit: "USD", Capacity: 8000, Held: 4000, Remaining: 4000}, line,
			"balance is a limit: the prepaid balance, what is spent, what gates hold and what remains")

		refusal := requireAllowanceExhausted(t, admitOne(t, w.alpha, reservation(customer, "b", 2000)), "monthly")
		require.NotNil(t, refusal.RetryAfterSeconds)
		require.Positive(t, *refusal.RetryAfterSeconds)
		balance(t, w.alpha, customer, 8000, 0, 8000)

		c := admitOne(t, w.alpha, reservation(customer, "c", 1000))
		require.True(t, c.Allowed(), "the window has exactly 1000 left")
		c.release(t)
		balance(t, w.alpha, customer, 8000, 0, 8000)

		// The capture is pending against the balance and settles in the window.
		a.capture(t, computeUsage)
		balance(t, w.alpha, customer, 4000, 4000, 8000)
		requireAllowanceExhausted(t, admitOne(t, w.alpha, reservation(customer, "d", 1500)), "monthly")
		require.True(t, admitOne(t, w.alpha, reservation(customer, "e", 1000)).Allowed(), "4000 settled leaves 1000 in the window")

		// The balance refuses while the window has room: the window takes nothing.
		thin := billing.CustomerID(uuid.New())
		fund(t, w.alpha, thin, "thin", 500)
		requireDenied(t, admitOne(t, w.alpha, reservation(thin, "x", 800)), billing.DenyInsufficientBalance)
		balance(t, w.alpha, thin, 500, 0, 500)
		require.True(t, admitOne(t, w.alpha, reservation(thin, "y", 500)).Allowed())
		fund(t, w.alpha, thin, "more", 4500)
		require.True(t, admitOne(t, w.alpha, reservation(thin, "z", 4500)).Allowed(), "the refused 800 took nothing from the window")
		fund(t, w.alpha, thin, "spare", 1000)
		requireAllowanceExhausted(t, admitOne(t, w.alpha, reservation(thin, "q", 1)), "monthly")
		balance(t, w.alpha, thin, 6000, 0, 6000)
	})

	t.Run("OR-J23-S16/an-overrun-settles-past-capacity-and-refuses-until-a-refill", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, unitPlan)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "plan", 24)
		work := func(id string, n int64) billing.AdmitParams {
			p := usageAdmission(customer, id, "work", map[string]int64{"units": n}, nil)
			p.Usage.Amount = ptr(int64(0))
			return p
		}
		units := func(n int64) billing.CaptureUsage {
			return billing.CaptureUsage{Dimensions: map[string]int64{"units": n}}
		}

		estimate := admitOne(t, w.alpha, work("estimate", 60))
		require.True(t, estimate.Allowed())
		estimate.capture(t, units(130))
		quota := customerAllowance(t, w.alpha, customer, "quota")
		require.EqualValues(t, 130, quota.Used, "usage above its estimate settles in full")
		require.EqualValues(t, -30, quota.Remaining)
		requireAllowanceExhausted(t, admitOne(t, w.alpha, work("refused", 1)), "quota")

		// Increasing the product allowance makes room in the same window.
		setProductQuotaCapacity(t, w.alpha, "quota", 150)
		refilled := admitOne(t, w.alpha, work("after-catalog-edit", 10))
		require.True(t, refilled.Allowed())
		refilled.capture(t, units(40))
		quota = customerAllowance(t, w.alpha, customer, "quota")
		require.EqualValues(t, 170, quota.Used)
		require.EqualValues(t, 150, quota.Capacity)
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
			p := usageAdmission(customer, id, "work", map[string]int64{"units": 5}, nil)
			p.Usage.Amount = ptr(int64(0))
			return p
		}
		delegated := func(p billing.AdmitParams) billing.AdmitParams {
			p.Invoker, p.InvokerType = "agent:"+uuid.NewString(), billing.InvokerTypeDelegated
			return p
		}
		for _, p := range []billing.AdmitParams{delegated(reservation(customer, "money", 100)), delegated(work("units"))} {
			requireDenied(t, admitOne(t, w.alpha, p), billing.DenyDelegatedSpendNotAllowed)
		}
		balance(t, w.alpha, customer, 1000, 0, 1000)
		quota := customerAllowance(t, w.alpha, customer, "quota")
		require.Nil(t, quota.WindowStartsAt, "a refused request opens no window")
		require.Zero(t, quota.Held)
		own := admitOne(t, w.alpha, work("own"))
		require.True(t, own.Allowed(), "the customer's own credential is admitted")
	})

	t.Run("OR-J23-S18/invokers-share-the-customers-tier-allowance", func(t *testing.T) {
		w := newWorld(t, goldTrust)
		meterForCapture(t, w)
		setGoldSpendAllowances(t, w)
		customer := billing.CustomerID(uuid.New())
		fund(t, w.alpha, customer, "funded", 10_000)
		key := func(p billing.AdmitParams, invoker string) billing.AdmitParams {
			p.Invoker = invoker
			return p
		}
		require.True(t, admitOne(t, w.alpha, key(reservation(customer, "key-one", 600), "apiKey:one")).Allowed())
		requireAllowanceExhausted(t, admitOne(t, w.alpha, key(reservation(customer, "key-two", 600), "apiKey:two")), "free-month")
		require.True(t, admitOne(t, w.alpha, key(reservation(customer, "key-two-small", 400), "apiKey:two")).Allowed())
		// Open tickets hold their windows. No charge is posted before capture.
		balance(t, w.alpha, customer, 10_000, 0, 10_000)
	})

	t.Run("OR-J23-S33/rated-spend-from-usd-and-eur-shares-one-metered-allowance", func(t *testing.T) {
		w := newWorld(t, goldTrust, func(w *world) {
			w.deps.FXTransport = fixedFX(t, map[[2]string]float64{{"eur", "usd"}: 1.25, {"usd", "eur"}: 0.8})
		})
		setTierSpendAllowance(t, w.alpha, "hourly", "free", "USD", 100_000_000, catalog.UsagePeriod{Kind: catalog.PeriodRolling, WindowSeconds: 3600})
		_, price := usageMeter(t, w.alpha, 10_000_000)
		price.Currency = "EUR"
		_, err := setMeterAndPrice(t.Context(), w.alpha, "euro-compute",
			billing.SetMeterParams{EventType: "euro-compute", ValueProperty: "units", Aggregation: catalog.AggregationSum}, price)
		require.NoError(t, err)
		customer := billing.CustomerID(uuid.New())
		fund(t, w.alpha, customer, "funded", 300_000_000)
		_, err = w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
			CustomerID: customer, Currency: "EUR", Amount: 300_000_000, Source: "critical", SourceID: "funded-eur",
		}})
		require.NoError(t, err)
		setCustomerTier(t, w, customer, "EUR", "gold")
		for tier, capacity := range map[string]int64{"free": 10, "gold": 20} {
			_, err := invoke[*billing.Allowance](t.Context(), w.alpha, "SetAllowance", "requests-"+tier, billing.SetAllowanceParams{
				Meter: "euro-compute", Unit: "requests", IssueAfterReset: catalog.IssueAfterReset{Amount: catalog.AllowanceAmount(capacity)},
				UsagePeriod: catalog.UsagePeriod{Kind: catalog.PeriodRolling, WindowSeconds: 3600},
			})
			require.NoError(t, err)
			grantTierKeys(t, w.alpha, tier, "requests-"+tier)
		}
		euro := usageInput(customer, "euro", 4)
		euro.Currency, euro.EventType = "EUR", "euro-compute"
		settleUsage(t, w.alpha, newStream(), numbered(1, usageInput(customer, "dollar", 5), euro)...)
		require.EqualValues(t, 100_000_000, customerAllowance(t, w.alpha, customer, "hourly").Used,
			"50 USD and 40 EUR at 1.25 settle in the USD tier's limit")
		// The EUR tier's grant counts the request; both tiers' allowances on the
		// meter and window count it alike, and the larger is the line.
		require.EqualValues(t, 4, customerAllowance(t, w.alpha, customer, "requests-gold").Used)
		require.NotContains(t, allowanceKeys(mustAllowances(t, w.alpha, customer)), "requests-free")
		more := reservation(customer, "over", 1)
		requireAllowanceExhausted(t, admitOne(t, w.alpha, more), "hourly")
		more.Currency = "EUR"
		requireAllowanceExhausted(t, admitOne(t, w.alpha, more), "hourly")
	})

	t.Run("OR-J23-S75/rated-spend-counts-what-usage-cost-in-every-reset-to-the-instant", func(t *testing.T) {
		t.Run("a-fixed-window-tiled-from-the-epoch-counts-its-priced-usage-and-a-first-use-window-is-refused", func(t *testing.T) {
			w := newWorld(t)
			setTierSpendAllowance(t, w.alpha, "hour", "free", "USD", 500, catalog.UsagePeriod{Kind: catalog.PeriodFixed, WindowSeconds: 3600, Anchor: catalog.AnchorSubscription})
			usageMeter(t, w.alpha, 100)
			customer, _ := fundedCustomer(t, w)
			settleUsage(t, w.alpha, newStream(), numbered(1, usageInput(customer, "in-the-hour", 5))...)
			hour := customerAllowance(t, w.alpha, customer, "hour")
			require.EqualValues(t, 500, hour.Used)
			epoch := time.Unix(0, 0).UTC()
			same(t, ptr(epoch.Add(w.clock.Now().Sub(epoch)/time.Hour*time.Hour)), hour.WindowStartsAt)
			requireAllowanceExhausted(t, admitOne(t, w.alpha, reservation(customer, "over", 100)), "hour")
			// Rated spend keeps no window start of its own: no session or
			// first-use window.
			for _, reset := range []catalog.UsagePeriod{{Kind: catalog.PeriodSession, WindowSeconds: 3600}, {Kind: catalog.PeriodFixed, WindowSeconds: 3600, Anchor: catalog.AnchorFirstUse}} {
				_, err := invoke[*billing.Allowance](t.Context(), w.alpha, "SetAllowance", "session", billing.SetAllowanceParams{Meter: catalog.RatedSpendMeter, Unit: "USD", IssueAfterReset: catalog.IssueAfterReset{Amount: 500}, UsagePeriod: reset})
				requireCode(t, err, billing.CodeInvalidParam)
			}
		})
		t.Run("a-rate-limit-drains-as-time-passes", func(t *testing.T) {
			w := newWorld(t)
			setTierSpendAllowance(t, w.alpha, "rate", "free", "USD", 600, catalog.UsagePeriod{Kind: catalog.PeriodRate, WindowSeconds: 3600})
			usageMeter(t, w.alpha, 100)
			customer, _ := fundedCustomer(t, w)
			settleUsage(t, w.alpha, newStream(), numbered(1, usageInput(customer, "at-the-rate", 6))...)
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
			setTierSpendAllowance(t, w.alpha, "rolling", "free", "USD", 500, catalog.UsagePeriod{Kind: catalog.PeriodRolling, WindowSeconds: 300})
			usageMeter(t, w.alpha, 100)
			customer, _ := fundedCustomer(t, w)
			settleUsage(t, w.alpha, newStream(), numbered(1, usageInput(customer, "in-the-window", 5))...)
			require.EqualValues(t, 500, customerAllowance(t, w.alpha, customer, "rolling").Used)
			w.clock.advanceTo(quarter.Add(8 * time.Minute))
			require.Zero(t, customerAllowance(t, w.alpha, customer, "rolling").Used, "the usage left the window, within its quarter hour")
		})
	})

	t.Run("OR-J23-S42/credit-and-metered-spend-ceilings-are-independent", func(t *testing.T) {
		// The policy caps arrears at $20. The tier's meter caps spend at $15
		// an hour. A view exposes both ceilings.
		a, _, customer := usageBillingWorld(t, false, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.BillingPolicies = []billing.BillingPolicy{{Name: "team", OutstandingCapAmount: 20_000_000,
				BadSpendWindows: []billing.BudgetWindow{{Key: "grace", WindowSeconds: 3600, Limit: 1, Currency: "USD"}}}}
			m.BillingPolicyBindings = []billing.BillingPolicyBinding{{PolicyName: "team"}}
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		setTierSpendAllowance(t, a.alpha, "hourly", "free", "USD", 15_000_000, catalog.UsagePeriod{Kind: catalog.PeriodRolling, WindowSeconds: 3600})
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

		// $20 owed takes the whole line: a failure past its grace is owed at
		// once.
		failed := usageInput(customer, "owed", 0)
		failed.Outcome, failed.Amount = billing.UsageFailed, ptr(int64(20_000_001))
		settleUsage(t, a.alpha, newStream(), numbered(1, failed)...)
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
