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
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/stretchr/testify/require"
)

// computeView asks for a customer's view for compute requests.
func computeView(customer billing.CustomerID) billing.ViewParams {
	return billing.ViewParams{CustomerID: customer, Invoker: customer.String(), Currency: "USD", EventType: ptr("compute")}
}

// workView asks for a customer's view for work requests (unitPlan).
func workView(customer billing.CustomerID) billing.ViewParams {
	return billing.ViewParams{CustomerID: customer, Invoker: customer.String(), Currency: "USD", EventType: ptr("work")}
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

// lineOf is a view's line of an allowance.
func lineOf(t *testing.T, v billing.View, limit string) billing.ViewAllowance {
	t.Helper()
	for _, l := range v.Allowances {
		if l.Allowance == limit {
			return l
		}
	}
	require.Failf(t, "no line", "%s: %+v", limit, v.Allowances)
	return billing.ViewAllowance{}
}

// quotaPlan is a quota of work units at plan's level that never resets: a
// gate's usage holds on it count while its stream is live.
const quotaPlan = `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
allowances:
  quota: {meter: work, amount: "0", levels: [{entitlement: plan, amount: "1000"}]}
products:
  plan: {display_name: Plan, entitlements: [plan]}
`

// quotaHold holds amount whole units of the customer's quota.
func quotaHold(customer billing.CustomerID, amount int64) []billing.UsageHold {
	return []billing.UsageHold{{CustomerID: customer, Allowance: "quota", Unit: "work", Amount: decQty(amount * catalog.Unit)}}
}

// grantQuota declares quotaPlan and gives the customer its quota.
func grantQuota(t *testing.T, w *world, customer billing.CustomerID) {
	t.Helper()
	applyAllowances(t, w.alpha, quotaPlan)
	grantAllowanceProduct(t, w.alpha, customer, "plan", 24)
}

func TestUsageStreamSyncs(t *testing.T) {
	t.Run("OR-J24-S06/a-lost-reply-is-resent-marked-and-only-its-new-events-are-taken", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		walletMeter(t, w.alpha, 100)
		stream := newStream()
		first := []billing.UsageEvent{walletInput(customer, "a", 1), walletInput(customer, "b", 1), walletInput(customer, "c", 1)}
		settleUsage(t, w.alpha, stream, first...)
		walletBalance(t, w.alpha, customer, 700, 300, 1000)
		// The reply was lost: the gate resends its unacknowledged events with
		// the next one, marked so, and only the new one is taken.
		resendUsage(t, w.alpha, stream, append(first, walletInput(customer, "d", 1))...)
		walletBalance(t, w.alpha, customer, 600, 400, 1000)
		// Events carry no order: a later one sent first, then an earlier one,
		// are each taken.
		settleUsage(t, w.alpha, stream, walletInput(customer, "f", 1))
		settleUsage(t, w.alpha, stream, walletInput(customer, "e", 1))
		walletBalance(t, w.alpha, customer, 400, 600, 1000)
	})

	t.Run("OR-J24-S07/a-new-process-resends-a-dead-streams-outbox-once", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		walletMeter(t, w.alpha, 100)
		stream := newStream()
		grantQuota(t, w, customer)
		outbox := []billing.UsageEvent{walletInput(customer, "a", 1), walletInput(customer, "b", 2), walletInput(customer, "c", 3)}
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Events: outbox[:2], Views: []billing.ViewParams{walletView(customer)},
			Holds: quotaHold(customer, 100)})
		require.Empty(t, out.Refused)
		walletBalance(t, w.alpha, customer, 700, 300, 1000)
		require.Equal(t, decQty(100*catalog.Unit), customerAllowance(t, w.alpha, customer, "quota").Held)
		// The process dies with item 3 unsent and a request open; once the
		// stream stops syncing its usage hold counts nowhere.
		w.clock.Advance(allowances.StreamLifetime + time.Second)
		require.Equal(t, catalog.Decimal("0"), customerAllowance(t, w.alpha, customer, "quota").Held)
		walletBalance(t, w.alpha, customer, 700, 300, 1000)
		// Its successor resends the outbox against the dead stream with close:
		// the first two answer that they settled, the third settles as late
		// usage, and the close clears its usage holds for good.
		out = syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Events: outbox, Close: true, Resend: true})
		require.Empty(t, out.Refused)
		require.False(t, out.Stream.ExpiresAt.After(w.clock.Now()), "a closed stream has ended")
		walletBalance(t, w.alpha, customer, 400, 600, 1000)
		require.Equal(t, catalog.Decimal("0"), customerAllowance(t, w.alpha, customer, "quota").Held)
		again := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Events: outbox, Resend: true})
		require.Empty(t, again.Refused)
		walletBalance(t, w.alpha, customer, 400, 600, 1000)
	})
	t.Run("OR-J24-S08/a-batch-job-that-loses-its-first-reply-sends-the-batch-again-and-it-posts-once", func(t *testing.T) {
		w := newWorld(t, calendarMonths)
		customer, _ := fundedCustomer(t, w)
		walletMeter(t, w.alpha, 100)
		// A batch job names its events by its own rows, and sends them to the
		// events route: a resend of the batch answers what the first stored.
		batch := []billing.UsageEvent{walletInput(customer, "row-9041", 1), walletInput(customer, "row-9042", 1)}
		for range 2 {
			out, err := w.alpha.Usage().Create(t.Context(), billing.CreateUsageEventsParams{Events: batch})
			require.NoError(t, err)
			require.Empty(t, out.Refused)
		}
		walletBalance(t, w.alpha, customer, 800, 200, 1000)
		fleet := startFleet(t, w)
		nextMonth(w)
		postDays(t, fleet)
		require.Len(t, usageDeductions(t, w.alpha, customer), 1)
		walletBalance(t, w.alpha, customer, 800, 0, 800)
	})

	t.Run("OR-J24-S09/a-batch-is-priced-on-its-total", func(t *testing.T) {
		w := newWorld(t)
		customer := billing.CustomerID(uuid.New())
		fund(t, w.alpha, customer, "funded", 1_000_000)
		product, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "tokens", DisplayName: "Tokens"})
		require.NoError(t, err)
		_, err = setMeterAndPrice(t.Context(), w.alpha, "tokens", billing.SetMeterParams{EventType: "chat", ValueProperty: "input_tokens", Aggregation: catalog.AggregationSum}, billing.CreatePriceParams{Kind: catalog.PriceMetered, ProductID: product.ID, Metered: &catalog.MeteredPrice{MeteredTerms: catalog.MeteredTerms{Pricing: catalog.RatePrice{Model: catalog.ModelPerUnit,
			PerUnit: &catalog.PerUnitPrice{UnitAmount: decCredits(150_000), DivideBy: 1_000_000}}}}, Currency: walletUnit},
		)
		require.NoError(t, err)
		items := make([]billing.UsageEvent, 1000)
		for i := range items {
			items[i] = billing.UsageEvent{CustomerID: customer, Invoker: customer.String(), Currency: walletUnit,
				EventType: "chat", Properties: billing.UsageProperties{"input_tokens": 1234}, Source: "critical", ID: fmt.Sprintf("req-%d", i)}
		}
		settleUsage(t, w.alpha, newStream(), items...)
		// 1,234,000 tokens at 0.15 a million, in the unit the wallet holds.
		walletBalance(t, w.alpha, customer, 1_000_000-185_100, 185_100, 1_000_000)
	})

	t.Run("OR-J24-S10/periods-and-rate-card-revisions-are-priced-apart", func(t *testing.T) {
		w := newWorld(t)
		product, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "graduated", DisplayName: "Graduated"})
		require.NoError(t, err)
		ten := decQty(10 * catalog.Unit)
		_, err = setMeterAndPrice(t.Context(), w.alpha, "graduated", billing.SetMeterParams{EventType: "graduated", ValueProperty: "units", Aggregation: catalog.AggregationSum}, billing.CreatePriceParams{Kind:

		// Two items of 8 units in two pricing periods (30-day tiles from the
		// epoch): each is priced in its own period's first tier.
		catalog.PriceMetered, ProductID: product.ID, Metered: &catalog.MeteredPrice{MeteredTerms: catalog.MeteredTerms{Pricing: catalog.RatePrice{Model: catalog.ModelTiered,
			Tiered: &catalog.TieredPrice{Mode: catalog.TierModeGraduated, Tiers: []catalog.RateTier{{UpTo: &ten, UnitAmount: decCredits(1)}, {UnitAmount: decCredits(100)}}}}}}, Currency: walletUnit},
		)
		require.NoError(t, err)

		periods := billing.CustomerID(uuid.New())
		fund(t, w.alpha, periods, "periods", 1000)
		now := w.clock.Now().UTC()
		start := time.Unix(now.Unix()-now.Unix()%(30*24*3600), 0).UTC()
		late := billing.UsageEvent{CustomerID: periods, Invoker: periods.String(), Currency: walletUnit, EventType: "graduated", Properties: billing.UsageProperties{"units": 8}, Source: "critical", ID: "late", Timestamp: start.Add(-time.Hour)}
		current := late
		current.ID, current.Timestamp = "current", time.Time{}
		settleUsage(t, w.alpha, newStream(), late, current)
		walletBalance(t, w.alpha, periods, 1000-16, 16, 1000)
	})

	t.Run("OR-J24-S11/a-period-posts-once-at-its-end-and-a-top-up-posts-nothing", func(t *testing.T) {
		w := newWorld(t, calendarMonthsAtMonthEnd)
		customer, _ := fundedCustomer(t, w)
		walletMeter(t, w.alpha, 100)
		stream := newStream()
		settleUsage(t, w.alpha, stream, walletInput(customer, "a", 2))
		walletBalance(t, w.alpha, customer, 800, 200, 1000)
		// Until it posts, the usage is pending: a view leaves what remains.
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Views: []billing.ViewParams{walletView(customer)}})
		require.Equal(t, decCredits(800), lineOf(t, viewOf(t, out, customer), catalog.BalanceAllowance).Remaining)

		// A top-up posts nothing: the usage stays pending.
		w.clock.Advance(time.Minute)
		fund(t, w.alpha, customer, "top-up", 500)
		walletBalance(t, w.alpha, customer, 1300, 200, 1500)
		require.Empty(t, usageDeductions(t, w.alpha, customer))
		settleUsage(t, w.alpha, stream, walletInput(customer, "b", 1))
		walletBalance(t, w.alpha, customer, 1200, 300, 1500)

		// The period's usage posts once, at its end.
		fleet := startFleet(t, w)
		postDays(t, fleet)
		require.Empty(t, usageDeductions(t, w.alpha, customer), "the period has not ended")
		now := w.clock.Now().UTC()
		_, end := monthOf(now)
		nextDay(w)
		postDays(t, fleet)
		walletBalance(t, w.alpha, customer, 1200, 0, 1200)
		deductions := usageDeductions(t, w.alpha, customer)
		require.Len(t, deductions, 1)
		require.Equal(t, decCredits(-300), deductions[0].Amount)
		invoice := postedOn(t, w.alpha, deductions[0])
		require.True(t, invoice.Usage.PeriodEndsAt.Equal(end), "the period's invoice: %s", invoice.Usage.PeriodEndsAt)
		require.Equal(t, [2]any{decCredits(300), billing.InvoicePaid}, [2]any{invoice.Total, invoice.Status})
		same(t, []meteredLine{{meter: "compute", quantity: 3 * catalog.Unit, amount: 300}}, periodless(t, now, invoice))
		postDays(t, fleet)
		require.Len(t, usageDeductions(t, w.alpha, customer), 1, "a posted period posts nothing again")
	})

	t.Run("OR-J24-S71/usage-past-the-balance-is-pending-and-what-the-wallet-cannot-pay-is-forgiven", func(t *testing.T) {
		w := newWorld(t, calendarMonthsAtMonthEnd)
		customer, _ := fundedCustomer(t, w)
		walletMeter(t, w.alpha, 100)
		// Gates decide on views that lag settled usage by a few syncs: usage
		// can settle past zero. It is pending, and the balance shows it.
		settleUsage(t, w.alpha, newStream(), walletInput(customer, "past-zero", 15))
		walletBalance(t, w.alpha, customer, 0, 1500, 1000)
		view := walletView(customer)
		view.Currency = walletUnit
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{view}})
		require.Equal(t, decCredits(-500), lineOf(t, viewOf(t, out, customer), catalog.BalanceAllowance).Remaining)
		// The period's end posting takes the balance and records the overrun on
		// wallets.overdraft: nothing is owed as money in a unit.
		fleet := startFleet(t, w)
		nextDay(w)
		postDays(t, fleet)
		b, err := invoke[*billing.Wallet](t.Context(), w.alpha, "GetWallet", customer, billing.GetWalletParams{Currency: walletUnit})
		require.NoError(t, err)
		require.Equal(t, catalog.Decimal("0"), b.Balance)
		require.Equal(t, catalog.Decimal("0"), b.AvailableAmount)
		require.Equal(t, decCredits(500), b.OverdraftAmount, "unit overrun posts to wallets.overdraft")
		deductions := usageDeductions(t, w.alpha, customer)
		require.Len(t, deductions, 1, "the grant's spend")
		require.Equal(t, decCredits(-1000), deductions[0].Amount)
		invoice := postedOn(t, w.alpha, deductions[0])
		require.Equal(t, [2]any{decCredits(1500), catalog.Decimal("0")}, [2]any{invoice.Total, invoice.Usage.AmountDue}, "unit invoice is never owed as money")
	})

	t.Run("OR-J24-S14/views-of-an-occasional-customer-reserve-nothing-and-show-what-settled", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, unitPlan)
		customer := billing.CustomerID(uuid.New())
		grantAllowanceProduct(t, w.alpha, customer, "plan", 24)
		settleUsage(t, w.alpha, newStream(), workReport(customer, "opens", 1))
		gates := make([]billing.UsageStreamID, 10)
		for i := range gates {
			gates[i] = newStream()
			out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: gates[i], Views: []billing.ViewParams{workView(customer)}})
			require.NotNil(t, out.AllowanceSets[0])
			require.Nil(t, out.AllowanceSets[0].Refusal)
			require.Contains(t, out.AllowanceSets[0].Allowances, "quota")
			require.Equal(t, decQty(99*catalog.Unit), lineOf(t, viewOf(t, out, customer), "quota").Remaining, "each process sees what is left")
			require.Equal(t, i+2, out.Gates, "every live stream counts, the batch job's too")
		}
		require.Equal(t, catalog.Decimal("0"), customerAllowance(t, w.alpha, customer, "quota").Held, "views reserve nothing")

		// A batch settles 95 units: each process's next view shows it.
		settleUsage(t, w.alpha, newStream(), workReport(customer, "batch", 95))
		for _, gate := range gates {
			out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: gate, Views: []billing.ViewParams{workView(customer)}})
			line := lineOf(t, viewOf(t, out, customer), "quota")
			require.Equal(t, decQty(96*catalog.Unit), line.Used)
			require.Equal(t, decQty(4*catalog.Unit), line.Remaining)
		}
	})
	t.Run("OR-J24-S16/a-closed-stream-settles-and-clears-its-usage-holds", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		walletMeter(t, w.alpha, 100)
		grantQuota(t, w, customer)
		stream := newStream()
		syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Holds: quotaHold(customer, 200)})
		require.Equal(t, decQty(200*catalog.Unit), customerAllowance(t, w.alpha, customer, "quota").Held)
		walletBalance(t, w.alpha, customer, 1000, 0, 1000)

		// A sync with close settles its usage, then clears its usage holds
		// and ends it, long before it would expire.
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Events: []billing.UsageEvent{walletInput(customer, "last", 1)}, Close: true})
		require.Empty(t, out.Refused)
		require.False(t, out.Stream.ExpiresAt.After(w.clock.Now()), "a closed stream has ended")
		require.Equal(t, catalog.Decimal("0"), customerAllowance(t, w.alpha, customer, "quota").Held)
		walletBalance(t, w.alpha, customer, 900, 100, 1000)

		// Usage against a closed stream still settles, in full, and its usage
		// holds stay clear.
		out = syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Events: []billing.UsageEvent{walletInput(customer, "late", 1)},
			Holds: quotaHold(customer, 100)})
		require.Empty(t, out.Refused)
		require.Equal(t, catalog.Decimal("0"), customerAllowance(t, w.alpha, customer, "quota").Held)
		walletBalance(t, w.alpha, customer, 800, 200, 1000)
		again := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Close: true})
		sameInstant(t, out.Stream.ExpiresAt, again.Stream.ExpiresAt, "a stream closes once")
	})

	t.Run("OR-J24-S37/a-batch-reporters-events-sent-again-are-answered-as-their-first-copies", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		walletMeter(t, w.alpha, 100)
		// A batch reporter sends events to the events route, named by its own
		// ids, nothing else.
		items := []billing.UsageEvent{walletInput(customer, "fee-1", 1), walletInput(customer, "fee-2", 2)}
		create := func(events ...billing.UsageEvent) *billing.CreateUsageEventsResult {
			t.Helper()
			out, err := invoke[*billing.CreateUsageEventsResult](t.Context(), w.alpha, "CreateUsageEvents", billing.CreateUsageEventsParams{Events: events})
			require.NoError(t, err)
			return out
		}
		require.Empty(t, create(items...).Refused)
		walletBalance(t, w.alpha, customer, 700, 300, 1000)
		require.Empty(t, create(items...).Refused, "a resend answers what was stored")
		// A changed payload under the same id is not compared: the first
		// copy stands, alone or beside the others.
		changed := items[1]
		changed.Properties = billing.UsageProperties{"units": 3}
		for _, resend := range [][]billing.UsageEvent{{items[0], changed}, {changed}} {
			require.Empty(t, create(resend...).Refused)
		}
		walletBalance(t, w.alpha, customer, 700, 300, 1000)
		require.Empty(t, create(items[:1]...).Refused)
		walletBalance(t, w.alpha, customer, 700, 300, 1000)
	})

	t.Run("OR-J24-S38/batch-and-invoker-usage-accumulates-in-the-same-allowance", func(t *testing.T) {
		w := newWorld(t)
		usageMeter(t, w.alpha, 100)
		setGoldSpendAllowances(t, w)
		customer := billing.CustomerID(uuid.New())
		onCredit(t, w.alpha, customer)
		grantGoldEntitlement(t, w, customer)
		attributed := computeView(customer)
		attributed.Invoker = "apiKey:customer"
		work := usageInput(customer, "attributed", 2)
		work.Invoker = attributed.Invoker
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{
			StreamID: newStream(), Events: []billing.UsageEvent{usageInput(customer, "batch", 3), work},
			Views: []billing.ViewParams{computeView(customer), attributed},
		})
		require.Empty(t, out.Refused)
		require.Equal(t, []string{"balance", "monthly"}, out.AllowanceSets[0].Allowances)
		require.Equal(t, out.AllowanceSets[0].Allowances, out.AllowanceSets[1].Allowances)
		require.Equal(t, decUSD(500), lineOf(t, viewOf(t, out, customer), "monthly").Used)
	})

	t.Run("OR-J24-S42/missing-fx-refuses-only-the-affected-view-and-capture-needs-none", func(t *testing.T) {
		fx := &switchableFX{RoundTripper: fixedFX(t)}
		fx.down.Store(true)
		w := newWorld(t, func(w *world) { w.deps.FXTransport = fx })
		usageMeter(t, w.alpha, 100)
		applyAllowances(t, w.alpha, "schema_version: 1\nproducts:\n  gold: {display_name: Gold, entitlements: [gold]}\n")
		setTierSpendAllowance(t, w.alpha, "hourly", "gold", "JPY", 1_000_000, catalog.UsagePeriod{Interval: "1 hour", Kind: catalog.PeriodRolling})
		// Spend limits convert real money: these customers spend dollars,
		// which no wallet holds.
		plain, gold := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		grantGoldEntitlement(t, w, gold)
		settleUsage(t, w.alpha, newStream(), usageInput(plain, "plain", 1))

		btc := computeView(plain)
		btc.Currency = "BTC"
		noCustomer := computeView(billing.CustomerID{})
		goldJPY := computeView(gold)
		goldJPY.Currency, goldJPY.EventType = "JPY", nil
		// Every customer has the JPY cap, the plain one at its base of 0, so
		// each USD view needs the rate; the JPY view does not.
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{
			btc, noCustomer, computeView(gold), computeView(plain), goldJPY,
		}})
		require.Len(t, out.RefusedViews, 4)
		require.Equal(t, billing.CodeCurrencyUnsupported, out.RefusedViews[0].Error.Code)
		require.Equal(t, billing.CodeInvalidParam, out.RefusedViews[1].Error.Code)
		for i, refusal := range out.RefusedViews {
			require.Equal(t, i, refusal.Index)
			require.Nil(t, out.AllowanceSets[i])
		}
		require.NotNil(t, out.AllowanceSets[4], "the JPY view needs no conversion")
		require.Contains(t, out.AllowanceSets[4].Allowances, "hourly")

		// Intake prices nothing, so capture needs no conversion; the rated
		// spend converts when it is read.
		stream := newStream()
		items := []billing.UsageEvent{usageInput(gold, "gold", 2)}
		settleUsage(t, w.alpha, stream, items...)
		pendingUSD(t, w, gold, 200)
		fx.down.Store(false)
		// The successful production refresh clears the cached upstream failure.
		require.NoError(t, engine.Graph(w.engine).Runtime.FXProvider.Refresh(t.Context()))
		settleUsage(t, w.alpha, stream, items...)
		pendingUSD(t, w, gold, 200)
		require.Equal(t, decIn(2, "JPY"), customerAllowance(t, w.alpha, gold, "hourly").Used, "one capture of 200 USD native units at a 1:1 rate is 2 JPY native units")
	})

	t.Run("OR-J24-S43/rated-spend-counts-usage-on-the-correct-side-of-a-millisecond-week-boundary", func(t *testing.T) {
		w := newWorld(t)
		usageMeter(t, w.alpha, 100)
		setTierSpendAllowance(t, w.alpha, "weekly", "free", "USD", 1_000_000, catalog.UsagePeriod{Interval: "1 week"})
		customer := billing.CustomerID(uuid.New())
		today := w.clock.Now().UTC().Truncate(24 * time.Hour)
		boundary := today.AddDate(0, 0, 7-(int(today.Weekday())+6)%7)
		w.clock.advanceTo(boundary.Add(2 * time.Second))
		// Rated spend is what usage that occurred in the window cost: each
		// item occurred as it was admitted, a millisecond either side of the
		// week's start.
		before, after := usageInput(customer, "before", 1), usageInput(customer, "after", 2)
		before.AdmittedAt, after.AdmittedAt = ptr(boundary.Add(-time.Millisecond)), ptr(boundary)
		before.Timestamp, after.Timestamp = boundary.Add(-time.Millisecond), boundary
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Events: []billing.UsageEvent{before, after}, Views: []billing.ViewParams{computeView(customer)}})
		require.Empty(t, out.Refused)
		line := lineOf(t, viewOf(t, out, customer), "weekly")
		require.True(t, line.WindowStartsAt.Equal(boundary))
		require.Equal(t, decUSD(200), line.Used, "only the item admitted at the boundary counts in the new week")
		// A cap is never refilled by staff.
		_, err := invoke[*billing.CustomerAllowance](t.Context(), w.alpha, "RefillCustomerAllowance", customer, billing.RefillCustomerAllowanceParams{Allowance: "weekly", SourceID: "midweek", Reason: "support ticket"})
		requireCode(t, err, billing.CodeInvalidParam)
	})

	t.Run("OR-J24-S45/a-usage-hold-naming-a-customer-another-transaction-spends-does-not-wait", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		walletMeter(t, w.alpha, 100)
		stream := newStream()
		syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream})
		// A host transaction holds the customer's spend lock.
		tx, err := w.pool.Begin(t.Context())
		require.NoError(t, err)
		defer tx.Rollback(context.Background()) //nolint:errcheck
		_, err = withTx(t, w.alpha, tx).Charges().Start(t.Context(), billing.StartRunningChargeParams{Reference: "host", CustomerID: customer, Currency: walletUnit, RatePerHour: decCredits(3600)})
		require.NoError(t, err)
		// A sync holding the customer's usage for the first time takes no
		// lock of the customer and so commits at once.
		started := time.Now()
		_, err = invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{StreamID: stream, Holds: quotaHold(customer, 200)})
		require.NoError(t, err)
		require.Less(t, time.Since(started), time.Second)
		require.NoError(t, tx.Commit(t.Context()))
		walletBalance(t, w.alpha, customer, 1000, 0, 1000)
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

// walletView is computeView in walletUnit: the view of a wallet-funded
// customer.
func walletView(customer billing.CustomerID) billing.ViewParams {
	v := computeView(customer)
	v.Currency = walletUnit
	return v
}

// pendingUSD checks what the customer's dollar usage has pending.
func pendingUSD(t *testing.T, w *world, customer billing.CustomerID, pending int64) {
	t.Helper()
	b, err := invoke[*billing.Wallet](t.Context(), w.alpha, "GetWallet", customer, billing.GetWalletParams{Currency: "USD"})
	require.NoError(t, err)
	require.Equal(t, decUSD(pending), b.PendingAmount)
	require.Equal(t, catalog.Decimal("0"), b.Balance, "no wallet holds dollars")
}
