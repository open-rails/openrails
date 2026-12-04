//go:build integration

package critical_test

import (
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/catalog"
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

func TestUsageRollup(t *testing.T) {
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
		require.Equal(t, usageSums{5, 5 * catalog.Unit, 5 * catalog.Unit}, all, "the quota's usage is its limit units in the store")
		walletBalance(t, w.alpha, customer, 995, 5, 1000)
	})

	t.Run("OR-J24-S114/the-rollups-and-the-raw-events-after-them-read-as-the-raw-events-while-the-job-runs-and-a-pass-run-again-changes-nothing", func(t *testing.T) {
		w := newWorld(t)
		walletMeter(t, w.alpha, 1)
		computeQuota(t, w.alpha)
		alice, _ := fundedCustomer(t, w)
		bob, _ := fundedCustomer(t, w)
		settleUsage(t, w.alpha, newStream(), walletInput(alice, "alice", 1), walletInput(bob, "bob", 2))
		// Raw events across two hours of windows, the store's first.
		now := storeNow(t, w)
		for k := range 24 {
			seedUsage(t, w, []string{"alice", "bob"}[k%2], now.Add(time.Duration(k)*time.Second-time.Duration(k+1)*5*time.Minute), fmt.Sprintf("seed-%d", k))
		}
		want := billedAs(rawSums(t, w, everything))
		require.Equal(t, billedUsage{Requests: 26, Quantity: 39 * catalog.Unit, PeriodQuantity: 39 * catalog.Unit, Units: 39 * catalog.Unit}, want, "the quota's usage is its limit units in the store")

		// Every read while the job rolls them up is the raw events' sums: a
		// window's totals and the mark past it land together.
		store, ctx := usageStore(t, w)
		var rolled error
		done := make(chan struct{})
		go func() {
			defer close(done)
			rolled = store.RollUp(ctx)
		}()
		reads := 0
		for running := true; running; reads++ {
			select {
			case <-done:
				running = false
			default:
			}
			require.Equal(t, want, readUsage(t, w, w.alpha.MerchantID()), "read %d while the job runs", reads)
		}
		require.NoError(t, rolled)
		t.Logf("%d reads while the job rolled up", reads)
		mark := rollupMark(t, w)
		require.Equal(t, rawSums(t, w, mark), rolledSums(t, w))
		require.GreaterOrEqual(t, rolledSums(t, w).Requests, int64(24), "the seeded windows are rolled up")

		// Those windows passed over again add nothing: every rollup is as it
		// was, row for row and part for part.
		holdMerges(t, w)
		before := rollupState(t, w)
		require.NoError(t, store.Rebuild(ctx, now.Add(-2*time.Hour-5*time.Minute), now))
		require.Equal(t, before, rollupState(t, w))
		require.Equal(t, want, readUsage(t, w, w.alpha.MerchantID()))
	})
}
