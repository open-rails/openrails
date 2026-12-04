//go:build integration

package critical_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/retention"
)

// Copies of an event: however far apart they land, whatever each attempt
// stamped, the first copy is the one that counts, and a sync settles an item
// it finds stored as that copy says.
func TestUsageCopies(t *testing.T) {
	t.Run("OR-J24-S117/an-item-naming-no-instant-retried-eleven-minutes-after-its-first-attempt-reached-the-store-counts-once", func(t *testing.T) {
		w, _ := exactlyOnceWorld(t)
		customer, _ := fundedCustomer(t, w)
		stream := newStream()
		settleUsage(t, w.alpha, stream, unitItems(customer, 1, 1)...)
		storedAgo(t, w, stream, 20*time.Minute)
		// The items name no occurred_at: intake dates each attempt's copy.
		items := unitItems(customer, 2, 3)
		failAfterStore(t, stream)
		_, err := invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{StreamID: stream, Events: items})
		require.Error(t, err)
		ageUsage(t, w, fmt.Sprintf("stream_id = toUUID('%s') AND id IN (%s)", stream.UUID(), idsIn(items)), 11*time.Minute)

		resendUsage(t, w.alpha, stream, items...)
		require.EqualValues(t, 4, storeCount(t, w, "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = {m}"), "one copy of each counts")
		require.EqualValues(t, 4*catalog.Unit, readUsage(t, w, w.alpha.MerchantID()).PeriodQuantity)
		balance(t, w.alpha, customer, 996, 4, 1000)
		rollUp(t, w)
		require.EqualValues(t, 4*catalog.Unit, readUsage(t, w, w.alpha.MerchantID()).PeriodQuantity)
	})

	t.Run("OR-J24-S118/copies-minutes-apart-or-either-side-of-midnight-count-once", func(t *testing.T) {
		w, _ := exactlyOnceWorld(t)
		customer, _ := fundedCustomer(t, w)
		stream := newStream()
		settleUsage(t, w.alpha, stream, unitItems(customer, 1, 4)...)
		// Events 1 and 2 have a second copy three minutes after the first,
		// events 3 and 4 one taken either side of midnight, as a killed
		// attempt's queued insert lands after the retry's.
		now := storeNow(t, w)
		midnight := now.Truncate(24 * time.Hour)
		first, last := "id IN ('unit-1', 'unit-2')", "id IN ('unit-3', 'unit-4')"
		ageUsage(t, w, first, 30*time.Minute)
		ageUsage(t, w, last, now.Sub(midnight.Add(-90*time.Second)))
		storeExec(t, w, "INSERT INTO {db}.usage_events SELECT * REPLACE (ingested_at + toIntervalMinute(3) AS ingested_at) FROM (SELECT * FROM {db}.usage_events WHERE merchant_id = {m} AND "+first+")")
		storeExec(t, w, "INSERT INTO {db}.usage_events SELECT * REPLACE (ingested_at + toIntervalSecond(180) AS ingested_at) FROM (SELECT * FROM {db}.usage_events WHERE merchant_id = {m} AND "+last+")")
		require.EqualValues(t, 8, storeCount(t, w, "SELECT count() FROM {db}.usage_events WHERE merchant_id = {m}"), "two copies of each")

		require.EqualValues(t, 4*catalog.Unit, readUsage(t, w, w.alpha.MerchantID()).PeriodQuantity)
		rollUp(t, w)
		require.EqualValues(t, 4*catalog.Unit, readUsage(t, w, w.alpha.MerchantID()).PeriodQuantity, "each counts in its first copy's window, once")
		require.EqualValues(t, 4, storeCount(t, w, "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = {m}"), "the raw reads agree")
		balance(t, w.alpha, customer, 996, 4, 1000)
	})

	t.Run("OR-J24-S119/an-item-found-stored-is-settled-as-its-copy-says", func(t *testing.T) {
		t.Run("an-accepted-copy-is-counted-and-not-refused-when-intake-would-now-refuse-it", func(t *testing.T) {
			w, _ := exactlyOnceWorld(t)
			customer, _ := fundedCustomer(t, w)
			stream := newStream()
			// Inside the ingest window by a minute: the retry, two minutes
			// later, would be outside it.
			items := occurredAt(unitItems(customer, 1, 1), w.clock.Now().Add(-retention.UsageIngestWindow+time.Minute))
			failAfterStore(t, stream)
			_, err := invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{StreamID: stream, Events: items})
			require.Error(t, err)
			w.clock.Advance(2 * time.Minute)

			out := resendUsage(t, w.alpha, stream, items...)
			require.Empty(t, out.Refused, "the host is told what the store counts")
			require.EqualValues(t, catalog.Unit, readUsage(t, w, w.alpha.MerchantID()).PeriodQuantity)
		})
		t.Run("a-refused-copy-is-answered-refused-and-never-billed-when-intake-would-now-accept-it", func(t *testing.T) {
			w, _ := exactlyOnceWorld(t)
			customer, _ := fundedCustomer(t, w)
			stream := newStream()
			// Ten minutes ahead: refused now, acceptable once the clock moves.
			items := occurredAt(unitItems(customer, 1, 1), w.clock.Now().Add(10*time.Minute))
			failAfterStore(t, stream)
			_, err := invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{StreamID: stream, Events: items})
			require.Error(t, err)
			w.clock.Advance(10 * time.Minute)

			out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Events: items, Resend: true})
			require.Len(t, out.Refused, 1)
			require.Equal(t, billing.CodeInvalidParam, out.Refused[0].Error.Code)
			require.Zero(t, readUsage(t, w, w.alpha.MerchantID()).PeriodQuantity, "the refused copy counts nowhere")
			balance(t, w.alpha, customer, 1000, 0, 1000)
		})
	})

	t.Run("OR-J24-S120/a-syncs-failed-items-charge-nothing-at-intake-and-post-as-one-failed-usage-line", func(t *testing.T) {
		w, _ := exactlyOnceWorld(t, calendarMonths)
		customer, _ := fundedCustomer(t, w)
		// 300 failed items of 1: the hourly grace forgives 100, the 200 left
		// is pending, not charged item by item.
		items := make([]billing.UsageEvent, 300)
		for i := range items {
			items[i] = usageInput(customer, fmt.Sprintf("failed-%d", i), 1)
			items[i].Outcome, items[i].Amount = billing.UsageFailed, ptr(int64(1))
		}
		settleUsage(t, w.alpha, newStream(), items...)
		page, err := invoke[*billing.ListPage[billing.WalletTransaction]](t.Context(), w.alpha, "ListWalletTransactions", customer, billing.WalletTransactionListParams{Currency: "USD"})
		require.NoError(t, err)
		require.Len(t, page.Items, 1, "the grant alone: intake moves no balance")
		balance(t, w.alpha, customer, 800, 200, 1000)

		// The posting bills it on one line of the usage invoice.
		fleet := startFleet(t, w)
		nextMonth(w)
		postDays(t, fleet)
		balance(t, w.alpha, customer, 800, 0, 800)
		var lines int
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+booksTable(w, "invoice_lines")+
			" WHERE merchant_id = $1 AND customer_id = $2 AND source = 'failed_usage'", w.alpha.MerchantID().UUID(), customer.UUID()).Scan(&lines))
		require.Equal(t, 1, lines, "one line, not one per item")
		require.EqualValues(t, 200, failedCharged(t, w, customer))
	})

	t.Run("OR-J24-S122/a-sync-reads-the-event-store-only-to-settle-a-resend", func(t *testing.T) {
		w := newWorld(t)
		usageMeter(t, w.alpha, 1)
		// No funds and no usage billing: the balance check after a sync has
		// nothing to read either.
		customer := billing.CustomerID(uuid.New())
		stream := newStream()
		// The world's reads of its usage while send runs and the replica
		// checks the balances it moved; the test reads nothing meanwhile.
		reads := func(send func()) uint64 {
			t.Helper()
			from := storeNow(t, w)
			send()
			balancesChecked(t, w)
			to := storeNow(t, w)
			storeExec(t, w, "SYSTEM FLUSH LOGS")
			return storeCount(t, w, fmt.Sprintf(`SELECT count() FROM system.query_log WHERE type = 'QueryFinish' AND query_kind = 'Select'
  AND has(databases, '%s') AND event_time_microseconds BETWEEN toDateTime64('%s', 6, 'UTC') AND toDateTime64('%s', 6, 'UTC')
  AND match(query, 'usage_(events|periods|history)|limit_usage')`, w.schema, from.Format(clickHouseTime), to.Format(clickHouseTime)))
		}
		require.Zero(t, reads(func() { settleUsage(t, w.alpha, stream, unitItems(customer, 1, 2)...) }), "a first send only inserts")

		// An attempt whose commit failed after the store took its usage.
		items := unitItems(customer, 3, 2)
		require.Zero(t, reads(func() {
			failAfterStore(t, stream)
			_, err := invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{StreamID: stream, Events: items})
			require.Error(t, err)
		}), "nor does an attempt that fails")
		// Its resend says so: it reads the copies by their keys and stores
		// none again.
		require.NotZero(t, reads(func() { resendUsage(t, w.alpha, stream, items...) }), "a resend reads its copies")
		require.EqualValues(t, 4, storeCount(t, w, "SELECT count() FROM {db}.usage_events WHERE merchant_id = {m}"), "one copy of each")
		require.Zero(t, reads(func() { settleUsage(t, w.alpha, stream, unitItems(customer, 5, 1)...) }), "the next first send only inserts")
	})
}

// clickHouseTime formats an instant as ClickHouse's DateTime64(6) reads it.
const clickHouseTime = "2006-01-02 15:04:05.000000"
