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

// crossingQuota counts work units toward a first-use daily quota, plan's
// level, that admits the request that crosses it.
const crossingQuota = `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
allowances:
  quota:
    amount: "0"
    levels: [{entitlement: plan, amount: "10"}]
    meter: work
    usage_period: {interval: "1 day", anchor: first_use}
    overrun: admit_while_positive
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

// burstSession counts work units toward a one-minute window its first use
// opens.
const burstSession = `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
allowances:
  burst:
    amount: "0"
    levels: [{entitlement: plan, amount: "100"}]
    meter: work
    usage_period: {interval: "1 minute", anchor: first_use}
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

// lapsePlan meters work for allowances of several kinds at plan's level,
// each balance on a meter of its own (two never share one): a daily
// first-use quota, a week tiled from the subscription (none: the calendar's),
// an hour its first use opens and one that never resets; and a rolling
// hour, a counter.
const lapsePlan = `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
  work-week: {event_type: work, value_property: units, aggregation: sum}
  work-visit: {event_type: work, value_property: units, aggregation: sum}
  work-ever: {event_type: work, value_property: units, aggregation: sum}
allowances:
  quota: {meter: work, amount: "0", levels: [{entitlement: plan, amount: "100"}], usage_period: {interval: "1 day", anchor: first_use}}
  weekly: {meter: work-week, amount: "0", levels: [{entitlement: plan, amount: "500"}], usage_period: {interval: "1 week", anchor: subscription}}
  recent: {meter: work, amount: "0", levels: [{entitlement: plan, amount: "100"}], usage_period: {interval: "1 hour", kind: rolling}}
  visit: {meter: work-visit, amount: "0", levels: [{entitlement: plan, amount: "100"}], usage_period: {interval: "1 hour", anchor: first_use}}
  ever: {meter: work-ever, amount: "0", levels: [{entitlement: plan, amount: "1000"}]}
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

// everyKindPlan meters work for an allowance of every usage period at
// plan's level: each balance on a meter of its own, the counters on work.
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
allowances:
  quota: {meter: work-quota, amount: "0", levels: [{entitlement: plan, amount: "100"}], usage_period: {interval: "60 minutes", anchor: first_use}}
  tiles: {meter: work-tiles, amount: "0", levels: [{entitlement: plan, amount: "100"}], usage_period: {interval: "1 week", anchor: subscription}}
  visit: {meter: work-visit, amount: "0", levels: [{entitlement: plan, amount: "100"}], usage_period: {interval: "1 hour", anchor: first_use}}
  recent: {meter: work, amount: "0", levels: [{entitlement: plan, amount: "100"}], usage_period: {interval: "1 hour", kind: rolling}}
  pace: {meter: work, amount: "0", levels: [{entitlement: plan, amount: "600"}], usage_period: {interval: "10 minutes", kind: rate}}
  period: {meter: work-period, amount: "0", levels: [{entitlement: plan, amount: "100"}], usage_period: {interval: billing_period}}
  ever: {meter: work-ever, amount: "0", levels: [{entitlement: plan, amount: "100"}]}
  week: {meter: work-week, amount: "0", levels: [{entitlement: plan, amount: "100"}], usage_period: {interval: "1 week"}}
  month: {meter: work-month, amount: "0", levels: [{entitlement: plan, amount: "100"}], usage_period: {interval: "1 month"}}
products:
  plan: {display_name: Plan, entitlements: [plan]}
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

// storedBalance is an allowance grant as stored: the allowance that issued
// its window, what it held then less exact consumptions, and the window's
// start; the event store's usage of the window is not in it.
type storedBalance struct {
	Key            string
	Remaining      int64
	WindowStartsAt time.Time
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
	rows, err := w.pool.Query(t.Context(), "SELECT meter_key, allowance_key, remaining, window_starts_at FROM "+booksTable(w, "allowance_balances")+
		" WHERE merchant_id = $1 AND customer_id = $2 ORDER BY meter_key", merchant.UUID(), customer.UUID())
	require.NoError(t, err)
	defer rows.Close()
	out := map[string]storedBalance{}
	for rows.Next() {
		var meter string
		var b storedBalance
		require.NoError(t, rows.Scan(&meter, &b.Key, &b.Remaining, &b.WindowStartsAt))
		b.WindowStartsAt = b.WindowStartsAt.UTC()
		out[meter] = b
	}
	require.NoError(t, rows.Err())
	return out
}

// goldTrust declares the named tier a fixture can give a customer, so a
// level may name it; only assignment reaches it.
func goldTrust(w *world) {
	m := cfgMerchant(w.cfg, "alpha")
	m.TrustTiers = []billing.TrustTier{usdTier("gold", 1_000_000_000_000_000, 0)}
	setCfgMerchant(&w.cfg, "alpha", m)
}

// setGoldSpendAllowances caps every customer's monthly rated spend at 1000
// native USD, and a gold customer's, by its level, at 5000.
func setGoldSpendAllowances(t *testing.T, w *world) {
	t.Helper()
	_, err := invoke[*billing.Allowance](t.Context(), w.alpha, "SetAllowance", "monthly", billing.SetAllowanceParams{Meter: catalog.RatedSpendMeter,
		Amount: "0.001 USD", Levels: []catalog.AllowanceLevel{{Tier: ptr("gold"), Amount: "0.005 USD"}}, UsagePeriod: &catalog.UsagePeriod{Interval: "1 month"}})
	require.NoError(t, err)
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
func workReport(customer billing.CustomerID, id string, units int64) billing.UsageEvent {
	return billing.UsageEvent{CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD", EventType: "work",
		Properties: billing.UsageProperties{"units": units}, Source: "critical", ID: id}
}

func TestUsageStreamVersions(t *testing.T) {
	t.Run("OR-J24-S18/a-lapsed-streams-usage-holds-count-nowhere-until-it-syncs-again", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		walletMeter(t, w.alpha, 100)
		grantQuota(t, w, customer)
		stream := newStream()
		holds := quotaHold(customer, 300)
		syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Holds: holds})
		require.EqualValues(t, 300*catalog.Unit, customerAllowance(t, w.alpha, customer, "quota").Held)

		// Past its lifetime the stream's usage holds count nowhere.
		w.clock.Advance(allowances.StreamLifetime + time.Second)
		require.Zero(t, customerAllowance(t, w.alpha, customer, "quota").Held)
		// Its next sync makes it live again.
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Holds: holds})
		require.True(t, out.Stream.ExpiresAt.After(w.clock.Now()))
		require.EqualValues(t, 300*catalog.Unit, customerAllowance(t, w.alpha, customer, "quota").Held)
		walletBalance(t, w.alpha, customer, 1000, 0, 1000)
	})
	t.Run("OR-J24-S19/stream-ids-are-uuidv7-an-id-past-the-replay-horizon-is-not-found-and-a-usage-only-close-ends-an-earlier-stream", func(t *testing.T) {
		a := newAuthorityWorld(t)
		walletMeter(t, a.alphaRemote, 100)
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
		_, err = invoke[*billing.SyncUsageResult](t.Context(), a.alphaRemote, "SyncUsage", billing.SyncUsageParams{StreamID: old, Events: []billing.UsageEvent{walletInput(alice, "forgotten", 1)}})
		requireCode(t, err, billing.CodeUsageStreamNotFound)
		walletBalance(t, a.alphaRemote, alice, 1000, 0, 1000)

		// A process resending an earlier stream's usage with close settles it
		// and ends the stream.
		stream := newStream()
		syncUsage(t, a.alphaRemote, billing.SyncUsageParams{StreamID: stream, Views: []billing.ViewParams{walletView(alice)}})
		a.clock.Advance(allowances.StreamLifetime + time.Second)
		closed := syncUsage(t, a.alphaRemote, billing.SyncUsageParams{StreamID: stream, Events: []billing.UsageEvent{walletInput(alice, "outbox", 1)}, Close: true, Resend: true})
		require.Empty(t, closed.Refused)
		require.False(t, closed.Stream.ExpiresAt.After(a.clock.Now()))
		walletBalance(t, a.alphaRemote, alice, 900, 100, 1000)
	})

	t.Run("OR-J24-S93/the-usage-sync-names-its-usage-stream-on-the-wire", func(t *testing.T) {
		a := newAuthorityWorld(t)
		walletMeter(t, a.alphaRemote, 100)
		alice := billing.CustomerID(uuid.MustParse(a.alice.ID))
		fund(t, a.alphaRemote, alice, "funded", 1000)

		stream := newStream()
		require.True(t, strings.HasPrefix(stream.String(), "ust_"), stream.String())
		status, raw := a.request(t, http.MethodPost, "/v1/app/usage/sync", a.alphaKey.Secret,
			map[string]any{"stream_id": stream.String(), "events": []billing.UsageEvent{walletInput(alice, "wire", 1)}})
		require.Equal(t, http.StatusOK, status, string(raw))
		var out struct {
			Stream struct {
				ID string `json:"id"`
			} `json:"stream"`
			Refused []billing.UsageEventRefusal `json:"refused"`
		}
		require.NoError(t, json.Unmarshal(raw, &out))
		require.Equal(t, stream.String(), out.Stream.ID)
		require.NotNil(t, out.Refused, "refused is present, empty")
		require.Empty(t, out.Refused)
		walletBalance(t, a.alphaRemote, alice, 900, 100, 1000)
		// The numbered spelling is gone too.
		status, raw = a.request(t, http.MethodPost, "/v1/app/usage/sync", a.alphaKey.Secret,
			map[string]any{"stream_id": stream.String(), "usage": []billing.UsageEvent{walletInput(alice, "numbered", 1)}})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), `"code":"unknown_field"`)

		// The lease spelling is gone: its route, its body field and its id prefix.
		status, raw = a.request(t, http.MethodPost, "/v1/app/leases/sync", a.alphaKey.Secret, map[string]any{"stream_id": newStream().String()})
		require.Equal(t, http.StatusNotFound, status, string(raw))
		status, raw = a.request(t, http.MethodPost, "/v1/app/usage/sync", a.alphaKey.Secret, map[string]any{"lease_id": newStream().String()})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		status, raw = a.request(t, http.MethodPost, "/v1/app/usage/sync", a.alphaKey.Secret, map[string]any{"stream_id": "lse_" + newStream().UUID().String()})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), `"code":"invalid_param"`)
		walletBalance(t, a.alphaRemote, alice, 900, 100, 1000)
	})

	t.Run("OR-J24-S20/views-price-with-the-cards-in-force-and-gate-usage-settles-at-them", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		_, params := walletMeter(t, w.alpha, 100)
		stream := newStream()
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Views: []billing.ViewParams{walletView(customer)}})
		require.EqualValues(t, 100, boundOf(t, out, "compute"))

		// A price change reaches the gate with its next view; usage admitted
		// before it and settled after is priced by the cards in force.
		params.Metered.Pricing.PerUnit.UnitAmount = 300
		_, err := invoke[*billing.Price](t.Context(), w.alpha, "CreatePrice", params)
		require.NoError(t, err)
		admitted := walletInput(customer, "before-the-edit", 1)
		admitted.AdmittedAt = ptr(w.clock.Now().Add(-time.Second))
		out = syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Events: []billing.UsageEvent{admitted}, Views: []billing.ViewParams{walletView(customer)}})
		require.Empty(t, out.Refused)
		require.EqualValues(t, 300, boundOf(t, out, "compute"))
		require.EqualValues(t, 700, lineOf(t, viewOf(t, out, customer), "balance").Remaining, "the view shows what the sync's own usage settled")
		walletBalance(t, w.alpha, customer, 700, 300, 1000)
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

	t.Run("OR-J24-S22/usage-after-a-wallet-grant-lapses-never-draws-it", func(t *testing.T) {
		w := newWorld(t, calendarMonths, func(w *world) { w.clock.advanceTo(w.clock.nextLocalMidnight(time.UTC).Add(12 * time.Hour)) })
		walletMeter(t, w.alpha, 100)
		customer := billing.CustomerID(uuid.New())
		expires := w.clock.Now().Add(time.Hour)
		_, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: 1000, Source: "critical", SourceID: "lapsing", ExpiresAt: &expires}})
		require.NoError(t, err)
		stream := newStream()
		settleUsage(t, w.alpha, stream, walletInput(customer, "while-live", 2))
		w.clock.Advance(2 * time.Hour)
		settleUsage(t, w.alpha, stream, walletInput(customer, "after-it-lapsed", 3))
		fleet := startFleet(t, w)
		nextMonth(w)
		postDays(t, fleet)
		b, err := invoke[*billing.Wallet](t.Context(), w.alpha, "GetWallet", customer, billing.GetWalletParams{Currency: walletUnit})
		require.NoError(t, err)
		require.Zero(t, b.Balance, "the grant paid for the usage before it lapsed and expired with the rest")
		require.Zero(t, owedOf(b), "nothing is owed in a unit")
		var forgiven int64
		for _, invoice := range periodUsageInvoices(t, w.alpha, customer) {
			for _, l := range meteredLines(t, invoice) {
				forgiven += l.forgiven
			}
		}
		require.EqualValues(t, 300, forgiven, "usage after the lapse is forgiven, never drawn from the lapsed grant")
	})

	t.Run("OR-J24-S23/a-resend-of-a-refused-event-answers-the-same-refusal-and-the-store-keeps-it-once-with-its-code", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		walletMeter(t, w.alpha, 100)
		stream := newStream()
		items := []billing.UsageEvent{walletInput(billing.CustomerID{}, "bad", 1), walletInput(customer, "good", 1)}
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Events: items})
		refused := refusedItem(t, out, 0)
		require.Equal(t, http.StatusBadRequest, refused.Status)
		require.Equal(t, billing.CodeInvalidParam, refused.Error.Code)
		require.Len(t, out.Refused, 1)
		walletBalance(t, w.alpha, customer, 900, 100, 1000)

		// A resend finds the refused copy and answers its refusal again; it
		// charges nothing and stores nothing again.
		for range 2 {
			again := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Events: items, Resend: true})
			require.Len(t, again.Refused, 1)
			require.Equal(t, billing.CodeInvalidParam, refusedItem(t, again, 0).Error.Code)
		}
		walletBalance(t, w.alpha, customer, 900, 100, 1000)
		require.Equal(t, [][]string{{"bad", "refused", "invalid_param"}, {"good", "succeeded", ""}},
			storeRows(t, w, "SELECT id, toString(outcome), toString(refusal) FROM {db}.usage_events WHERE merchant_id = {m} ORDER BY id"))
	})

	t.Run("OR-J24-S24/views-answer-per-customer-and-a-host-stated-set-claims-only-money", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, unitPlan)
		walletMeter(t, w.alpha, 100)
		one, _ := fundedCustomer(t, w)
		two, _ := fundedCustomer(t, w)
		for _, c := range []billing.CustomerID{one, two} {
			grantAllowanceProduct(t, w.alpha, c, "plan", 24)
		}
		// Views in the unit the customers' wallets hold.
		work := func(c billing.CustomerID) billing.ViewParams {
			v := workView(c)
			v.Currency = walletUnit
			return v
		}
		stated := billing.ViewParams{CustomerID: one, Invoker: one.String(), InvokerType: billing.InvokerTypeCustomer, Currency: walletUnit}
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{work(one), work(two), stated}})
		require.Len(t, out.Views, 2, "one view per customer and currency")
		for i, c := range []billing.CustomerID{one, two} {
			set := out.AllowanceSets[i]
			require.NotNil(t, set)
			require.Nil(t, set.Refusal)
			require.Equal(t, "balance", set.Allowances[0])
			require.Contains(t, set.Allowances, "quota")
			require.Equal(t, billing.DenyInsufficientBalance, set.BalanceDenyCode)
			require.EqualValues(t, 1000, lineOf(t, viewOf(t, out, c), "balance").Remaining)
			require.EqualValues(t, 100*catalog.Unit, lineOf(t, viewOf(t, out, c), "quota").Remaining)
		}
		require.NotContains(t, out.AllowanceSets[2].Allowances, "quota", "a host-stated request claims no named-unit allowance")
		walletBalance(t, w.alpha, one, 1000, 0, 1000)
	})
	t.Run("OR-J24-S25/changing-the-customers-tier-keeps-metered-usage-in-the-current-month", func(t *testing.T) {
		w := newWorld(t)
		usageMeter(t, w.alpha, 100)
		setGoldSpendAllowances(t, w)
		// A dollar cap counts dollar usage, spent on a credit line opened
		// before the tier.
		customer := billing.CustomerID(uuid.New())
		onCredit(t, w.alpha, customer)
		req := computeView(customer)
		req.Invoker = "apiKey:plain"
		stream := newStream()
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{
			StreamID: stream, Events: []billing.UsageEvent{usageInput(customer, "before-promotion", 3)}, Views: []billing.ViewParams{req},
		})
		require.Empty(t, out.Refused)
		require.Equal(t, []string{"balance", "monthly"}, out.AllowanceSets[0].Allowances)
		require.EqualValues(t, 300, lineOf(t, viewOf(t, out, customer), "monthly").Used)
		require.EqualValues(t, 1000, lineOf(t, viewOf(t, out, customer), "monthly").Capacity)

		setCustomerTier(t, w, customer, "USD", "gold")
		req.Invoker = "apiKey:gold"
		out = syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Views: []billing.ViewParams{req}})
		require.Equal(t, []string{"balance", "monthly"}, out.AllowanceSets[0].Allowances)
		require.EqualValues(t, 5000, lineOf(t, viewOf(t, out, customer), "monthly").Capacity, "gold's level")
		require.EqualValues(t, 300, lineOf(t, viewOf(t, out, customer), "monthly").Used,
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
		require.EqualValues(t, 100*catalog.Unit, line.Remaining)
		require.Nil(t, customerAllowance(t, w.alpha, customer, "burst").WindowStartsAt)

		// The first use settles a few seconds after its admission: the session
		// opens at the admission.
		admitted := w.clock.Now().UTC().Truncate(time.Second)
		w.clock.Advance(3 * time.Second)
		first := workReport(customer, "first", 2)
		first.AdmittedAt = &admitted
		out = syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Events: []billing.UsageEvent{first}, Views: []billing.ViewParams{workView(customer)}})
		require.Empty(t, out.Refused)
		line = lineOf(t, viewOf(t, out, customer), "burst")
		require.NotNil(t, line.WindowStartsAt)
		require.True(t, admitted.Equal(*line.WindowStartsAt), "opened at %s, admitted at %s", line.WindowStartsAt, admitted)
		require.EqualValues(t, 98*catalog.Unit, line.Remaining)

		// Usage admitted in it and settled after it ended counts there, and
		// opens no other.
		w.clock.Advance(time.Minute)
		late := workReport(customer, "late", 1)
		late.AdmittedAt = ptr(admitted.Add(10 * time.Second))
		syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Events: []billing.UsageEvent{late}})
		require.Nil(t, customerAllowance(t, w.alpha, customer, "burst").WindowStartsAt, "the session ended and none opened")
	})
	t.Run("OR-J24-S27/admit-while-positive-admits-the-crossing-request-once", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, crossingQuota)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "plan", 24)
		settleUsage(t, w.alpha, newStream(), workReport(customer, "most", 8))
		work := func(id string, units int64) billing.AdmitParams {
			p := usageAdmission(customer, id, "work", billing.UsageProperties{"units": units})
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
		require.NoError(t, crossing.Capture(t.Context(), &billing.CaptureUsage{Properties: billing.UsageProperties{"units": 5}}))
		gateFlush(t, g)
		require.EqualValues(t, -3*catalog.Unit, customerAllowance(t, w.alpha, customer, "quota").Remaining, "the crossing request settles in full")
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
						params.Holds = append(params.Holds, billing.UsageHold{CustomerID: c, Allowance: "quota", Unit: "work", Amount: catalog.Unit})
						params.Events = append(params.Events, workReport(c, fmt.Sprintf("use-%d-%d-%d", g, round, i), 1))
					}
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
			require.EqualValues(t, 20*catalog.Unit, customerAllowance(t, w.alpha, c, "quota").Used, "every report settled once")
		}
	})
	t.Run("OR-J24-S31/a-sync-behind-a-posting-that-holds-its-account-waits-for-it-and-settles-once", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		walletMeter(t, w.alpha, 100)
		stream := newStream()
		settleUsage(t, w.alpha, stream, walletInput(customer, "queued", 1))
		walletBalance(t, w.alpha, customer, 900, 100, 1000)

		// A posting holds the customer's queued account.
		tx, err := w.pool.Begin(t.Context())
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(context.Background()) }()
		tag, err := tx.Exec(t.Context(), "SELECT customer_id FROM "+pgx.Identifier{w.schema, "usage_accounts"}.Sanitize()+" WHERE merchant_id = $1 AND customer_id = $2 AND currency = $3 FOR UPDATE",
			w.alpha.MerchantID().UUID(), customer.UUID(), walletUnit)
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
				Events: []billing.UsageEvent{walletInput(customer, "behind-a-posting", 1)}})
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
		require.Empty(t, out.Refused)
		walletBalance(t, w.alpha, customer, 800, 200, 1000)
		require.EqualValues(t, 2, storeCount(t, w, "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = {m}"))
	})

	t.Run("OR-J24-S32/different-customer-tiers-are-enforced-at-their-catalog-capacities", func(t *testing.T) {
		w := newWorld(t)
		usageMeter(t, w.alpha, 100)
		setGoldSpendAllowances(t, w)
		// Dollar caps bind dollar requests, on credit lines opened before the
		// tier.
		free, gold := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		onCredit(t, w.alpha, free, gold)
		setCustomerTier(t, w, gold, "USD", "gold")

		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{computeView(free), computeView(gold)}})
		require.Equal(t, []string{"balance", "monthly"}, out.AllowanceSets[0].Allowances)
		require.Equal(t, []string{"balance", "monthly"}, out.AllowanceSets[1].Allowances)
		require.EqualValues(t, 1000, lineOf(t, viewOf(t, out, free), "monthly").Capacity)
		require.EqualValues(t, 5000, lineOf(t, viewOf(t, out, gold), "monthly").Capacity, "gold's level, never the base's too")

		freeWork := usageAdmission(free, "free-15", "compute", billing.UsageProperties{"units": 15})
		requireAllowanceExhausted(t, admitOne(t, w.alpha, freeWork), "monthly")
		goldWork := usageAdmission(gold, "gold-15", "compute", billing.UsageProperties{"units": 15})
		require.True(t, admitOne(t, w.alpha, goldWork).Allowed())
	})
	t.Run("OR-J24-S33/usage-at-an-amount-of-0-counts-so-a-level-gained-or-regained-reads-the-periods-whole-use", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, lapsePlan)
		customer := billing.CustomerID(uuid.New())
		every := []string{"quota", "weekly", "recent", "visit", "ever"}
		// A customer every key gives 0 reports use anyway (a host's report,
		// never a gate's admission): every key counts it, so buying the plan
		// mid-period reads the period's whole use against its amount.
		settleUsage(t, w.alpha, newStream(), workReport(customer, "free", 500))
		require.Empty(t, storedBalances(t, w, customer), "synced usage stores nothing: each balance reads it from the store")
		grantAllowanceProduct(t, w.alpha, customer, "plan", 1)
		for _, key := range every {
			line := customerAllowance(t, w.alpha, customer, key)
			require.EqualValues(t, 500*catalog.Unit, line.Used, "%s counts the use from before the plan", key)
			require.Equal(t, line.Capacity-500*catalog.Unit, line.Remaining, key)
		}
		require.NotNil(t, customerAllowance(t, w.alpha, customer, "visit").WindowStartsAt, "the use opened its first-use window")
		settleUsage(t, w.alpha, newStream(), workReport(customer, "granted", 10))
		for _, key := range every {
			require.EqualValues(t, 510*catalog.Unit, customerAllowance(t, w.alpha, customer, key).Used, "granted usage takes from %s", key)
		}
		w.clock.Advance(2 * time.Hour)
		// The plan lapsed: every key is back at 0, still listed, and refuses
		// what it counts.
		page, err := invoke[*billing.ListPage[billing.CustomerAllowance]](t.Context(), w.alpha, "ListCustomerAllowances", billing.CustomerAllowanceListParams{CustomerID: customer})
		require.NoError(t, err)
		for _, line := range page.Items {
			if slices.Contains(every, line.Allowance) {
				require.Zero(t, line.Capacity, "%s lapsed to its base", line.Allowance)
			}
		}
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{workView(customer)}})
		require.NotNil(t, out.AllowanceSets[0].Refusal, "a lapsed level refuses")
		require.Equal(t, billing.DenyAllowanceNotGranted, out.AllowanceSets[0].Refusal.DenyCode)
		require.NotContains(t, out.AllowanceSets[0].Allowances, "quota")
		settleUsage(t, w.alpha, newStream(), workReport(customer, "lapsed", 30))
		// Each balance reads its use at 0 while lapsed, and the plan back
		// reads the whole against its amount again.
		require.Empty(t, storedBalances(t, w, customer), "synced usage stores nothing")
		grantAllowanceProduct(t, w.alpha, customer, "plan", 24)
		quota := customerAllowance(t, w.alpha, customer, "quota")
		require.EqualValues(t, 100*catalog.Unit, quota.Capacity)
		require.EqualValues(t, 540*catalog.Unit, quota.Used, "the day's balance kept every use")
		require.EqualValues(t, 540*catalog.Unit, customerAllowance(t, w.alpha, customer, "weekly").Used)
		require.EqualValues(t, 540*catalog.Unit, customerAllowance(t, w.alpha, customer, "ever").Used, "so did the lifetime balance")
		require.EqualValues(t, 30*catalog.Unit, customerAllowance(t, w.alpha, customer, "recent").Used, "the earlier hour left the rolling window; the lapsed use counted")
	})

	t.Run("OR-J24-S91/a-read-or-a-synced-use-stores-nothing-and-a-staff-refill-stores-one-grant", func(t *testing.T) {
		w := newWorld(t)
		start := nextWeekday(w, time.Wednesday).Add(250 * time.Millisecond)
		w.clock.advanceTo(start)
		applyAllowances(t, w.alpha, everyKindPlan)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "plan", 24*30)
		// Reads compute every refill and write nothing: an idle customer has
		// no balance.
		require.Len(t, allowanceKeys(mustAllowances(t, w.alpha, customer)), 9)
		require.Empty(t, storedBalances(t, w, customer), "an idle customer stores no balance")
		settleUsage(t, w.alpha, newStream(), workReport(customer, "first", 10))

		// Every kind places its window where it did: the clock, the
		// subscription (none: the calendar's) or the first use.
		second := start.Truncate(time.Second)
		week := 7 * 24 * time.Hour
		monday := start.Truncate(24*time.Hour).AddDate(0, 0, -2)
		tile := monday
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
			require.EqualValues(t, 10*catalog.Unit, line.Used, key)
			same(t, want[0], line.WindowStartsAt, key)
			same(t, want[1], line.ResetsAt, key)
		}
		ever := customerAllowance(t, w.alpha, customer, "ever")
		require.EqualValues(t, 10*catalog.Unit, ever.Used)
		require.Nil(t, ever.ResetsAt, "a lifetime allowance never refills")
		period := customerAllowance(t, w.alpha, customer, "period")
		require.EqualValues(t, 10*catalog.Unit, period.Used)
		require.False(t, period.WindowStartsAt.After(start))
		require.True(t, period.ResetsAt.After(start))
		// The use is the event store's: no grant is stored until a fold, and
		// the rate allowances count theirs in Redis.
		require.Empty(t, storedBalances(t, w, customer), "a synced use stores no balance")

		// A staff refill fills the week and keeps its calendar window: the
		// next use takes from the refilled balance.
		w.clock.Advance(time.Second)
		reset, err := invoke[*billing.CustomerAllowance](t.Context(), w.alpha, "RefillCustomerAllowance", customer, billing.RefillCustomerAllowanceParams{Allowance: "week", SourceID: "restart-week", Reason: "support ticket"})
		require.NoError(t, err)
		same(t, ptr(monday), reset.WindowStartsAt, "a refill keeps the calendar week")
		same(t, ptr(monday.Add(week)), reset.ResetsAt)
		require.Zero(t, reset.Used)
		settleUsage(t, w.alpha, newStream(), workReport(customer, "after-reset", 5))
		require.EqualValues(t, 5*catalog.Unit, customerAllowance(t, w.alpha, customer, "week").Used)
		require.EqualValues(t, 15*catalog.Unit, customerAllowance(t, w.alpha, customer, "month").Used)

		// A first-use window, sixty minutes or an hour, opens anew at the next
		// use after it closed.
		w.clock.advanceTo(start.Add(time.Hour))
		settleUsage(t, w.alpha, newStream(), workReport(customer, "next-hour", 3))
		for _, key := range []string{"quota", "visit"} {
			line := customerAllowance(t, w.alpha, customer, key)
			require.EqualValues(t, 3*catalog.Unit, line.Used, key)
			same(t, ptr(second.Add(time.Hour)), line.WindowStartsAt, key)
			same(t, ptr(second.Add(2*time.Hour)), line.ResetsAt, key)
		}
		// The refill alone stored a grant: the week's amount, and the usage
		// it had already counted, which the store still holds.
		same(t, map[string]storedBalance{"work-week": {Key: "week", Remaining: 110 * catalog.Unit, WindowStartsAt: monday}}, storedBalances(t, w, customer))
		require.EqualValues(t, 8*catalog.Unit, customerAllowance(t, w.alpha, customer, "week").Used)
	})

	t.Run("OR-J24-S121/a-sync-locks-no-customer-and-its-metered-entitlements-read-its-usage-from-the-store", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, crossingQuota)
		applyAllowances(t, w.alpha, "schema_version: 1\nmeters:\n  pings: {event_type: ping, aggregation: count}\n")
		customer := billing.CustomerID(uuid.New())
		ping := func(id string) billing.UsageEvent {
			return billing.UsageEvent{CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD",
				EventType: "ping", Source: "critical", ID: id}
		}
		stream := newStream()
		settleUsage(t, w.alpha, stream, ping("first"))
		// Another transaction holds the customer's lock. No balance counts
		// its pings: its sync waits on no lock.
		tx, err := w.pool.Begin(t.Context())
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(context.Background()) }()
		var locked uuid.UUID
		require.NoError(t, tx.QueryRow(t.Context(), "SELECT id FROM "+pgx.Identifier{w.schema, "customers"}.Sanitize()+
			" WHERE merchant_id = $1 AND id = $2 FOR NO KEY UPDATE", w.alpha.MerchantID().UUID(), customer.UUID()).Scan(&locked))
		settleUsage(t, w.alpha, stream, ping("second"))
		require.Empty(t, storedBalances(t, w, customer), "no balance took it")
		require.NoError(t, tx.Rollback(t.Context()))

		// Customers whose use a balance counts, at the plan's amount or at 0
		// without it, are not locked either: their use is the store's, and
		// their balances are read from it.
		holder, free := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, holder, "plan", 24)
		tx, err = w.pool.Begin(t.Context())
		require.NoError(t, err)
		require.NoError(t, tx.QueryRow(t.Context(), "SELECT id FROM "+pgx.Identifier{w.schema, "customers"}.Sanitize()+
			" WHERE merchant_id = $1 AND id = $2 FOR NO KEY UPDATE", w.alpha.MerchantID().UUID(), holder.UUID()).Scan(&locked))
		settleUsage(t, w.alpha, stream, workReport(holder, "held", 4), workReport(free, "free", 4))
		require.Empty(t, storedBalances(t, w, holder), "the sync stored nothing")
		require.Empty(t, storedBalances(t, w, free))
		require.NoError(t, tx.Rollback(t.Context()))
		require.EqualValues(t, 4*catalog.Unit, customerAllowance(t, w.alpha, holder, "quota").Used)
		require.EqualValues(t, -4*catalog.Unit, customerAllowance(t, w.alpha, free, "quota").Remaining, "a customer at 0 counts its use too")
	})

	t.Run("OR-J24-S92/use-after-a-grant-lapsed-unused-counts-at-0-and-the-grant-back-reads-it", func(t *testing.T) {
		w := newWorld(t)
		start := nextWeekday(w, time.Monday)
		w.clock.advanceTo(start)
		applyAllowances(t, w.alpha, lapsePlan)
		customer := billing.CustomerID(uuid.New())
		// The customer does not use the plan in the hour it holds it.
		grantAllowanceProduct(t, w.alpha, customer, "plan", 1)

		// A minute after the grant ends every key is at 0, and still counts
		// the use: the week, the rolling hour and the lifetime take it, and
		// it opens the first-use windows.
		w.clock.advanceTo(start.Add(61 * time.Minute))
		settleUsage(t, w.alpha, newStream(), workReport(customer, "a-minute-after", 30))
		require.Empty(t, storedBalances(t, w, customer), "synced usage stores nothing")
		grantAllowanceProduct(t, w.alpha, customer, "plan", 24)
		for _, key := range []string{"weekly", "recent", "ever", "quota", "visit"} {
			require.EqualValues(t, 30*catalog.Unit, customerAllowance(t, w.alpha, customer, key).Used, "the plan back reads %s's whole use", key)
		}
		require.NotNil(t, customerAllowance(t, w.alpha, customer, "quota").WindowStartsAt)
		require.NotNil(t, customerAllowance(t, w.alpha, customer, "visit").WindowStartsAt)
		require.Empty(t, storedBalances(t, w, customer), "reading the lines stored nothing")
	})

	t.Run("OR-J24-S34/a-full-sync-across-a-thousand-customers-settles-whole-at-once", func(t *testing.T) {
		w := newWorld(t)
		usageMeter(t, w.alpha, 1)
		customers := make([]billing.CustomerID, 1000)
		for i := range customers {
			customers[i] = billing.CustomerID(uuid.New())
		}
		items := make([]billing.UsageEvent, billing.MaxUsageEvents)
		for i := range items {
			items[i] = usageInput(customers[i%len(customers)], fmt.Sprintf("backlog-%d", i), 1)
		}
		stream := newStream()
		// The most a sync carries settles in its one transaction.
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Events: items})
		require.Empty(t, out.Refused)
		// A resend of the whole backlog finds every copy and charges nothing
		// again.
		out = syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Events: items, Resend: true})
		require.Empty(t, out.Refused)
		require.EqualValues(t, len(items), storeCount(t, w, "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = {m}"), "every item settled exactly once")
		require.EqualValues(t, len(items), readUsage(t, w, w.alpha.MerchantID()).Requests)
	})

	t.Run("OR-J24-S70/a-sync-out-of-time-commits-nothing-and-its-resend-takes-each-event-once", func(t *testing.T) {
		w := newWorld(t)
		holdMerges(t, w)
		usageMeter(t, w.alpha, 1)
		stream := newStream()
		// Thirty customers' events, one refused alone.
		items := make([]billing.UsageEvent, 30)
		for i := range items {
			items[i] = usageInput(billing.CustomerID(uuid.New()), fmt.Sprintf("whole-%d", i), 1)
		}
		bad := 10
		items[bad] = usageInput(billing.CustomerID{}, "no-customer", 1)
		sent := items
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
		_, err := invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{StreamID: stream, Events: sent})
		require.Error(t, err)
		require.EqualValues(t, len(items), stored("1"), "the store took the attempt, its refused item too")

		// The resend takes all of it at once, the event refused alone
		// answered as its copy was, and the store takes no second copy.
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Events: sent, Resend: true})
		require.Len(t, out.Refused, 1)
		require.Equal(t, bad, out.Refused[0].Index)
		require.Equal(t, http.StatusBadRequest, out.Refused[0].Status)
		require.Equal(t, billing.CodeInvalidParam, out.Refused[0].Error.Code)
		require.EqualValues(t, len(items)-1, stored("outcome != 'refused'"), "each event once")
		require.EqualValues(t, 1, stored("outcome = 'refused' AND refusal = 'invalid_param'"))

		// A resend of all of it answers it the same, and charges nothing
		// again.
		out = syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Events: items, Resend: true})
		require.Len(t, out.Refused, 1)
		require.Equal(t, bad, out.Refused[0].Index)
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
allowances:
  ever: {meter: work, amount: "0", levels: [{entitlement: plan, amount: "1000"}]}
  monthly: {meter: work-month, amount: "0", levels: [{entitlement: plan, amount: "100"}], usage_period: {interval: "1 month"}}
products:
  plan: {display_name: Plan, entitlements: [plan]}
  metered: {display_name: Metered, prices: {work: {kind: metered, currency: USD, metered: {meter: work, pricing: {model: dynamic}}}}}
`)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, source.alpha, customer, "plan", 24*30)
		use := func(key string, units int64) {
			item := workReport(customer, key, units)
			item.Amount = ptr(int64(0))
			stream := newStream()
			settleUsage(t, source.alpha, stream, item)
			syncUsage(t, source.alpha, billing.SyncUsageParams{StreamID: stream, Close: true})
		}
		use("before-reset", 100)
		require.Zero(t, customerAllowance(t, source.alpha, customer, "monthly").Remaining)
		source.clock.Advance(time.Second)
		params := billing.RefillCustomerAllowanceParams{Allowance: "monthly", SourceID: "monthly-reset", Reason: "support ticket"}
		reset, err := invoke[*billing.CustomerAllowance](t.Context(), source.alpha, "RefillCustomerAllowance", customer, params)
		require.NoError(t, err)
		require.EqualValues(t, 100*catalog.Unit, reset.Remaining)
		now := source.clock.Now().UTC()
		same(t, ptr(time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)), reset.WindowStartsAt, "a refill keeps the calendar month")
		use("after-reset", 20)
		ever, monthly := customerAllowance(t, source.alpha, customer, "ever"), customerAllowance(t, source.alpha, customer, "monthly")
		require.EqualValues(t, 120*catalog.Unit, ever.Used)
		require.EqualValues(t, 20*catalog.Unit, monthly.Used)
		same(t, reset.WindowStartsAt, monthly.WindowStartsAt)

		archive := archiveBytes(t, source.alpha)
		restored, target := archiveTarget(t, source)
		restored.clock.advanceTo(source.clock.Now())
		_, err = importArchive(t.Context(), target, bytes.NewReader(archive))
		require.NoError(t, err)
		same(t, ever, customerAllowance(t, target, customer, "ever"))
		same(t, monthly, customerAllowance(t, target, customer, "monthly"))
		moved := storedBalancesOf(t, restored, source.alpha.MerchantID(), customer)
		require.Len(t, moved, 1, "the refill stored the month's; synced usage stores none")
		same(t, storedBalances(t, source, customer), moved, "the balances moved as stored")
		restored.clock.Advance(time.Second)
		retried, err := invoke[*billing.CustomerAllowance](t.Context(), target, "RefillCustomerAllowance", customer, params)
		require.NoError(t, err)
		same(t, monthly, *retried, "a restored reset key replays without resetting again")
	})
}
