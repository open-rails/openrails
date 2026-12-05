//go:build integration

package critical_test

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/modules/ledger"
)

// An allowance's balance is derived from the event store: a sync stamps each
// use in its window and writes nothing for it in PostgreSQL; a read burns
// the store's usage over the customer's stored grant; the fold job, or the
// next exact Consume, burns each closed window into the grant once.

// weeklyWork is a weekly allowance of work units every customer holds, and
// a dynamic price that prices work at what it states.
const weeklyWork = `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
allowances:
  weekly: {meter: work, amount: "100", usage_period: {interval: "1 week"}}
products:
  metered:
    display_name: Metered
    prices:
      work: {kind: metered, currency: USD, metered: {meter: work, pricing: {model: dynamic}}}
`

// rolloverWork is weeklyWork's allowance rolling over up to three weeks'.
var rolloverWork = strings.Replace(weeklyWork, `usage_period: {interval: "1 week"}}`, `usage_period: {interval: "1 week"}, max_rollover_amount: "200"}`, 1)

// folds are the fold rows alpha's customer's grants logged.
func folds(t *testing.T, w *world, customer billing.CustomerID) int {
	t.Helper()
	var n int
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+booksTable(w, "allowance_log")+
		" WHERE merchant_id = $1 AND customer_id = $2 AND type = 'fold'", w.alpha.MerchantID().UUID(), customer.UUID()).Scan(&n))
	return n
}

