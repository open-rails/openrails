//go:build integration

package critical_test

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/incidents"
)

// A sync stores its usage in usage_events as its last step before it
// commits. A retry of a sync whose commit failed after the store took it
// finds the copies stored since the attempt could have been made and takes
// none again; a copy taken again anyway collapses on its key, the earliest
// winning. These read the raw events as stored, merges held, so a second
// copy shows, and billing's reads, the rollups up to their mark and the raw
// events after it.

// storeTables are the event store's usage tables.
var storeTables = []string{"usage_events", "usage_periods", "usage_history", "limit_usage"}

// holdMerges stops the world's store merging its tables, so a copy a table
// took twice stays visible to a read without FINAL. A mutation waits while
// merges are held.
func holdMerges(t *testing.T, w *world) {
	t.Helper()
	for _, table := range storeTables {
		require.NoError(t, w.deps.ClickHouse.Exec(t.Context(), "SYSTEM STOP MERGES `"+w.schema+"`."+table))
	}
}

// exactlyOnceWorld meters compute at 1 a unit with a quota on it, on a
// ClickHouse whose usage inserts can be refused or lose their
// acknowledgment.
func exactlyOnceWorld(t *testing.T, configure ...func(*world)) (*world, *refusingInserts) {
	t.Helper()
	var conn *refusingInserts
	w := newWorld(t, append(slices.Clone(configure), refusable(&conn))...)
	usageMeter(t, w.alpha, 1)
	computeQuota(t, w.alpha)
	return w, conn
}

// quotaCapacity is computeQuota's, in micro-units: a million units, more
// than any scenario uses and within billing.MaxUsageValue.
var quotaCapacity = qty("1000000")

// computeQuota gives every customer an allowance of compute units that
// never resets: a sync stamps its usage in the event store, and the
// customer's grant derives its balance from it.
func computeQuota(t *testing.T, client *openrails.Client) {
	t.Helper()
	_, err := invoke[*billing.Allowance](t.Context(), client, "SetAllowance", "compute-quota", billing.SetAllowanceParams{Meter: "compute",
		Amount: catalog.AllowanceAmount(catalog.FormatQuantity(quotaCapacity))})
	require.NoError(t, err)
}

// quotaTaken is what syncs stamped on alpha's customers' compute quotas:
// their events' compute lines, each event once, in micro-units.
func quotaTaken(t *testing.T, w *world) int64 {
	t.Helper()
	return int64(storeCount(t, w, "SELECT toUInt64(sum(arraySum((k, u) -> if(k = 'allowance:compute-quota', u, 0), `limits.key`, `limits.units`))) FROM {db}.usage_events FINAL WHERE merchant_id = {m} AND outcome != 'refused'")) // #nosec G115 -- a test's small sum
}

// quotaUsed is what the customer's compute quota reads used: its grant less
// the store's usage it is derived from.
func quotaUsed(t *testing.T, w *world, customer billing.CustomerID) int64 {
	t.Helper()
	return parseQty(t, customerAllowance(t, w.alpha, customer, "compute-quota").Used)
}

// storeRows are a query's rows, every column as text.
func storeRows(t *testing.T, w *world, query string) [][]string {
	t.Helper()
	rows, err := w.deps.ClickHouse.Query(t.Context(), storeSQL(w, w.alpha.MerchantID(), query))
	require.NoError(t, err)
	defer rows.Close()
	var out [][]string
	for rows.Next() {
		row := make([]string, len(rows.Columns()))
		dest := make([]any, len(row))
		for i := range row {
			dest[i] = &row[i]
		}
		require.NoError(t, rows.Scan(dest...))
		out = append(out, row)
	}
	require.NoError(t, rows.Err())
	return out
}

// storedAgo dates the stream's last first send ago by the database's clock,
// as if it had sent nothing new since.
func storedAgo(t *testing.T, w *world, stream billing.GateSessionID, ago time.Duration) {
	t.Helper()
	tag, err := w.pool.Exec(t.Context(), "UPDATE "+booksTable(w, "usage_streams")+" SET stored_at = now() - make_interval(secs => $3) WHERE merchant_id = $1 AND id = $2",
		w.alpha.MerchantID().UUID(), stream.UUID(), ago.Seconds())
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())
}

