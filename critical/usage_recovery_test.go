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
	t.Run("OR-J24-S61/a-grant-lapsing-mid-month-funds-exactly-the-usage-before-its-lapse", func(t *testing.T) {
		lapsing := func(t *testing.T, w *world, customer billing.CustomerID, amount int64) (billing.WalletGrantID, time.Time) {
			t.Helper()
			lapse := w.clock.Now().UTC().Add(time.Hour)
			grants, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: amount,
				Source: "critical", SourceID: "lapsing", ExpiresAt: &lapse}})
			require.NoError(t, err)
			return grants[0].ID, lapse
		}
		expired := func(t *testing.T, w *world, grantID billing.WalletGrantID) billing.WalletGrant {
			t.Helper()
			eventually(t, func() bool { return grantExpired(t, w.alpha, grantID) > 0 }, 15*time.Second, 50*time.Millisecond, "the watch expires the grant")
			grant, err := invoke[*billing.WalletGrant](t.Context(), w.alpha, "GetWalletGrant", grantID)
			require.NoError(t, err)
			return *grant
		}
		t.Run("usage-after-the-lapse-holds-back-nothing", func(t *testing.T) {
			w := newWorld(t, earlyInMonth, calendarMonths)
			walletMeter(t, w.alpha, 1)
			customer := billing.CustomerID(uuid.New())
			grantID, lapse := lapsing(t, w, customer, 100)
			stream := newStream()
			settleUsage(t, w.alpha, stream, walletInput(customer, "before", 70))
			w.clock.advanceTo(lapse.Add(10 * time.Minute))
			settleUsage(t, w.alpha, stream, walletInput(customer, "after", 50))
			fleet := quietFleet(t, w)
			require.False(t, runPass(t, fleet))
			grant := expired(t, w, grantID)
			require.EqualValues(t, 70, grant.SpentAmount, "the grant funds all the usage before its lapse")
			require.EqualValues(t, 30, grant.ExpiredAmount)
			nextMonth(w)
			require.False(t, runPass(t, fleet))
			invoices := periodUsageInvoices(t, w.alpha, customer)
			require.Len(t, invoices, 1, "the lapse and the period's end bill one invoice")
			var forgiven int64
			for _, l := range meteredLines(t, invoices[0]) {
				forgiven += l.forgiven
			}
			require.EqualValues(t, 50, forgiven, "only the usage after the lapse is forgiven, nothing owed in a unit")
			require.Zero(t, invoices[0].Usage.AmountDue)
		})
		t.Run("a-running-charge-posted-at-the-lapse-draws-it-too", func(t *testing.T) {
			w := newWorld(t, earlyInMonth)
			walletMeter(t, w.alpha, 1)
			customer := billing.CustomerID(uuid.New())
			grantID, lapse := lapsing(t, w, customer, 100)
			_, err := w.alpha.Charges().Start(t.Context(), billing.StartRunningChargeParams{Reference: "lapsing", CustomerID: customer, Currency: walletUnit, RatePerHour: 30})
			require.NoError(t, err)
			stream := newStream()
			settleUsage(t, w.alpha, stream, walletInput(customer, "before", 50))
			w.clock.advanceTo(lapse.Add(10 * time.Minute))
			settleUsage(t, w.alpha, stream, walletInput(customer, "after", 40))
			fleet := quietFleet(t, w)
			require.False(t, runPass(t, fleet))
			grant := expired(t, w, grantID)
			require.EqualValues(t, 80, grant.SpentAmount, "50 of usage and 30 accrued before the lapse")
			require.EqualValues(t, 20, grant.ExpiredAmount)
		})
	})

	t.Run("OR-J24-S85/usage-reported-after-a-lapse-is-split-at-it-and-only-what-came-before-draws-the-grant", func(t *testing.T) {
		// The posting before the lapse takes what occurred before it from
		// history's quarter hours and the raw events of the last.
		w := newWorld(t, earlyInMonth, calendarMonths)
		walletMeter(t, w.alpha, 1)
		customer := billing.CustomerID(uuid.New())
		lapse := w.clock.Now().UTC().Add(time.Hour).Truncate(time.Second)
		grants, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: 100,
			Source: "critical", SourceID: "lapsing", ExpiresAt: &lapse}})
		require.NoError(t, err)
		// One sync after the lapse, before any look expired the grant, carries
		// usage from either side of it.
		w.clock.advanceTo(lapse.Add(30 * time.Minute))
		before := walletInput(customer, "before", 60)
		before.Timestamp = lapse.Add(-30 * time.Minute)
		after := walletInput(customer, "after", 25)
		after.Timestamp = lapse.Add(10 * time.Minute)
		settleUsage(t, w.alpha, newStream(), before, after)
		fleet := quietFleet(t, w)
		require.False(t, runPass(t, fleet))
		eventually(t, func() bool { return grantExpired(t, w.alpha, grants[0].ID) > 0 }, 15*time.Second, 50*time.Millisecond, "the watch expires the grant")
		grant, err := invoke[*billing.WalletGrant](t.Context(), w.alpha, "GetWalletGrant", grants[0].ID)
		require.NoError(t, err)
		require.EqualValues(t, 60, grant.SpentAmount, "the posting before the lapse took only the usage before it")
		require.EqualValues(t, 40, grant.ExpiredAmount)
		nextMonth(w)
		require.False(t, runPass(t, fleet))
		var forgiven int64
		for _, invoice := range periodUsageInvoices(t, w.alpha, customer) {
			for _, l := range meteredLines(t, invoice) {
				forgiven += l.forgiven
			}
		}
		require.EqualValues(t, 25, forgiven, "the usage after the lapse is forgiven, never owed in a unit")
	})

	t.Run("OR-J24-S65/a-merchants-configuration-first-read-inside-credit-expiry-loads", func(t *testing.T) {
		w := newWorld(t, earlyInMonth)
		walletMeter(t, w.alpha, 1)
		customer := billing.CustomerID(uuid.New())
		lapse := w.clock.Now().UTC().Add(time.Hour)
		grants, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: 100,
			Source: "critical", SourceID: "lapsing", ExpiresAt: &lapse}})
		require.NoError(t, err)
		settleUsage(t, w.alpha, newStream(), walletInput(customer, "before", 30))
		w.clock.advanceTo(lapse.Add(10 * time.Minute))
		fleet := quietFleet(t, w)
		// The process forgets the merchant's configuration, as one that has
		// not read it since it started: the look reads it first, inside its
		// transaction, and the load runs on its own.
		embedded.Graph(w.engine).Runtime.MerchantConfig.Forget(w.alpha.MerchantID())
		require.False(t, runPass(t, fleet), "every look of the pass succeeds")
		grant, err := invoke[*billing.WalletGrant](t.Context(), w.alpha, "GetWalletGrant", grants[0].ID)
		require.NoError(t, err)
		require.EqualValues(t, 30, grant.SpentAmount, "the grant funds the usage before its lapse")
		require.EqualValues(t, 70, grant.ExpiredAmount, "the look expired the rest")
	})

	t.Run("OR-J24-S62/a-store-total-below-what-posted-posts-and-credits-nothing-until-it-passes-it", func(t *testing.T) {
		w := newWorld(t, calendarMonthsAtMonthEnd)
		walletMeter(t, w.alpha, 100)
		customer, _ := fundedCustomer(t, w)
		stream := newStream()
		day := w.clock.Now().UTC()
		settleUsage(t, w.alpha, stream, walletInput(customer, "posted", 3))
		fleet := startFleet(t, w)
		nextDay(w)
		postDays(t, fleet)
		walletBalance(t, w.alpha, customer, 700, 0, 700)
		// Fixture: the store is restored from a backup older than that usage.
		for _, table := range []string{"usage_events", "usage_periods", "limit_usage", "usage_history"} {
			require.NoError(t, w.deps.ClickHouse.Exec(t.Context(), "ALTER TABLE `"+w.schema+"`."+table+" DELETE WHERE merchant_id = toUUID(?) SETTINGS mutations_sync = 2",
				w.alpha.MerchantID().String()))
		}
		// Usage of the same day reported after the restore leaves the
		// period's total below what posted: nothing is pending, nothing
		// posts, nothing is credited back.
		after := walletInput(customer, "after-the-restore", 2)
		after.Timestamp = day.Add(time.Minute)
		settleUsage(t, w.alpha, stream, after)
		walletBalance(t, w.alpha, customer, 700, 0, 700)
		nextMonth(w)
		postDays(t, fleet)
		walletBalance(t, w.alpha, customer, 700, 0, 700)
		require.Len(t, usageDeductions(t, w.alpha, customer), 1)
		// The posting raises it: the period's store total is below what posted.
		behind := incidentsOf(t, w.alpha, incidents.UsageStoreBehind, customer.String()+":"+walletUnit+":", "")
		require.Len(t, behind, 1)
		require.Equal(t, string(incidents.High), behind[0].Severity)
		lines, ok := behind[0].Evidence["lines"].([]any)
		require.True(t, ok)
		require.Len(t, lines, 1)
		require.EqualValues(t, 2*catalog.Unit, lines[0].(map[string]any)["quantity"])
		require.EqualValues(t, 3*catalog.Unit, lines[0].(map[string]any)["posted_quantity"])
		// Once the total passes what posted, the rest is pending and posts.
		more := walletInput(customer, "past-what-posted", 2)
		more.Timestamp = day.Add(2 * time.Minute)
		settleUsage(t, w.alpha, stream, more)
		walletBalance(t, w.alpha, customer, 600, 100, 700)
		nextMonth(w)
		postDays(t, fleet)
		walletBalance(t, w.alpha, customer, 600, 0, 600)
		deductions := usageDeductions(t, w.alpha, customer)
		require.Len(t, deductions, 2)
		require.EqualValues(t, -100, deductions[0].Amount, "4 of the period less the 3 posted")
		require.True(t, incidentClosed(t, w.alpha, behind[0].ID), "the store caught up")
	})

	t.Run("OR-J24-S63/an-erasure-run-again-after-stopping-part-way-clears-the-events-and-leaves-history-alone", func(t *testing.T) {
		var conn *failingConn
		a := newAuthorityWorld(t, func(w *world) {
			w.deps.UserInfo, w.deps.Contacts = nil, nil
			conn = &failingConn{Conn: w.deps.ClickHouse}
			w.deps.ClickHouse = conn
		})
		walletMeter(t, a.alpha, 100)
		customer := keptCustomer(t, a, "erased")
		fund(t, a.alpha, customer, "erased-funds", 1000)
		settleUsage(t, a.alpha, newStream(), walletInput(customer, "first", 2), walletInput(customer, "second", 3))
		w := a.world

		// The erasure's job stops at the events' update; River runs it again.
		history := func() [2]int64 {
			read := readUsage(t, w, w.alpha.MerchantID())
			return [2]int64{read.Requests, read.Quantity}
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

		require.Zero(t, storeCount(t, w, "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = {m} AND (invoker != '' OR properties != '')"))
		require.Equal(t, before, history(), "history names no invoker: erasure leaves it as it was")
		require.Equal(t, [2]int64{2, 5 * catalog.Unit}, before, "each event once, quantities once, in micro-units")
		walletBalance(t, a.alpha, customer, 500, 500, 1000)
	})

	t.Run("OR-J24-S72/a-resend-after-a-lost-reply-adds-nothing-to-pending", func(t *testing.T) {
		w := newWorld(t, earlyInMonth)
		walletMeter(t, w.alpha, 100)
		customer, _ := fundedCustomer(t, w)
		stream := newStream()
		items := []billing.UsageEvent{walletInput(customer, "a", 1), walletInput(customer, "b", 2)}
		settleUsage(t, w.alpha, stream, items...)
		walletBalance(t, w.alpha, customer, 700, 300, 1000)

		// The reply was lost: the gate resends, marked so, and the stored
		// copies answer.
		resendUsage(t, w.alpha, stream, items...)
		require.EqualValues(t, 2, storeCount(t, w, "SELECT count() FROM {db}.usage_events WHERE merchant_id = {m}"), "the resend inserts nothing")
		walletBalance(t, w.alpha, customer, 700, 300, 1000)

		// Resent with the next event, only the next is taken.
		resendUsage(t, w.alpha, stream, append(items, walletInput(customer, "c", 1))...)
		walletBalance(t, w.alpha, customer, 600, 400, 1000)
	})

	t.Run("OR-J24-S73/a-sync-that-failed-before-its-commit-inserted-nothing-and-the-resend-adds-it-once", func(t *testing.T) {
		var conn *refusingInserts
		w := newWorld(t, calendarMonthsAtMonthEnd, refusable(&conn))
		// The first 100 units at 2, the rest at 1: 251 units cost 351.
		walletPricedMeter(t, w.alpha, tiers(catalog.TierModeGraduated, 2, 1, 100))
		customer, _ := fundedCustomer(t, w)
		stream := newStream()
		items := walletItems(customer, 1, 251)
		// The store refuses the sync's insert, its last step: the sync rolls
		// back and answers 503.
		conn.refuse.Store(1)
		_, err := invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{StreamID: stream, Events: items})
		requireUnavailable(t, err)
		storeAnswers(t, w)
		require.Zero(t, storeCount(t, w, "SELECT count() FROM {db}.usage_events WHERE merchant_id = {m}"), "the store took nothing")
		walletBalance(t, w.alpha, customer, 1000, 0, 1000)

		// The resend settles all of it at once: each item's price is pending
		// once, priced from the period's start, as if the failed sync never
		// ran, and the store counts each once.
		resendUsage(t, w.alpha, stream, items...)
		require.EqualValues(t, 251, storeCount(t, w, "SELECT count() FROM {db}.usage_events WHERE merchant_id = {m}"))
		require.Equal(t, billedUsage{Requests: 251, Quantity: 251 * catalog.Unit, PeriodQuantity: 251 * catalog.Unit}, readUsage(t, w, w.alpha.MerchantID()))
		walletBalance(t, w.alpha, customer, 649, 351, 1000)
		fleet := startFleet(t, w)
		nextDay(w)
		postDays(t, fleet)
		walletBalance(t, w.alpha, customer, 649, 0, 649)
	})

	t.Run("OR-J24-S74/a-posting-before-the-resend-leaves-unsettled-usage-to-it", func(t *testing.T) {
		var conn *refusingInserts
		w := newWorld(t, calendarMonthsAtMonthEnd, refusable(&conn))
		walletMeter(t, w.alpha, 1)
		customer, _ := fundedCustomer(t, w)
		stream := newStream()
		settleUsage(t, w.alpha, stream, walletInput(customer, "settled", 10))
		items := walletItems(customer, 2, 251)
		conn.refuse.Store(1)
		_, err := invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{StreamID: stream, Events: items})
		requireUnavailable(t, err)
		storeAnswers(t, w)
		walletBalance(t, w.alpha, customer, 990, 10, 1000)
		require.EqualValues(t, 1, storeCount(t, w, "SELECT count() FROM {db}.usage_events WHERE merchant_id = {m}"), "the failed sync inserted nothing")

		// The period's end posting takes what settled and leaves what the
		// failed sync did not settle.
		fleet := startFleet(t, w)
		nextDay(w)
		postDays(t, fleet)
		walletBalance(t, w.alpha, customer, 990, 0, 990)

		// The resend settles it: pending once, then posted once, at its own
		// period's end, and the store counts it once.
		resendUsage(t, w.alpha, stream, items...)
		walletBalance(t, w.alpha, customer, 739, 251, 990)
		require.EqualValues(t, 252, storeCount(t, w, "SELECT count() FROM {db}.usage_events WHERE merchant_id = {m}"))
		require.EqualValues(t, 252, readUsage(t, w, w.alpha.MerchantID()).Requests)
		nextMonth(w)
		postDays(t, fleet)
		walletBalance(t, w.alpha, customer, 739, 0, 739)
	})

	t.Run("OR-J24-S87/a-failed-items-grace-counts-each-failure-once", func(t *testing.T) {
		// Dollars, which the grace window counts in: what it charges is owed.
		w := newWorld(t, meteredPolicy)
		usageMeter(t, w.alpha, 1)
		customer := billing.CustomerID(uuid.New())
		failed := func(id string, amount int64) billing.UsageEvent {
			v := usageInput(customer, id, 0)
			v.Outcome, v.Amount = billing.UsageFailed, ptr(amount)
			return v
		}

		// A sync's commit fails after the store took its failure of 80. The
		// resend settles the same failure: the stored copy is that failure,
		// not an earlier one, so all of it is within the 100 of grace.
		stream := newStream()
		items := []billing.UsageEvent{failed("first", 80)}
		failAfterStore(t, stream)
		_, err := invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{StreamID: stream, Events: items})
		require.Error(t, err)
		resendUsage(t, w.alpha, stream, items...)
		require.Zero(t, owed(t, w.alpha, customer))

		// One sync's two failures share the window with the first: 80, 15
		// and 15 are 110, 10 past the 100 of grace.
		settleUsage(t, w.alpha, newStream(), failed("second", 15), failed("third", 15))
		dollars(t, w.alpha, customer, 10, 0)
	})
}

