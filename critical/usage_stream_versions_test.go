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
	"github.com/open-rails/openrails/internal/modules/limits"
	"github.com/open-rails/openrails/internal/modules/usagestreams"
	"github.com/open-rails/openrails/internal/retention"
	"github.com/stretchr/testify/require"
)

// crossingQuota counts work units toward a daily quota that admits the
// request that crosses it.
const crossingQuota = `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
limits:
  quota:
    capacity: '10'
    meter: work
    unit: units
    reset: {kind: fixed, window_seconds: 86400, anchor: first_use}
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
limits:
  burst:
    capacity: '100'
    meter: work
    unit: units
    reset: {kind: session, window_seconds: 20}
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
limits:
  minute:
    capacity: '0'
    meter: work
    unit: units
    reset: {kind: fixed, window_seconds: 60, anchor: subscription}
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

// lapsePlan counts work units toward a daily first-use quota, a week tiled
// from the epoch, a rolling hour, an hour's session and a lifetime
// allowance.
const lapsePlan = `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
limits:
  quota:
    capacity: '100'
    meter: work
    unit: units
    reset: {kind: fixed, window_seconds: 86400, anchor: first_use}
  weekly:
    capacity: '500'
    meter: work
    unit: units
    reset: {kind: fixed, window_seconds: 604800, anchor: subscription}
  recent:
    capacity: '100'
    meter: work
    unit: units
    reset: {kind: rolling, window_seconds: 3600}
  visit:
    capacity: '100'
    meter: work
    unit: units
    reset: {kind: session, window_seconds: 3600}
  ever:
    capacity: '1000'
    meter: work
    unit: units
    reset: {kind: lifetime}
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

