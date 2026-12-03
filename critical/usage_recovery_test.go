//go:build integration

package critical_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	embedded "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/modules/usagestreams"
	"github.com/open-rails/openrails/internal/usageerasure"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"
)

// Recovery from what goes wrong between the event store and PostgreSQL: an
// intake whose transaction never committed, a store that lost events, an
// erasure stopped part way.

// erasureEvents starts the world's fleet and follows its job outcomes.
func erasureEvents(t *testing.T, w *world) <-chan *river.Event {
	t.Helper()
	events, unsubscribe := quietFleet(t, w).Subscribe(river.EventKindJobCompleted, river.EventKindJobFailed, river.EventKindJobSnoozed)
	t.Cleanup(unsubscribe)
	return events
}

// awaitErasure is the outcome of the next run of a usage erasure job.
func awaitErasure(t *testing.T, events <-chan *river.Event) river.EventKind {
	t.Helper()
	deadline := time.NewTimer(60 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case event := <-events:
			if event != nil && event.Job.Kind == usageerasure.Kind {
				return event.Kind
			}
		case <-deadline.C:
			t.Fatal("no usage erasure ran")
		}
	}
}

// failingConn is the world's ClickHouse failing, once armed, the next
// statement that names fail.
type failingConn struct {
	driver.Conn
	fail atomic.Pointer[string]
}

func (c *failingConn) Exec(ctx context.Context, query string, args ...any) error {
	if fail := c.fail.Load(); fail != nil && strings.Contains(query, *fail) && c.fail.CompareAndSwap(fail, nil) {
		return errStoreDown
	}
	return c.Conn.Exec(ctx, query, args...)
}