// unitItems are count one-unit events for a customer, named from first on.
func unitItems(customer billing.CustomerID, first int64, count int) []billing.UsageEvent {
	items := make([]billing.UsageEvent, count)
	for i := range items {
		items[i] = usageInput(customer, fmt.Sprintf("unit-%d", first+int64(i)), 1)
	}
	return items
}

// failAfterCommit stops the stream's next sync once it committed, before
// it answers, as a crash there would: its usage is stored and settled, and
// its answer is lost.
func failAfterCommit(t *testing.T, stream billing.UsageStreamID) {
	t.Helper()
	var failed atomic.Bool
	t.Cleanup(failpoint.Set(func(_ context.Context, site failpoint.Site) error {
		if site.Point == failpoint.Committed && site.Kind == usagestreams.FailpointKind && site.Operation == stream.UUID() && failed.CompareAndSwap(false, true) {
			return errors.New("the sync stops between its commit and its answer")
		}
		return nil
	}))
}

// failAfterStore fails the stream's next sync once the event store took its
// usage, before it commits: the sync rolls back and the store keeps the
// copies.
func failAfterStore(t *testing.T, stream billing.UsageStreamID) {
	t.Helper()
	var failed atomic.Bool
	t.Cleanup(failpoint.Set(func(_ context.Context, site failpoint.Site) error {
		if site.Point == failpoint.AfterStore && site.Kind == usagestreams.FailpointKind && site.Operation == stream.UUID() && failed.CompareAndSwap(false, true) {
			return errors.New("the sync fails after the store took its usage")
		}
		return nil
	}))
}
