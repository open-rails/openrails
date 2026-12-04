//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/open-rails/openrails/internal/modules/usagestreams"
	"github.com/open-rails/openrails/internal/retention"
	"github.com/stretchr/testify/require"
)

// crossingQuota counts work units toward a daily quota that admits the
// request that crosses it.
const crossingQuota = `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
entitlements:
  quota:
    issue_after_reset: {amount: '10'}
    meter: work
    unit: units
    usage_period: {kind: fixed, window_seconds: 86400, anchor: first_use}
    overrun: admit_while_positive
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

// burstSession counts work units toward a twenty-second session.
const burstSession = `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
entitlements:
  burst:
    issue_after_reset: {amount: '100'}
    meter: work
    unit: units
    usage_period: {kind: session, window_seconds: 20}
products:
  plan: {display_name: Plan, entitlements: [burst]}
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

// minuteQuota counts work units toward one-minute windows on the epoch's
// tiles: every customer's window closes at the same instant.
const minuteQuota = `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
entitlements:
  minute:
    issue_after_reset: {amount: '0'}
    meter: work
    unit: units
    usage_period: {kind: fixed, window_seconds: 60, anchor: subscription}
products:
  metered:
    entitlements: [minute]
    display_name: Metered
    prices:
      work:
        kind: metered
        currency: USD
        metered:
          meter: work
          pricing: {model: dynamic}
`

// lapsePlan meters work for a metered entitlement of several kinds, each on
// a meter of its own (on one meter only the largest would apply): a daily
// first-use quota, a week tiled from the epoch, an hour's session and a
// lifetime allowance; and a rolling hour, a rate allowance.
const lapsePlan = `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
  work-week: {event_type: work, value_property: units, aggregation: sum}
  work-visit: {event_type: work, value_property: units, aggregation: sum}
  work-ever: {event_type: work, value_property: units, aggregation: sum}
entitlements:
  quota:
    issue_after_reset: {amount: '100'}
    meter: work
    unit: units
    usage_period: {kind: fixed, window_seconds: 86400, anchor: first_use}
  weekly:
    issue_after_reset: {amount: '500'}
    meter: work-week
    unit: units
    usage_period: {kind: fixed, window_seconds: 604800, anchor: subscription}
  recent:
    issue_after_reset: {amount: '100'}
    meter: work
    unit: units
    usage_period: {kind: rolling, window_seconds: 3600}
  visit:
    issue_after_reset: {amount: '100'}
    meter: work-visit
    unit: units
    usage_period: {kind: session, window_seconds: 3600}
  ever:
    issue_after_reset: {amount: '1000'}
    meter: work-ever
    unit: units
    usage_period: {kind: lifetime}
products:
  plan: {display_name: Plan, entitlements: [quota, weekly, recent, visit, ever]}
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

// everyKindPlan meters work for an allowance of every reset kind: each metered
// entitlement on a meter of its own, the rate allowances on work.
const everyKindPlan = `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
  work-quota: {event_type: work, value_property: units, aggregation: sum}
  work-tiles: {event_type: work, value_property: units, aggregation: sum}
  work-visit: {event_type: work, value_property: units, aggregation: sum}
  work-period: {event_type: work, value_property: units, aggregation: sum}
  work-ever: {event_type: work, value_property: units, aggregation: sum}
  work-week: {event_type: work, value_property: units, aggregation: sum}
  work-month: {event_type: work, value_property: units, aggregation: sum}
entitlements:
  quota: {issue_after_reset: {amount: '100'}, meter: work-quota, unit: units, usage_period: {kind: fixed, window_seconds: 3600, anchor: first_use}}
  tiles: {issue_after_reset: {amount: '100'}, meter: work-tiles, unit: units, usage_period: {kind: fixed, window_seconds: 604800, anchor: subscription}}
  visit: {issue_after_reset: {amount: '100'}, meter: work-visit, unit: units, usage_period: {kind: session, window_seconds: 3600}}
  recent: {issue_after_reset: {amount: '100'}, meter: work, unit: units, usage_period: {kind: rolling, window_seconds: 3600}}
  pace: {issue_after_reset: {amount: '600'}, meter: work, unit: units, usage_period: {kind: rate, window_seconds: 600}}
  period: {issue_after_reset: {amount: '100'}, meter: work-period, unit: units, usage_period: {kind: billing_period}}
  ever: {issue_after_reset: {amount: '100'}, meter: work-ever, unit: units, usage_period: {kind: lifetime}}
  week: {issue_after_reset: {amount: '100'}, meter: work-week, unit: units, usage_period: {kind: week}}
  month: {issue_after_reset: {amount: '100'}, meter: work-month, unit: units, usage_period: {kind: month}}
products:
  plan: {display_name: Plan, entitlements: [quota, tiles, visit, recent, pace, period, ever, week, month]}