func TestUsageRecovery(t *testing.T) {
	t.Run("OR-J24-S61/a-lot-lapsing-mid-month-funds-exactly-the-usage-before-its-lapse", func(t *testing.T) {
		lapsing := func(t *testing.T, w *world, customer billing.CustomerID, amount int64) (billing.CreditGrantID, time.Time) {
			t.Helper()
			lapse := w.clock.Now().UTC().Add(time.Hour)
			grants, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: "USD", Amount: amount,
				Source: "critical", SourceID: "lapsing", ExpiresAt: &lapse}})
			require.NoError(t, err)
			return grants[0].ID, lapse
		}
		expired := func(t *testing.T, w *world, lot billing.CreditGrantID) billing.CreditGrant {
			t.Helper()
			eventually(t, func() bool { return lotExpired(t, w.alpha, lot) > 0 }, 15*time.Second, 50*time.Millisecond, "the watch expires the lot")
			grant, err := invoke[*billing.CreditGrant](t.Context(), w.alpha, "GetCreditGrant", lot)
			require.NoError(t, err)
			return *grant
		}
		t.Run("usage-after-the-lapse-holds-back-nothing", func(t *testing.T) {
			w := newWorld(t, earlyInMonth, calendarMonths)
			usageMeter(t, w.alpha, 1)
			customer := billing.CustomerID(uuid.New())
			lot, lapse := lapsing(t, w, customer, 100)
			stream := newStream()
			settleUsage(t, w.alpha, stream, numbered(1, usageInput(customer, "before", 70))...)
			w.clock.advanceTo(lapse.Add(10 * time.Minute))
			settleUsage(t, w.alpha, stream, numbered(2, usageInput(customer, "after", 50))...)
			fleet := quietFleet(t, w)
			require.False(t, runPass(t, fleet))
			grant := expired(t, w, lot)
			require.EqualValues(t, 70, grant.SpentAmount, "the lot funds all the usage before its lapse")
			require.EqualValues(t, 30, grant.ExpiredAmount)
			require.Zero(t, owed(t, w.alpha, customer), "the usage after the lapse waits for the period's end")
			nextMonth(w)
			require.False(t, runPass(t, fleet))
			require.EqualValues(t, 50, owed(t, w.alpha, customer), "only the usage after the lapse is owed")
			invoices := periodUsageInvoices(t, w.alpha, customer)
			require.Len(t, invoices, 1, "the lapse and the period's end bill one invoice")
			require.Equal(t, [3]any{int64(120), billing.InvoiceOpen, int64(50)}, [3]any{invoices[0].Total, invoices[0].Status, invoices[0].Usage.AmountDue})
		})
		t.Run("a-running-charge-posted-at-the-lapse-draws-it-too", func(t *testing.T) {
			w := newWorld(t, earlyInMonth)
			usageMeter(t, w.alpha, 1)
			customer := billing.CustomerID(uuid.New())
			lot, lapse := lapsing(t, w, customer, 100)
			_, err := w.alpha.Charges().Start(t.Context(), billing.StartRunningChargeParams{Reference: "lapsing", CustomerID: customer, Currency: "USD", RatePerHour: 30})
			require.NoError(t, err)
			stream := newStream()
			settleUsage(t, w.alpha, stream, numbered(1, usageInput(customer, "before", 50))...)
			w.clock.advanceTo(lapse.Add(10 * time.Minute))
			settleUsage(t, w.alpha, stream, numbered(2, usageInput(customer, "after", 40))...)
			fleet := quietFleet(t, w)
			require.False(t, runPass(t, fleet))
			grant := expired(t, w, lot)
			require.EqualValues(t, 80, grant.SpentAmount, "50 of usage and 30 accrued before the lapse")
			require.EqualValues(t, 20, grant.ExpiredAmount)
		})
	})

	t.Run("OR-J24-S85/usage-reported-after-a-lapse-is-split-at-it-and-only-what-came-before-draws-the-lot", func(t *testing.T) {
		// The posting before the lapse takes what occurred before it from
		// history's quarter hours and the raw events of the last.
		w := newWorld(t, earlyInMonth, calendarMonths)
		usageMeter(t, w.alpha, 1)
		customer := billing.CustomerID(uuid.New())
		lapse := w.clock.Now().UTC().Add(time.Hour).Truncate(time.Second)
		grants, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: "USD", Amount: 100,
			Source: "critical", SourceID: "lapsing", ExpiresAt: &lapse}})
		require.NoError(t, err)
		// One sync after the lapse, before any look expired the lot, carries
		// usage from either side of it.
		w.clock.advanceTo(lapse.Add(30 * time.Minute))
		before := usageInput(customer, "before", 60)
		before.OccurredAt = lapse.Add(-30 * time.Minute)
		after := usageInput(customer, "after", 25)
		after.OccurredAt = lapse.Add(10 * time.Minute)
		settleUsage(t, w.alpha, newStream(), numbered(1, before, after)...)
		fleet := quietFleet(t, w)
		require.False(t, runPass(t, fleet))
		eventually(t, func() bool { return lotExpired(t, w.alpha, grants[0].ID) > 0 }, 15*time.Second, 50*time.Millisecond, "the watch expires the lot")
		grant, err := invoke[*billing.CreditGrant](t.Context(), w.alpha, "GetCreditGrant", grants[0].ID)
		require.NoError(t, err)
		require.EqualValues(t, 60, grant.SpentAmount, "the posting before the lapse took only the usage before it")
		require.EqualValues(t, 40, grant.ExpiredAmount)
		nextMonth(w)
		require.False(t, runPass(t, fleet))
		require.EqualValues(t, 25, owed(t, w.alpha, customer), "the usage after the lapse is owed")
	})

	t.Run("OR-J24-S65/a-merchants-configuration-first-read-inside-credit-expiry-loads", func(t *testing.T) {
		w := newWorld(t, earlyInMonth)
		usageMeter(t, w.alpha, 1)
		customer := billing.CustomerID(uuid.New())
		lapse := w.clock.Now().UTC().Add(time.Hour)
		grants, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: "USD", Amount: 100,
			Source: "critical", SourceID: "lapsing", ExpiresAt: &lapse}})
		require.NoError(t, err)
		settleUsage(t, w.alpha, newStream(), numbered(1, usageInput(customer, "before", 30))...)
		w.clock.advanceTo(lapse.Add(10 * time.Minute))
		fleet := quietFleet(t, w)
		// The process forgets the merchant's configuration, as one that has
		// not read it since it started: the look reads it first, inside its
		// transaction, and the load runs on its own.
		embedded.Graph(w.engine).Runtime.MerchantConfig.Forget(w.alpha.MerchantID())
		require.False(t, runPass(t, fleet), "every look of the pass succeeds")
		grant, err := invoke[*billing.CreditGrant](t.Context(), w.alpha, "GetCreditGrant", grants[0].ID)
		require.NoError(t, err)
		require.EqualValues(t, 30, grant.SpentAmount, "the lot funds the usage before its lapse")
		require.EqualValues(t, 70, grant.ExpiredAmount, "the look expired the rest")
	})

	t.Run("OR-J24-S62/a-store-total-below-what-posted-posts-and-credits-nothing-until-it-passes-it", func(t *testing.T) {
		w := newWorld(t, calendarMonthsAtMonthEnd)
		usageMeter(t, w.alpha, 100)
		customer, _ := fundedCustomer(t, w)
		stream := newStream()
		day := w.clock.Now().UTC()
		settleUsage(t, w.alpha, stream, numbered(1, usageInput(customer, "posted", 3))...)
		fleet := startFleet(t, w)
		nextDay(w)
		postDays(t, fleet)
		balance(t, w.alpha, customer, 700, 0, 700)
		// Fixture: the store is restored from a backup older than that usage.
		for _, table := range []string{"usage_events", "usage_periods", "limit_usage", "usage_history"} {
			require.NoError(t, w.deps.ClickHouse.Exec(t.Context(), "ALTER TABLE `"+w.schema+"`."+table+" DELETE WHERE merchant_id = toUUID(?) SETTINGS mutations_sync = 2",
				w.alpha.MerchantID().String()))
		}
		// Usage of the same day reported after the restore leaves the
		// period's total below what posted: nothing is pending, nothing
		// posts, nothing is credited back.
		after := usageInput(customer, "after-the-restore", 2)
		after.OccurredAt = day.Add(time.Minute)
		settleUsage(t, w.alpha, stream, numbered(2, after)...)
		balance(t, w.alpha, customer, 700, 0, 700)
		nextMonth(w)
		postDays(t, fleet)
		balance(t, w.alpha, customer, 700, 0, 700)
		require.Len(t, usageDeductions(t, w.alpha, customer), 1)
		// The posting raises it: the period's store total is below what posted.
		behind := incidentsOf(t, w.alpha, incidents.UsageStoreBehind, customer.String()+":USD:", "")
		require.Len(t, behind, 1)
		require.Equal(t, string(incidents.High), behind[0].Severity)
		lines, ok := behind[0].Evidence["lines"].([]any)
		require.True(t, ok)
		require.Len(t, lines, 1)
		require.EqualValues(t, 2, lines[0].(map[string]any)["quantity"])
		require.EqualValues(t, 3, lines[0].(map[string]any)["posted_quantity"])
		// Once the total passes what posted, the rest is pending and posts.
		more := usageInput(customer, "past-what-posted", 2)
		more.OccurredAt = day.Add(2 * time.Minute)
		settleUsage(t, w.alpha, stream, numbered(3, more)...)
		balance(t, w.alpha, customer, 600, 100, 700)
		nextMonth(w)
		postDays(t, fleet)
		balance(t, w.alpha, customer, 600, 0, 600)
		deductions := usageDeductions(t, w.alpha, customer)
		require.Len(t, deductions, 2)
		require.EqualValues(t, -100, deductions[0].Amount, "4 of the period less the 3 posted")
		require.True(t, incidentClosed(t, w.alpha, behind[0].ID), "the store caught up")
	})

	t.Run("OR-J24-S63/an-erasure-run-again-after-stopping-part-way-clears-the-events-and-leaves-history-alone", func(t *testing.T) {
		var conn *failingConn
		a := newAuthorityWorld(t, func(w *world) {
			w.deps.UserInfo = nil
			conn = &failingConn{Conn: w.deps.ClickHouse}
			w.deps.ClickHouse = conn
		})
		usageMeter(t, a.alpha, 100)
		customer := keptCustomer(t, a, "erased")
		fund(t, a.alpha, customer, "erased-funds", 1000)
		settleUsage(t, a.alpha, newStream(), numbered(1, usageInput(customer, "first", 2), usageInput(customer, "second", 3))...)
		w := a.world

		// The erasure's job stops at the events' update; River runs it again.
		history := func() [2]uint64 {
			return [2]uint64{storeCount(t, w, "SELECT toUInt64(sum(requests)) FROM {db}.usage_history WHERE merchant_id = {m} AND meter = ''"),
				storeCount(t, w, "SELECT toUInt64(sum(quantity)) FROM {db}.usage_history WHERE merchant_id = {m}")}
		}
		before := history()
		events := erasureEvents(t, w)
		stop := ".usage_events UPDATE"
		conn.fail.Store(&stop)
		require.NoError(t, a.alphaRemote.Customers().Delete(t.Context(), customer))
		require.Equal(t, river.EventKindJobSnoozed, awaitErasure(t, events), "the first run stops part way")
		store := embedded.Graph(w.engine).Runtime.DB.EventStore()
		eventually(t, func() bool { return store.Availability() == nil }, 15*time.Second, 20*time.Millisecond, "event store probe clears transient unavailability")
		w.clock.Advance(time.Minute)
		require.Equal(t, river.EventKindJobCompleted, awaitErasure(t, events), "the next finishes")

		require.Zero(t, storeCount(t, w, "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = {m} AND (invoker != '' OR metadata != '')"))
		require.Equal(t, before, history(), "history names no invoker: erasure leaves it as it was")
		require.EqualValues(t, [2]uint64{2, 5}, before, "each event once, quantities once")
		balance(t, a.alpha, customer, 500, 500, 1000)
	})

	t.Run("OR-J24-S72/a-resend-after-a-lost-reply-adds-nothing-to-pending", func(t *testing.T) {
		w := newWorld(t, earlyInMonth)
		usageMeter(t, w.alpha, 100)
		customer, _ := fundedCustomer(t, w)
		stream := newStream()
		items := numbered(1, usageInput(customer, "a", 1), usageInput(customer, "b", 2))
		settleUsage(t, w.alpha, stream, items...)
		balance(t, w.alpha, customer, 700, 300, 1000)

		// The reply was lost: the gate resends, and the stream's receipts answer.
		out := settleUsage(t, w.alpha, stream, items...)
		require.EqualValues(t, 2, out.Usage.ThroughN)
		require.EqualValues(t, 2, storeCount(t, w, "SELECT count() FROM {db}.usage_events WHERE merchant_id = {m}"), "the resend inserts nothing")
		balance(t, w.alpha, customer, 700, 300, 1000)

		// Resent with the next item, only the next settles.
		settleUsage(t, w.alpha, stream, append(items, numbered(3, usageInput(customer, "c", 1))...)...)
		balance(t, w.alpha, customer, 600, 400, 1000)
	})

	t.Run("OR-J24-S73/a-sync-that-failed-before-its-commit-inserted-nothing-and-the-resend-adds-it-once", func(t *testing.T) {
		w := newWorld(t, calendarMonthsAtMonthEnd)
		// The first 100 units at 2, the rest at 1.
		pricedMeter(t, w.alpha, tiers(catalog.TierModeGraduated, 2, 1, 100))
		customer, _ := fundedCustomer(t, w)
		stream := newStream()
		items := unitItems(customer, 1, usagestreams.UsageChunkItems+1)
		failAfterFirstChunk(t, stream)
		_, err := invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{StreamID: stream, Usage: items})
		require.Error(t, err)
		require.Zero(t, storeCount(t, w, "SELECT count() FROM {db}.usage_events WHERE merchant_id = {m}"), "the store takes nothing a sync did not commit")
		balance(t, w.alpha, customer, 1000, 0, 1000)

		// The resend settles all of it: each item's price is pending once,
		// priced from the period's start, as if the failed sync never ran, and
		// the store counts each once.
		out := settleUsage(t, w.alpha, stream, items...)
		require.EqualValues(t, usagestreams.UsageChunkItems+1, out.Usage.ThroughN)
		require.EqualValues(t, usagestreams.UsageChunkItems+1, storeCount(t, w, "SELECT count() FROM {db}.usage_events WHERE merchant_id = {m}"))
		require.EqualValues(t, usagestreams.UsageChunkItems+1, storeCount(t, w, "SELECT toUInt64(sum(requests)) FROM {db}.usage_history WHERE merchant_id = {m} AND meter = ''"))
		require.EqualValues(t, usagestreams.UsageChunkItems+1, storeCount(t, w, "SELECT toUInt64(sum(requests)) FROM {db}.usage_periods WHERE merchant_id = {m} AND meter = ''"))
		require.EqualValues(t, usagestreams.UsageChunkItems+1, storeCount(t, w, "SELECT toUInt64(sum(quantity)) FROM {db}.usage_periods WHERE merchant_id = {m} AND meter = 'compute'"))
		balance(t, w.alpha, customer, 649, 351, 1000)
		fleet := startFleet(t, w)
		nextDay(w)
		postDays(t, fleet)
		balance(t, w.alpha, customer, 649, 0, 649)
	})

	t.Run("OR-J24-S74/a-posting-before-the-resend-leaves-unsettled-usage-to-it", func(t *testing.T) {
		w := newWorld(t, calendarMonthsAtMonthEnd)
		usageMeter(t, w.alpha, 1)
		customer, _ := fundedCustomer(t, w)
		stream := newStream()
		settleUsage(t, w.alpha, stream, numbered(1, usageInput(customer, "settled", 10))...)
		items := unitItems(customer, 2, usagestreams.UsageChunkItems+1)
		failAfterFirstChunk(t, stream)
		_, err := invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{StreamID: stream, Usage: items})
		require.Error(t, err)
		balance(t, w.alpha, customer, 990, 10, 1000)
		require.EqualValues(t, 1, storeCount(t, w, "SELECT count() FROM {db}.usage_events WHERE merchant_id = {m}"), "the failed sync inserted nothing")

		// The period's end posting takes what settled and leaves what the
		// failed sync did not settle.
		fleet := startFleet(t, w)
		nextDay(w)
		postDays(t, fleet)
		balance(t, w.alpha, customer, 990, 0, 990)

		// The resend settles it: pending once, then posted once, at its own
		// period's end, and each table of the store counts it once.
		settleUsage(t, w.alpha, stream, items...)
		balance(t, w.alpha, customer, 739, 251, 990)
		for _, q := range []string{"SELECT count() FROM {db}.usage_events WHERE merchant_id = {m}",
			"SELECT toUInt64(sum(requests)) FROM {db}.usage_history WHERE merchant_id = {m} AND meter = ''",
			"SELECT toUInt64(sum(requests)) FROM {db}.usage_periods WHERE merchant_id = {m} AND meter = ''"} {
			require.EqualValues(t, usagestreams.UsageChunkItems+2, storeCount(t, w, q), q)
		}
		nextMonth(w)
		postDays(t, fleet)
		balance(t, w.alpha, customer, 739, 0, 739)
	})

	t.Run("OR-J24-S87/a-failed-items-grace-counts-each-failure-once", func(t *testing.T) {
		w := newWorld(t, meteredPolicy)
		usageMeter(t, w.alpha, 1)
		customer, _ := fundedCustomer(t, w)
		failed := func(id string, amount int64) billing.UsageItem {
			v := usageInput(customer, id, 0)
			v.Outcome, v.Amount = billing.UsageFailed, ptr(amount)
			return v
		}
		// After the customer, these fill a chunk and start the next.
		others := make([]billing.UsageItem, usagestreams.UsageChunkCustomers)
		for i := range others {
			others[i] = usageInput(billing.CustomerID(uuid.New()), fmt.Sprintf("other-%d", i), 1)
		}

		// A sync fails after the chunk that took a failure of 80; its resend
		// reads no copy of it: all of it is within the 100 of grace.
		stream := newStream()
		items := numbered(1, append([]billing.UsageItem{failed("first", 80)}, others...)...)
		failAfterFirstChunk(t, stream)
		_, err := invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{StreamID: stream, Usage: items})
		require.Error(t, err)
		settleUsage(t, w.alpha, stream, items...)
		balance(t, w.alpha, customer, 1000, 0, 1000)

		// One sync's failures in two chunks: the second chunk's grace counts
		// the first's. 80 and 15 leave 5, so the last 15 is charged 10.
		items = numbered(1, append(append([]billing.UsageItem{failed("second", 15)}, others...), failed("third", 15))...)
		settleUsage(t, w.alpha, newStream(), items...)
		balance(t, w.alpha, customer, 990, 0, 990)
	})

	t.Run("OR-J24-S75/a-resend-older-than-the-kept-receipts-settles-nothing-again", func(t *testing.T) {
		w := newWorld(t, earlyInMonth)
		usageMeter(t, w.alpha, 1)
		customer, _ := fundedCustomer(t, w)
		stream := newStream()
		first := numbered(1, usageInput(customer, "first", 1))
		settleUsage(t, w.alpha, stream, first...)
		// One settlement per sync until the stream no longer keeps the first's
		// receipt.
		table := pgx.Identifier{w.schema, "usage_streams"}.Sanitize()
		n := int64(1)
		for kept := int64(1); kept == 1; {
			n++
			settleUsage(t, w.alpha, stream, numbered(n, usageInput(customer, fmt.Sprintf("item-%d", n), 1))...)
			require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT min((r->>'from_n')::bigint) FROM "+table+", jsonb_array_elements(receipts) r WHERE merchant_id = $1 AND id = $2",
				w.alpha.MerchantID().UUID(), stream.UUID()).Scan(&kept))
			require.Less(t, n, int64(1000), "the stream keeps a bounded number of receipts")
		}
		balance(t, w.alpha, customer, 1000-n, n, 1000)

		// Its settled number still covers it: nothing settles again.
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: stream, Usage: first})
		require.Equal(t, n, out.Usage.ThroughN)
		require.Empty(t, out.Usage.Refused)
		require.EqualValues(t, n, storeCount(t, w, "SELECT count() FROM {db}.usage_events WHERE merchant_id = {m}"))
		balance(t, w.alpha, customer, 1000-n, n, 1000)
	})
}

