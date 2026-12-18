//go:build integration

package critical_test

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/eventstore"
)

// The rollups are derived from the raw events by the rollup job, one ingest
// window (a minute of ingested_at, ClickHouse's clock) at a time: a window
// is rolled up a minute after it ends and checked again an hour after.
// Billing reads the running totals up to the job's mark and the raw events
// after it. These seed raw events as the store would have taken them, at an
// ingested_at of their own, by copying a synced event's row.

// rollupTables are the rollups, in the job's order.
var rollupTables = []string{"usage_periods", "usage_history", "limit_usage"}

// observedRollup pauses after each committed write for the reader to check it.
type observedRollup struct {
	driver.Conn
	now      time.Time
	wrote    chan struct{}
	readDone chan struct{}
}

func (c *observedRollup) Query(ctx context.Context, query string, args ...any) (driver.Rows, error) {
	if query == "SELECT now64(6)" && !c.now.IsZero() {
		query = fmt.Sprintf("SELECT fromUnixTimestamp64Micro(%d, 'UTC')", c.now.UnixMicro())
	}
	return c.Conn.Query(ctx, query, args...)
}

func (c *observedRollup) Exec(ctx context.Context, query string, args ...any) error {
	if err := c.Conn.Exec(ctx, query, args...); err != nil {
		return err
	}
	if c.wrote == nil {
		return nil
	}
	select {
	case c.wrote <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-c.readDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// seedUsage takes alpha's event whose id is source again as a new event,
// id, as if the store had taken it at at.
func seedUsage(t *testing.T, w *world, source string, at time.Time, id string) {
	t.Helper()
	// The subquery selects it: a WHERE beside REPLACE reads the new id.
	storeExec(t, w, fmt.Sprintf("INSERT INTO {db}.usage_events SELECT * REPLACE (generateUUIDv4() AS event_id, toDateTime64('%s', 6, 'UTC') AS ingested_at, '%s' AS id) "+
		"FROM (SELECT * FROM {db}.usage_events WHERE merchant_id = {m} AND id = '%s')", at.UTC().Format("2006-01-02 15:04:05.000000"), id, source))
}

// usageSums are usage's requests, meter quantity and limit units (failed
// usage's grace windows' and allowances' windows').
type usageSums struct{ Requests, Quantity, Units int64 }

func storeInts(t *testing.T, w *world, query string) []int64 {
	t.Helper()
	rows := storeRows(t, w, query)
	require.Len(t, rows, 1)
	out := make([]int64, len(rows[0]))
	for i, v := range rows[0] {
		n, err := strconv.ParseInt(v, 10, 64)
		require.NoError(t, err, v)
		out[i] = n
	}
	return out
}

// rawSums are the sums of alpha's raw events FINAL (one row an event) that
// the store took before before, refused ones left out.
func rawSums(t *testing.T, w *world, before time.Time) usageSums {
	t.Helper()
	v := storeInts(t, w, fmt.Sprintf(`SELECT toString(count()), toString(sum(arraySum(charges.quantity))), toString(sum(arraySum(limits.units)))
FROM {db}.usage_events FINAL WHERE merchant_id = {m} AND outcome != 'refused' AND ingested_at < toDateTime64(%d, 6, 'UTC')`, before.Unix()))
	return usageSums{v[0], v[1], v[2]}
}

// everything is a bound past every event's ingestion.
var everything = time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)

// rolledSums are alpha's running totals as the rollups hold them (window 0):
// the periods' requests and quantity, which history's requests equal, and
// the limits' units.
func rolledSums(t *testing.T, w *world) usageSums {
	t.Helper()
	v := storeInts(t, w, `SELECT
  toString((SELECT sum(requests) FROM {db}.usage_periods WHERE ingest_window = 0 AND merchant_id = {m} AND meter = '')),
  toString((SELECT sum(quantity) FROM {db}.usage_periods WHERE ingest_window = 0 AND merchant_id = {m} AND meter != '')),
  toString((SELECT sum(requests) FROM {db}.usage_history WHERE ingest_window = 0 AND merchant_id = {m} AND meter = '')),
  toString((SELECT sum(units) FROM {db}.limit_usage WHERE ingest_window = 0 AND merchant_id = {m}))`)
	require.Equal(t, v[0], v[2], "history counts the periods' requests")
	return usageSums{v[0], v[1], v[3]}
}

// billedAs is what billing reads of usage whose sums are s.
func billedAs(s usageSums) billedUsage {
	return billedUsage{Requests: s.Requests, Quantity: s.Quantity, PeriodQuantity: s.Quantity, Units: s.Units}
}

// rollupMark is the end of the last ingest window the job rolled up, the
// same in every rollup.
func rollupMark(t *testing.T, w *world) time.Time {
	t.Helper()
	var marks []string
	for _, table := range rollupTables {
		marks = append(marks, storeRows(t, w, "SELECT toString(max(rolled_through)) FROM {db}."+table+
			" WHERE ingest_window = 0 AND merchant_id = toUUID('00000000-0000-0000-0000-000000000000')")[0][0])
	}
	require.Equal(t, []string{marks[0], marks[0], marks[0]}, marks, "every rollup is rolled up as far")
	n, err := strconv.ParseInt(marks[0], 10, 64)
	require.NoError(t, err)
	require.NotZero(t, n, "rolled up")
	return time.Unix((n+1)*int64(eventstore.RollupWindow/time.Second), 0).UTC()
}

// rollupState is every rollup's rows as stored and its active parts.
func rollupState(t *testing.T, w *world) []string {
	t.Helper()
	var out []string
	for _, table := range rollupTables {
		for _, r := range storeRows(t, w, "SELECT formatRow('TabSeparated', *) AS r FROM {db}."+table+" ORDER BY r") {
			out = append(out, table+": "+r[0])
		}
		parts := storeRows(t, w, "SELECT toString(count()) FROM system.parts WHERE database = '"+w.schema+"' AND table = '"+table+"' AND active")
		out = append(out, table+" parts: "+parts[0][0])
	}
	return out
}

// seedAgedRollupGap records the total for the one aged event, with its
// unchecked checkpoint but without the contribution the old TTL dropped.
func seedAgedRollupGap(t *testing.T, w *world) int64 {
	t.Helper()
	ingested := storeInts(t, w, "SELECT toString(toUnixTimestamp(min(ingested_at))) FROM {db}.usage_events WHERE merchant_id = {m}")[0]
	window := ingested / int64(eventstore.RollupWindow/time.Second)

	// The first pass committed, then the two-day TTL left only its
	// totals and checkpoint. Seed precisely that persisted state.
	for _, table := range rollupTables {
		storeExec(t, w, fmt.Sprintf("INSERT INTO {db}.%s (ingest_window, merchant_id, rolled_through, checked_through) VALUES (0, '00000000-0000-0000-0000-000000000000', %d, %d)", table, window, window-1))
	}
	storeExec(t, w, "INSERT INTO {db}.usage_periods (ingest_window, merchant_id, customer_id, currency, period_starts_at, meter, cell, price_id, quantity, stated, requests) "+
		"SELECT 0, merchant_id, customer_id, currency, period_starts_at, charges.meter, charges.cell, charges.price_id, charges.quantity, charges.stated, sign FROM {db}.usage_events ARRAY JOIN charges WHERE merchant_id = {m}")
	storeExec(t, w, "INSERT INTO {db}.usage_periods (ingest_window, merchant_id, customer_id, currency, period_starts_at, stated, requests) "+
		"SELECT 0, merchant_id, customer_id, currency, period_starts_at, ifNull(stated, 0), sign FROM {db}.usage_events WHERE merchant_id = {m}")
	storeExec(t, w, "INSERT INTO {db}.usage_history (ingest_window, merchant_id, customer_id, bucket_at, currency, event_type, meter, cell, price_id, period_starts_at, requests, quantity, stated) "+
		"SELECT 0, merchant_id, customer_id, toStartOfFifteenMinutes(toDateTime(occurred_at, 'UTC')), currency, event_type, charges.meter, charges.cell, charges.price_id, period_starts_at, sign, charges.quantity, charges.stated FROM {db}.usage_events ARRAY JOIN charges WHERE merchant_id = {m}")
	storeExec(t, w, "INSERT INTO {db}.usage_history (ingest_window, merchant_id, customer_id, bucket_at, currency, event_type, period_starts_at, stated, requests) "+
		"SELECT 0, merchant_id, customer_id, toStartOfFifteenMinutes(toDateTime(occurred_at, 'UTC')), currency, event_type, period_starts_at, ifNull(stated, 0), sign FROM {db}.usage_events WHERE merchant_id = {m}")
	storeExec(t, w, "INSERT INTO {db}.limit_usage (ingest_window, merchant_id, customer_id, limit_key, window_starts_at, window_ends_at, units) "+
		"SELECT 0, merchant_id, customer_id, limits.key, limits.window_starts_at, limits.window_ends_at, limits.units FROM {db}.usage_events ARRAY JOIN limits WHERE merchant_id = {m}")
	return window
}

func restoreAgedContributions(t *testing.T, w *world, window int64) {
	t.Helper()
	for _, table := range rollupTables {
		before := storeCount(t, w, "SELECT count() FROM {db}."+table+" WHERE ingest_window = 0 AND merchant_id = {m}")
		storeExec(t, w, fmt.Sprintf("INSERT INTO {db}.%[1]s SELECT * REPLACE (toUInt32(%[2]d) AS ingest_window) "+
			"FROM (SELECT * FROM {db}.%[1]s WHERE ingest_window = 0 AND merchant_id = {m})", table, window))
		require.Equal(t, before, storeCount(t, w, fmt.Sprintf("SELECT count() FROM {db}.%s WHERE ingest_window = %d AND merchant_id = {m}", table, window)), table)
	}
}

func TestUsageRollup(t *testing.T) {
	t.Run("OR-J24-S250/a-rollup-with-a-missing-aged-contribution-cannot-charge-the-window-again", func(t *testing.T) {
		w := newWorld(t, calendarMonthsAtMonthEnd)
		usageMeter(t, w.alpha, 1_000_000)
		customer := billing.CustomerID(uuid.New())
		_, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
			CustomerID: customer, Currency: "USD", Amount: "5", Source: "critical", SourceID: "rollup-credit",
		}})
		require.NoError(t, err)
		require.Empty(t, createEvents(t, w.alpha, usageInput(customer, "paused", 1)).Refused)
		ageUsage(t, w, "id = 'paused'", 72*time.Hour)
		window := seedAgedRollupGap(t, w)
		store, ctx := usageStore(t, w)
		var gap *eventstore.RollupGap
		require.ErrorAs(t, store.RollUp(ctx), &gap, "the store must hold an unprovable recheck")
		for _, table := range []string{"usage_periods", "usage_history"} {
			require.Equal(t, []int64{qty("1")}, storeInts(t, w, "SELECT toString(sum(quantity)) FROM {db}."+table+" WHERE ingest_window = 0 AND merchant_id = {m}"))
		}
		_, err = store.UsagePeriods(ctx, []billing.CustomerID{customer}, "USD", w.clock.Now().Add(-31*24*time.Hour))
		require.ErrorAs(t, err, &gap, "billing must wait too")

		restoreAgedContributions(t, w, window)
		rollUp(t, w)
		require.Equal(t, qty("1"), rolledSums(t, w).Quantity)
		fleet := quietFleet(t, w)
		nextDay(w)
		postDays(t, fleet)
		invoices := periodUsageInvoices(t, w.alpha, customer)
		require.Len(t, invoices, 1)
		require.EqualValues(t, 1_000_000, parseUSD(t, invoices[0].Total))
		require.Equal(t, billing.InvoicePaid, invoices[0].Status)
	})

	t.Run("OR-J24-S251/the-first-rollup-starts-with-the-oldest-retained-events", func(t *testing.T) {
		w := newWorld(t)
		walletMeter(t, w.alpha, 1)
		customer, _ := fundedCustomer(t, w)
		createEvents(t, w.alpha, walletInput(customer, "retained", 1))
		ageUsage(t, w, "id = 'retained'", 72*time.Hour)
		want := billedAs(rawSums(t, w, everything))
		require.Equal(t, int64(1), want.Requests)
		require.Equal(t, want, readUsage(t, w, w.alpha.MerchantID()))
		rollUp(t, w)
		require.Equal(t, want, readUsage(t, w, w.alpha.MerchantID()))
		require.Equal(t, qty("1"), rolledSums(t, w).Quantity)
	})

	t.Run("OR-J24-S254/rechecking-a-restored-window-takes-only-the-late-usage", func(t *testing.T) {
		w := newWorld(t)
		walletMeter(t, w.alpha, 1)
		computeQuota(t, w.alpha)
		customer, _ := fundedCustomer(t, w)
		settleUsage(t, w.alpha, newStream(), walletInput(customer, "early", 1))
		ageUsage(t, w, "id = 'early'", 72*time.Hour)
		window := seedAgedRollupGap(t, w)
		start := time.Unix(window*int64(eventstore.RollupWindow/time.Second), 0).UTC()
		seedUsage(t, w, "early", start.Add(40*time.Second), "late")
		restoreAgedContributions(t, w, window)

		store, ctx := usageStore(t, w)
		var gap *eventstore.RollupGap
		require.ErrorAs(t, store.RollUp(ctx), &gap)
		require.Equal(t, "usage_periods", gap.Table)
		sameInstant(t, start, gap.Start)
		require.Equal(t, qty("1"), rolledSums(t, w).Quantity)

		require.Error(t, store.RecheckRestoredWindow(ctx, gap.Table, start.Add(eventstore.RollupWindow)), "recovery must not skip the gap")
		for _, table := range rollupTables {
			require.NoError(t, store.RecheckRestoredWindow(ctx, table, start))
			require.NoError(t, store.RecheckRestoredWindow(ctx, table, start), "retrying the recovery takes nothing more")
		}
		rollUp(t, w)
		require.Equal(t, usageSums{Requests: 2, Quantity: qty("2"), Units: qty("2")}, rolledSums(t, w))
		require.Equal(t, billedAs(rawSums(t, w, everything)), readUsage(t, w, w.alpha.MerchantID()))
	})

	t.Run("OR-J24-S113/an-event-taken-into-an-ingest-window-after-its-roll-up-is-counted-by-its-recheck", func(t *testing.T) {
		w := newWorld(t)
		walletMeter(t, w.alpha, 1)
		computeQuota(t, w.alpha)
		customer, _ := fundedCustomer(t, w)
		settleUsage(t, w.alpha, newStream(), walletInput(customer, "template", 1))
		// The window whose recheck falls due 5 to 65 seconds from now, the
		// store's first: past the three inserts before the first roll-up
		// reads the store's clock.
		now := storeNow(t, w)
		end := now.Add(5*time.Second - eventstore.RecheckAfter).Truncate(eventstore.RollupWindow).Add(eventstore.RollupWindow)
		start := end.Add(-eventstore.RollupWindow)
		for i := range 3 {
			seedUsage(t, w, "template", start.Add(time.Duration(10+i)*time.Second), fmt.Sprintf("on-time-%d", i))
		}
		rollUp(t, w)
		mark := rollupMark(t, w)
		require.False(t, mark.Before(end), "the window is rolled up")
		require.Equal(t, rawSums(t, w, mark), rolledSums(t, w), "the running totals are the raw events' sums up to the mark")
		require.Equal(t, billedAs(rawSums(t, w, everything)), readUsage(t, w, w.alpha.MerchantID()), "reads add the raw events after it")

		// A copy whose insert committed into the window after it was rolled
		// up: until the window's recheck neither the totals nor the raw
		// events after the mark hold it.
		seedUsage(t, w, "template", start.Add(40*time.Second), "late")
		all := rawSums(t, w, everything)
		require.Equal(t, all.Requests-1, readUsage(t, w, w.alpha.MerchantID()).Requests, "the late copy waits for its window's recheck")
		eventually(t, func() bool { return !storeNow(t, w).Before(end.Add(eventstore.RecheckAfter)) }, 3*time.Minute, 100*time.Millisecond, "the window's recheck falls due")
		rollUp(t, w)
		mark = rollupMark(t, w)
		require.Equal(t, rawSums(t, w, mark), rolledSums(t, w), "the recheck added the late copy to the running totals")
		require.Equal(t, billedAs(rawSums(t, w, everything)), readUsage(t, w, w.alpha.MerchantID()))
		require.Equal(t, usageSums{5, qty("5"), qty("5")}, all, "the quota's usage is its limit units in the store")
		walletBalance(t, w.alpha, customer, 995, 5, 1000)
	})
}

