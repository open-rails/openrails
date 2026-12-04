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
	"github.com/open-rails/openrails/internal/modules/limits"
	"github.com/stretchr/testify/require"
)

// tokenPlan has a session and a weekly allowance of input tokens, each on a
// meter of its own (on one meter only the larger would apply).
const tokenPlan = `schema_version: 1
meters:
  input-tokens: {event_type: chat, value_property: input_tokens, aggregation: sum, dimensions: {model: model}}
  week-tokens: {event_type: chat, value_property: input_tokens, aggregation: sum, dimensions: {model: model}}
limits:
  five_hour:
    capacity: '1000'
    meter: input-tokens
    unit: usage_units
    reset: {kind: session, window_seconds: 18000}
    overrun: admit_while_positive
  weekly:
    capacity: '1500'
    meter: week-tokens
    unit: usage_units
    reset: {kind: fixed, window_seconds: 604800, anchor: first_use}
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
limits:
  quota:
    capacity: '100'
    meter: work
    unit: units
    reset: {kind: fixed, window_seconds: 86400, anchor: first_use}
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
limits:
  tokens:
    capacity: '100'
    meter: input-tokens
    unit: usage_units
    reset: {kind: lifetime}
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
// it. An admitted request's usage holds, on the balance and its limit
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
func holdsReported() { time.Sleep(2*limits.SyncInterval + 500*time.Millisecond) }

func requireLimitReached(t *testing.T, d decided, limit string) *billing.Refusal {
	t.Helper()
	require.False(t, d.Allowed())
	refusal := d.Refusal()
	require.NotNil(t, refusal)
	require.Equal(t, billing.DenyLimitReached, refusal.DenyCode)
	require.NotNil(t, refusal.Limit)
	require.Equal(t, limit, *refusal.Limit)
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

func setTierSpendLimit(t *testing.T, client *openrails.Client, key, tier, unit string, capacity int64, reset catalog.LimitReset) {
	t.Helper()
	_, err := invoke[*billing.Limit](t.Context(), client, "SetLimit", key, billing.SetLimitParams{
		Meter: catalog.RatedSpendMeter, Unit: unit, Capacity: capacity, Reset: reset,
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
	_, err := client.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: amount, Source: "critical", SourceID: id}})
	require.NoError(t, err)
}

func TestLimitDecisions(t *testing.T) {
	t.Run("OR-J23-S52/absurd-usage-units-are-refused-and-absurd-usage-holds-clamped-to-the-bound", func(t *testing.T) {
		w := newWorld(t)
		applyLimits(t, w.alpha, unitPlan)
		customer := billing.CustomerID(uuid.New())
		grantLimitProduct(t, w.alpha, customer, "plan", 24)
		const most, bound = int64(math.MaxInt64), int64(1) << 53 // limits.MaxUnits
		// A usage hold past limits.MaxUnits claims that much, on a limit and
		// the balance alike: a hold lasts a moment, so the sync takes it rather
		// than failing every customer the gate serves, and a view still answers.
		for _, amount := range []int64{most, bound} {
			syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Holds: []billing.UsageHold{{CustomerID: customer, Limit: "quota", Unit: "units", Amount: amount},
				{CustomerID: customer, Limit: catalog.BalanceLimit, Unit: "USD", Amount: amount}}})
		}
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{workView(customer)}})
		require.LessOrEqual(t, lineOf(t, viewOf(t, out, customer), "quota").Remaining, int64(0), "the usage holds fill the limit")
		require.EqualValues(t, 2*bound, lineOf(t, viewOf(t, out, customer), catalog.BalanceLimit).Held, "each balance hold claims at most the bound")

		// A usage item counting more than limits.MaxUnits toward a limit is
		// refused alone; the next settles.
		other := billing.CustomerID(uuid.New())
		grantLimitProduct(t, w.alpha, other, "plan", 24)
		work := func(id string, units int64) billing.UsageEvent {
			return billing.UsageEvent{CustomerID: other, Invoker: other.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD",
				EventType: "work", Properties: billing.UsageProperties{"units": units}, Amount: ptr(int64(0)), Source: "critical", ID: id}
		}
		out = syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Events: []billing.UsageEvent{work("most", most), work("one", 1)}})
		require.Len(t, out.Refused, 1)
		require.Equal(t, 0, out.Refused[0].Index)
		require.Equal(t, billing.CodeInvalidParam, out.Refused[0].Error.Code)
		require.EqualValues(t, 1, customerLimit(t, w.alpha, other, "quota").Used, "only the item within the bound counts")
	})
	t.Run("OR-J23-S53/a-rated-spend-window-reads-the-same-spend-however-often-the-store-has-run-the-read", func(t *testing.T) {
		w := newWorld(t)
		setTierSpendLimit(t, w.alpha, "monthly", "free", "USD", 5000, catalog.LimitReset{Kind: catalog.ResetMonth})
		walletMeter(t, w.alpha, 100)
		customer, _ := fundedCustomer(t, w)
		settleUsage(t, w.alpha, newStream(), walletInput(customer, "priced", 5))
		// ClickHouse compiles an expression from its fourth run: the reads
		// after that price the same spend. (A metered entitlement reads its
		// balance in PostgreSQL, not the store.)
		for range 5 {
			monthly := customerLimit(t, w.alpha, customer, "monthly")
			require.EqualValues(t, 500, monthly.Used)
			require.EqualValues(t, 4500, monthly.Remaining)
		}
	})
	t.Run("OR-J23-S13/a-session-cap-lets-the-crossing-request-finish-and-refuses-the-next-until-it-resets", func(t *testing.T) {
		w := newWorld(t)
		applyLimits(t, w.alpha, tokenPlan)
		customer := billing.CustomerID(uuid.New())
		grantLimitProduct(t, w.alpha, customer, "pro", 24*30)
		require.Nil(t, customerLimit(t, w.alpha, customer, "five_hour").WindowStartsAt, "no use, no session")

		first := admitOne(t, w.alpha, chatAdmission(customer, "first", "large", 500))
		require.True(t, first.Allowed(), "the initial 500 tokens fit")
		first.capture(t, chatUsage("large", 500))
		five := customerLimit(t, w.alpha, customer, "five_hour")
		require.NotNil(t, five.WindowStartsAt, "first use opens the session")
		require.True(t, five.WindowStartsAt.Add(5*time.Hour).Equal(*five.ResetsAt))
		require.EqualValues(t, 500, five.Used)
		require.EqualValues(t, 500, five.Remaining)
		weekly := customerLimit(t, w.alpha, customer, "weekly")
		require.NotNil(t, weekly.WindowStartsAt, "the weekly window is anchored at the first use")
		require.EqualValues(t, 1000, weekly.Remaining)

		second := admitOne(t, w.alpha, chatAdmission(customer, "second", "small", 400))
		require.True(t, second.Allowed())
		second.capture(t, chatUsage("small", 400))
		require.EqualValues(t, 100, customerLimit(t, w.alpha, customer, "five_hour").Remaining)

		// The session has 100 left: the crossing request is admitted while
		// any capacity remains and settles in full.
		crossing := admitOne(t, w.alpha, chatAdmission(customer, "crossing", "large", 500))
		require.True(t, crossing.Allowed(), "admit_while_positive admits while any capacity remains")
		crossing.capture(t, chatUsage("large", 500))
		five = customerLimit(t, w.alpha, customer, "five_hour")
		require.EqualValues(t, 1400, five.Used, "never clamped")
		require.EqualValues(t, -400, five.Remaining)
		require.EqualValues(t, 100, customerLimit(t, w.alpha, customer, "weekly").Remaining)

		next := admitOne(t, w.alpha, chatAdmission(customer, "next", "small", 10))
		refusal := requireLimitReached(t, next, "five_hour")
		require.NotNil(t, refusal.ResetsAt)
		require.True(t, five.ResetsAt.Equal(*refusal.ResetsAt), "the session resets five hours after its first use")
		require.NotNil(t, refusal.RetryAfterSeconds)
		require.Positive(t, *refusal.RetryAfterSeconds)
		require.EqualValues(t, 1400, customerLimit(t, w.alpha, customer, "five_hour").Used, "a refusal takes nothing")
	})

	t.Run("OR-J23-S35/a-product-limit-counts-only-its-selected-meter", func(t *testing.T) {
		w := newAuthorityWorld(t).world
		applyLimits(t, w.alpha, sharedTokenPlan)
		declared, err := invoke[*billing.Limit](t.Context(), w.alpha, "GetLimit", "tokens")
		require.NoError(t, err)
		require.Equal(t, "input-tokens", declared.Meter)
		customer := billing.CustomerID(uuid.New())
		grantLimitProduct(t, w.alpha, customer, "pro", 48)
		g := newGate(t, w.alpha, openrails.GateDeps{})
		request := func(id string, input, output int64) billing.AdmitParams {
			p := usageAdmission(customer, id, "chat", billing.UsageProperties{"input_tokens": input, "output_tokens": output})
			p.Usage.Amount = ptr(int64(0))
			return p
		}
		first := gateAdmit(t, g, request("first", 60, 1000))
		require.NoError(t, first.Capture(t.Context(), new(billing.CaptureUsage{Properties: billing.UsageProperties{"input_tokens": 60, "output_tokens": 1000}})))
		gateFlush(t, g)
		line := customerLimit(t, w.alpha, customer, "tokens")
		require.EqualValues(t, 60, line.Used)
		require.EqualValues(t, 40, line.Remaining)
		refused, err := g.Admit(t.Context(), request("too-many", 41, 0))
		require.NoError(t, err)
		require.False(t, refused.Allowed())
		require.Equal(t, billing.DenyLimitReached, refused.Refusal().DenyCode)
		second := gateAdmit(t, g, request("exact", 40, 500))
		require.NoError(t, second.Capture(t.Context(), new(billing.CaptureUsage{Properties: billing.UsageProperties{"input_tokens": 40, "output_tokens": 500}})))
		gateFlush(t, g)
		require.EqualValues(t, 100, customerLimit(t, w.alpha, customer, "tokens").Used)
	})

	t.Run("OR-J23-S14/a-request-past-the-balance-or-a-monthly-spend-cap-takes-from-neither", func(t *testing.T) {
		w := newWorld(t)
		setTierSpendLimit(t, w.alpha, "monthly", "free", "USD", 5000, catalog.LimitReset{Kind: catalog.ResetMonth})
		meterForCapture(t, w)
		customer := billing.CustomerID(uuid.New())
		fund(t, w.alpha, customer, "funded", 8000)

		// An open ticket holds the balance and the spend window alike; the
		// balance's money moves only once its usage settles.
		a := admitOne(t, w.alpha, walletReservation(customer, "a", 4000))
		require.True(t, a.Allowed())
		walletBalance(t, w.alpha, customer, 8000, 0, 8000)
		line := customerLimit(t, w.alpha, customer, "balance")
		require.Equal(t, "USD", line.Unit)
		same(t, billing.CustomerLimit{CustomerID: customer, Limit: "balance", Unit: "USD", Capacity: 8000, Held: 4000, Remaining: 4000}, line,
			"balance is a limit: the prepaid balance, what is spent, what gates hold and what remains")

		refusal := requireLimitReached(t, admitOne(t, w.alpha, walletReservation(customer, "b", 2000)), "monthly")
		require.NotNil(t, refusal.RetryAfterSeconds)
		require.Positive(t, *refusal.RetryAfterSeconds)
		walletBalance(t, w.alpha, customer, 8000, 0, 8000)

		c := admitOne(t, w.alpha, walletReservation(customer, "c", 1000))
		require.True(t, c.Allowed(), "the window has exactly 1000 left")
		c.release(t)
		walletBalance(t, w.alpha, customer, 8000, 0, 8000)

		// The capture is pending against the balance and settles in the window.
		a.capture(t, computeUsage)
		walletBalance(t, w.alpha, customer, 4000, 4000, 8000)
		requireLimitReached(t, admitOne(t, w.alpha, walletReservation(customer, "d", 1500)), "monthly")
		require.True(t, admitOne(t, w.alpha, walletReservation(customer, "e", 1000)).Allowed(), "4000 settled leaves 1000 in the window")

		// The balance refuses while the window has room: the window takes nothing.
		thin := billing.CustomerID(uuid.New())
		fund(t, w.alpha, thin, "thin", 500)
		requireDenied(t, admitOne(t, w.alpha, walletReservation(thin, "x", 800)), billing.DenyInsufficientBalance)
		walletBalance(t, w.alpha, thin, 500, 0, 500)
		require.True(t, admitOne(t, w.alpha, walletReservation(thin, "y", 500)).Allowed())
		fund(t, w.alpha, thin, "more", 4500)
		require.True(t, admitOne(t, w.alpha, walletReservation(thin, "z", 4500)).Allowed(), "the refused 800 took nothing from the window")
		fund(t, w.alpha, thin, "spare", 1000)
		requireLimitReached(t, admitOne(t, w.alpha, walletReservation(thin, "q", 1)), "monthly")
		walletBalance(t, w.alpha, thin, 6000, 0, 6000)
	})

	t.Run("OR-J23-S16/an-overrun-settles-past-capacity-and-refuses-until-a-refill", func(t *testing.T) {
		w := newWorld(t)
		applyLimits(t, w.alpha, unitPlan)
		customer := billing.CustomerID(uuid.New())
		grantLimitProduct(t, w.alpha, customer, "plan", 24)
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
		quota := customerLimit(t, w.alpha, customer, "quota")
		require.EqualValues(t, 130, quota.Used, "usage above its estimate settles in full")
		require.EqualValues(t, -30, quota.Remaining)
		requireLimitReached(t, admitOne(t, w.alpha, work("refused", 1)), "quota")

		// Increasing the product allowance makes room in the same window.
		setProductQuotaCapacity(t, w.alpha, "quota", 150)
		refilled := admitOne(t, w.alpha, work("after-catalog-edit", 10))
		require.True(t, refilled.Allowed())
		refilled.capture(t, units(40))
		quota = customerLimit(t, w.alpha, customer, "quota")
		require.EqualValues(t, 170, quota.Used)
		require.EqualValues(t, 150, quota.Capacity)
		requireLimitReached(t, admitOne(t, w.alpha, work("refused-again", 1)), "quota")

		// Reaching capacity is recorded nowhere: no measure counts it.
		schema, err := invoke[*billing.MetricsSchema](t.Context(), w.alpha, "GetMetricsSchema")
		require.NoError(t, err)
		for _, m := range schema.Measures {
			require.NotEqual(t, "limits_reached", m.Name)
		}
		for _, d := range schema.Dimensions {
			require.NotEqual(t, "limit", d.Name)
		}
		_, err = invoke[*billing.MetricsResult](t.Context(), w.alpha, "QueryMetrics", billing.QueryMetricsParams{Measures: []string{"limits_reached"}, Range: &billing.MetricsRange{Last: "30d"}})
		require.Equal(t, "unknown_measure", metricRefusals(t, err)["measures[0]"]["code"])
	})

	t.Run("OR-J23-S17/a-delegated-invoker-is-refused-and-takes-nothing", func(t *testing.T) {
		w := newWorld(t)
		applyLimits(t, w.alpha, unitPlan)
		customer := billing.CustomerID(uuid.New())
		grantLimitProduct(t, w.alpha, customer, "plan", 24)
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
		quota := customerLimit(t, w.alpha, customer, "quota")
		require.Nil(t, quota.WindowStartsAt, "a refused request opens no window")
		require.Zero(t, quota.Held)
		own := admitOne(t, w.alpha, work("own"))
		require.True(t, own.Allowed(), "the customer's own credential is admitted")
	})

	t.Run("OR-J23-S18/invokers-share-the-customers-tier-allowance", func(t *testing.T) {
		w := newWorld(t, goldTrust)
		meterForCapture(t, w)
		setGoldSpendLimits(t, w)
		customer := billing.CustomerID(uuid.New())
		fund(t, w.alpha, customer, "funded", 10_000)
		key := func(p billing.AdmitParams, invoker string) billing.AdmitParams {
			p.Invoker = invoker
			return p
		}
		require.True(t, admitOne(t, w.alpha, key(walletReservation(customer, "key-one", 600), "apiKey:one")).Allowed())
		requireLimitReached(t, admitOne(t, w.alpha, key(walletReservation(customer, "key-two", 600), "apiKey:two")), "free-month")
		require.True(t, admitOne(t, w.alpha, key(walletReservation(customer, "key-two-small", 400), "apiKey:two")).Allowed())
		// Open tickets hold their windows. No charge is posted before capture.
		walletBalance(t, w.alpha, customer, 10_000, 0, 10_000)
	})

	t.Run("OR-J23-S33/rated-spend-from-usd-and-eur-shares-one-metered-limit", func(t *testing.T) {
		w := newWorld(t, goldTrust, func(w *world) {
			w.deps.FXTransport = fixedFX(t, map[[2]string]float64{{"eur", "usd"}: 1.25, {"usd", "eur"}: 0.8})
		})
		setTierSpendLimit(t, w.alpha, "hourly", "free", "USD", 100_000_000, catalog.LimitReset{Kind: catalog.ResetRolling, WindowSeconds: 3600})
		_, price := walletMeter(t, w.alpha, 10_000_000)
		price.Currency = "EUR"
		_, err := setMeterAndPrice(t.Context(), w.alpha, "euro-compute",
			billing.SetMeterParams{EventType: "euro-compute", ValueProperty: "units", Aggregation: catalog.AggregationSum}, price)
		require.NoError(t, err)
		customer := billing.CustomerID(uuid.New())
		fund(t, w.alpha, customer, "funded", 300_000_000)
		_, err = w.alpha.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{
			CustomerID: customer, Currency: "EUR", Amount: 300_000_000, Source: "critical", SourceID: "funded-eur",
		}})
		require.NoError(t, err)
		setCustomerTier(t, w, customer, "EUR", "gold")
		for tier, capacity := range map[string]int64{"free": 10, "gold": 20} {
			_, err := invoke[*billing.Limit](t.Context(), w.alpha, "SetLimit", "requests-"+tier, billing.SetLimitParams{
				Meter: "euro-compute", Unit: "requests", Capacity: capacity,
				Reset: catalog.LimitReset{Kind: catalog.ResetRolling, WindowSeconds: 3600},
			})
			require.NoError(t, err)
			grantTierKeys(t, w.alpha, tier, "requests-"+tier)
		}
		euro := walletInput(customer, "euro", 4)
		euro.Currency, euro.EventType = "EUR", "euro-compute"
		settleUsage(t, w.alpha, newStream(), walletInput(customer, "dollar", 5), euro)
		require.EqualValues(t, 100_000_000, customerLimit(t, w.alpha, customer, "hourly").Used,
			"50 USD and 40 EUR at 1.25 settle in the USD tier's limit")
		// The EUR tier's grant counts the request; both tiers' limits on the
		// meter and window count it alike, and the larger is the line.
		require.EqualValues(t, 4, customerLimit(t, w.alpha, customer, "requests-gold").Used)
		require.NotContains(t, limitKeys(mustLimits(t, w.alpha, customer)), "requests-free")
		more := walletReservation(customer, "over", 1)
		requireLimitReached(t, admitOne(t, w.alpha, more), "hourly")
		more.Currency = "EUR"
		requireLimitReached(t, admitOne(t, w.alpha, more), "hourly")
	})

	t.Run("OR-J23-S75/rated-spend-counts-what-usage-cost-in-every-reset-to-the-instant", func(t *testing.T) {
		t.Run("a-fixed-window-tiled-from-the-epoch-counts-its-priced-usage-and-a-first-use-window-is-refused", func(t *testing.T) {
			w := newWorld(t)
			setTierSpendLimit(t, w.alpha, "hour", "free", "USD", 500, catalog.LimitReset{Kind: catalog.ResetFixed, WindowSeconds: 3600, Anchor: catalog.AnchorSubscription})
			walletMeter(t, w.alpha, 100)
			customer, _ := fundedCustomer(t, w)
			settleUsage(t, w.alpha, newStream(), walletInput(customer, "in-the-hour", 5))
			hour := customerLimit(t, w.alpha, customer, "hour")
			require.EqualValues(t, 500, hour.Used)
			epoch := time.Unix(0, 0).UTC()
			same(t, ptr(epoch.Add(w.clock.Now().Sub(epoch)/time.Hour*time.Hour)), hour.WindowStartsAt)
			requireLimitReached(t, admitOne(t, w.alpha, reservation(customer, "over", 100)), "hour")
			// Rated spend keeps no window start of its own: no session or
			// first-use window.
			for _, reset := range []catalog.LimitReset{{Kind: catalog.ResetSession, WindowSeconds: 3600}, {Kind: catalog.ResetFixed, WindowSeconds: 3600, Anchor: catalog.AnchorFirstUse}} {
				_, err := invoke[*billing.Limit](t.Context(), w.alpha, "SetLimit", "session", billing.SetLimitParams{Meter: catalog.RatedSpendMeter, Unit: "USD", Capacity: 500, Reset: reset})
				requireCode(t, err, billing.CodeInvalidParam)
			}
		})
		t.Run("a-rate-limit-drains-as-time-passes", func(t *testing.T) {
			w := newWorld(t)
			setTierSpendLimit(t, w.alpha, "rate", "free", "USD", 600, catalog.LimitReset{Kind: catalog.ResetRate, WindowSeconds: 3600})
			walletMeter(t, w.alpha, 100)
			customer, _ := fundedCustomer(t, w)
			settleUsage(t, w.alpha, newStream(), walletInput(customer, "at-the-rate", 6))
			require.EqualValues(t, 600, customerLimit(t, w.alpha, customer, "rate").Used)
			// Half a window on, about half has drained.
			w.clock.Advance(30 * time.Minute)
			used := customerLimit(t, w.alpha, customer, "rate").Used
			require.Greater(t, used, int64(250))
			require.Less(t, used, int64(350))
		})
		t.Run("a-five-minute-rolling-window-forgets-what-left-it-within-a-quarter-hour", func(t *testing.T) {
			w := newWorld(t)
			quarter := w.clock.Now().UTC().Truncate(15 * time.Minute).Add(15 * time.Minute)
			w.clock.advanceTo(quarter.Add(time.Minute))
			setTierSpendLimit(t, w.alpha, "rolling", "free", "USD", 500, catalog.LimitReset{Kind: catalog.ResetRolling, WindowSeconds: 300})
			walletMeter(t, w.alpha, 100)
			customer, _ := fundedCustomer(t, w)
			settleUsage(t, w.alpha, newStream(), walletInput(customer, "in-the-window", 5))
			require.EqualValues(t, 500, customerLimit(t, w.alpha, customer, "rolling").Used)
			w.clock.advanceTo(quarter.Add(8 * time.Minute))
			require.Zero(t, customerLimit(t, w.alpha, customer, "rolling").Used, "the usage left the window, within its quarter hour")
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
		setTierSpendLimit(t, a.alpha, "hourly", "free", "USD", 15_000_000, catalog.LimitReset{Kind: catalog.ResetRolling, WindowSeconds: 3600})
		view := func() (*billing.LimitSet, billing.ViewLimit) {
			t.Helper()
			out := syncUsage(t, a.alpha, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{computeView(customer)}})
			set := out.LimitSets[0]
			require.Nil(t, set.Refusal)
			require.Contains(t, set.Limits, "hourly")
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
		settleUsage(t, a.alpha, newStream(), failed)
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
			Holds: []billing.UsageHold{{CustomerID: customer, Limit: window.Limit, Unit: window.Unit, Amount: 20_000_000}}})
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