`

// nextWeekday is noon of the next given weekday after the clock's day.
func nextWeekday(w *world, day time.Weekday) time.Time {
	today := w.clock.Now().UTC().Truncate(24 * time.Hour)
	ahead := (int(day) - int(today.Weekday()) + 7) % 7
	if ahead == 0 {
		ahead = 7
	}
	return today.AddDate(0, 0, ahead).Add(12 * time.Hour)
}

// storedBalance is an allowance balance as stored: the allowance that last
// refilled it, what it held then less what was taken, and its window's start.
type storedBalance struct {
	Key        string
	Balance    int64
	RefilledAt time.Time
}

// storedBalances are alpha's customer's stored allowance balances by meter.
func storedBalances(t *testing.T, w *world, customer billing.CustomerID) map[string]storedBalance {
	t.Helper()
	return storedBalancesOf(t, w, w.alpha.MerchantID(), customer)
}

// storedBalancesOf are a merchant's customer's stored allowance balances by
// meter.
func storedBalancesOf(t *testing.T, w *world, merchant billing.MerchantID, customer billing.CustomerID) map[string]storedBalance {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), "SELECT meter_key, allowance_key, balance, refilled_at FROM "+booksTable(w, "allowance_balances")+
		" WHERE merchant_id = $1 AND customer_id = $2 ORDER BY meter_key", merchant.UUID(), customer.UUID())
	require.NoError(t, err)
	defer rows.Close()
	out := map[string]storedBalance{}
	for rows.Next() {
		var meter string
		var b storedBalance
		require.NoError(t, rows.Scan(&meter, &b.Key, &b.Balance, &b.RefilledAt))
		b.RefilledAt = b.RefilledAt.UTC()
		out[meter] = b
	}
	require.NoError(t, rows.Err())
	return out
}

// goldTrust defines the named tier a fixture can give a customer.
func goldTrust(w *world) {
	m := cfgMerchant(w.cfg, "alpha")
	m.BillingPolicies = []billing.BillingPolicy{{Name: "free"}, {Name: "gold"}}
	m.BillingPolicyBindings = []billing.BillingPolicyBinding{{PolicyName: "free"}, {PolicyName: "gold", Tier: "gold"}}
	setCfgMerchant(&w.cfg, "alpha", m)
}

func setGoldSpendAllowances(t *testing.T, w *world) {
	t.Helper()
	month := catalog.UsagePeriod{Kind: catalog.PeriodMonth}
	setTierSpendAllowance(t, w.alpha, "free-month", "free", "USD", 1000, month)
	setTierSpendAllowance(t, w.alpha, "gold-month", "gold", "USD", 5000, month)
}

func setCustomerTier(t *testing.T, w *world, customer billing.CustomerID, currency catalog.Currency, tier string) {
	t.Helper()
	_, err := w.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{TrustLevels: []billing.TrustLevel{{Currency: currency, TrustLevel: tier}}})
	require.NoError(t, err)
}

// boundOf is a pricing's highest marginal price of a meter.
func boundOf(t *testing.T, out *billing.SyncUsageResult, meter string) int64 {
	t.Helper()
	for _, p := range out.Pricing {
		for _, b := range p.PriceBounds {
			if b.Meter == meter {
				return b.UnitAmount
			}
		}
	}
	require.Failf(t, "meter not bounded", "%s: %+v", meter, out.Pricing)
	return 0
}

// workReport reports n work units for a customer.
func workReport(customer billing.CustomerID, id string, units int64) billing.UsageItem {
	return billing.UsageItem{CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD", EventType: "work",
		Dimensions: map[string]int64{"units": units}, Source: "critical", SourceID: id}
}

func TestUsageStreamVersions(t *testing.T) {
	t.Run("OR-J24-S18/a-lapsed-streams-usage-holds-count-nowhere-until-it-syncs-again", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		usageMeter(t, w.alpha, 100)
		grantQuota(t, w, customer)
		stream := newStream()
		holds := quotaHold(customer, 300)
		syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Holds: holds})
		require.EqualValues(t, 300, customerAllowance(t, w.alpha, customer, "quota").Held)

		// Past its lifetime the stream's usage holds count nowhere.
		w.clock.Advance(allowances.StreamLifetime + time.Second)
		require.Zero(t, customerAllowance(t, w.alpha, customer, "quota").Held)
		// Its next sync makes it live again.
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Holds: holds})
		require.True(t, out.Stream.ExpiresAt.After(w.clock.Now()))
		require.EqualValues(t, 300, customerAllowance(t, w.alpha, customer, "quota").Held)
		balance(t, w.alpha, customer, 1000, 0, 1000)
	})
	t.Run("OR-J24-S19/stream-ids-are-uuidv7-an-id-past-the-replay-horizon-is-not-found-and-a-usage-only-close-ends-an-earlier-stream", func(t *testing.T) {
		a := newAuthorityWorld(t)
		usageMeter(t, a.alphaRemote, 100)
		alice := billing.CustomerID(uuid.MustParse(a.alice.ID))
		fund(t, a.alphaRemote, alice, "funded", 1000)

		random := billing.UsageStreamID(uuid.New())
		_, err := invoke[*billing.SyncUsageResult](t.Context(), a.alphaRemote, "SyncUsage", billing.SyncUsageParams{StreamID: random})
		require.ErrorIs(t, err, billing.ErrInvalid)
		status, raw := a.request(t, http.MethodPost, "/v1/app/usage/sync", a.alphaKey.Secret, map[string]any{"stream_id": random.String()})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), `"code":"invalid_param"`)

		// An id minted before the replay horizon names a stream that may be
		// forgotten: its usage never posts again.
		old := streamMintedAt(a.clock.Now().Add(-retention.UsageStreams))
		_, err = invoke[*billing.SyncUsageResult](t.Context(), a.alphaRemote, "SyncUsage", billing.SyncUsageParams{StreamID: old, Usage: numbered(1, usageInput(alice, "forgotten", 1))})
		requireCode(t, err, billing.CodeUsageStreamNotFound)
		balance(t, a.alphaRemote, alice, 1000, 0, 1000)

		// A process resending an earlier stream's usage with close settles it
		// and ends the stream.
		stream := newStream()
		syncUsage(t, a.alphaRemote, billing.SyncUsageParams{StreamID: stream, Views: []billing.ViewParams{computeView(alice)}})
		a.clock.Advance(allowances.StreamLifetime + time.Second)
		closed := syncUsage(t, a.alphaRemote, billing.SyncUsageParams{StreamID: stream, Usage: numbered(1, usageInput(alice, "outbox", 1)), Close: true})
		require.EqualValues(t, 1, closed.Usage.ThroughN)
		require.Empty(t, closed.Usage.Refused)
		require.False(t, closed.Stream.ExpiresAt.After(a.clock.Now()))
		balance(t, a.alphaRemote, alice, 900, 100, 1000)
	})

	t.Run("OR-J24-S93/the-usage-sync-names-its-usage-stream-on-the-wire", func(t *testing.T) {
		a := newAuthorityWorld(t)
		usageMeter(t, a.alphaRemote, 100)
		alice := billing.CustomerID(uuid.MustParse(a.alice.ID))
		fund(t, a.alphaRemote, alice, "funded", 1000)

		stream := newStream()
		require.True(t, strings.HasPrefix(stream.String(), "ust_"), stream.String())
		status, raw := a.request(t, http.MethodPost, "/v1/app/usage/sync", a.alphaKey.Secret,
			map[string]any{"stream_id": stream.String(), "usage": numbered(1, usageInput(alice, "wire", 1))})
		require.Equal(t, http.StatusOK, status, string(raw))
		var out struct {
			Stream struct {
				ID string `json:"id"`
			} `json:"stream"`
			Usage struct {
				ThroughN int64 `json:"through_n"`
			} `json:"usage"`
		}
		require.NoError(t, json.Unmarshal(raw, &out))
		require.Equal(t, stream.String(), out.Stream.ID)
		require.EqualValues(t, 1, out.Usage.ThroughN)
		balance(t, a.alphaRemote, alice, 900, 100, 1000)

		// The lease spelling is gone: its route, its body field and its id prefix.
		status, raw = a.request(t, http.MethodPost, "/v1/app/leases/sync", a.alphaKey.Secret, map[string]any{"stream_id": newStream().String()})
		require.Equal(t, http.StatusNotFound, status, string(raw))
		status, raw = a.request(t, http.MethodPost, "/v1/app/usage/sync", a.alphaKey.Secret, map[string]any{"lease_id": newStream().String()})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		status, raw = a.request(t, http.MethodPost, "/v1/app/usage/sync", a.alphaKey.Secret, map[string]any{"stream_id": "lse_" + newStream().UUID().String()})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), `"code":"invalid_param"`)
		balance(t, a.alphaRemote, alice, 900, 100, 1000)
	})

	t.Run("OR-J24-S20/views-price-with-the-cards-in-force-and-gate-usage-settles-at-them", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		_, params := usageMeter(t, w.alpha, 100)
		stream := newStream()
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Views: []billing.ViewParams{computeView(customer)}})
		require.EqualValues(t, 100, boundOf(t, out, "compute"))

		// A price change reaches the gate with its next view; usage admitted
		// before it and settled after is priced by the cards in force.
		params.Metered.Pricing.PerUnit.UnitAmount = 300
		_, err := invoke[*billing.Price](t.Context(), w.alpha, "CreatePrice", params)
		require.NoError(t, err)
		admitted := usageInput(customer, "before-the-edit", 1)
		admitted.AdmittedAt = ptr(w.clock.Now().Add(-time.Second))
		out = syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Usage: numbered(1, admitted), Views: []billing.ViewParams{computeView(customer)}})
		require.Empty(t, out.Usage.Refused)
		require.EqualValues(t, 300, boundOf(t, out, "compute"))
		require.EqualValues(t, 700, lineOf(t, viewOf(t, out, customer), "balance").Remaining, "the view shows what the sync's own usage settled")
		balance(t, w.alpha, customer, 700, 300, 1000)
	})
	t.Run("OR-J24-S21/what-usage-leaves-owed-is-dated-before-its-periods-end", func(t *testing.T) {
		a, _, customer := usageBillingWorld(t, true)
		periodEnd := billDate(a.clock.Now())
		oneUsage(t, a.alpha, usageInput(customer, "late-in-the-day", 3))
		fleet := startFleet(t, a.world)
		// Its period's end posts it, before the usage-billing check: what it
		// leaves owed is dated at the period's last instant, so the invoice
		// of that period bills it.
		postUsageMonth(t, a.world, fleet)
		runUsageDue(t, fleet)
		invoice := oneUsageInvoice(t, a, customer)
		require.EqualValues(t, 30_000_000, invoice.Total)
		require.True(t, periodEnd.Add(-time.Microsecond).Equal(owedAccruedAt(t, a.world, invoice.ID)), "dated at its period's last instant, not at its posting")
		require.True(t, invoice.Usage.PeriodEndsAt.Equal(periodEnd), "the invoice of that period: %s", invoice.Usage.PeriodEndsAt)
	})

	t.Run("OR-J24-S22/usage-after-a-credit-lot-lapses-never-draws-it", func(t *testing.T) {
		w := newWorld(t, calendarMonths, func(w *world) { w.clock.advanceTo(w.clock.nextLocalMidnight(time.UTC).Add(12 * time.Hour)) })
		usageMeter(t, w.alpha, 100)
		customer := billing.CustomerID(uuid.New())
		expires := w.clock.Now().Add(time.Hour)
		_, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: "USD", Amount: 1000, Source: "critical", SourceID: "lapsing", ExpiresAt: &expires}})
		require.NoError(t, err)
		stream := newStream()
		settleUsage(t, w.alpha, stream, numbered(1, usageInput(customer, "while-live", 2))...)
		w.clock.Advance(2 * time.Hour)
		settleUsage(t, w.alpha, stream, numbered(2, usageInput(customer, "after-it-lapsed", 3))...)
		fleet := startFleet(t, w)
		nextMonth(w)
		postDays(t, fleet)
		b, err := invoke[*billing.Balance](t.Context(), w.alpha, "GetBalance", customer, billing.GetBalanceParams{Currency: "USD"})
		require.NoError(t, err)
		require.Zero(t, b.BalanceAmount, "the lot paid for the usage before it lapsed and expired with the rest")
		require.EqualValues(t, 300, b.OwedAmount, "usage after the lapse is owed, never drawn from the lapsed lot")
	})

	t.Run("OR-J24-S23/a-resend-of-a-refused-item-answers-it-settled-and-the-store-keeps-it-once-with-its-code", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		usageMeter(t, w.alpha, 100)
		stream := newStream()
		items := numbered(1, usageInput(billing.CustomerID{}, "bad", 1), usageInput(customer, "good", 1))
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Usage: items})
		require.EqualValues(t, 2, out.Usage.ThroughN)
		refused := refusedItem(t, out, 1)
		require.Equal(t, http.StatusBadRequest, refused.Status)
		require.Equal(t, billing.CodeInvalidParam, refused.Error.Code)
		require.Len(t, out.Usage.Refused, 1)
		balance(t, w.alpha, customer, 900, 100, 1000)

		// The stream keeps no refusals: a resend of the refused item answers
		// that it settled, refused, and charges nothing.
		for range 2 {
			again := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Usage: items})
			require.EqualValues(t, 2, again.Usage.ThroughN)
			require.Empty(t, again.Usage.Refused)
		}
		balance(t, w.alpha, customer, 900, 100, 1000)
		require.Equal(t, [][]string{{"1", "refused", "invalid_param"}, {"2", "succeeded", ""}},
			storeRows(t, w, "SELECT toString(n), toString(outcome), toString(refusal) FROM {db}.usage_events WHERE merchant_id = {m} ORDER BY n"))
	})

	t.Run("OR-J24-S24/views-answer-per-customer-and-a-host-stated-set-claims-only-money", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, unitPlan)
		usageMeter(t, w.alpha, 100)
		one, _ := fundedCustomer(t, w)
		two, _ := fundedCustomer(t, w)
		for _, c := range []billing.CustomerID{one, two} {
			grantAllowanceProduct(t, w.alpha, c, "plan", 24)
		}
		stated := billing.ViewParams{CustomerID: one, Invoker: one.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD"}
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{workView(one), workView(two), stated}})
		require.Len(t, out.Views, 2, "one view per customer and currency")
		for i, c := range []billing.CustomerID{one, two} {
			set := out.AllowanceSets[i]
			require.NotNil(t, set)
			require.Nil(t, set.Refusal)
			require.Equal(t, "balance", set.Allowances[0])
			require.Contains(t, set.Allowances, "quota")
			require.Equal(t, billing.DenyInsufficientBalance, set.BalanceDenyCode)
			require.EqualValues(t, 1000, lineOf(t, viewOf(t, out, c), "balance").Remaining)
			require.EqualValues(t, 100, lineOf(t, viewOf(t, out, c), "quota").Remaining)
		}
		require.NotContains(t, out.AllowanceSets[2].Allowances, "quota", "a host-stated request claims no named-unit allowance")
		balance(t, w.alpha, one, 1000, 0, 1000)
	})
	t.Run("OR-J24-S25/changing-the-customers-tier-keeps-metered-usage-in-the-current-month", func(t *testing.T) {
		w := newWorld(t, goldTrust)
		usageMeter(t, w.alpha, 100)
		setGoldSpendAllowances(t, w)
		customer := billing.CustomerID(uuid.New())
		fund(t, w.alpha, customer, "funded", 10_000)
		req := computeView(customer)
		req.Invoker = "apiKey:plain"
		stream := newStream()
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{
			StreamID: stream, Usage: numbered(1, usageInput(customer, "before-promotion", 3)), Views: []billing.ViewParams{req},
		})
		require.Empty(t, out.Usage.Refused)
		require.Equal(t, []string{"balance", "free-month"}, out.AllowanceSets[0].Allowances)
		require.EqualValues(t, 300, lineOf(t, viewOf(t, out, customer), "free-month").Used)

		setCustomerTier(t, w, customer, "USD", "gold")
		req.Invoker = "apiKey:gold"
		out = syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Views: []billing.ViewParams{req}})
		require.Equal(t, []string{"balance", "gold-month"}, out.AllowanceSets[0].Allowances)
		require.EqualValues(t, 300, lineOf(t, viewOf(t, out, customer), "gold-month").Used,
			"metered usage earlier in the month still counts after promotion")
	})
	t.Run("OR-J24-S26/a-view-never-opens-a-session-and-the-first-use-opens-it-at-its-admission", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, burstSession)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "plan", 24)
		stream := newStream()
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Views: []billing.ViewParams{workView(customer)}})
		line := lineOf(t, viewOf(t, out, customer), "burst")
		require.Nil(t, line.WindowStartsAt, "a view opens no session")
		require.EqualValues(t, 100, line.Remaining)
		require.Nil(t, customerAllowance(t, w.alpha, customer, "burst").WindowStartsAt)

		// The first use settles a few seconds after its admission: the session
		// opens at the admission.
		admitted := w.clock.Now().UTC().Truncate(time.Second)
		w.clock.Advance(3 * time.Second)
		first := workReport(customer, "first", 2)
		first.AdmittedAt = &admitted
		out = syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Usage: numbered(1, first), Views: []billing.ViewParams{workView(customer)}})
		require.Empty(t, out.Usage.Refused)
		line = lineOf(t, viewOf(t, out, customer), "burst")
		require.NotNil(t, line.WindowStartsAt)
		require.True(t, admitted.Equal(*line.WindowStartsAt), "opened at %s, admitted at %s", line.WindowStartsAt, admitted)
		require.EqualValues(t, 98, line.Remaining)

		// Usage admitted in it and settled after it ended counts there, and
		// opens no other.
		w.clock.Advance(20 * time.Second)
		late := workReport(customer, "late", 1)
		late.AdmittedAt = ptr(admitted.Add(10 * time.Second))
		syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Usage: numbered(2, late)})
		require.Nil(t, customerAllowance(t, w.alpha, customer, "burst").WindowStartsAt, "the session ended and none opened")
	})
	t.Run("OR-J24-S27/admit-while-positive-admits-the-crossing-request-once", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, crossingQuota)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "plan", 24)
		settleUsage(t, w.alpha, newStream(), numbered(1, workReport(customer, "most", 8))...)
		work := func(id string, units int64) billing.AdmitParams {
			p := usageAdmission(customer, id, "work", map[string]int64{"units": units}, nil)
			p.Usage.Amount = ptr(int64(0))
			return p
		}
		// Two left: the request of five crosses, and is admitted once; the
		// next finds nothing left.
		g := newGate(t, w.alpha, openrails.GateDeps{})
		crossing := gateAdmit(t, g, work("crossing", 5))
		after, err := g.Admit(t.Context(), work("after", 1))
		require.NoError(t, err)
		require.False(t, after.Allowed())
		require.Equal(t, billing.DenyAllowanceExhausted, after.Refusal().DenyCode)
		// The capture reports the admitted event type.
		require.NoError(t, crossing.Capture(t.Context(), &billing.CaptureUsage{Dimensions: map[string]int64{"units": 5}}))
		gateFlush(t, g)
		require.EqualValues(t, -3, customerAllowance(t, w.alpha, customer, "quota").Remaining, "the crossing request settles in full")
	})
	t.Run("OR-J24-S29/concurrent-syncs-on-the-same-customers-never-deadlock", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, unitPlan)
		setProductQuotaCapacity(t, w.alpha, "quota", 10)
		customers := []billing.CustomerID{billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())}
		for _, c := range customers {
			grantAllowanceProduct(t, w.alpha, c, "plan", 24)
		}
		var wg sync.WaitGroup
		errs := make(chan error, 64)
		for g := range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				stream := newStream()
				for round := range 5 {
					// Each gate settles, holds and asks for its customers in its
					// own order.
					params := billing.SyncUsageParams{StreamID: stream}
					for i := range customers {
						c := customers[(g+i+round)%len(customers)]
						params.Views = append(params.Views, workView(c))
						params.Holds = append(params.Holds, billing.UsageHold{CustomerID: c, Allowance: "quota", Unit: "units", Amount: 1})
						params.Usage = append(params.Usage, workReport(c, fmt.Sprintf("use-%d-%d-%d", g, round, i), 1))
					}
					params.Usage = numbered(int64(round*len(customers))+1, params.Usage...)
					if _, err := invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", params); err != nil {
						errs <- err
						return
					}
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err)
		}
		for _, c := range customers {
			require.EqualValues(t, 20, customerAllowance(t, w.alpha, c, "quota").Used, "every report settled once")
		}
	})
	t.Run("OR-J24-S31/a-sync-behind-a-posting-that-holds-its-account-waits-for-it-and-settles-once", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		usageMeter(t, w.alpha, 100)
		stream := newStream()
		settleUsage(t, w.alpha, stream, numbered(1, usageInput(customer, "queued", 1))...)
		balance(t, w.alpha, customer, 900, 100, 1000)

		// A posting holds the customer's queued account.
		tx, err := w.pool.Begin(t.Context())
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(context.Background()) }()
		tag, err := tx.Exec(t.Context(), "SELECT customer_id FROM "+pgx.Identifier{w.schema, "money_accounts"}.Sanitize()+" WHERE merchant_id = $1 AND customer_id = $2 FOR UPDATE",
			w.alpha.MerchantID().UUID(), customer.UUID())
		require.NoError(t, err)
		require.EqualValues(t, 1, tag.RowsAffected(), "the account is held")
		// The sync holds the queued account before the store takes its
		// usage: it waits for the posting, so the posting either sees its
		// usage or finished before it was stored.
		var out *billing.SyncUsageResult
		var syncErr error
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			out, syncErr = invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{StreamID: stream,
				Usage: numbered(2, usageInput(customer, "behind-a-posting", 1))})
		}()
		holds(t, func() bool {
			select {
			case <-finished:
				return false
			default:
			}
			return storeCount(t, w, "SELECT count() FROM {db}.usage_events WHERE merchant_id = {m}") == 1
		}, 500*time.Millisecond, 20*time.Millisecond, "the sync waits for the posting and the store has taken nothing")
		require.NoError(t, tx.Rollback(t.Context()))

		// The posting done, the sync settles, once.
		<-finished
		require.NoError(t, syncErr)
		require.EqualValues(t, 2, out.Usage.ThroughN)
		require.Empty(t, out.Usage.Refused)
		balance(t, w.alpha, customer, 800, 200, 1000)
		require.EqualValues(t, 2, storeCount(t, w, "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = {m}"))
	})

	t.Run("OR-J24-S32/different-customer-tiers-are-enforced-at-their-catalog-capacities", func(t *testing.T) {
		w := newWorld(t, goldTrust)
		usageMeter(t, w.alpha, 100)
		setGoldSpendAllowances(t, w)
		free, gold := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		fund(t, w.alpha, free, "funded", 10_000)
		fund(t, w.alpha, gold, "funded", 10_000)
		setCustomerTier(t, w, gold, "USD", "gold")

		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{computeView(free), computeView(gold)}})
		require.Equal(t, []string{"balance", "free-month"}, out.AllowanceSets[0].Allowances)
		require.Equal(t, []string{"balance", "gold-month"}, out.AllowanceSets[1].Allowances)
		require.EqualValues(t, 1000, lineOf(t, viewOf(t, out, free), "free-month").Capacity)
		require.EqualValues(t, 5000, lineOf(t, viewOf(t, out, gold), "gold-month").Capacity)

		freeWork := usageAdmission(free, "free-15", "compute", map[string]int64{"units": 15}, nil)
		requireAllowanceExhausted(t, admitOne(t, w.alpha, freeWork), "free-month")
		goldWork := usageAdmission(gold, "gold-15", "compute", map[string]int64{"units": 15}, nil)
		require.True(t, admitOne(t, w.alpha, goldWork).Allowed())
	})
	t.Run("OR-J24-S33/usage-without-a-grant-takes-from-no-balance-and-a-lapsed-grants-balances-keep-taking", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, lapsePlan)
		customer := billing.CustomerID(uuid.New())
		every := []string{"quota", "weekly", "recent", "visit", "ever"}
		// A free customer's heavy use takes from no balance and stores none:
		// buying the plan mid-week gives its whole capacity, and unpaid use
		// starts no session.
		settleUsage(t, w.alpha, newStream(), numbered(1, workReport(customer, "free", 500))...)
		require.Empty(t, storedBalances(t, w, customer), "usage without a grant stores no balance")
		grantAllowanceProduct(t, w.alpha, customer, "plan", 1)
		for _, key := range every {
			line := customerAllowance(t, w.alpha, customer, key)
			require.Zero(t, line.Used, "%s counted usage from before any grant", key)
			require.Equal(t, line.Capacity, line.Remaining, key)
		}
		require.Nil(t, customerAllowance(t, w.alpha, customer, "visit").WindowStartsAt, "unpaid use started no session")
		settleUsage(t, w.alpha, newStream(), numbered(1, workReport(customer, "granted", 10))...)
		for _, key := range every {
			require.EqualValues(t, 10, customerAllowance(t, w.alpha, customer, key).Used, "granted usage takes from %s", key)
		}
		w.clock.Advance(2 * time.Hour)
		page, err := invoke[*billing.ListPage[billing.CustomerAllowance]](t.Context(), w.alpha, "ListCustomerAllowances", billing.CustomerAllowanceListParams{CustomerID: customer})
		require.NoError(t, err)
		require.NotContains(t, allowanceKeys(page.Items), "quota", "a customer reads only the limits it is granted")
		require.NotContains(t, allowanceKeys(page.Items), "ever")
		// While the grant has lapsed nothing enforces the allowances, yet usage is
		// taken from the balances the grant stored, under the entitlement that
		// refilled them; a rate allowance counts only while held.
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{workView(customer)}})
		require.NotContains(t, out.AllowanceSets[0].Allowances, "quota", "a lapsed grant's limits bind nothing")
		settleUsage(t, w.alpha, newStream(), numbered(1, workReport(customer, "lapsed", 30))...)
		stored := storedBalances(t, w, customer)
		require.Equal(t, [2]any{"quota", int64(60)}, [2]any{stored["work"].Key, stored["work"].Balance}, "the day's balance took the lapsed use")
		require.Equal(t, [2]any{"ever", int64(960)}, [2]any{stored["work-ever"].Key, stored["work-ever"].Balance})
		grantAllowanceProduct(t, w.alpha, customer, "plan", 24)
		quota := customerAllowance(t, w.alpha, customer, "quota")
		require.EqualValues(t, 100, quota.Capacity)
		require.EqualValues(t, 40, quota.Used, "the day's balance kept taking while the grant lapsed")
		require.EqualValues(t, 40, customerAllowance(t, w.alpha, customer, "weekly").Used)
		require.EqualValues(t, 40, customerAllowance(t, w.alpha, customer, "ever").Used, "so did the lifetime balance")
		require.Zero(t, customerAllowance(t, w.alpha, customer, "recent").Used, "the granted hour left the rolling window and the lapsed use counted in none")
	})

	t.Run("OR-J24-S91/a-read-stores-nothing-and-a-use-stores-one-balance-per-metered-entitlement", func(t *testing.T) {
		w := newWorld(t)
		start := nextWeekday(w, time.Wednesday).Add(250 * time.Millisecond)
		w.clock.advanceTo(start)
		applyAllowances(t, w.alpha, everyKindPlan)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "plan", 24*30)
		// Reads compute every refill and write nothing: an idle customer has
		// no balance.
		require.Len(t, mustAllowances(t, w.alpha, customer), 9)
		require.Empty(t, storedBalances(t, w, customer), "an idle customer stores no balance")
		settleUsage(t, w.alpha, newStream(), numbered(1, workReport(customer, "first", 10))...)

		// Every kind places its window where it did: the clock, the
		// subscription (none: tiles from the epoch) or the first use.
		second := start.Truncate(time.Second)
		week := 7 * 24 * time.Hour
		epoch := time.Unix(0, 0).UTC()
		tile := epoch.Add(start.Sub(epoch) / week * week)
		monday := start.Truncate(24*time.Hour).AddDate(0, 0, -2)
		firstOfMonth := time.Date(start.Year(), start.Month(), 1, 0, 0, 0, 0, time.UTC)
		for key, want := range map[string][2]*time.Time{
			"quota":  {ptr(second), ptr(second.Add(time.Hour))},
			"visit":  {ptr(second), ptr(second.Add(time.Hour))},
			"tiles":  {ptr(tile), ptr(tile.Add(week))},
			"recent": {ptr(start.Add(-time.Hour).Truncate(time.Minute)), ptr(start.Truncate(time.Minute).Add(time.Minute + time.Hour))},
			"pace":   {nil, ptr(second.Add(10 * time.Second))},
			"week":   {ptr(monday), ptr(monday.Add(week))},
			"month":  {ptr(firstOfMonth), ptr(firstOfMonth.AddDate(0, 1, 0))},
		} {
			line := customerAllowance(t, w.alpha, customer, key)
			require.EqualValues(t, 10, line.Used, key)
			same(t, want[0], line.WindowStartsAt, key)
			same(t, want[1], line.ResetsAt, key)
		}
		ever := customerAllowance(t, w.alpha, customer, "ever")
		require.EqualValues(t, 10, ever.Used)
		require.Nil(t, ever.ResetsAt, "a lifetime allowance never refills")
		period := customerAllowance(t, w.alpha, customer, "period")
		require.EqualValues(t, 10, period.Used)
		require.False(t, period.WindowStartsAt.After(start))
		require.True(t, period.ResetsAt.After(start))
		// One balance per metered entitlement's meter, as of its window's
		// start; the rate allowances keep theirs in Redis.
		same(t, map[string]storedBalance{
			"work-quota":  {Key: "quota", Balance: 90, RefilledAt: second},
			"work-visit":  {Key: "visit", Balance: 90, RefilledAt: second},
			"work-tiles":  {Key: "tiles", Balance: 90, RefilledAt: tile},
			"work-week":   {Key: "week", Balance: 90, RefilledAt: monday},
			"work-month":  {Key: "month", Balance: 90, RefilledAt: firstOfMonth},
			"work-ever":   {Key: "ever", Balance: 90, RefilledAt: second},
			"work-period": {Key: "period", Balance: 90, RefilledAt: *period.WindowStartsAt},
		}, storedBalances(t, w, customer))

		// A staff refill fills the week and keeps its calendar window: the
		// next use takes from the refilled balance.
		w.clock.Advance(time.Second)
		reset, err := invoke[*billing.CustomerAllowance](t.Context(), w.alpha, "RefillCustomerAllowance", customer, billing.RefillCustomerAllowanceParams{Allowance: "week", SourceID: "restart-week", Reason: "support ticket"})
		require.NoError(t, err)
		same(t, ptr(monday), reset.WindowStartsAt, "a refill keeps the calendar week")
		same(t, ptr(monday.Add(week)), reset.ResetsAt)
		require.Zero(t, reset.Used)
		settleUsage(t, w.alpha, newStream(), numbered(1, workReport(customer, "after-reset", 5))...)
		require.EqualValues(t, 5, customerAllowance(t, w.alpha, customer, "week").Used)
		require.EqualValues(t, 15, customerAllowance(t, w.alpha, customer, "month").Used)

		// A first-use allowance refills at its next tile; a session opens anew.
		w.clock.advanceTo(start.Add(time.Hour))
		settleUsage(t, w.alpha, newStream(), numbered(1, workReport(customer, "next-hour", 3))...)
		for _, key := range []string{"quota", "visit"} {
			line := customerAllowance(t, w.alpha, customer, key)
			require.EqualValues(t, 3, line.Used, key)
			same(t, ptr(second.Add(time.Hour)), line.WindowStartsAt, key)
			same(t, ptr(second.Add(2*time.Hour)), line.ResetsAt, key)
		}
		stored := storedBalances(t, w, customer)
		same(t, storedBalance{Key: "quota", Balance: 97, RefilledAt: second.Add(time.Hour)}, stored["work-quota"])
		same(t, storedBalance{Key: "visit", Balance: 97, RefilledAt: second.Add(time.Hour)}, stored["work-visit"])
		same(t, storedBalance{Key: "week", Balance: 92, RefilledAt: monday}, stored["work-week"])
	})

	t.Run("OR-J24-S121/a-sync-locks-only-customers-whose-metered-entitlements-take-their-usage", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, crossingQuota)
		customer := billing.CustomerID(uuid.New())
		stream := newStream()
		settleUsage(t, w.alpha, stream, numbered(1, workReport(customer, "first", 5))...)
		// Another transaction holds the customer's lock. The customer holds
		// no plan and stores no balance: its sync waits on no lock.
		tx, err := w.pool.Begin(t.Context())
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(context.Background()) }()
		var locked uuid.UUID
		require.NoError(t, tx.QueryRow(t.Context(), "SELECT id FROM "+pgx.Identifier{w.schema, "customers"}.Sanitize()+
			" WHERE merchant_id = $1 AND id = $2 FOR NO KEY UPDATE", w.alpha.MerchantID().UUID(), customer.UUID()).Scan(&locked))
		settleUsage(t, w.alpha, stream, numbered(2, workReport(customer, "second", 5))...)
		require.Empty(t, storedBalances(t, w, customer), "no entitlement took it")
		require.NoError(t, tx.Rollback(t.Context()))

		// A customer holding the plan is locked, and its use taken.
		holder := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, holder, "plan", 24)
		settleUsage(t, w.alpha, stream, numbered(3, workReport(holder, "held", 4))...)
		require.EqualValues(t, 6, storedBalances(t, w, holder)["work"].Balance)
	})

	t.Run("OR-J24-S92/a-grant-that-lapsed-unused-takes-nothing-of-the-use-after-it", func(t *testing.T) {
		w := newWorld(t)
		start := nextWeekday(w, time.Monday)
		w.clock.advanceTo(start)
		applyAllowances(t, w.alpha, lapsePlan)
		customer := billing.CustomerID(uuid.New())
		// The customer does not use the plan in the hour it holds it.
		grantAllowanceProduct(t, w.alpha, customer, "plan", 1)

		// A minute after the grant ends nothing holds a balance for it: the
		// use counts toward no week, rolling hour or lifetime, and opens no
		// first-use window or session.
		w.clock.advanceTo(start.Add(61 * time.Minute))
		settleUsage(t, w.alpha, newStream(), numbered(1, workReport(customer, "a-minute-after", 30))...)
		require.Empty(t, storedBalances(t, w, customer))
		grantAllowanceProduct(t, w.alpha, customer, "plan", 24)
		for _, key := range []string{"weekly", "recent", "ever", "quota", "visit"} {
			require.Zero(t, customerAllowance(t, w.alpha, customer, key).Used, key)
		}
		require.Nil(t, customerAllowance(t, w.alpha, customer, "quota").WindowStartsAt)
		require.Nil(t, customerAllowance(t, w.alpha, customer, "visit").WindowStartsAt)
		require.Empty(t, storedBalances(t, w, customer), "reading the lines stored nothing")
	})

	t.Run("OR-J24-S34/a-full-sync-across-a-thousand-customers-settles-whole-at-once", func(t *testing.T) {
		w := newWorld(t)
		usageMeter(t, w.alpha, 1)
		customers := make([]billing.CustomerID, 1000)
		for i := range customers {
			customers[i] = billing.CustomerID(uuid.New())
		}
		items := make([]billing.UsageItem, billing.MaxSyncUsageItems)
		for i := range items {
			items[i] = usageInput(customers[i%len(customers)], fmt.Sprintf("backlog-%d", i), 1)
		}
		items = numbered(1, items...)
		stream := newStream()
		// The most a sync carries settles in its one transaction.
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Usage: items})
		require.Empty(t, out.Usage.Refused)
		require.EqualValues(t, len(items), out.Usage.ThroughN)
		// A resend of the whole backlog answers it as settled and charges
		// nothing again.
		out = syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Usage: items})
		require.Empty(t, out.Usage.Refused)
		require.EqualValues(t, len(items), out.Usage.ThroughN)
		require.EqualValues(t, len(items), storeCount(t, w, "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = {m}"), "every item settled exactly once")
		require.EqualValues(t, len(items), readUsage(t, w, w.alpha.MerchantID()).Requests)
	})

	t.Run("OR-J24-S70/a-sync-out-of-time-settles-nothing-and-its-resend-settles-each-item-once", func(t *testing.T) {
		w := newWorld(t)
		holdMerges(t, w)
		usageMeter(t, w.alpha, 1)
		stream := newStream()
		// Thirty customers' items, one refused alone, and one past a gap.
		items := make([]billing.UsageItem, 30)
		for i := range items {
			items[i] = usageInput(billing.CustomerID(uuid.New()), fmt.Sprintf("whole-%d", i), 1)
		}
		bad := int64(11)
		items[bad-1] = usageInput(billing.CustomerID{}, "no-customer", 1)
		items = numbered(1, items...)
		gap := int64(len(items) + 2)
		sent := append(slices.Clone(items), numbered(gap, usageInput(billing.CustomerID(uuid.New()), "past-a-gap", 1))...)
		stored := func(where string) uint64 {
			return storeCount(t, w, "SELECT count() FROM {db}.usage_events WHERE merchant_id = {m} AND "+where)
		}
		// The store takes the sync's usage, then it runs past its time: it
		// commits nothing.
		var slow sync.Once
		t.Cleanup(failpoint.Set(func(_ context.Context, site failpoint.Site) error {
			if site.Point == failpoint.AfterStore && site.Kind == usagestreams.FailpointKind && site.Operation == stream.UUID() {
				slow.Do(func() { time.Sleep(allowances.SyncTimeout - 800*time.Millisecond) })
			}
			return nil
		}))
		_, err := invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{StreamID: stream, Usage: sent})
		require.Error(t, err)
		require.EqualValues(t, len(items), stored("1"), "the store took the attempt, its refused item too")

		// The resend settles all of it at once: the item refused alone, the
		// gap refused, and the store takes no second copy.
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Usage: sent, Resend: true})
		require.EqualValues(t, len(items), out.Usage.ThroughN)
		require.Len(t, out.Usage.Refused, 2)
		require.Equal(t, bad, out.Usage.Refused[0].N)
		require.Equal(t, http.StatusBadRequest, out.Usage.Refused[0].Status)
		require.Equal(t, billing.CodeInvalidParam, out.Usage.Refused[0].Error.Code)
		require.Equal(t, gap, out.Usage.Refused[1].N)
		require.Equal(t, http.StatusConflict, out.Usage.Refused[1].Status)
		require.Equal(t, billing.CodeUsageOutOfOrder, out.Usage.Refused[1].Error.Code)
		require.EqualValues(t, len(items)-1, stored("outcome != 'refused'"), "each settled item once")
		require.EqualValues(t, 1, stored("outcome = 'refused' AND refusal = 'invalid_param'"))

		// A resend of all of it answers it as settled, refuses nothing again
		// and charges nothing again.
		out = syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Usage: items})
		require.EqualValues(t, len(items), out.Usage.ThroughN)
		require.Empty(t, out.Usage.Refused)
		require.EqualValues(t, len(items), stored("1"))
	})

}

func TestAllowanceArchive(t *testing.T) {
	t.Run("OR-J31-S14/allowance-balances-and-staff-refills-move-with-the-book", func(t *testing.T) {
		source := newWorld(t)
		source.clock.advanceTo(dayOfMonth(source.clock.Now(), 15).Add(12 * time.Hour))
		applyAllowances(t, source.alpha, `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
  work-month: {event_type: work, value_property: units, aggregation: sum}