// Give the reads during rollup their own watchdog budget.
func TestUsageRollupWhileReading(t *testing.T) {
	t.Run("OR-J24-S114/the-rollups-and-the-raw-events-after-them-read-as-the-raw-events-while-the-job-runs-and-a-pass-run-again-changes-nothing", func(t *testing.T) {
		w := newWorld(t)
		walletMeter(t, w.alpha, 1)
		computeQuota(t, w.alpha)
		alice, _ := fundedCustomer(t, w)
		bob, _ := fundedCustomer(t, w)
		settleUsage(t, w.alpha, newStream(), walletInput(alice, "alice", 1), walletInput(bob, "bob", 2))
		// The last four seeded windows become due for recheck between the
		// two clock readings. The original events remain in the raw tail.
		now := storeNow(t, w).Truncate(eventstore.RollupWindow)
		first := now.Add(-eventstore.RecheckAfter - 24*eventstore.RollupWindow)
		for k := range 24 {
			seedUsage(t, w, []string{"alice", "bob"}[k%2], first.Add(time.Duration(k)*eventstore.RollupWindow), fmt.Sprintf("seed-%d", k))
		}
		want := billedAs(rawSums(t, w, everything))
		require.Equal(t, billedUsage{Requests: 26, Quantity: qty("39"), PeriodQuantity: qty("39"), Units: qty("39")}, want, "the quota's usage is its limit units in the store")

		// Read after each write while the job runs: a window's totals and
		// the mark past it must land together.
		store, ctx := usageStore(t, w)
		ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		conn := &observedRollup{Conn: w.deps.ClickHouse}
		observed, err := eventstore.Open(ctx, conn, w.schema, eventstore.Options{Validate: true})
		require.NoError(t, err)
		require.Equal(t, want, readUsageIn(t, ctx, w, w.alpha.MerchantID()), "before any rollup")
		run := func(at time.Time) {
			passCtx, stop := context.WithCancel(ctx)
			var rolling sync.WaitGroup
			defer func() {
				stop()
				rolling.Wait()
			}()
			conn.now = at
			conn.wrote, conn.readDone = make(chan struct{}), make(chan struct{})
			var rolled error
			rolling.Go(func() {
				defer close(conn.wrote)
				rolled = observed.RollUp(passCtx)
			})
			reads := 0
			for range conn.wrote {
				reads++
				require.Equal(t, want, readUsageIn(t, passCtx, w, w.alpha.MerchantID()), "read %d during rollup at %s", reads, at)
				select {
				case conn.readDone <- struct{}{}:
				case <-passCtx.Done():
					t.Fatal(passCtx.Err())
				}
			}
			require.NoError(t, rolled)
			require.Positive(t, reads, "read the usage while the job ran")
			checked := at.Add(-eventstore.RecheckAfter-eventstore.RollupWindow).Unix() / int64(eventstore.RollupWindow/time.Second)
			for _, table := range rollupTables {
				mark := storeInts(t, w, "SELECT toString(max(checked_through)) FROM {db}."+table+" WHERE ingest_window = 0 AND merchant_id = toUUID('00000000-0000-0000-0000-000000000000')")
				require.Equal(t, checked, mark[0], table)
			}
		}
		run(now.Add(-4 * eventstore.RollupWindow))
		run(now)
		mark := rollupMark(t, w)
		require.Equal(t, rawSums(t, w, mark), rolledSums(t, w))
		require.GreaterOrEqual(t, rolledSums(t, w).Requests, int64(24), "the seeded windows are rolled up")

		// Those windows passed over again add nothing: every rollup is as it
		// was, row for row and part for part.
		holdMerges(t, w)
		before := rollupState(t, w)
		require.NoError(t, store.Rebuild(ctx, first, now))
		require.Equal(t, before, rollupState(t, w))
		require.Equal(t, want, readUsage(t, w, w.alpha.MerchantID()))
	})
}
