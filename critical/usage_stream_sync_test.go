//go:build integration

package critical_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/modules/limits"
	"github.com/stretchr/testify/require"
)

// computeView asks for a customer's view for compute requests.
func computeView(customer billing.CustomerID) billing.ViewParams {
	return billing.ViewParams{CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD", EventType: ptr("compute")}
}

// workView asks for a customer's view for work requests (unitPlan).
func workView(customer billing.CustomerID) billing.ViewParams {
	return billing.ViewParams{CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD", EventType: ptr("work")}
}

// viewOf is an answer's view of a customer.
func viewOf(t *testing.T, out *billing.SyncUsageResult, customer billing.CustomerID) billing.View {
	t.Helper()
	for _, v := range out.Views {
		if v.CustomerID == customer {
			return v
		}
	}
	require.Failf(t, "no view", "%s: %+v", customer, out.Views)
	return billing.View{}
}

// lineOf is a view's line of a limit.
func lineOf(t *testing.T, v billing.View, limit string) billing.ViewLimit {
	t.Helper()
	for _, l := range v.Limits {
		if l.Limit == limit {
			return l
		}
	}
	require.Failf(t, "no line", "%s: %+v", limit, v.Limits)
	return billing.ViewLimit{}
}

// quotaPlan is a lifetime quota of work units: a gate's usage holds on it
// count while its stream is live.
const quotaPlan = `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
limits:
  quota:
    capacity: '1000'
    meter: work
    unit: units
    reset: {kind: lifetime}
products:
  plan: {display_name: Plan, entitlements: [quota]}
`

// quotaHold is a usage hold of amount on the customer's quota.
func quotaHold(customer billing.CustomerID, amount int64) []billing.UsageHold {
	return []billing.UsageHold{{CustomerID: customer, Limit: "quota", Unit: "units", Amount: amount}}
}

// grantQuota declares quotaPlan and gives the customer its quota.
func grantQuota(t *testing.T, w *world, customer billing.CustomerID) {
	t.Helper()
	applyLimits(t, w.alpha, quotaPlan)
	grantLimitProduct(t, w.alpha, customer, "plan", 24)
}

func TestUsageStreamSyncs(t *testing.T) {
	t.Run("OR-J24-S06/a-lost-reply-resends-a-gap-is-refused", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		usageMeter(t, w.alpha, 100)
		stream := newStream()
		first := numbered(1, usageInput(customer, "a", 1), usageInput(customer, "b", 1), usageInput(customer, "c", 1))
		settleUsage(t, w.alpha, stream, first...)
		balance(t, w.alpha, customer, 700, 300, 1000)
		// The reply was lost: the gate resends its unacknowledged items with
		// the next one, and only the new one settles.
		out := settleUsage(t, w.alpha, stream, append(first, numbered(4, usageInput(customer, "d", 1))...)...)
		require.EqualValues(t, 4, out.Usage.ThroughN)
		balance(t, w.alpha, customer, 600, 400, 1000)
		// A gap is refused and settles nothing; the item that fills it does.
		gap := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Usage: numbered(6, usageInput(customer, "f", 1))})
		require.EqualValues(t, 4, gap.Usage.ThroughN)
		refused := refusedItem(t, gap, 6)
		require.Equal(t, http.StatusConflict, refused.Status)
		require.Equal(t, billing.CodeUsageOutOfOrder, refused.Error.Code)
		balance(t, w.alpha, customer, 600, 400, 1000)
		settleUsage(t, w.alpha, stream, numbered(5, usageInput(customer, "e", 1), usageInput(customer, "f", 1))...)
		balance(t, w.alpha, customer, 400, 600, 1000)
	})

	t.Run("OR-J24-S07/a-new-process-resends-a-dead-streams-outbox-once", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		usageMeter(t, w.alpha, 100)
		stream := newStream()
		grantQuota(t, w, customer)
		outbox := numbered(1, usageInput(customer, "a", 1), usageInput(customer, "b", 2), usageInput(customer, "c", 3))
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Usage: outbox[:2], Views: []billing.ViewParams{computeView(customer)},
			Holds: quotaHold(customer, 100)})
		require.Empty(t, out.Usage.Refused)
		balance(t, w.alpha, customer, 700, 300, 1000)
		require.EqualValues(t, 100, customerLimit(t, w.alpha, customer, "quota").Held)
		// The process dies with item 3 unsent and a request open; once the
		// stream stops syncing its usage hold counts nowhere.
		w.clock.Advance(limits.StreamLifetime + time.Second)
		require.Zero(t, customerLimit(t, w.alpha, customer, "quota").Held)
		balance(t, w.alpha, customer, 700, 300, 1000)
		// Its successor resends the outbox against the dead stream with close:
		// the first two answer their receipts, the third settles as late
		// usage, and the close clears its usage holds for good.
		out = syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Usage: outbox, Close: true})
		require.EqualValues(t, 3, out.Usage.ThroughN)
		require.Empty(t, out.Usage.Refused)
		require.False(t, out.Stream.ExpiresAt.After(w.clock.Now()), "a closed stream has ended")
		balance(t, w.alpha, customer, 400, 600, 1000)
		require.Zero(t, customerLimit(t, w.alpha, customer, "quota").Held)
		again := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Usage: outbox})
		require.Empty(t, again.Usage.Refused)
		balance(t, w.alpha, customer, 400, 600, 1000)
	})
	t.Run("OR-J24-S08/a-batch-job-that-loses-its-first-reply-posts-once", func(t *testing.T) {
		w := newWorld(t, calendarMonths)
		customer, _ := fundedCustomer(t, w)
		usageMeter(t, w.alpha, 100)
		stream := newStream()
		// A batch job numbers its items from its own cursor.
		batch := numbered(9041, usageInput(customer, "row-9041", 1), usageInput(customer, "row-9042", 1))
		settleUsage(t, w.alpha, stream, batch...)
		out := settleUsage(t, w.alpha, stream, batch...)
		require.EqualValues(t, 9042, out.Usage.ThroughN)
		balance(t, w.alpha, customer, 800, 200, 1000)
		fleet := startFleet(t, w)
		nextMonth(w)
		postDays(t, fleet)
		require.Len(t, usageDeductions(t, w.alpha, customer), 1)
		balance(t, w.alpha, customer, 800, 0, 800)
	})

	t.Run("OR-J24-S09/a-batch-is-priced-on-its-total", func(t *testing.T) {
		w := newWorld(t)
		customer := billing.CustomerID(uuid.New())
		fund(t, w.alpha, customer, "funded", 1_000_000)
		product, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "tokens", DisplayName: "Tokens"})
		require.NoError(t, err)
		_, err = setMeterAndPrice(t.Context(), w.alpha, "tokens", billing.SetMeterParams{EventType: "chat", ValueProperty: "input_tokens", Aggregation: catalog.AggregationSum}, billing.CreatePriceParams{Kind: catalog.PriceMetered, ProductID: product.ID, Metered: &catalog.MeteredPrice{MeteredTerms: catalog.MeteredTerms{Pricing: catalog.RatePrice{Model: catalog.ModelPerUnit,
			PerUnit: &catalog.PerUnitPrice{UnitAmount: 150_000, DivideBy: 1_000_000}}}}, Currency: "USD"},
		)
		require.NoError(t, err)
		items := make([]billing.UsageItem, 1000)
		for i := range items {
			items[i] = billing.UsageItem{CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD",
				EventType: "chat", Dimensions: map[string]int64{"input_tokens": 1234}, Source: "critical", SourceID: fmt.Sprintf("req-%d", i)}
		}
		settleUsage(t, w.alpha, newStream(), numbered(1, items...)...)
		// 1,234,000 tokens at $0.15 per million.
		balance(t, w.alpha, customer, 1_000_000-185_100, 185_100, 1_000_000)
	})

	t.Run("OR-J24-S10/periods-and-rate-card-revisions-are-priced-apart", func(t *testing.T) {
		w := newWorld(t)
		product, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "graduated", DisplayName: "Graduated"})
		require.NoError(t, err)
		ten := int64(10)
		_, err = setMeterAndPrice(t.Context(), w.alpha, "graduated", billing.SetMeterParams{EventType: "graduated", ValueProperty: "units", Aggregation: catalog.AggregationSum}, billing.CreatePriceParams{Kind:

		// Two items of 8 units in two pricing periods (30-day tiles from the
		// epoch): each is priced in its own period's first tier.
		catalog.PriceMetered, ProductID: product.ID, Metered: &catalog.MeteredPrice{MeteredTerms: catalog.MeteredTerms{Pricing: catalog.RatePrice{Model: catalog.ModelTiered,
			Tiered: &catalog.TieredPrice{Mode: catalog.TierModeGraduated, Tiers: []catalog.RateTier{{UpTo: &ten, UnitAmount: 1}, {UnitAmount: 100}}}}}}, Currency: "USD"},
		)
		require.NoError(t, err)

		periods := billing.CustomerID(uuid.New())
		fund(t, w.alpha, periods, "periods", 1000)
		now := w.clock.Now().UTC()
		start := time.Unix(now.Unix()-now.Unix()%(30*24*3600), 0).UTC()
		late := billing.UsageItem{CustomerID: periods, Invoker: periods.String(), Currency: "USD", EventType: "graduated", Dimensions: map[string]int64{"units": 8}, Source: "critical", SourceID: "late", OccurredAt: start.Add(-time.Hour)}
		current := late
		current.SourceID, current.OccurredAt = "current", time.Time{}
		settleUsage(t, w.alpha, newStream(), numbered(1, late, current)...)
		balance(t, w.alpha, periods, 1000-16, 16, 1000)
	})

	t.Run("OR-J24-S11/a-period-posts-once-at-its-end-and-a-top-up-posts-nothing", func(t *testing.T) {
		w := newWorld(t, calendarMonthsAtMonthEnd)
		customer, _ := fundedCustomer(t, w)
		usageMeter(t, w.alpha, 100)
		stream := newStream()
		settleUsage(t, w.alpha, stream, numbered(1, usageInput(customer, "a", 2))...)
		balance(t, w.alpha, customer, 800, 200, 1000)
		// Until it posts, the usage is pending: a view leaves what remains.
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Views: []billing.ViewParams{computeView(customer)}})
		require.EqualValues(t, 800, lineOf(t, viewOf(t, out, customer), catalog.BalanceLimit).Remaining)

		// A top-up posts nothing: the usage stays pending.
		w.clock.Advance(time.Minute)
		fund(t, w.alpha, customer, "top-up", 500)
		balance(t, w.alpha, customer, 1300, 200, 1500)
		require.Empty(t, usageDeductions(t, w.alpha, customer))
		settleUsage(t, w.alpha, stream, numbered(2, usageInput(customer, "b", 1))...)
		balance(t, w.alpha, customer, 1200, 300, 1500)

		// The period's usage posts once, at its end.
		fleet := startFleet(t, w)
		postDays(t, fleet)
		require.Empty(t, usageDeductions(t, w.alpha, customer), "the period has not ended")
		now := w.clock.Now().UTC()
		_, end := monthOf(now)
		nextDay(w)
		postDays(t, fleet)
		balance(t, w.alpha, customer, 1200, 0, 1200)
		deductions := usageDeductions(t, w.alpha, customer)
		require.Len(t, deductions, 1)
		require.EqualValues(t, -300, deductions[0].Amount)
		invoice := postedOn(t, w.alpha, deductions[0])
		require.True(t, invoice.Usage.PeriodEndsAt.Equal(end), "the period's invoice: %s", invoice.Usage.PeriodEndsAt)
		require.Equal(t, [2]any{int64(300), billing.InvoicePaid}, [2]any{invoice.Total, invoice.Status})
		same(t, []meteredLine{{meter: "compute", quantity: 3, amount: 300}}, periodless(t, now, invoice))
		postDays(t, fleet)
		require.Len(t, usageDeductions(t, w.alpha, customer), 1, "a posted period posts nothing again")
	})

	t.Run("OR-J24-S71/usage-past-the-balance-is-pending-and-posts-as-owed", func(t *testing.T) {
		w := newWorld(t, calendarMonthsAtMonthEnd)
		customer, _ := fundedCustomer(t, w)
		usageMeter(t, w.alpha, 100)
		// Gates decide on views that lag settled usage by a few syncs: usage
		// can settle past zero. It is pending, and the balance shows it.
		settleUsage(t, w.alpha, newStream(), numbered(1, usageInput(customer, "past-zero", 15))...)
		balance(t, w.alpha, customer, -500, 1500, 1000)
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{computeView(customer)}})
		require.EqualValues(t, -500, lineOf(t, viewOf(t, out, customer), catalog.BalanceLimit).Remaining)
		// The period's end posting takes the balance and leaves the rest owed,
		// due on the period's invoice.
		fleet := startFleet(t, w)
		nextDay(w)
		postDays(t, fleet)
		balance(t, w.alpha, customer, 0, 0, 0)
		require.EqualValues(t, 500, owed(t, w.alpha, customer))
		deductions := usageDeductions(t, w.alpha, customer)
		require.Len(t, deductions, 2, "the lot's spend and the owed accrual")
		// The owed leg's id adds its share (meter and period) to the posting's.
		posting := func(id string) string { p, _, _ := strings.Cut(id, "/"); return p }
		require.Equal(t, posting(deductions[0].SourceID), posting(deductions[1].SourceID), "one posting took it all")
		require.ElementsMatch(t, []int64{-1000, 500}, []int64{deductions[0].Amount, deductions[1].Amount})
		invoice := postedOn(t, w.alpha, deductions[0])
		require.Equal(t, [3]any{int64(1500), billing.InvoiceOpen, int64(500)}, [3]any{invoice.Total, invoice.Status, invoice.Usage.AmountDue})
	})

	t.Run("OR-J24-S14/views-of-an-occasional-customer-reserve-nothing-and-show-what-settled", func(t *testing.T) {
		w := newWorld(t)
		applyLimits(t, w.alpha, unitPlan)
		customer := billing.CustomerID(uuid.New())
		grantLimitProduct(t, w.alpha, customer, "plan", 24)
		settleUsage(t, w.alpha, newStream(), numbered(1, workReport(customer, "opens", 1))...)
		gates := make([]billing.UsageStreamID, 10)
		for i := range gates {
			gates[i] = newStream()
			out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: gates[i], Views: []billing.ViewParams{workView(customer)}})
			require.NotNil(t, out.LimitSets[0])
			require.Nil(t, out.LimitSets[0].Refusal)
			require.Contains(t, out.LimitSets[0].Limits, "quota")
			require.EqualValues(t, 99, lineOf(t, viewOf(t, out, customer), "quota").Remaining, "each process sees what is left")
			require.Equal(t, i+2, out.Gates, "every live stream counts, the batch job's too")
		}
		require.Zero(t, customerLimit(t, w.alpha, customer, "quota").Held, "views reserve nothing")

		// A batch settles 95 units: each process's next view shows it.
		settleUsage(t, w.alpha, newStream(), numbered(1, workReport(customer, "batch", 95))...)
		for _, gate := range gates {
			out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: gate, Views: []billing.ViewParams{workView(customer)}})
			line := lineOf(t, viewOf(t, out, customer), "quota")
			require.EqualValues(t, 96, line.Used)
			require.EqualValues(t, 4, line.Remaining)
		}
	})
	t.Run("OR-J24-S16/a-closed-stream-settles-and-clears-its-usage-holds", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		usageMeter(t, w.alpha, 100)
		grantQuota(t, w, customer)
		stream := newStream()
		syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Holds: quotaHold(customer, 200)})
		require.EqualValues(t, 200, customerLimit(t, w.alpha, customer, "quota").Held)
		balance(t, w.alpha, customer, 1000, 0, 1000)

		// A sync with close settles its usage, then clears its usage holds
		// and ends it, long before it would expire.
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Usage: numbered(1, usageInput(customer, "last", 1)), Close: true})
		require.EqualValues(t, 1, out.Usage.ThroughN)
		require.Empty(t, out.Usage.Refused)
		require.False(t, out.Stream.ExpiresAt.After(w.clock.Now()), "a closed stream has ended")
		require.Zero(t, customerLimit(t, w.alpha, customer, "quota").Held)
		balance(t, w.alpha, customer, 900, 100, 1000)

		// Usage against a closed stream still settles, in full, and its usage
		// holds stay clear.
		out = syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Usage: numbered(2, usageInput(customer, "late", 1)),
			Holds: quotaHold(customer, 100)})
		require.EqualValues(t, 2, out.Usage.ThroughN)
		require.Zero(t, customerLimit(t, w.alpha, customer, "quota").Held)
		balance(t, w.alpha, customer, 800, 200, 1000)
		again := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Close: true})
		require.EqualValues(t, 2, again.Usage.ThroughN)
		sameInstant(t, out.Stream.ExpiresAt, again.Stream.ExpiresAt, "a stream closes once")
	})

	t.Run("OR-J24-S37/a-batch-reporters-usage-only-sync-answers-as-before", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		usageMeter(t, w.alpha, 100)
		// The shape a batch reporter sends: a stream id and numbered usage,
		// nothing else.
		stream := newStream()
		items := numbered(1, usageInput(customer, "fee-1", 1), usageInput(customer, "fee-2", 2))
		out, err := invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{StreamID: stream, Usage: items})
		require.NoError(t, err)
		require.EqualValues(t, 2, out.Usage.ThroughN)
		require.Empty(t, out.Usage.Refused)
		require.Empty(t, out.Views)
		require.Empty(t, out.LimitSets)
		balance(t, w.alpha, customer, 700, 300, 1000)
		again, err := invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{StreamID: stream, Usage: items})
		require.NoError(t, err)
		require.EqualValues(t, 2, again.Usage.ThroughN)
		require.Empty(t, again.Usage.Refused, "a resend answers its receipt")
		changed := items[1]
		changed.Dimensions = map[string]int64{"units": 3}
		out, err = invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{StreamID: stream, Usage: []billing.UsageItem{items[0], changed}})
		require.NoError(t, err)
		require.Len(t, out.Usage.Refused, 1)
		require.Equal(t, billing.CodeIdempotencyKeyReused, refusedItem(t, out, 2).Error.Code)
		require.Equal(t, http.StatusUnprocessableEntity, out.Usage.Refused[0].Status)
		require.Equal(t, "usage[1]", *out.Usage.Refused[0].Error.Param)
		balance(t, w.alpha, customer, 700, 300, 1000)
		out = syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Usage: []billing.UsageItem{changed}})
		require.Len(t, out.Usage.Refused, 1)
		refused := refusedItem(t, out, 2)
		require.Equal(t, http.StatusUnprocessableEntity, refused.Status)
		require.Equal(t, billing.CodeIdempotencyKeyReused, refused.Error.Code)
		require.Equal(t, "usage item 2 was settled with other terms", refused.Error.Message)
		require.Equal(t, "usage[0]", *refused.Error.Param)
		balance(t, w.alpha, customer, 700, 300, 1000)
		out = syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Usage: items[:1]})
		require.Empty(t, out.Usage.Refused)
		balance(t, w.alpha, customer, 700, 300, 1000)
	})

	t.Run("OR-J24-S38/batch-and-invoker-usage-accumulates-in-the-same-tier-limit", func(t *testing.T) {
		w := newWorld(t, goldTrust)
		usageMeter(t, w.alpha, 100)
		setGoldSpendLimits(t, w)
		customer := billing.CustomerID(uuid.New())
		fund(t, w.alpha, customer, "funded", 10_000)
		setCustomerTier(t, w, customer, "USD", "gold")
		attributed := computeView(customer)
		attributed.Invoker = "apiKey:customer"
		work := usageInput(customer, "attributed", 2)
		work.Invoker = attributed.Invoker
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{
			StreamID: newStream(), Usage: numbered(1, usageInput(customer, "batch", 3), work),
			Views: []billing.ViewParams{computeView(customer), attributed},
		})
		require.Empty(t, out.Usage.Refused)
		require.Equal(t, []string{"balance", "gold-month"}, out.LimitSets[0].Limits)
		require.Equal(t, out.LimitSets[0].Limits, out.LimitSets[1].Limits)
		require.EqualValues(t, 500, lineOf(t, viewOf(t, out, customer), "gold-month").Used)
	})

	t.Run("OR-J24-S42/missing-fx-refuses-only-the-affected-view-and-capture-needs-none", func(t *testing.T) {
		fx := &switchableFX{RoundTripper: fixedFX(t)}
		fx.down.Store(true)
		w := newWorld(t, goldTrust, func(w *world) { w.deps.FXTransport = fx })
		usageMeter(t, w.alpha, 100)
		setTierSpendLimit(t, w.alpha, "hourly", "gold", "JPY", 1_000_000, catalog.LimitReset{
			Kind: catalog.ResetRolling, WindowSeconds: 3600,
		})
		plain, _ := fundedCustomer(t, w)
		gold, _ := fundedCustomer(t, w)
		setCustomerTier(t, w, gold, "JPY", "gold")
		settleUsage(t, w.alpha, newStream(), numbered(1, usageInput(plain, "plain", 1))...)

		btc := computeView(plain)
		btc.Currency = "BTC"
		agent := computeView(plain)
		agent.InvokerType = "agent"
		goldJPY := computeView(gold)
		goldJPY.Currency, goldJPY.EventType = "JPY", nil
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{
			btc, agent, computeView(gold), goldJPY, computeView(plain),
		}})
		require.Len(t, out.RefusedViews, 3)
		require.Equal(t, billing.CodeCurrencyUnsupported, out.RefusedViews[0].Error.Code)
		require.Equal(t, billing.CodeInvalidParam, out.RefusedViews[1].Error.Code)
		for i, refusal := range out.RefusedViews {
			require.Equal(t, i, refusal.Index)
			require.Nil(t, out.LimitSets[i])
		}
		require.NotNil(t, out.LimitSets[3], "the JPY view needs no conversion")
		require.Contains(t, out.LimitSets[3].Limits, "hourly")
		require.NotNil(t, out.LimitSets[4], "the other customer's USD view has no JPY limit")

		// Intake prices nothing, so capture needs no conversion; the rated
		// spend converts when it is read.
		stream := newStream()
		items := numbered(1, usageInput(gold, "gold", 2))
		settleUsage(t, w.alpha, stream, items...)
		balance(t, w.alpha, gold, 800, 200, 1000)
		fx.down.Store(false)
		// The successful production refresh clears the cached upstream failure.
		require.NoError(t, engine.Graph(w.engine).Runtime.FXProvider.Refresh(t.Context()))
		settleUsage(t, w.alpha, stream, items...)
		balance(t, w.alpha, gold, 800, 200, 1000)
		require.EqualValues(t, 2, customerLimit(t, w.alpha, gold, "hourly").Used, "one capture of 200 USD native units at a 1:1 rate is 2 JPY native units")
	})

	t.Run("OR-J24-S43/usage-counts-on-the-correct-side-of-a-millisecond-limit-reset", func(t *testing.T) {
		w := newWorld(t)
		usageMeter(t, w.alpha, 100)
		setTierSpendLimit(t, w.alpha, "weekly", "free", "USD", 1_000_000, catalog.LimitReset{Kind: catalog.ResetWeek})
		customer, _ := fundedCustomer(t, w)
		boundary := w.clock.Now().Truncate(time.Second).Add(time.Second + 500*time.Millisecond)
		w.clock.advanceTo(boundary)
		_, err := invoke[*billing.CustomerLimit](t.Context(), w.alpha, "ResetCustomerLimit", customer, billing.ResetCustomerLimitParams{Limit: "weekly", SourceID: "midweek", Reason: "support ticket"})
		require.NoError(t, err)
		w.clock.Advance(2 * time.Second)
		// Rated spend is what usage that occurred in the window cost: each
		// item occurred as it was admitted.
		before, after := usageInput(customer, "before", 1), usageInput(customer, "after", 2)
		before.AdmittedAt, after.AdmittedAt = ptr(boundary.Add(-time.Millisecond)), ptr(boundary)
		before.OccurredAt, after.OccurredAt = boundary.Add(-time.Millisecond), boundary
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Usage: numbered(1, before, after), Views: []billing.ViewParams{computeView(customer)}})
		require.Empty(t, out.Usage.Refused)
		line := lineOf(t, viewOf(t, out, customer), "weekly")
		require.True(t, line.WindowStartsAt.Equal(boundary))
		require.EqualValues(t, 200, line.Used, "only the item admitted at the reset counts in the new window")
	})

	t.Run("OR-J24-S45/a-usage-hold-naming-a-customer-another-transaction-spends-does-not-wait", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		usageMeter(t, w.alpha, 100)
		stream := newStream()
		syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream})
		// A host transaction holds the customer's spend lock.
		tx, err := w.pool.Begin(t.Context())
		require.NoError(t, err)
		defer tx.Rollback(context.Background()) //nolint:errcheck
		_, err = withTx(t, w.alpha, tx).Charges().Start(t.Context(), billing.StartRunningChargeParams{Reference: "host", CustomerID: customer, Currency: "USD", RatePerHour: 3600})
		require.NoError(t, err)
		// A sync holding the customer's usage for the first time takes no
		// lock of the customer and so commits at once.
		started := time.Now()
		_, err = invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{StreamID: stream, Holds: quotaHold(customer, 200)})
		require.NoError(t, err)
		require.Less(t, time.Since(started), time.Second)
		require.NoError(t, tx.Commit(t.Context()))
		balance(t, w.alpha, customer, 1000, 0, 1000)
	})
}

// switchableFX lets the fixture retry a capture after the FX source recovers.
type switchableFX struct {
	http.RoundTripper
	down atomic.Bool
}

func (f *switchableFX) RoundTrip(r *http.Request) (*http.Response, error) {
	if f.down.Load() {
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	}
	return f.RoundTripper.RoundTrip(r)
}