// everyKindPlan counts work units toward a limit of every reset kind.
const everyKindPlan = `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
limits:
  quota: {capacity: '100', meter: work, unit: units, reset: {kind: fixed, window_seconds: 3600, anchor: first_use}}
  tiles: {capacity: '100', meter: work, unit: units, reset: {kind: fixed, window_seconds: 604800, anchor: subscription}}
  visit: {capacity: '100', meter: work, unit: units, reset: {kind: session, window_seconds: 3600}}
  recent: {capacity: '100', meter: work, unit: units, reset: {kind: rolling, window_seconds: 3600}}
  pace: {capacity: '600', meter: work, unit: units, reset: {kind: rate, window_seconds: 600}}
  period: {capacity: '100', meter: work, unit: units, reset: {kind: billing_period}}
  ever: {capacity: '100', meter: work, unit: units, reset: {kind: lifetime}}
  week: {capacity: '100', meter: work, unit: units, reset: {kind: week}}
  month: {capacity: '100', meter: work, unit: units, reset: {kind: month}}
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

// storedStarts are the customer's stored window starts by limit, oldest
// first.
func storedStarts(t *testing.T, w *world, customer billing.CustomerID) map[string][]time.Time {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), "SELECT limit_key, window_starts_at FROM "+pgx.Identifier{w.schema, "limit_windows"}.Sanitize()+
		" WHERE merchant_id = $1 AND customer_id = $2 ORDER BY limit_key, window_starts_at", w.alpha.MerchantID().UUID(), customer.UUID())
	require.NoError(t, err)
	defer rows.Close()
	out := map[string][]time.Time{}
	for rows.Next() {
		var key string
		var start time.Time
		require.NoError(t, rows.Scan(&key, &start))
		out[key] = append(out[key], start.UTC())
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

func setGoldSpendLimits(t *testing.T, w *world) {
	t.Helper()
	month := catalog.LimitReset{Kind: catalog.ResetMonth}
	setTierSpendLimit(t, w.alpha, "free-month", "free", "USD", 1000, month)
	setTierSpendLimit(t, w.alpha, "gold-month", "gold", "USD", 5000, month)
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
		require.EqualValues(t, 300, customerLimit(t, w.alpha, customer, "quota").Held)

		// Past its lifetime the stream's usage holds count nowhere.
		w.clock.Advance(limits.StreamLifetime + time.Second)
		require.Zero(t, customerLimit(t, w.alpha, customer, "quota").Held)
		// Its next sync makes it live again.
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Holds: holds})
		require.True(t, out.Stream.ExpiresAt.After(w.clock.Now()))
		require.EqualValues(t, 300, customerLimit(t, w.alpha, customer, "quota").Held)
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
		a.clock.Advance(limits.StreamLifetime + time.Second)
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
		oneUsage(t, a.alpha, usageInput(customer, "late-in-the-day", 3))
		fleet := startFleet(t, a.world)
		// Its period's end posts it, before the usage-billing check: what it
		// leaves owed is dated at the period's last instant, so the invoice
		// of that period bills it.
		postUsageMonth(t, a.world, fleet)
		runUsageDue(t, fleet)
		invoice := oneUsageInvoice(t, a, customer)
		require.EqualValues(t, 30_000_000, invoice.Total)
		periodEnd := time.Date(2026, 9, 25, 0, 0, 0, 0, time.UTC)
		require.True(t, periodEnd.Add(-time.Microsecond).Equal(owedAccruedAt(t, a.world, invoice.ID)), "dated at its period's last instant, not at its posting")
		require.True(t, invoice.Usage.PeriodEndsAt.Equal(periodEnd), "the invoice of that period: %s", invoice.Usage.PeriodEndsAt)
	})

	t.Run("OR-J24-S22/usage-after-a-credit-lot-lapses-never-draws-it", func(t *testing.T) {
		w := newWorld(t, calendarMonths, func(w *world) {
			now := w.clock.Now().UTC()
			w.clock.Advance(now.Truncate(24 * time.Hour).Add(36 * time.Hour).Sub(now))
		})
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

	t.Run("OR-J24-S23/a-stream-keeps-refused-items-numbers-and-codes-within-its-bound", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		usageMeter(t, w.alpha, 100)
		stream := newStream()
		// Four syncs of a thousand refused items each: the oldest receipt goes
		// past the bound, and the stream keeps syncing.
		first := int64(1)
		for round := range 4 {
			items := make([]billing.UsageItem, billing.MaxSyncUsageItems)
			for i := range items {
				items[i] = usageInput(billing.CustomerID{}, fmt.Sprintf("bad-%d-%d", round, i), 1)
			}
			out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Usage: numbered(first, items...)})
			require.EqualValues(t, first+int64(len(items))-1, out.Usage.ThroughN)
			require.Len(t, out.Usage.Refused, len(items))
			first += int64(len(items))
		}
		settleUsage(t, w.alpha, stream, numbered(first, usageInput(customer, "good", 1))...)
		balance(t, w.alpha, customer, 900, 100, 1000)

		// The newest refused item's resend answers its code from the receipt.
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream,
			Usage: numbered(first-1, usageInput(billing.CustomerID{}, "bad-3-999", 1), usageInput(customer, "good", 1))})
		refused := refusedItem(t, out, first-1)
		require.Equal(t, http.StatusBadRequest, refused.Status)
		require.Equal(t, billing.CodeInvalidParam, refused.Error.Code)
		require.Len(t, out.Usage.Refused, 1, "the settled item answers as settled")
		// The oldest receipt is gone: its item answers as settled, and posts
		// nothing again.
		out = syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Usage: numbered(1, usageInput(billing.CustomerID{}, "bad-0-0", 1))})
		require.Empty(t, out.Usage.Refused)
		balance(t, w.alpha, customer, 900, 100, 1000)
	})

	t.Run("OR-J24-S24/views-answer-per-customer-and-a-host-stated-set-claims-only-money", func(t *testing.T) {
		w := newWorld(t)
		applyLimits(t, w.alpha, unitPlan)
		usageMeter(t, w.alpha, 100)
		one, _ := fundedCustomer(t, w)
		two, _ := fundedCustomer(t, w)
		for _, c := range []billing.CustomerID{one, two} {
			grantLimitProduct(t, w.alpha, c, "plan", 24)
		}
		stated := billing.ViewParams{CustomerID: one, Invoker: one.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD"}
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{workView(one), workView(two), stated}})
		require.Len(t, out.Views, 2, "one view per customer and currency")
		for i, c := range []billing.CustomerID{one, two} {
			set := out.LimitSets[i]
			require.NotNil(t, set)
			require.Nil(t, set.Refusal)
			require.Equal(t, "balance", set.Limits[0])
			require.Contains(t, set.Limits, "quota")
			require.Equal(t, billing.DenyInsufficientBalance, set.BalanceDenyCode)
			require.EqualValues(t, 1000, lineOf(t, viewOf(t, out, c), "balance").Remaining)
			require.EqualValues(t, 100, lineOf(t, viewOf(t, out, c), "quota").Remaining)
		}
		require.NotContains(t, out.LimitSets[2].Limits, "quota", "a host-stated request claims no named-unit limit")
		balance(t, w.alpha, one, 1000, 0, 1000)
	})
	t.Run("OR-J24-S25/changing-the-customers-tier-keeps-metered-usage-in-the-current-month", func(t *testing.T) {
		w := newWorld(t, goldTrust)
		usageMeter(t, w.alpha, 100)
		setGoldSpendLimits(t, w)
		customer := billing.CustomerID(uuid.New())
		fund(t, w.alpha, customer, "funded", 10_000)
		req := computeView(customer)
		req.Invoker = "apiKey:plain"
		stream := newStream()
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{
			StreamID: stream, Usage: numbered(1, usageInput(customer, "before-promotion", 3)), Views: []billing.ViewParams{req},
		})
		require.Empty(t, out.Usage.Refused)
		require.Equal(t, []string{"balance", "free-month"}, out.LimitSets[0].Limits)
		require.EqualValues(t, 300, lineOf(t, viewOf(t, out, customer), "free-month").Used)

		setCustomerTier(t, w, customer, "USD", "gold")
		req.Invoker = "apiKey:gold"
		out = syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Views: []billing.ViewParams{req}})
		require.Equal(t, []string{"balance", "gold-month"}, out.LimitSets[0].Limits)
		require.EqualValues(t, 300, lineOf(t, viewOf(t, out, customer), "gold-month").Used,
			"metered usage earlier in the month still counts after promotion")
	})
	t.Run("OR-J24-S26/a-view-never-opens-a-session-and-the-first-use-opens-it-at-its-admission", func(t *testing.T) {
		w := newWorld(t)
		applyLimits(t, w.alpha, burstSession)
		customer := billing.CustomerID(uuid.New())
		grantLimitProduct(t, w.alpha, customer, "plan", 24)
		stream := newStream()
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Views: []billing.ViewParams{workView(customer)}})
		line := lineOf(t, viewOf(t, out, customer), "burst")
		require.Nil(t, line.WindowStartsAt, "a view opens no session")
		require.EqualValues(t, 100, line.Remaining)
		require.Nil(t, customerLimit(t, w.alpha, customer, "burst").WindowStartsAt)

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
		require.Nil(t, customerLimit(t, w.alpha, customer, "burst").WindowStartsAt, "the session ended and none opened")
	})
	t.Run("OR-J24-S27/admit-while-positive-admits-the-crossing-request-once", func(t *testing.T) {
		w := newWorld(t)
		applyLimits(t, w.alpha, crossingQuota)
		customer := billing.CustomerID(uuid.New())
		grantLimitProduct(t, w.alpha, customer, "plan", 24)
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
		require.Equal(t, billing.DenyLimitReached, after.Refusal().DenyCode)
		// The capture reports the admitted event type.
		require.NoError(t, crossing.Capture(t.Context(), &billing.CaptureUsage{Dimensions: map[string]int64{"units": 5}}))
		gateFlush(t, g)
		require.EqualValues(t, -3, customerLimit(t, w.alpha, customer, "quota").Remaining, "the crossing request settles in full")
	})
	t.Run("OR-J24-S29/concurrent-syncs-on-the-same-customers-never-deadlock", func(t *testing.T) {
		w := newWorld(t)
		applyLimits(t, w.alpha, unitPlan)
		setProductQuotaCapacity(t, w.alpha, "quota", 10)
		customers := []billing.CustomerID{billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())}
		for _, c := range customers {
			grantLimitProduct(t, w.alpha, c, "plan", 24)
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
						params.Holds = append(params.Holds, billing.UsageHold{CustomerID: c, Limit: "quota", Unit: "units", Amount: 1})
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
			require.EqualValues(t, 20, customerLimit(t, w.alpha, c, "quota").Used, "every report settled once")
		}
	})
	t.Run("OR-J24-S31/a-sync-with-a-held-customer-or-posting-lock-fails-fast-and-retries-once", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		usageMeter(t, w.alpha, 100)
		stream := newStream()
		syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream})

		type streamProgress struct {
			lastSync time.Time
			through  int64
		}
		progress := func() streamProgress {
			var p streamProgress
			require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT last_sync_at, settled_through_n FROM "+pgx.Identifier{w.schema, "usage_streams"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
				w.alpha.MerchantID().UUID(), stream.UUID()).Scan(&p.lastSync, &p.through))
			return p
		}
		failWhileHeld := func(query string, usage []billing.UsageItem) {
			t.Helper()
			before := progress()
			w.clock.Advance(time.Second)
			tx, err := w.pool.Begin(t.Context())
			require.NoError(t, err)
			defer func() { _ = tx.Rollback(context.Background()) }()
			tag, err := tx.Exec(t.Context(), query, w.alpha.MerchantID().UUID(), customer.UUID())
			require.NoError(t, err)
			require.EqualValues(t, 1, tag.RowsAffected(), "the row is held")

			started := time.Now()
			_, err = invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{StreamID: stream, Usage: usage})
			require.Less(t, time.Since(started), limits.SyncTimeout-time.Second, "the sync failed fast, before the commit guard")
			var failure *billing.StatusError
			require.ErrorAs(t, err, &failure)
			require.Equal(t, http.StatusServiceUnavailable, failure.Status)
			require.Equal(t, billing.CodeServiceUnavailable, failure.Code)
			require.Equal(t, before, progress(), "the stream was not renewed or advanced")
		}

		first := numbered(1, usageInput(customer, "behind-a-spend-lock", 1))
		failWhileHeld("SELECT id FROM "+pgx.Identifier{w.schema, "customers"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2 FOR NO KEY UPDATE", first)
		balance(t, w.alpha, customer, 1000, 0, 1000)
		out := settleUsage(t, w.alpha, stream, first...)
		require.EqualValues(t, 1, out.Usage.ThroughN)
		balance(t, w.alpha, customer, 900, 100, 1000)

		second := numbered(2, usageInput(customer, "behind-a-posting", 1))
		failWhileHeld("SELECT customer_id FROM "+pgx.Identifier{w.schema, "money_accounts"}.Sanitize()+" WHERE merchant_id = $1 AND customer_id = $2 FOR UPDATE", second)
		balance(t, w.alpha, customer, 900, 100, 1000)
		out = settleUsage(t, w.alpha, stream, second...)
		require.EqualValues(t, 2, out.Usage.ThroughN)
		balance(t, w.alpha, customer, 800, 200, 1000)
	})

	t.Run("OR-J24-S32/different-customer-tiers-are-enforced-at-their-catalog-capacities", func(t *testing.T) {
		w := newWorld(t, goldTrust)
		usageMeter(t, w.alpha, 100)
		setGoldSpendLimits(t, w)
		free, gold := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		fund(t, w.alpha, free, "funded", 10_000)
		fund(t, w.alpha, gold, "funded", 10_000)
		setCustomerTier(t, w, gold, "USD", "gold")

		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{computeView(free), computeView(gold)}})
		require.Equal(t, []string{"balance", "free-month"}, out.LimitSets[0].Limits)
		require.Equal(t, []string{"balance", "gold-month"}, out.LimitSets[1].Limits)
		require.EqualValues(t, 1000, lineOf(t, viewOf(t, out, free), "free-month").Capacity)
		require.EqualValues(t, 5000, lineOf(t, viewOf(t, out, gold), "gold-month").Capacity)

		freeWork := usageAdmission(free, "free-15", "compute", map[string]int64{"units": 15}, nil)
		requireLimitReached(t, admitOne(t, w.alpha, freeWork), "free-month")
		goldWork := usageAdmission(gold, "gold-15", "compute", map[string]int64{"units": 15}, nil)
		require.True(t, admitOne(t, w.alpha, goldWork).Allowed())
	})
	t.Run("OR-J24-S33/usage-without-a-grant-opens-no-window-and-a-lapsed-grants-windows-keep-counting", func(t *testing.T) {
		w := newWorld(t)
		applyLimits(t, w.alpha, lapsePlan)
		customer := billing.CustomerID(uuid.New())
		every := []string{"quota", "weekly", "recent", "visit", "ever"}
		// A free customer's heavy use opens no window of any kind: buying the
		// plan mid-week gives its whole capacity, and unpaid use starts no
		// session.
		settleUsage(t, w.alpha, newStream(), numbered(1, workReport(customer, "free", 500))...)
		grantLimitProduct(t, w.alpha, customer, "plan", 1)
		for _, key := range every {
			line := customerLimit(t, w.alpha, customer, key)
			require.Zero(t, line.Used, "%s counted usage from before any grant", key)
			require.Equal(t, line.Capacity, line.Remaining, key)
		}
		require.Nil(t, customerLimit(t, w.alpha, customer, "visit").WindowStartsAt, "unpaid use started no session")
		settleUsage(t, w.alpha, newStream(), numbered(1, workReport(customer, "granted", 10))...)
		for _, key := range every {
			require.EqualValues(t, 10, customerLimit(t, w.alpha, customer, key).Used, "granted usage opens and counts in %s", key)
		}
		w.clock.Advance(2 * time.Hour)
		page, err := invoke[*billing.ListPage[billing.CustomerLimit]](t.Context(), w.alpha, "ListCustomerLimits", billing.CustomerLimitListParams{CustomerID: customer})
		require.NoError(t, err)
		require.NotContains(t, limitKeys(page.Items), "quota", "a customer reads only the limits it is granted")
		require.NotContains(t, limitKeys(page.Items), "ever")
		// While the grant has lapsed nothing enforces the limits; usage counts
		// in the windows the grant opened while they last, and opens none.
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{workView(customer)}})
		require.NotContains(t, out.LimitSets[0].Limits, "quota", "a lapsed grant's limits bind nothing")
		settleUsage(t, w.alpha, newStream(), numbered(1, workReport(customer, "lapsed", 30))...)
		grantLimitProduct(t, w.alpha, customer, "plan", 24)
		quota := customerLimit(t, w.alpha, customer, "quota")
		require.EqualValues(t, 100, quota.Capacity)
		require.EqualValues(t, 40, quota.Used, "the day's window kept counting while the grant lapsed")
		require.EqualValues(t, 40, customerLimit(t, w.alpha, customer, "ever").Used, "so did the lifetime window the first grant reached")
		visit := customerLimit(t, w.alpha, customer, "visit")
		require.Zero(t, visit.Used, "the session ended with its hour, and lapsed use started none")
		require.Nil(t, visit.WindowStartsAt)
	})

	t.Run("OR-J24-S91/only-window-starts-the-clock-cannot-place-are-stored", func(t *testing.T) {
		w := newWorld(t)
		start := nextWeekday(w, time.Wednesday).Add(250 * time.Millisecond)
		advanceTo(w, start)
		applyLimits(t, w.alpha, everyKindPlan)
		customer := billing.CustomerID(uuid.New())
		grantLimitProduct(t, w.alpha, customer, "plan", 24*30)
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
			"ever":   {nil, nil},
			"week":   {ptr(monday), ptr(monday.Add(week))},
			"month":  {ptr(firstOfMonth), ptr(firstOfMonth.AddDate(0, 1, 0))},
		} {
			line := customerLimit(t, w.alpha, customer, key)
			require.EqualValues(t, 10, line.Used, key)
			require.Equal(t, want[0], line.WindowStartsAt, key)
			require.Equal(t, want[1], line.ResetsAt, key)
		}
		period := customerLimit(t, w.alpha, customer, "period")
		require.EqualValues(t, 10, period.Used)
		require.False(t, period.WindowStartsAt.After(start))
		require.True(t, period.ResetsAt.After(start))
		require.Equal(t, map[string][]time.Time{"quota": {second}, "visit": {second}}, storedStarts(t, w, customer),
			"only the first-use windows store their start")

		// A staff reset stores its start, and the next admission counts from it.
		w.clock.Advance(time.Second)
		resetAt := w.clock.Now().UTC().Truncate(time.Microsecond)
		reset, err := invoke[*billing.CustomerLimit](t.Context(), w.alpha, "ResetCustomerLimit", customer, billing.ResetCustomerLimitParams{Limit: "week", SourceID: "restart-week", Reason: "support ticket"})
		require.NoError(t, err)
		require.Equal(t, ptr(resetAt), reset.WindowStartsAt)
		require.Equal(t, ptr(monday.Add(week)), reset.ResetsAt)
		require.Zero(t, reset.Used)
		settleUsage(t, w.alpha, newStream(), numbered(1, workReport(customer, "after-reset", 5))...)
		require.EqualValues(t, 5, customerLimit(t, w.alpha, customer, "week").Used)
		require.EqualValues(t, 15, customerLimit(t, w.alpha, customer, "month").Used)

		// A first-use window's next tile stores its start; a session opens anew.
		advanceTo(w, start.Add(time.Hour))
		settleUsage(t, w.alpha, newStream(), numbered(1, workReport(customer, "next-hour", 3))...)
		for _, key := range []string{"quota", "visit"} {
			line := customerLimit(t, w.alpha, customer, key)
			require.EqualValues(t, 3, line.Used, key)
			require.Equal(t, ptr(second.Add(time.Hour)), line.WindowStartsAt, key)
			require.Equal(t, ptr(second.Add(2*time.Hour)), line.ResetsAt, key)
		}
		require.Equal(t, map[string][]time.Time{
			"quota": {second, second.Add(time.Hour)},
			"visit": {second, second.Add(time.Hour)},
			"week":  {resetAt},
		}, storedStarts(t, w, customer))
	})

	t.Run("OR-J24-S92/a-lapsed-grant-counts-usage-in-the-windows-its-access-reached-used-or-not", func(t *testing.T) {
		w := newWorld(t)
		start := nextWeekday(w, time.Monday)
		advanceTo(w, start)
		applyLimits(t, w.alpha, lapsePlan)
		soon, late := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		// Neither uses the plan in the hour it holds it.
		grantLimitProduct(t, w.alpha, soon, "plan", 1)
		grantLimitProduct(t, w.alpha, late, "plan", 1)

		// A minute after the grant ends, its week, rolling hour and lifetime
		// still reach back to it: they count the use. It opens no first-use
		// window or session.
		advanceTo(w, start.Add(61*time.Minute))
		settleUsage(t, w.alpha, newStream(), numbered(1, workReport(soon, "a-minute-after", 30))...)
		grantLimitProduct(t, w.alpha, soon, "plan", 24)
		for key, used := range map[string]int64{"weekly": 30, "recent": 30, "ever": 30, "quota": 0, "visit": 0} {
			require.EqualValues(t, used, customerLimit(t, w.alpha, soon, key).Used, key)
		}
		require.Nil(t, customerLimit(t, w.alpha, soon, "quota").WindowStartsAt)
		require.Nil(t, customerLimit(t, w.alpha, soon, "visit").WindowStartsAt)

		// Two hours after it ended, the rolling hour no longer does.
		advanceTo(w, start.Add(3*time.Hour))
		settleUsage(t, w.alpha, newStream(), numbered(1, workReport(late, "hours-after", 30))...)
		grantLimitProduct(t, w.alpha, late, "plan", 24)
		for key, used := range map[string]int64{"weekly": 30, "recent": 0, "ever": 30, "quota": 0, "visit": 0} {
			require.EqualValues(t, used, customerLimit(t, w.alpha, late, key).Used, key)
		}
		require.Empty(t, storedStarts(t, w, late))
	})

	t.Run("OR-J24-S34/a-full-backlog-across-a-thousand-customers-settles-whole-across-syncs", func(t *testing.T) {
		w := newWorld(t)
		usageMeter(t, w.alpha, 1)
		items := make([]billing.UsageItem, billing.MaxSyncUsageItems)
		for i := range items {
			items[i] = usageInput(billing.CustomerID(uuid.New()), fmt.Sprintf("backlog-%d", i), 1)
		}
		items = numbered(1, items...)
		stream := newStream()
		// Each sync settles a prefix, at least a chunk, within its time, and
		// the next carries the rest, as a gate sends it.
		through, syncs := int64(0), 0
		for through < int64(len(items)) {
			require.Less(t, syncs, len(items)/usagestreams.UsageChunkCustomers, "every sync settles at least a chunk")
			out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Usage: items[through:]})
			syncs++
			require.Empty(t, out.Usage.Refused)
			require.Greater(t, out.Usage.ThroughN, through, "the sync made progress")
			through = out.Usage.ThroughN
		}
		// A resend of the whole backlog answers it as settled and charges
		// nothing again.
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Usage: items})
		require.Empty(t, out.Usage.Refused)
		require.EqualValues(t, len(items), out.Usage.ThroughN)
		require.EqualValues(t, len(items), storeCount(t, w, "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = {m}"), "every item settled exactly once")
	})

	t.Run("OR-J24-S70/a-sync-out-of-time-settles-a-prefix-and-the-next-continues-where-it-stopped", func(t *testing.T) {
		w := newWorld(t)
		usageMeter(t, w.alpha, 1)
		stream := newStream()
		// Two chunks' customers, an item of the second refused alone, and one
		// past a gap.
		chunk := usagestreams.UsageChunkCustomers
		items := make([]billing.UsageItem, chunk+chunk/2)
		for i := range items {
			items[i] = usageInput(billing.CustomerID(uuid.New()), fmt.Sprintf("prefix-%d", i), 1)
		}
		bad := int64(chunk + 11)
		items[bad-1] = usageInput(billing.CustomerID{}, "no-customer", 1)
		items = numbered(1, items...)
		gap := int64(len(items) + 2)
		sent := append(slices.Clone(items), numbered(gap, usageInput(billing.CustomerID(uuid.New()), "past-a-gap", 1))...)
		events := func() uint64 {
			return storeCount(t, w, "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = {m}")
		}
		// The first chunk ends past the sync's usage budget, as under load.
		var slow sync.Once
		t.Cleanup(failpoint.Set(func(_ context.Context, site failpoint.Site) error {
			if site.Point == failpoint.AfterChunk && site.Kind == usagestreams.FailpointKind && site.Operation == stream.UUID() {
				slow.Do(func() { time.Sleep(usagestreams.UsageBudget) })
			}
			return nil
		}))
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Usage: sent})
		require.EqualValues(t, chunk, out.Usage.ThroughN, "the sync settled its first chunk and started no other")
		require.Empty(t, out.Usage.Refused, "an item it left is neither settled nor refused, nor is the gap past it")
		require.EqualValues(t, chunk, events())

		// The next sync continues where it stopped: the rest settles, the
		// item refused alone, and the gap is refused once all before it settled.
		out = syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Usage: sent[chunk:]})
		require.EqualValues(t, len(items), out.Usage.ThroughN)
		require.Len(t, out.Usage.Refused, 2)
		require.Equal(t, bad, out.Usage.Refused[0].N)
		require.Equal(t, http.StatusBadRequest, out.Usage.Refused[0].Status)
		require.Equal(t, billing.CodeInvalidParam, out.Usage.Refused[0].Error.Code)
		require.Equal(t, gap, out.Usage.Refused[1].N)
		require.Equal(t, http.StatusConflict, out.Usage.Refused[1].Status)
		require.Equal(t, billing.CodeUsageOutOfOrder, out.Usage.Refused[1].Error.Code)
		require.EqualValues(t, len(items)-1, events(), "each settled item once")

		// A resend of all of it answers each settlement from its receipt and
		// charges nothing again.
		out = syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Usage: items})
		require.EqualValues(t, len(items), out.Usage.ThroughN)
		require.Len(t, out.Usage.Refused, 1)
		require.Equal(t, bad, out.Usage.Refused[0].N)
		require.Equal(t, billing.CodeInvalidParam, out.Usage.Refused[0].Error.Code)
		require.EqualValues(t, len(items)-1, events())
	})

}

func TestLimitArchive(t *testing.T) {
	t.Run("OR-J31-S14/open-limit-windows-and-staff-resets-move-with-the-book", func(t *testing.T) {
		source := newWorld(t)
		now := source.clock.Now().UTC()
		advanceTo(source, time.Date(now.Year(), now.Month(), 15, 12, 0, 0, 0, time.UTC))
		applyLimits(t, source.alpha, `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