// unitItems are count one-unit reports for a customer, numbered from first.
func unitItems(customer billing.CustomerID, first int64, count int) []billing.UsageItem {
	items := make([]billing.UsageItem, count)
	for i := range items {
		items[i] = usageInput(customer, fmt.Sprintf("unit-%d", first+int64(i)), 1)
	}
	return numbered(first, items...)
}

// failAfterCommit stops the stream's next sync once it committed, before its
// insert, as a crash there would.
func failAfterCommit(t *testing.T, stream billing.UsageStreamID) {
	t.Helper()
	var failed atomic.Bool
	t.Cleanup(failpoint.Set(func(_ context.Context, site failpoint.Site) error {
		if site.Point == failpoint.Committed && site.Kind == usagestreams.FailpointKind && site.Operation == stream.UUID() && failed.CompareAndSwap(false, true) {
			return errors.New("the sync stops between its commit and its insert")
		}
		return nil
	}))
}

// failAfterFirstChunk fails the stream's next sync once its transaction holds
// its first chunk's settlement: the sync rolls back.
func failAfterFirstChunk(t *testing.T, stream billing.UsageStreamID) {
	t.Helper()
	var failed atomic.Bool
	t.Cleanup(failpoint.Set(func(_ context.Context, site failpoint.Site) error {
		if site.Point == failpoint.AfterChunk && site.Kind == usagestreams.FailpointKind && site.Operation == stream.UUID() && failed.CompareAndSwap(false, true) {
			return errors.New("the sync fails after its first chunk")
		}
		return nil
	}))
}
