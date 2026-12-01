//go:build integration

package critical_test

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/modules/limits"
	"github.com/stretchr/testify/require"
)

// tokenPlan has session and weekly allowances for one token meter.
const tokenPlan = `schema_version: 1
meters:
  input-tokens: {event_type: chat, value_property: input_tokens, aggregation: sum, group_by: {model: model}}
limits:
  five_hour:
    product: pro
    capacity: '1000'
    meter: input-tokens
    unit: usage_units
    reset: {kind: session, window_seconds: 18000}
    overrun: admit_while_positive
  weekly:
    product: pro
    capacity: '1500'
    meter: input-tokens
    unit: usage_units
    reset: {kind: fixed, window_seconds: 604800, anchor: first_use}
    overrun: admit_while_positive
products:
  pro: {display_name: Pro}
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
    product: plan
    capacity: '100'
    meter: work
    unit: units
    reset: {kind: fixed, window_seconds: 86400, anchor: first_use}
products:
  plan: {display_name: Plan}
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
  input-tokens: {event_type: chat, value_property: input_tokens, aggregation: sum, group_by: {model: model}}
  output-tokens: {event_type: chat, value_property: output_tokens, aggregation: sum, group_by: {model: model}}
limits:
  tokens:
    product: pro
    capacity: '100'
    meter: input-tokens
    unit: usage_units
    reset: {kind: lifetime}
products:
  pro: {display_name: Pro}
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
// it. An admitted request's limit windows are reported in flight before
// admitOne returns; the balance never is.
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
		inFlightReported()
	}
	return decided{g, ticket}
}

// capture captures the request's usage and returns once it settled.
func (d decided) capture(t *testing.T, u billing.CaptureUsage) {
	t.Helper()
	require.NoError(t, d.Capture(t.Context(), u))
	gateFlush(t, d.g)
}

// release gives the request's take back and returns once it is no longer
// reported in flight.
func (d decided) release(t *testing.T) {
	t.Helper()
	require.NoError(t, d.Release(t.Context()))
	inFlightReported()
}

// inFlightReported waits for an active gate's report to catch up: it reports a
// ticket once a sync has passed it, and it syncs every interval.
func inFlightReported() { time.Sleep(2*limits.SyncInterval + 500*time.Millisecond) }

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

func limitsReached(t *testing.T, client *openrails.Client, from, to time.Time) int64 {
	t.Helper()
	result, err := client.QueryMetrics(t.Context(), billing.QueryMetricsParams{Measures: []string{"limits_reached"},
		Range: &billing.MetricsRange{From: from.Format(time.RFC3339), To: to.Format(time.RFC3339)}})
	require.NoError(t, err)
	var total int64
	for _, row := range result.Rows {
		var n int64
		_, err := fmt.Sscan(fmt.Sprint(row[len(row)-1]), &n)
		require.NoError(t, err)
		total += n
	}
	return total
}

func spendCap(windows ...billing.BudgetWindow) func(*world) {
	return func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		m.BillingPolicies = []billing.BillingPolicy{{Name: "capped", SpendWindows: windows}}
		m.BillingPolicyBindings = []billing.BillingPolicyBinding{{PolicyName: "capped"}}
		setCfgMerchant(&w.cfg, "alpha", m)
	}
}

func fund(t *testing.T, client *openrails.Client, customer billing.CustomerID, id string, amount int64) {
	t.Helper()
	_, err := client.CreateCreditGrants(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: "USD", Amount: amount, Source: "critical", SourceID: id}})
	require.NoError(t, err)
}

func TestLimitDecisions(t *testing.T) {
	t.Run("OR-J23-S52/totals-past-int64-saturate-and-never-free-a-limit-or-fail-a-view", func(t *testing.T) {
		w := newWorld(t)
		applyLimits(t, w.alpha, unitPlan)
		customer := billing.CustomerID(uuid.New())
		grantLimitProduct(t, w.alpha, customer, "plan", 24)
		const most = int64(math.MaxInt64)
		// Two live leases each report the most a line holds in flight: their
		// total saturates, and a view of the customer still answers.
		for range 2 {
			syncLease(t, w.alpha, billing.SyncLeasesParams{LeaseID: newLease(), InFlight: []billing.InFlight{{CustomerID: customer, Limit: "quota", Unit: "units", Amount: most}}})
		}
		out := syncLease(t, w.alpha, billing.SyncLeasesParams{LeaseID: newLease(), Views: []billing.ViewParams{workView(customer)}})
		require.LessOrEqual(t, lineOf(t, viewOf(t, out, customer), "quota").Remaining, int64(0), "what is in flight fills the limit")

		// A lifetime limit's units of two pricing periods, whose sum passes
		// int64, read as the most, never as room.
		l := newWorld(t)
		applyLimits(t, l.alpha, strings.Replace(unitPlan, "reset: {kind: fixed, window_seconds: 86400, anchor: first_use}", "reset: {kind: lifetime}", 1))
		other := billing.CustomerID(uuid.New())
		grantLimitProduct(t, l.alpha, other, "plan", 24*90)
		work := func(id string, units int64) billing.LeaseUsage {
			return billing.LeaseUsage{CustomerID: other, Invoker: other.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD",
				EventType: "work", Dimensions: map[string]int64{"units": units}, Amount: ptr(int64(0)), Source: "critical", SourceID: id}
		}
		settleUsage(t, l.alpha, newLease(), numbered(1, work("most", most))...)
		l.clock.Advance(32 * 24 * time.Hour)
		settleUsage(t, l.alpha, newLease(), numbered(1, work("next-month", 1))...)
		page, err := l.alpha.ListCustomerLimits(t.Context(), billing.CustomerLimitListParams{CustomerID: other})
		require.NoError(t, err)
		var quota *billing.CustomerLimit
		for i := range page.Items {
			if page.Items[i].Limit == "quota" {
				quota = &page.Items[i]
			}
		}
		require.NotNil(t, quota)
		require.Equal(t, most, quota.Used, "the sum saturates")
		require.Negative(t, quota.Remaining)
		requireLimitReached(t, admitOne(t, l.alpha, usageAdmission(other, "after", "work", map[string]int64{"units": 1}, nil)), "quota")
	})
	t.Run("OR-J23-S53/a-window-reads-the-same-units-however-often-the-store-has-run-the-read", func(t *testing.T) {
		w := newWorld(t)
		applyLimits(t, w.alpha, tokenPlan)
		customer := billing.CustomerID(uuid.New())
		grantLimitProduct(t, w.alpha, customer, "pro", 24*30)
		first := admitOne(t, w.alpha, chatAdmission(customer, "first", "large", 500))
		require.True(t, first.Allowed())
		first.capture(t, chatUsage("large", 500))
		// ClickHouse compiles an expression from its fourth run: the reads
		// after that count the same units.
		for range 5 {
			five := customerLimit(t, w.alpha, customer, "five_hour")
			require.EqualValues(t, 500, five.Used)
			require.EqualValues(t, 500, five.Remaining)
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
		declared, err := w.alpha.GetLimit(t.Context(), "tokens")
		require.NoError(t, err)
		require.Equal(t, ptr("input-tokens"), declared.Meter)
		customer := billing.CustomerID(uuid.New())
		grantLimitProduct(t, w.alpha, customer, "pro", 48)
		g := newGate(t, w.alpha, openrails.GateDeps{})
		request := func(id string, input, output int64) billing.AdmitParams {
			p := usageAdmission(customer, id, "chat", map[string]int64{"input_tokens": input, "output_tokens": output}, nil)
			p.Usage.Amount = ptr(int64(0))
			return p
		}
		first := gateAdmit(t, g, request("first", 60, 1000))
		require.NoError(t, first.Capture(t.Context(), billing.CaptureUsage{Dimensions: map[string]int64{"input_tokens": 60, "output_tokens": 1000}}))
		gateFlush(t, g)
		line := customerLimit(t, w.alpha, customer, "tokens")
		require.EqualValues(t, 60, line.Used)
		require.EqualValues(t, 40, line.Remaining)
		refused, err := g.Admit(t.Context(), request("too-many", 41, 0))
		require.NoError(t, err)
		require.False(t, refused.Allowed())
		require.Equal(t, billing.DenyLimitReached, refused.Refusal().DenyCode)
		second := gateAdmit(t, g, request("exact", 40, 500))
		require.NoError(t, second.Capture(t.Context(), billing.CaptureUsage{Dimensions: map[string]int64{"input_tokens": 40, "output_tokens": 500}}))
		gateFlush(t, g)
		require.EqualValues(t, 100, customerLimit(t, w.alpha, customer, "tokens").Used)
	})

	t.Run("OR-J23-S14/a-request-past-the-balance-or-a-monthly-spend-cap-takes-from-neither", func(t *testing.T) {
		w := newWorld(t, spendCap(billing.BudgetWindow{Key: "monthly", WindowSeconds: 30 * 24 * 3600, Limit: 5000, Currency: "USD"}))
		meterForCapture(t, w)
		customer := billing.CustomerID(uuid.New())
		fund(t, w.alpha, customer, "funded", 8000)

		// An open ticket holds nothing of the balance on the server: its
		// usage counts once it settles. The spend window counts it in flight.
		a := admitOne(t, w.alpha, reservation(customer, "a", 4000))
		require.True(t, a.Allowed())
		balance(t, w.alpha, customer, 8000, 0, 8000)
		line := customerLimit(t, w.alpha, customer, "balance")
		require.Equal(t, "USD", line.Unit)
		require.Equal(t, billing.CustomerLimit{CustomerID: customer, Limit: "balance", Unit: "USD", Capacity: 8000, Held: 0, Remaining: 8000}, line,
			"balance is a limit: the prepaid balance, its pending usage and what remains")

		refusal := requireDenied(t, admitOne(t, w.alpha, reservation(customer, "b", 2000)), billing.DenyBudgetExceeded)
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
		requireDenied(t, admitOne(t, w.alpha, reservation(customer, "d", 1500)), billing.DenyBudgetExceeded)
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
		requireDenied(t, admitOne(t, w.alpha, reservation(thin, "q", 1)), billing.DenyBudgetExceeded)
		balance(t, w.alpha, thin, 6000, 0, 6000)
	})

	t.Run("OR-J23-S16/an-overrun-settles-past-capacity-and-records-reached-once", func(t *testing.T) {
		w := newWorld(t)
		applyLimits(t, w.alpha, unitPlan)
		customer := billing.CustomerID(uuid.New())
		grantLimitProduct(t, w.alpha, customer, "plan", 24)
		began := w.clock.Now()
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
		require.Zero(t, limitsReached(t, w.alpha, began.Add(-time.Hour), began.Add(time.Hour)), "60 of 100 in flight is short of capacity")
		estimate.capture(t, units(130))
		quota := customerLimit(t, w.alpha, customer, "quota")
		require.EqualValues(t, 130, quota.Used, "usage above its estimate settles in full")
		require.EqualValues(t, -30, quota.Remaining)
		require.EqualValues(t, 1, limitsReached(t, w.alpha, began.Add(-time.Hour), began.Add(time.Hour)))
		requireLimitReached(t, admitOne(t, w.alpha, work("refused", 1)), "quota")

		// A refill makes room again; a second overrun records nothing new.
		_, err := w.alpha.AdjustCustomerLimit(t.Context(), customer, billing.AdjustCustomerLimitParams{Limit: "quota", Amount: 50, SourceID: "refill"})
		require.NoError(t, err)
		refilled := admitOne(t, w.alpha, work("after-refill", 10))
		require.True(t, refilled.Allowed())
		refilled.capture(t, units(40))
		quota = customerLimit(t, w.alpha, customer, "quota")
		require.EqualValues(t, 170, quota.Used)
		require.EqualValues(t, 150, quota.Capacity)
		requireLimitReached(t, admitOne(t, w.alpha, work("refused-again", 1)), "quota")
		require.EqualValues(t, 1, limitsReached(t, w.alpha, began.Add(-time.Hour), began.Add(time.Hour)), "a window records reaching capacity once")
	})

	t.Run("OR-J23-S17/a-delegated-invoker-is-refused-and-takes-nothing", func(t *testing.T) {
		w := newWorld(t)
		applyLimits(t, w.alpha, unitPlan)
		customer := billing.CustomerID(uuid.New())
		grantLimitProduct(t, w.alpha, customer, "plan", 24)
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
		quota := customerLimit(t, w.alpha, customer, "quota")
		require.Nil(t, quota.WindowStartsAt, "a refused request opens no window")
		require.Zero(t, quota.Held)
		own := admitOne(t, w.alpha, work("own"))
		require.True(t, own.Allowed(), "the customer's own credential is admitted")
	})

	t.Run("OR-J23-S18/invokers-with-one-limit-set-share-windows-another-trust-level-has-its-own", func(t *testing.T) {
		w := newWorld(t, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.BillingPolicies = []billing.BillingPolicy{
				{Name: "free", SpendWindows: []billing.BudgetWindow{{Key: "free-month", WindowSeconds: 30 * 24 * 3600, Limit: 1000, Currency: "USD"}}},
				{Name: "gold", SpendWindows: []billing.BudgetWindow{{Key: "gold-month", WindowSeconds: 30 * 24 * 3600, Limit: 5000, Currency: "USD"}}},
			}
			m.BillingPolicyBindings = []billing.BillingPolicyBinding{{PolicyName: "free"}, {PolicyName: "gold", Tier: "gold"}}
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		meterForCapture(t, w)
		customer := billing.CustomerID(uuid.New())
		fund(t, w.alpha, customer, "funded", 10_000)
		key := func(p billing.AdmitParams, invoker, trust string) billing.AdmitParams {
			p.Invoker, p.TrustLevel = invoker, trust
			return p
		}
		require.True(t, admitOne(t, w.alpha, key(reservation(customer, "key-one", 600), "apiKey:one", "")).Allowed())
		requireDenied(t, admitOne(t, w.alpha, key(reservation(customer, "key-two", 600), "apiKey:two", "")), billing.DenyBudgetExceeded)
		require.True(t, admitOne(t, w.alpha, key(reservation(customer, "key-two-small", 400), "apiKey:two", "")).Allowed(),
			"two keys with the same limits share one window")
		require.True(t, admitOne(t, w.alpha, key(reservation(customer, "gold-key", 600), "apiKey:three", "gold")).Allowed(),
			"another trust level is decided against its own window")
		// Open tickets hold their windows, never the balance on the server.
		balance(t, w.alpha, customer, 10_000, 0, 10_000)
	})

	t.Run("OR-J23-S33/a-spend-window-that-names-no-currency-is-in-its-policys-currency", func(t *testing.T) {
		// ¥100 an hour; at the fixture's rate of 1, $100 of USD requests.
		w := newWorld(t, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.BillingPolicies = []billing.BillingPolicy{{Name: "yen", PolicyCurrency: "JPY",
				SpendWindows: []billing.BudgetWindow{{Key: "hourly", WindowSeconds: 3600, Limit: 1_000_000}}}}
			m.BillingPolicyBindings = []billing.BillingPolicyBinding{{PolicyName: "yen"}}
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		customer := billing.CustomerID(uuid.New())
		fund(t, w.alpha, customer, "funded", 300_000_000)
		require.True(t, admitOne(t, w.alpha, reservation(customer, "within", 60_000_000)).Allowed(), "$60 is within ¥100, not past 1,000,000 USD units")
		requireDenied(t, admitOne(t, w.alpha, reservation(customer, "past", 50_000_000)), billing.DenyBudgetExceeded)
		balance(t, w.alpha, customer, 300_000_000, 0, 300_000_000)
	})

	t.Run("OR-J23-S42/one-policy-caps-what-is-owed-and-spend-per-window-and-a-customers-own-limit-overrides-its-cap", func(t *testing.T) {
		// The terms give $30 of credit; the policy caps what is owed at $20
		// and spend at $15 an hour. A gate refuses on the set's balance code
		// once the line is gone, and with budget_exceeded once the window is:
		// both are read from its view.
		a, _, customer := usageBillingWorld(t, false, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.BillingPolicies = []billing.BillingPolicy{{Name: "team", OutstandingCapAmount: 20_000_000,
				SpendWindows:    []billing.BudgetWindow{{Key: "hourly", WindowSeconds: 3600, Limit: 15_000_000, Currency: "USD"}},
				BadSpendWindows: []billing.BudgetWindow{{Key: "grace", WindowSeconds: 3600, Limit: 1, Currency: "USD"}}}}
			m.BillingPolicyBindings = []billing.BillingPolicyBinding{{PolicyName: "team"}}
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		view := func() (*billing.LimitSet, billing.ViewLimit) {
			t.Helper()
			out := syncLease(t, a.alpha, billing.SyncLeasesParams{LeaseID: newLease(), Views: []billing.ViewParams{computeView(customer)}})
			set := out.LimitSets[0]
			require.Nil(t, set.Refusal)
			for _, key := range set.Limits {
				if strings.HasPrefix(key, limits.SpendKeyPrefix) {
					return set, lineOf(t, viewOf(t, out, customer), key)
				}
			}
			require.FailNow(t, "the policy's spend window is in the set", "%v", set.Limits)
			return nil, billing.ViewLimit{}
		}
		set, window := view()
		require.EqualValues(t, 20_000_000, set.CreditLine, "the policy's cap, not the terms' line")
		require.Equal(t, billing.DenyInsufficientCredit, set.BalanceDenyCode)
		require.EqualValues(t, 15_000_000, window.Remaining)

		// $20 owed takes the whole line: a failure past its grace is owed at
		// once.
		failed := usageInput(customer, "owed", 0)
		failed.Outcome, failed.Amount = billing.UsageFailed, ptr(int64(20_000_001))
		settleUsage(t, a.alpha, newLease(), numbered(1, failed)...)
		require.EqualValues(t, 20_000_000, owed(t, a.alpha, customer))
		set, _ = view()
		require.Zero(t, set.CreditLine)
		require.Equal(t, billing.DenyOutstandingCapReached, set.BalanceDenyCode)

		// The customer's own $40 overrides the cap.
		_, err := a.alpha.UpdateCustomer(t.Context(), customer, billing.UpdateCustomerParams{CreditLimits: []billing.CreditLimit{{Currency: "USD", Amount: 40_000_000}}})
		require.NoError(t, err)
		set, window = view()
		require.EqualValues(t, 20_000_000, set.CreditLine, "$40 less the $20 owed")
		require.Equal(t, billing.DenyInsufficientCredit, set.BalanceDenyCode)

		// Another gate's $20 of open requests fills the window while the line
		// has room.
		syncLease(t, a.alpha, billing.SyncLeasesParams{LeaseID: newLease(),
			InFlight: []billing.InFlight{{CustomerID: customer, Limit: window.Limit, Unit: window.Unit, Amount: 20_000_000}}})
		set, window = view()
		require.EqualValues(t, 20_000_000, window.Held)
		require.LessOrEqual(t, window.Remaining, int64(0), "the window refuses")
		require.EqualValues(t, 20_000_000, set.CreditLine)
	})
}