limits:
  ever:
    capacity: '1000'
    meter: work
    unit: requests
    reset: {kind: lifetime}
  monthly:
    capacity: '100'
    meter: work
    unit: requests
    reset: {kind: month}
products:
  plan: {display_name: Plan, entitlements: [ever, monthly]}
  metered: {display_name: Metered, prices: {work: {kind: metered, currency: USD, metered: {meter: work, pricing: {model: dynamic}}}}}
`)
		customer := billing.CustomerID(uuid.New())
		grantLimitProduct(t, source.alpha, customer, "plan", 24*30)
		use := func(key string, units int64) {
			item := workReport(customer, key, units)
			item.Amount = ptr(int64(0))
			stream := newStream()
			settleUsage(t, source.alpha, stream, numbered(1, item)...)
			syncUsage(t, source.alpha, billing.SyncUsageParams{StreamID: stream, Close: true})
		}
		use("before-reset", 100)
		require.Zero(t, customerLimit(t, source.alpha, customer, "monthly").Remaining)
		source.clock.Advance(time.Second)
		params := billing.ResetCustomerLimitParams{Limit: "monthly", SourceID: "monthly-reset", Reason: "support ticket"}
		reset, err := invoke[*billing.CustomerLimit](t.Context(), source.alpha, "ResetCustomerLimit", customer, params)
		require.NoError(t, err)
		require.EqualValues(t, 100, reset.Remaining)
		use("after-reset", 20)
		ever, monthly := customerLimit(t, source.alpha, customer, "ever"), customerLimit(t, source.alpha, customer, "monthly")
		require.EqualValues(t, 120, ever.Used)
		require.EqualValues(t, 20, monthly.Used)
		require.Equal(t, reset.WindowStartsAt, monthly.WindowStartsAt)

		archive := archiveBytes(t, source.alpha)
		restored, target := archiveTarget(t, source)
		advanceTo(restored, source.clock.Now())
		_, err = importArchive(t.Context(), target, bytes.NewReader(archive))
		require.NoError(t, err)
		require.Equal(t, ever, customerLimit(t, target, customer, "ever"))
		require.Equal(t, monthly, customerLimit(t, target, customer, "monthly"))
		restored.clock.Advance(time.Second)
		retried, err := invoke[*billing.CustomerLimit](t.Context(), target, "ResetCustomerLimit", customer, params)
		require.NoError(t, err)
		require.Equal(t, monthly, *retried, "a restored reset key replays without resetting again")
	})
}