func TestAllowanceFolds(t *testing.T) {
	t.Run("OR-J24-S180/a-sync-of-ten-thousand-items-over-five-thousand-customers-on-an-allowance-meter-locks-no-customer-and-adds-at-most-three-reads", func(t *testing.T) {
		counter := &statementCounter{}
		w := newWorld(t, traced(t, counter))
		usageMeter(t, w.alpha, 1)
		customers := make([]billing.CustomerID, billing.MaxUsageEvents/2)
		warm := make([]billing.UsageEvent, len(customers))
		for i := range customers {
			customers[i] = billing.CustomerID(uuid.New())
			warm[i] = usageInput(customers[i], "first-use", 1)
		}
		for first := 0; first < len(warm); first += 1000 {
			settleUsage(t, w.alpha, newStream(), warm[first:first+1000]...)
		}
		marker := "payload-" + uuid.NewString()[:8]
		counter.marker.Store(&marker)
		// Two items a customer, of every customer: the most a sync carries.
		items := func(prefix string, n int) []billing.UsageEvent {
			out := make([]billing.UsageEvent, n)
			for i := range out {
				out[i] = usageInput(customers[i/2], marker+"-"+prefix+"-"+strconv.Itoa(i), 1)
				out[i].Properties["note"] = marker
			}
			return out
		}
		plain, carried := syncStatements(t, w, counter, items("plain", billing.MaxUsageEvents))
		require.Empty(t, carried)

		// Every customer holds a weekly allowance on the meter.
		_, err := invoke[*billing.Allowance](t.Context(), w.alpha, "SetAllowance", "compute-weekly", billing.SetAllowanceParams{Meter: "compute",
			Amount: "1000000", UsagePeriod: &catalog.UsagePeriod{Interval: "1 week"}})
		require.NoError(t, err)
		syncStatements(t, w, counter, items("first", 10))
		many, carried := syncStatements(t, w, counter, items("many", billing.MaxUsageEvents))
		require.Empty(t, carried, "no statement carries an item's payload")
		few, _ := syncStatements(t, w, counter, items("few", 10))
		require.Empty(t, statementsDiff(few, many), "ten items of five customers and ten thousand of five thousand run the same statements")
		var added []string
		for name, n := range many {
			for range n - plain[name] {
				added = append(added, name)
			}
		}
		require.LessOrEqual(t, len(added), 3, "the allowance meter adds at most three statements: %v", statementsDiff(plain, many))
		for _, name := range added {
			require.True(t, strings.HasPrefix(name, "List") || strings.HasPrefix(name, "Get"), "%s: the allowance meter adds reads alone", name)
		}
		for _, name := range []string{"LockBalanceCustomers", "ListAllowanceBalances", "SaveAllowanceBalances", "InsertAllowanceLog"} {
			require.NotContains(t, many, name, "a sync neither locks a customer nor reads or writes a grant")
		}

		// A held customer lock does not hold the sync up, and the usage counts.
		tx, err := w.pool.Begin(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		_, err = tx.Exec(t.Context(), "SELECT 1 FROM "+pgx.Identifier{w.schema, "customers"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2 FOR NO KEY UPDATE",
			w.alpha.MerchantID().UUID(), customers[0].UUID())
		require.NoError(t, err)
		started := time.Now()
		settleUsage(t, w.alpha, newStream(), usageInput(customers[0], "while-locked", 1))
		require.Less(t, time.Since(started), time.Second, "intake takes no customer's lock")
		require.NoError(t, tx.Rollback(t.Context()))
		require.Equal(t, decQty(7*catalog.Unit), customerAllowance(t, w.alpha, customers[0], "compute-weekly").Used, "two items of each sync since the grant, and the one while locked")
		require.Empty(t, storedBalances(t, w, customers[0]))
	})

	t.Run("OR-J24-S181/a-view-sees-usage-the-grant-has-not-folded-and-the-fold-job-burns-a-closed-week-once", func(t *testing.T) {
		w := newWorld(t)
		start := nextWeekday(w, time.Wednesday)
		w.clock.advanceTo(start)
		applyAllowances(t, w.alpha, weeklyWork)
		customer, idle := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		settleUsage(t, w.alpha, newStream(), workReport(customer, "used", 30))

		// A gate's view and the customer's line read the store's usage; the
		// sync stored nothing.
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{workView(customer), workView(idle)}})
		require.Equal(t, decQty(70*catalog.Unit), lineOf(t, viewOf(t, out, customer), "weekly").Remaining)
		require.Equal(t, decQty(100*catalog.Unit), lineOf(t, viewOf(t, out, idle), "weekly").Remaining)
		require.Equal(t, decQty(30*catalog.Unit), customerAllowance(t, w.alpha, customer, "weekly").Used)
		require.Empty(t, storedBalances(t, w, customer), "unfolded")

		// The week closes: the fold job burns it into the grant, which the
		// next week starts full, once; the idle customer writes nothing.
		monday := mondayAfter(start)
		w.clock.advanceTo(monday.Add(ledger.AllowanceFoldDelay + time.Minute))
		require.Equal(t, catalog.Decimal("0"), customerAllowance(t, w.alpha, customer, "weekly").Used, "read before the fold, the new week")
		fleet := startFleet(t, w)
		for range 2 {
			runRegistered(t, fleet, "openrails.allowance_folds", 1)
			same(t, map[string]storedBalance{"work": {Key: "weekly", Remaining: 100 * catalog.Unit, WindowStartsAt: monday}}, storedBalances(t, w, customer))
			require.Equal(t, 1, folds(t, w, customer), "folded once")
		}
		require.Empty(t, storedBalances(t, w, idle), "an idle customer writes nothing")
		require.Zero(t, folds(t, w, idle))
		settleUsage(t, w.alpha, newStream(), workReport(customer, "next-week", 5))
		require.Equal(t, decQty(5*catalog.Unit), customerAllowance(t, w.alpha, customer, "weekly").Used)
	})

	t.Run("OR-J24-S182/a-fold-with-rollover-counts-the-usage-before-it-once", func(t *testing.T) {
		w := newWorld(t)
		start := nextWeekday(w, time.Wednesday)
		w.clock.advanceTo(start)
		applyAllowances(t, w.alpha, rolloverWork)
		customer := billing.CustomerID(uuid.New())
		remaining := func() int64 {
			t.Helper()
			return parseQty(t, customerAllowance(t, w.alpha, customer, "weekly").Remaining)
		}
		settleUsage(t, w.alpha, newStream(), workReport(customer, "week-zero", 30))
		require.EqualValues(t, 70*catalog.Unit, remaining())

		// Monday: the seventy left roll over and a hundred is added, read
		// before any fold.
		monday := mondayAfter(start)
		w.clock.advanceTo(monday.Add(time.Hour))
		require.EqualValues(t, 170*catalog.Unit, remaining())
		settleUsage(t, w.alpha, newStream(), workReport(customer, "week-one", 20))
		require.EqualValues(t, 150*catalog.Unit, remaining())

		// The fold stores the week's start, 170, and still reads this week's
		// twenty from the store: the week before counts once, however often
		// it runs.
		fleet := startFleet(t, w)
		for range 2 {
			runRegistered(t, fleet, "openrails.allowance_folds", 1)
			same(t, map[string]storedBalance{"work": {Key: "weekly", Remaining: 170 * catalog.Unit, WindowStartsAt: monday}}, storedBalances(t, w, customer))
			require.EqualValues(t, 150*catalog.Unit, remaining())
		}

		// A week on: 150 rolls over up to 200, plus 100.
		w.clock.advanceTo(monday.AddDate(0, 0, 7).Add(time.Hour))
		require.EqualValues(t, 250*catalog.Unit, remaining())
		runRegistered(t, fleet, "openrails.allowance_folds", 1)
		same(t, map[string]storedBalance{"work": {Key: "weekly", Remaining: 250 * catalog.Unit, WindowStartsAt: monday.AddDate(0, 0, 7)}}, storedBalances(t, w, customer))
		require.EqualValues(t, 250*catalog.Unit, remaining())
		require.Equal(t, 2, folds(t, w, customer), "one fold a closed week")
	})

	t.Run("OR-J24-S183/two-concurrent-consumptions-and-a-gates-sync-never-overspend-a-refused-allowance", func(t *testing.T) {
		a := newAuthorityWorld(t)
		applyAllowances(t, a.alphaRemote, `schema_version: 1
meters:
  translation-votes: {event_type: translation-vote, aggregation: count}
allowances:
  votes-ten: {meter: translation-votes, amount: "10", usage_period: {interval: "1 week"}}
`)
		customer := billing.CustomerID(uuid.New())
		g := newGate(t, a.alpha, openrails.GateDeps{})
		voteRequest := func(id string) billing.AdmitParams {
			return billing.AdmitParams{RequestID: id, CustomerID: customer, Invoker: customer.String(),
				Currency: "USD", Usage: &billing.UsageEstimate{EventType: "translation-vote"}}
		}
		// The gate syncs eight votes to the store and holds a ninth.
		for i := range 8 {
			require.NoError(t, gateAdmit(t, g, voteRequest(fmt.Sprintf("synced-%d", i))).Capture(t.Context(), new(billing.CaptureUsage{})))
		}
		gateFlush(t, g)
		held := gateAdmit(t, g, voteRequest("held"))
		holdsReported()
		require.Equal(t, decQty(8*catalog.Unit), voteLine(t, a.alpha, customer).Used, "the synced votes are read from the store")

		// One vote is left: two consumptions race for it while the gate
		// captures its held vote and syncs it. The hold, or the stored vote
		// it becomes, counts throughout (both for the instant between the
		// store taking the vote and the sync replacing the hold, which only
		// refuses), so at most one consumption takes the last vote.
		var mu sync.Mutex
		taken, refused := 0, 0
		var wg sync.WaitGroup
		synced := make(chan error, 1)
		wg.Go(func() {
			if err := held.Capture(t.Context(), new(billing.CaptureUsage{})); err != nil {
				synced <- err
				return
			}
			flush, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			synced <- g.Flush(flush)
		})
		for i := range 2 {
			client := a.alpha
			if i == 1 {
				client = a.alphaRemote
			}
			wg.Go(func() {
				key := fmt.Sprintf("race-%d", i)
				out, err := invoke[*billing.Consumption](t.Context(), client, "Consume", key, strict(customer, key, "translation-vote"))
				if err != nil {
					t.Errorf("consume %d: %v", i, err)
					return
				}
				mu.Lock()
				defer mu.Unlock()
				if out.Refusal == nil {
					taken++
				} else if out.Refusal.DenyCode == billing.DenyAllowanceExhausted {
					refused++
				}
			})
		}
		wg.Wait()
		require.NoError(t, <-synced)
		require.LessOrEqual(t, taken, 1, "the store's eight and the gate's ninth leave one")
		require.Equal(t, 2, taken+refused)
		line := voteLine(t, a.alpha, customer)
		require.Equal(t, decQty(int64(9+taken)*catalog.Unit), line.Used, "never past the allowance")
		if taken == 0 {
			require.Nil(t, vote(t, a.alpha, customer, "last").Refusal, "the vote both refused for is there")
		}
		require.Equal(t, billing.DenyAllowanceExhausted, vote(t, a.alpha, customer, "after").Refusal.DenyCode)
		require.Equal(t, catalog.Decimal("0"), voteLine(t, a.alpha, customer).Remaining)
	})

	t.Run("OR-J24-S190/a-weekly-and-a-monthly-allowance-on-one-meter-each-refuse-at-their-own-bound", func(t *testing.T) {
		w := newWorld(t)
		// The first Monday of next month: the next one is in the same month.
		monday := monthAfter(w)
		for monday.Weekday() != time.Monday {
			monday = monday.AddDate(0, 0, 1)
		}
		w.clock.advanceTo(monday.Add(12 * time.Hour))
		applyAllowances(t, w.alpha, `schema_version: 1
meters:
  ai-requests: {event_type: ai-request, aggregation: count}
allowances:
  ai-weekly: {meter: ai-requests, amount: "3", usage_period: {interval: "1 week"}}
  ai-monthly: {meter: ai-requests, amount: "5", usage_period: {interval: "1 month"}}
`)
		customer := billing.CustomerID(uuid.New())
		require.Equal(t, []string{"ai-monthly", "ai-weekly"}, allowanceKeys(mustAllowances(t, w.alpha, customer)), "both bind")
		aiSpend(t, w.alpha, customer, "week-one", 3)
		refused, err := invoke[*billing.Consumption](t.Context(), w.alpha, "Consume", "fourth", strict(customer, "fourth", "ai-request"))
		require.NoError(t, err)
		require.Equal(t, ptr("ai-weekly"), refused.Refusal.Allowance, "the week binds first")
		require.Equal(t, decQty(2*catalog.Unit), customerAllowance(t, w.alpha, customer, "ai-monthly").Remaining, "the month counted the same three")

		// A week on the weekly has room again, and the month binds after two
		// more.
		w.clock.advanceTo(mondayAfter(w.clock.Now()))
		aiSpend(t, w.alpha, customer, "week-two", 2)
		refused, err = invoke[*billing.Consumption](t.Context(), w.alpha, "Consume", "sixth", strict(customer, "sixth", "ai-request"))
		require.NoError(t, err)
		require.Equal(t, ptr("ai-monthly"), refused.Refusal.Allowance, "the month binds at its own bound")
		require.Equal(t, decQty(catalog.Unit), customerAllowance(t, w.alpha, customer, "ai-weekly").Remaining)
		// Each keeps its own grant.
		require.ElementsMatch(t, []string{"ai-monthly", "ai-weekly"}, func() []string {
			var keys []string
			for _, r := range allowanceRows(t, w, customer) {
				keys = append(keys, r.Allowance)
			}
			return keys
		}())
	})

	t.Run("OR-J24-S191/a-first-use-and-a-weekly-allowance-on-one-meter-both-read-synced-usage-from-the-store", func(t *testing.T) {
		w := newWorld(t)
		// Wednesday noon: five hours on are in the same calendar week.
		w.clock.advanceTo(nextWeekday(w, time.Wednesday))
		applyAllowances(t, w.alpha, `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
allowances:
  five-hour: {meter: work, amount: "100", usage_period: {interval: "5 hours", anchor: first_use}}
  weekly: {meter: work, amount: "300", usage_period: {interval: "1 week"}}
products:
  metered:
    display_name: Metered
    prices:
      work: {kind: metered, currency: USD, metered: {meter: work, pricing: {model: dynamic}}}
`)
		customer := billing.CustomerID(uuid.New())
		settleUsage(t, w.alpha, newStream(), workReport(customer, "first", 80))
		five := customerAllowance(t, w.alpha, customer, "five-hour")
		require.Equal(t, decQty(80*catalog.Unit), five.Used)
		require.NotNil(t, five.WindowStartsAt, "the first use opened the window")
		require.Equal(t, decQty(80*catalog.Unit), customerAllowance(t, w.alpha, customer, "weekly").Used)

		// The view refuses past the five-hour bound while the week has room.
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{workView(customer)}})
		require.Equal(t, decQty(20*catalog.Unit), lineOf(t, viewOf(t, out, customer), "five-hour").Remaining)
		require.Equal(t, decQty(220*catalog.Unit), lineOf(t, viewOf(t, out, customer), "weekly").Remaining)
		past := usageAdmission(customer, "past-five", "work", billing.UsageProperties{"units": 30})
		past.Usage.Amount = ptr(catalog.Decimal("0"))
		requireAllowanceExhausted(t, admitOne(t, w.alpha, past), "five-hour")

		// Five hours on the window is spent and the next use opens another;
		// the week keeps counting both.
		w.clock.Advance(5*time.Hour + time.Minute)
		settleUsage(t, w.alpha, newStream(), workReport(customer, "second", 90))
		require.Equal(t, decQty(90*catalog.Unit), customerAllowance(t, w.alpha, customer, "five-hour").Used)
		require.Equal(t, decQty(170*catalog.Unit), customerAllowance(t, w.alpha, customer, "weekly").Used)
		require.Empty(t, storedBalances(t, w, customer), "synced usage stores nothing")
	})

	t.Run("OR-J24-S192/a-level-gained-weeks-after-a-spend-pays-out-from-the-current-week-only", func(t *testing.T) {
		w := newWorld(t)
		w.clock.advanceTo(nextWeekday(w, time.Wednesday))
		applyAllowances(t, w.alpha, `schema_version: 1
meters:
  ai-requests: {event_type: ai-request, aggregation: count}
allowances:
  ai: {meter: ai-requests, amount: "10", usage_period: {interval: "1 week"}, levels: [{entitlement: pro, amount: "10", max_rollover_amount: "20"}]}
products:
  pro: {display_name: Pro, entitlements: [pro]}
`)
		customer := billing.CustomerID(uuid.New())
		aiSpend(t, w.alpha, customer, "week-zero", 3)
		require.Equal(t, decQty(7*catalog.Unit), aiLine(t, w.alpha, customer).Remaining)
		// Four weeks on the customer gains pro's rollover: the weeks between
		// reset under the terms it had, so it holds this week's ten.
		w.clock.advanceTo(mondayAfter(w.clock.Now()).AddDate(0, 0, 21).Add(time.Hour))
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*30)
		line := aiLine(t, w.alpha, customer)
		require.Equal(t, decQty(30*catalog.Unit), line.Capacity, "pro's level")
		require.Equal(t, decQty(10*catalog.Unit), line.Remaining, "no rollover before it had the level")
	})

	t.Run("OR-J24-S193/a-level-bought-by-an-old-customer-pays-out-no-weeks-before-it", func(t *testing.T) {
		w := newWorld(t)
		w.clock.advanceTo(nextWeekday(w, time.Wednesday))
		applyAllowances(t, w.alpha, `schema_version: 1
meters:
  ai-requests: {event_type: ai-request, aggregation: count}
allowances:
  ai: {meter: ai-requests, amount: "0", usage_period: {interval: "1 week"}, levels: [{entitlement: pro, amount: "20", max_rollover_amount: "40"}]}
products:
  pro: {display_name: Pro, entitlements: [pro]}
`)
		customer := billing.CustomerID(uuid.New())
		fund(t, w.alpha, customer, "record", 100)
		w.clock.Advance(20 * 7 * 24 * time.Hour)
		grantAllowanceProduct(t, w.alpha, customer, "pro", 24*30)
		require.Equal(t, decQty(20*catalog.Unit), customerAllowance(t, w.alpha, customer, "ai").Remaining, "this week's twenty, not twenty weeks rolled over")
	})

	t.Run("OR-J24-S194/a-downgrade-under-preserved-overage-drains-past-weeks-at-their-own-amount", func(t *testing.T) {
		w := newWorld(t)
		start := nextWeekday(w, time.Monday).Add(time.Hour)
		w.clock.advanceTo(start)
		applyAllowances(t, w.alpha, `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
allowances:
  tokens: {meter: work, amount: "10", usage_period: {interval: "1 week"}, preserve_overage_at_reset: true, levels: [{entitlement: premium, amount: "30"}]}
products:
  premium: {display_name: Premium, entitlements: [premium]}
  metered:
    display_name: Metered
    prices:
      work: {kind: metered, currency: USD, metered: {meter: work, pricing: {model: dynamic}}}
`)
		customer := billing.CustomerID(uuid.New())
		premium := grantAllowanceProduct(t, w.alpha, customer, "premium", 24*60)
		settleUsage(t, w.alpha, newStream(), workReport(customer, "overspent", 130))
		require.Equal(t, decQty(-100*catalog.Unit), customerAllowance(t, w.alpha, customer, "tokens").Remaining)

		// The week closes and folds under premium: the overage carries, less
		// premium's thirty.
		week1 := mondayAfter(start)
		w.clock.advanceTo(week1.Add(ledger.AllowanceFoldDelay + time.Minute))
		fleet := startFleet(t, w)
		runRegistered(t, fleet, "openrails.allowance_folds", 1)
		same(t, map[string]storedBalance{"work": {Key: "tokens", Remaining: -70 * catalog.Unit, WindowStartsAt: week1}}, storedBalances(t, w, customer))

		// Premium ends: the weeks since the fold drain at premium's thirty,
		// and only the current one takes the base's ten.
		require.NoError(t, w.alpha.Access().Revoke(t.Context(), premium.ID, billing.RevokeProductAccessParams{Reason: "downgrade"}))
		w.clock.advanceTo(week1.AddDate(0, 0, 14).Add(time.Hour))
		require.Equal(t, decQty(-30*catalog.Unit), customerAllowance(t, w.alpha, customer, "tokens").Remaining, "-70, -40, -10, then this week's ten less premium's thirty")
	})

	t.Run("OR-J24-S195/the-fold-job-reads-the-windows-that-ended-by-their-end-not-every-window-the-merchant-keeps", func(t *testing.T) {
		w := newWorld(t)
		start := nextWeekday(w, time.Wednesday)
		w.clock.advanceTo(start)
		applyAllowances(t, w.alpha, `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
  seats: {event_type: seat, value_property: n, aggregation: sum}
allowances:
  weekly: {meter: work, amount: "100", usage_period: {interval: "1 week"}}
  seats: {meter: seats, amount: "1000000"}
`)
		// Four thousand customers hold a window that never ends, four
		// granules of limit_usage; one a week that ends on Monday.
		seats := make([]billing.UsageEvent, 4000)
		for i := range seats {
			c := billing.CustomerID(uuid.New())
			seats[i] = billing.UsageEvent{CustomerID: c, Invoker: c.String(), Currency: "USD", EventType: "seat",
				Properties: billing.UsageProperties{"n": 1}, Source: "critical", ID: "seat-" + strconv.Itoa(i)}
		}
		for first := 0; first < len(seats); first += 1000 {
			settleUsage(t, w.alpha, newStream(), seats[first:first+1000]...)
		}
		customer := billing.CustomerID(uuid.New())
		settleUsage(t, w.alpha, newStream(), workReport(customer, "used", 30))
		ageUsage(t, w, "1", 5*time.Minute)
		rollUp(t, w)
		require.EqualValues(t, 4001, storeCount(t, w, "SELECT count() FROM (SELECT customer_id, limit_key FROM {db}.limit_usage FINAL WHERE ingest_window = 0 AND merchant_id = {m} GROUP BY customer_id, limit_key)"))
		// One part, so its granules are known: each rollup pass's part
		// holds the mark row every read takes, in its first granule.
		storeExec(t, w, "OPTIMIZE TABLE {db}.limit_usage FINAL")

		monday := mondayAfter(start)
		w.clock.advanceTo(monday.Add(ledger.AllowanceFoldDelay + time.Minute))
		fleet := startFleet(t, w)
		from := storeNow(t, w)
		runRegistered(t, fleet, "openrails.allowance_folds", 1)
		to := storeNow(t, w)
		same(t, map[string]storedBalance{"work": {Key: "weekly", Remaining: 100 * catalog.Unit, WindowStartsAt: monday}}, storedBalances(t, w, customer))

		// The read of the windows that ended skips the granules holding none
		// (by_window_end): it reads the mark's granule and the ended
		// window's, at most two of limit_usage's 1024 rows, of the
		// merchant's four.
		storeExec(t, w, "SYSTEM FLUSH LOGS")
		rows := storeRows(t, w, fmt.Sprintf(`SELECT toString(read_rows)
FROM system.query_log WHERE type = 'QueryFinish' AND query_kind = 'Select' AND has(tables, '%[1]s.limit_usage') AND match(query, 'window_ends_at > ')
  AND event_time_microseconds BETWEEN toDateTime64('%[2]s', 6, 'UTC') AND toDateTime64('%[3]s', 6, 'UTC')`, w.schema, from.Format(clickHouseTime), to.Format(clickHouseTime)))
		require.Len(t, rows, 1, "one read of the windows that ended")
		read, err := strconv.Atoi(rows[0][0])
		require.NoError(t, err)
		require.LessOrEqual(t, read, 2*1024, "the mark's granule and the ended window's, not the merchant's four")
	})

	t.Run("OR-J24-S196/an-allowance-whose-synced-usage-is-not-folded-keeps-its-meter-and-usage-period", func(t *testing.T) {
		w := newWorld(t)
		w.clock.advanceTo(nextWeekday(w, time.Wednesday))
		applyAllowances(t, w.alpha, `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
  idle: {event_type: idle, value_property: units, aggregation: sum}
allowances:
  weekly: {meter: work, amount: "100", usage_period: {interval: "1 week"}}
  unused: {meter: idle, amount: "50", usage_period: {interval: "1 week"}}
`)
		monthly := billing.SetAllowanceParams{Meter: "work", Amount: "100", UsagePeriod: &catalog.UsagePeriod{Interval: "1 month"}}
		unused := billing.SetAllowanceParams{Meter: "idle", Amount: "50", UsagePeriod: &catalog.UsagePeriod{Interval: "1 month"}}

		customer := billing.CustomerID(uuid.New())
		settleUsage(t, w.alpha, newStream(), workReport(customer, "used", 30))
		require.Empty(t, storedBalances(t, w, customer), "the usage is the store's, folded into no grant")

		// The used allowance keeps its window, whether the edit is a
		// dashboard's or a document's; its amount may change.
		_, err := invoke[*billing.Allowance](t.Context(), w.alpha, "SetAllowance", "weekly", monthly)
		requireCode(t, err, billing.CodeResourceConflict)
		document, err := catalog.ParseApplicationYAML([]byte("schema_version: 1\nallowances:\n  weekly: {meter: work, amount: \"100\", usage_period: {interval: \"1 month\"}}\n"))
		require.NoError(t, err)
		receipt, err := declare(t, w.alpha, document)
		requireCode(t, err, billing.CodeCatalogApplyFailed)
		require.Len(t, receipt.Failed, 1)
		require.Equal(t, "weekly", receipt.Failed[0].Key)
		_, err = invoke[*billing.Allowance](t.Context(), w.alpha, "SetAllowance", "weekly", billing.SetAllowanceParams{Meter: "work", Amount: "120",
			UsagePeriod: &catalog.UsagePeriod{Interval: "1 week"}})
		require.NoError(t, err)
		require.Equal(t, decQty(90*catalog.Unit), customerAllowance(t, w.alpha, customer, "weekly").Remaining)

		// An allowance nothing used changes its window freely.
		_, err = invoke[*billing.Allowance](t.Context(), w.alpha, "SetAllowance", "unused", unused)
		require.NoError(t, err)
	})
}