// idsIn are the events' ids as a ClickHouse list.
func idsIn(items []billing.UsageEvent) string {
	quoted := make([]string, len(items))
	for i, it := range items {
		quoted[i] = "'" + it.ID + "'"
	}
	return strings.Join(quoted, ", ")
}

// occurredAt dates items at.
func occurredAt(items []billing.UsageEvent, at time.Time) []billing.UsageEvent {
	for i := range items {
		items[i].Timestamp = at
	}
	return items
}

func TestUsageExactlyOnce(t *testing.T) {
	t.Run("OR-J24-S94/a-sync-whose-commit-failed-after-the-store-took-its-usage-is-sent-again-and-counts-and-posts-once", func(t *testing.T) {
		w, _ := exactlyOnceWorld(t, calendarMonthsAtMonthEnd)
		holdMerges(t, w)
		customer, _ := fundedCustomer(t, w)
		stream := newStream()
		items := unitItems(customer, 1, 3)
		failAfterStore(t, stream)
		_, err := invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{SessionID: stream, Events: items})
		require.Error(t, err)
		require.Equal(t, [4]uint64{3, 3, 3, 3}, storeCounts(t, w), "the store took the attempt, its quota lines with it; PostgreSQL settled nothing")

		// Sent again, the sync finds the attempt's copies by the events' ids:
		// it answers them stored and the store takes no second copy.
		resendUsage(t, w.alpha, stream, items...)
		require.Equal(t, [4]uint64{3, 3, 3, 3}, storeCounts(t, w))
		balance(t, w.alpha, customer, -3, 3, 0)
		fleet := quietFleet(t, w)
		nextDay(w)
		postDays(t, fleet)
		dollars(t, w.alpha, customer, 0, 3)
		invoices := periodUsageInvoices(t, w.alpha, customer)
		require.Len(t, invoices, 1)
		require.Equal(t, decUSD(3), invoices[0].Total)
		postDays(t, fleet)
		require.EqualValues(t, 3, owed(t, w.alpha, customer), "and once")
	})

	t.Run("OR-J24-S95/two-replicas-syncing-one-batch-at-once-count-it-once-and-both-answer-it", func(t *testing.T) {
		// A first send looks no id up, so the replica that waited on the
		// stream's lock stores the batch again: its raw copies may be two
		// until they merge, and the store's reads and the quota, derived
		// from them, count it once.
		w, _ := exactlyOnceWorld(t)
		holdMerges(t, w)
		customer, _ := fundedCustomer(t, w)
		stream := newStream()
		together := func(items []billing.UsageEvent) {
			t.Helper()
			outs := make([]*billing.SyncUsageResult, 2)
			errs := make([]error, 2)
			var wg sync.WaitGroup
			for i := range outs {
				wg.Go(func() {
					outs[i], errs[i] = invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{SessionID: stream, Events: items})
				})
			}
			wg.Wait()
			for i := range outs {
				require.NoError(t, errs[i], "replica %d", i)
				require.Empty(t, outs[i].Refused, "replica %d", i)
			}
		}
		// The stream's first sync, which both create, then a later one: each
		// event counts once, in the store's reads and the quota.
		counted := func() [3]uint64 {
			c := storeCounts(t, w)
			return [3]uint64(c[1:])
		}
		together(unitItems(customer, 1, 3))
		require.Equal(t, [3]uint64{3, 3, 3}, counted())
		together(unitItems(customer, 4, 2))
		require.Equal(t, [3]uint64{5, 5, 5}, counted())
		balance(t, w.alpha, customer, -5, 5, 0)
		require.EqualValues(t, qty("5"), quotaUsed(t, w, customer), "the customer's quota is taken once")
	})

	t.Run("OR-J24-S96/a-retry-hours-after-its-first-attempt-reached-the-store-counts-once", func(t *testing.T) {
		// The gate admitted three items three hours ago; its sync of them
		// reached the store two hours ago and its commit failed. The
		// rollup job has taken that window into its totals since: a second
		// copy now would count again in the raw events after the mark.
		// ingested_at cannot be set (the store stamps it, and it is in the
		// partition key), so the attempt's copies are taken again two hours
		// earlier and the fresh ones deleted.
		attempt := func(t *testing.T, w *world, stream billing.GateSessionID, items []billing.UsageEvent) {
			t.Helper()
			failAfterStore(t, stream)
			_, err := invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{SessionID: stream, Events: items})
			require.Error(t, err)
			ageUsage(t, w, fmt.Sprintf("stream_id = toUUID('%s') AND id IN (%s)", stream.UUID(), idsIn(items)), 2*time.Hour)
		}
		t.Run("on-a-stream-that-settled-before", func(t *testing.T) {
			w, _ := exactlyOnceWorld(t)
			customer, _ := fundedCustomer(t, w)
			stream := newStream()
			settleUsage(t, w.alpha, stream, unitItems(customer, 1, 1)...)
			items := occurredAt(unitItems(customer, 2, 3), w.clock.Now().Add(-3*time.Hour))
			attempt(t, w, stream, items)
			storedAgo(t, w, stream, 3*time.Hour)
			rollUp(t, w)
			holdMerges(t, w)
			balance(t, w.alpha, customer, -4, 4, 0)

			resendUsage(t, w.alpha, stream, items...)
			require.Equal(t, [4]uint64{4, 4, 4, 4}, storeCounts(t, w), "the resend found the attempt's copies and took none again")
			balance(t, w.alpha, customer, -4, 4, 0)
			rollUp(t, w)
			balance(t, w.alpha, customer, -4, 4, 0)
		})
		t.Run("on-a-new-stream-whose-first-sync-it-was", func(t *testing.T) {
			w, _ := exactlyOnceWorld(t)
			customer, _ := fundedCustomer(t, w)
			admitted := w.clock.Now().Add(-3 * time.Hour)
			// The gate started the stream when it admitted them.
			stream := streamMintedAt(admitted)
			items := occurredAt(unitItems(customer, 1, 3), admitted)
			attempt(t, w, stream, items)
			rollUp(t, w)
			holdMerges(t, w)

			resendUsage(t, w.alpha, stream, items...)
			require.Equal(t, [4]uint64{3, 3, 3, 3}, storeCounts(t, w), "the resend found the attempt's copies and took none again")
			balance(t, w.alpha, customer, -3, 3, 0)
			rollUp(t, w)
			balance(t, w.alpha, customer, -3, 3, 0)
		})
	})

	t.Run("OR-J24-S97/an-insert-outage-longer-than-an-hour-bills-everything-exactly-once-on-recovery", func(t *testing.T) {
		w, conn := exactlyOnceWorld(t, calendarMonths)
		holdMerges(t, w)
		customer, _ := fundedCustomer(t, w)
		stream := newStream()
		settleUsage(t, w.alpha, stream, unitItems(customer, 1, 1)...)
		// The store refuses every usage insert for over two hours: the
		// gate's syncs of what it admitted meanwhile answer 503 and store
		// nothing, and the stream settles no further.
		outage := occurredAt(unitItems(customer, 2, 3), w.clock.Now().Add(-2*time.Hour))
		conn.refuse.Store(1 << 20)
		for range 3 {
			_, err := invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{SessionID: stream, Events: outage})
			requireUnavailable(t, err)
		}
		storedAgo(t, w, stream, 2*time.Hour)
		conn.refuse.Store(0)
		storeAnswers(t, w)
		require.Equal(t, [4]uint64{1, 1, 1, 1}, storeCounts(t, w), "the outage stored nothing")

		// The store answers: the resend settles, nothing is parked, and each
		// item is billed once.
		resendUsage(t, w.alpha, stream, outage...)
		require.Equal(t, [4]uint64{4, 4, 4, 4}, storeCounts(t, w))
		balance(t, w.alpha, customer, -4, 4, 0)
		require.Empty(t, incidentsOf(t, w.alpha, incidents.UsageBatchExpired, "", ""))
		fleet := quietFleet(t, w)
		nextMonth(w)
		postDays(t, fleet)
		dollars(t, w.alpha, customer, 0, 4)
		require.EqualValues(t, 4, invoicedByMeter(t, w.alpha, customer)["compute"], "each item posted once")
	})
}