entitlements:
  ever:
    issue_after_reset: {amount: '1000'}
    meter: work
    unit: requests
    usage_period: {kind: lifetime}
  monthly:
    issue_after_reset: {amount: '100'}
    meter: work-month
    unit: requests
    usage_period: {kind: month}
products:
  plan: {display_name: Plan, entitlements: [ever, monthly]}
  metered: {display_name: Metered, prices: {work: {kind: metered, currency: USD, metered: {meter: work, pricing: {model: dynamic}}}}}
`)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, source.alpha, customer, "plan", 24*30)
		use := func(key string, units int64) {
			item := workReport(customer, key, units)
			item.Amount = ptr(int64(0))
			stream := newStream()
			settleUsage(t, source.alpha, stream, numbered(1, item)...)
			syncUsage(t, source.alpha, billing.SyncUsageParams{StreamID: stream, Close: true})
		}
		use("before-reset", 100)
		require.Zero(t, customerAllowance(t, source.alpha, customer, "monthly").Remaining)
		source.clock.Advance(time.Second)
		params := billing.RefillCustomerAllowanceParams{Allowance: "monthly", SourceID: "monthly-reset", Reason: "support ticket"}
		reset, err := invoke[*billing.CustomerAllowance](t.Context(), source.alpha, "RefillCustomerAllowance", customer, params)
		require.NoError(t, err)
		require.EqualValues(t, 100, reset.Remaining)
		now := source.clock.Now().UTC()
		same(t, ptr(time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)), reset.WindowStartsAt, "a refill keeps the calendar month")
		use("after-reset", 20)
		ever, monthly := customerAllowance(t, source.alpha, customer, "ever"), customerAllowance(t, source.alpha, customer, "monthly")
		require.EqualValues(t, 120, ever.Used)
		require.EqualValues(t, 20, monthly.Used)
		same(t, reset.WindowStartsAt, monthly.WindowStartsAt)

		archive := archiveBytes(t, source.alpha)
		restored, target := archiveTarget(t, source)
		restored.clock.advanceTo(source.clock.Now())
		_, err = importArchive(t.Context(), target, bytes.NewReader(archive))
		require.NoError(t, err)
		same(t, ever, customerAllowance(t, target, customer, "ever"))
		same(t, monthly, customerAllowance(t, target, customer, "monthly"))
		moved := storedBalancesOf(t, restored, source.alpha.MerchantID(), customer)
		require.Len(t, moved, 2)
		same(t, storedBalances(t, source, customer), moved, "the balances moved as stored")
		restored.clock.Advance(time.Second)
		retried, err := invoke[*billing.CustomerAllowance](t.Context(), target, "RefillCustomerAllowance", customer, params)
		require.NoError(t, err)
		same(t, monthly, *retried, "a restored reset key replays without resetting again")
	})
}