func TestUsageRefusedItems(t *testing.T) {
	t.Run("OR-J24-S115/items-whose-first-attempt-could-predate-raw-retention-less-a-day-are-refused-as-expired-stored-refused-and-billed-nowhere", func(t *testing.T) {
		w := newWorld(t)
		walletMeter(t, w.alpha, 100)
		customer, _ := fundedCustomer(t, w)
		store, _ := usageStore(t, w)
		// Older than the store keeps raw events less a day: an attempt then
		// may have been stored and dropped since.
		stale := store.EventsKept() - 24*time.Hour + time.Hour
		stream := newStream()
		settleUsage(t, w.alpha, stream, walletInput(customer, "settled", 1))
		storedAgo(t, w, stream, stale)
		// The gate resends events it first sent that long ago, marked so.
		expired := occurredAt([]billing.UsageEvent{walletInput(customer, "expired-a", 2), walletInput(customer, "expired-b", 3)}, w.clock.Now().Add(-stale))
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{SessionID: stream, Events: expired, Resend: true})
		require.Len(t, out.Refused, 2)
		for _, r := range out.Refused {
			require.Equal(t, http.StatusUnprocessableEntity, r.Status)
			require.Equal(t, billing.CodeUsageExpired, r.Error.Code)
		}
		require.Equal(t, [][]string{{"expired-a", "refused", "usage_expired"}, {"expired-b", "refused", "usage_expired"}},
			storeRows(t, w, "SELECT id, toString(outcome), toString(refusal) FROM {db}.usage_events FINAL WHERE merchant_id = {m} AND id LIKE 'expired-%' ORDER BY id"))
		walletBalance(t, w.alpha, customer, 900, 100, 1000)
		incident := openIncidentAbout(t, w.alpha, incidents.UsageBatchExpired, stream.String()+":expired-a..expired-b")
		require.Equal(t, string(incidents.High), incident.Severity)
		require.True(t, incident.NeedsPerson)
		require.EqualValues(t, 2, incident.Evidence["events"])

		// The stream's first sends are taken from there.
		settleUsage(t, w.alpha, stream, walletInput(customer, "after", 1))
		walletBalance(t, w.alpha, customer, 800, 200, 1000)

		// A stream idle as long whose next events are first sends is not
		// refused: no attempt of them can be that old.
		idle := newStream()
		settleUsage(t, w.alpha, idle, walletInput(customer, "idle-first", 1))
		storedAgo(t, w, idle, stale)
		settleUsage(t, w.alpha, idle, walletInput(customer, "fresh", 1))
		walletBalance(t, w.alpha, customer, 600, 400, 1000)
		require.Equal(t, billedUsage{Requests: 4, Quantity: qty("4"), PeriodQuantity: qty("4")}, readUsage(t, w, w.alpha.MerchantID()), "the expired events count nowhere")
		require.Len(t, incidentsOf(t, w.alpha, incidents.UsageBatchExpired, "", ""), 1)
	})

	t.Run("OR-J24-S116/refused-items-are-kept-in-the-event-store-with-their-codes-and-count-nowhere", func(t *testing.T) {
		w := newWorld(t)
		walletMeter(t, w.alpha, 100)
		computeQuota(t, w.alpha)
		customer, _ := fundedCustomer(t, w)
		ok := walletInput(customer, "ok", 2)
		ok.Invoker = "app"
		over := walletInput(customer, "properties-too-large", 3)
		over.Invoker = "app"
		over.Properties["note"] = strings.Repeat("a", billing.MaxUsagePropertiesBytes)
		long := walletInput(customer, strings.Repeat("s", 256), 4)
		long.Invoker = "app"
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{SessionID: newStream(), Events: []billing.UsageEvent{ok, over, long}})
		require.Len(t, out.Refused, 2)
		for _, i := range []int{1, 2} {
			refused := refusedItem(t, out, i)
			require.Equal(t, http.StatusBadRequest, refused.Status)
			require.Equal(t, billing.CodeInvalidParam, refused.Error.Code)
		}
		require.Equal(t, [][]string{{"properties-too-large", "refused", "invalid_param"}, {strings.Repeat("s", 256), "refused", "invalid_param"}},
			storeRows(t, w, "SELECT id, toString(outcome), toString(refusal) FROM {db}.usage_events FINAL WHERE merchant_id = {m} AND outcome = 'refused' ORDER BY id"))

		counted := func(what string) {
			t.Helper()
			walletBalance(t, w.alpha, customer, 800, 200, 1000)
			require.Equal(t, billedUsage{Requests: 1, Quantity: qty("2"), PeriodQuantity: qty("2"), Units: qty("2")}, readUsage(t, w, w.alpha.MerchantID()), what)
			require.EqualValues(t, qty("2"), quotaUsed(t, w, customer), "%s: only the settled item took from the quota", what)
			now := w.clock.Now()
			report, err := invoke[*billing.Usage](t.Context(), w.alpha, "GetUsage", customer, billing.GetUsageParams{Currency: walletUnit, GroupBy: billing.UsageByInvoker,
				From: now.Add(-time.Hour), To: now.Add(time.Hour)})
			require.NoError(t, err)
			require.Len(t, report.Data, 1, what)
			require.Equal(t, [3]any{"app", int64(1), decCredits(200)}, [3]any{report.Data[0].Key, report.Data[0].EventCount, report.Data[0].Amount}, what)
		}
		counted("from the raw events")
		// Their window rolled up, the rollups count them nowhere either.
		ageUsage(t, w, "1", 10*time.Minute)
		rollUp(t, w)
		require.NotZero(t, storeCount(t, w, "SELECT count() FROM {db}.usage_history WHERE ingest_window = 0 AND merchant_id = {m}"), "the window is rolled up")
		counted("from the rollups")
	})

	t.Run("OR-J24-S247/dedup-holds-past-raw-7d-retention-up-to-35d-for-both-accepted-and-refused-events", func(t *testing.T) {
		w := newWorld(t)
		walletMeter(t, w.alpha, 100)
		customer, _ := fundedCustomer(t, w)

		// Ingest one accepted event and one refused event (oversized properties,
		// kept refused with invalid_param), dated 33 days ago (inside the 35d
		// ingest window, well past 7d raw usage_events retention and past 30d).
		day33 := w.clock.Now().Add(-33 * 24 * time.Hour)
		okEvent := walletInput(customer, "dedup-33d-ok", 2)
		okEvent.Timestamp = day33
		refusedEvent := walletInput(customer, "dedup-33d-refused", 3)
		refusedEvent.Timestamp = day33
		refusedEvent.Properties["note"] = strings.Repeat("a", billing.MaxUsagePropertiesBytes)

		out := syncUsage(t, w.alpha, billing.SyncUsageParams{
			SessionID: newStream(),
			Events:    []billing.UsageEvent{okEvent, refusedEvent},
		})
		require.Len(t, out.Refused, 1)
		require.Equal(t, billing.CodeInvalidParam, out.Refused[0].Error.Code)

		// Roll up the accepted event, then age both raw and index rows 33 days
		// and materialize TTL so usage_events drops its 7d raw partition while
		// usage_events_by_id keeps its 40d dedup index intact.
		ageUsage(t, w, "1", 10*time.Minute)
		rollUp(t, w)
		storeExec(t, w, `INSERT INTO {db}.usage_events_by_id (merchant_id, event_id, customer_id, ingested_at, outcome, refusal)
SELECT merchant_id, event_id, customer_id, ingested_at - toIntervalDay(33), outcome, refusal
FROM {db}.usage_events_by_id WHERE merchant_id = {m}`)
		storeExec(t, w, "ALTER TABLE {db}.usage_events_by_id DELETE WHERE merchant_id = {m} AND ingested_at >= now64(6) - toIntervalDay(1) SETTINGS mutations_sync = 2")
		storeExec(t, w, "ALTER TABLE {db}.usage_events DELETE WHERE merchant_id = {m} SETTINGS mutations_sync = 2")
		storeExec(t, w, "ALTER TABLE {db}.usage_events MATERIALIZE TTL SETTINGS mutations_sync = 2")
		storeExec(t, w, "ALTER TABLE {db}.usage_events_by_id MATERIALIZE TTL SETTINGS mutations_sync = 2")
		require.Zero(t, storeCount(t, w, "SELECT count() FROM {db}.usage_events WHERE merchant_id = {m} AND id IN ('dedup-33d-ok', 'dedup-33d-refused')"),
			"raw usage_events copies expired past 7d TTL")
		require.EqualValues(t, 2, storeCount(t, w, "SELECT count() FROM {db}.usage_events_by_id WHERE merchant_id = {m}"),
			"usage_events_by_id keeps both 33-day-old identities under its 40d TTL")

		// Replay both via CreateBackfill (valid payloads now, within the 35d
		// ingest window): StoredSince finds both in usage_events_by_id so the
		// accepted copy is not re-inserted or double-billed and the refused copy
		// still answers its original invalid_param refusal.
		retryRefused := walletInput(customer, "dedup-33d-refused", 3)
		retryRefused.Timestamp = day33
		bf, err := w.alpha.Usage().CreateBackfill(t.Context(), billing.CreateUsageBackfillParams{
			Reason: "replay 33d events after raw ttl expiry",
			Events: []billing.UsageEvent{okEvent, retryRefused},
		}, openrails.WithIdempotencyKey("dedup-33d-bf"))
		require.NoError(t, err)
		require.Equal(t, billing.UsageBackfillCompleted, bf.Status)
		require.Equal(t, 1, bf.AcceptedCount)
		require.Equal(t, 1, bf.RefusedCount)
		require.Len(t, bf.Refused, 1)
		require.Equal(t, "dedup-33d-refused", bf.Refused[0].ID)
		require.Equal(t, billing.CodeInvalidParam, bf.Refused[0].Error.Code)
		require.Zero(t, storeCount(t, w, "SELECT count() FROM {db}.usage_events WHERE merchant_id = {m} AND id IN ('dedup-33d-ok', 'dedup-33d-refused')"),
			"backfill did not re-insert deduplicated 33d events into usage_events")

		// Even if a duplicate copy of the 33-day-old event reaches usage_events
		// directly (e.g. a first-send gate sync), rollup anti-join against the
		// 40d usage_events_by_id table keeps it counted exactly once.
		settleUsage(t, w.alpha, newStream(), okEvent)
		// Age only the newly inserted raw copy by 10m so rollUp processes its
		// window while preserving the 33-day-old entry in usage_events_by_id.
		recent := storeRows(t, w, "SELECT toString(min(ingested_at)) FROM {db}.usage_events WHERE merchant_id = {m} AND id = 'dedup-33d-ok'")
		require.Len(t, recent, 1)
		recentSel := "merchant_id = {m} AND id = 'dedup-33d-ok' AND ingested_at >= toDateTime64('" + recent[0][0] + "', 6, 'UTC')"
		storeExec(t, w, "INSERT INTO {db}.usage_events SELECT * REPLACE (ingested_at - toIntervalMinute(10) AS ingested_at) FROM (SELECT * FROM {db}.usage_events WHERE "+recentSel+")")
		storeExec(t, w, "ALTER TABLE {db}.usage_events DELETE WHERE "+recentSel+" SETTINGS mutations_sync = 2")
		rollUp(t, w)
		require.Equal(t, billedUsage{Requests: 1, Quantity: qty("2"), PeriodQuantity: qty("2")}, readUsage(t, w, w.alpha.MerchantID()),
			"33-day-old event still counts exactly once after rollup")
		walletBalance(t, w.alpha, customer, 800, 200, 1000)
	})
}
