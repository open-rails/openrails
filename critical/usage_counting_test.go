//go:build integration

package critical_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/usagedelivery"
)

// Usage is counted in the event store: intake stamps and locks no customer,
// pending usage and postings read the store's totals, and the delivery that
// has the store take usage checks the balances it moved.

// statementCounter counts the statements a pool runs.
type statementCounter struct{ n atomic.Int64 }

func (c *statementCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.n.Add(1)
	return ctx
}

func (c *statementCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestUsageCounting(t *testing.T) {
	t.Run("OR-J24-S105/a-sync-locks-no-customer-and-its-statements-do-not-grow-with-the-customers-it-carries", func(t *testing.T) {
		counter := &statementCounter{}
		w := newWorld(t, func(w *world) {
			pc := w.pool.Config().Copy()
			pc.ConnConfig.Tracer = counter
			traced, err := pgxpool.NewWithConfig(t.Context(), pc)
			require.NoError(t, err)
			t.Cleanup(traced.Close)
			w.deps.Postgres = traced
		})
		usageMeter(t, w.alpha, 100)
		customers := make([]billing.CustomerID, 100)
		warm := make([]billing.UsageItem, len(customers))
		for i := range customers {
			customers[i] = billing.CustomerID(uuid.New())
			warm[i] = usageInput(customers[i], "first-use", 1)
		}
		// Every customer's first usage makes its rows and queues its posting.
		settleUsage(t, w.alpha, newStream(), numbered(1, warm...)...)
		count := func(items []billing.UsageItem) int64 {
			t.Helper()
			before := counter.n.Load()
			settleUsage(t, w.alpha, newStream(), numbered(1, items...)...)
			return counter.n.Load() - before
		}
		one, many := make([]billing.UsageItem, len(customers)), make([]billing.UsageItem, len(customers))
		for i, c := range customers {
			one[i] = usageInput(customers[0], fmt.Sprintf("one-%d", i), 1)
			many[i] = usageInput(c, "many", 1)
		}
		require.Equal(t, count(one), count(many), "a hundred items of one customer and of a hundred run the same statements")

		// A posting or a spend holds the customer's lock: its usage settles
		// without waiting for it.
		tx, err := w.pool.Begin(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		_, err = tx.Exec(t.Context(), "SELECT 1 FROM "+pgx.Identifier{w.schema, "customers"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2 FOR NO KEY UPDATE",
			w.alpha.MerchantID().UUID(), customers[0].UUID())
		require.NoError(t, err)
		started := time.Now()
		settleUsage(t, w.alpha, newStream(), numbered(1, usageInput(customers[0], "while-locked", 1))...)
		require.Less(t, time.Since(started), time.Second, "intake takes no customer's lock")
		require.NoError(t, tx.Rollback(t.Context()))
	})

	t.Run("OR-J25-S302/a-balance-alert-is-recorded-within-ten-seconds-of-the-usage-that-crossed", func(t *testing.T) {
		w := newWorld(t, lowAt600)
		usageMeter(t, w.alpha, 100)
		customer, _ := fundForBalance(t, w, 1000, nil)
		settleUsage(t, w.alpha, newStream(), numbered(1, usageInput(customer, "above-the-line", 3))...)
		balance(t, w.alpha, customer, 700, 300, 1000)
		require.Zero(t, lowNotices(t, w, customer))
		// The store's total takes the available balance to the line.
		settleUsage(t, w.alpha, newStream(), numbered(1, usageInput(customer, "crossing", 1))...)
		eventually(t, func() bool { return lowNotices(t, w, customer) == 1 }, 10*time.Second, 50*time.Millisecond, "the crossing is told")
		checkLowActions(t, w, customer, 1)
		balance(t, w.alpha, customer, 600, 400, 1000)
	})

	t.Run("OR-J26-S84/a-collection-threshold-crossing-is-recorded-within-ten-seconds-of-the-usage-that-crossed", func(t *testing.T) {
		a, _, customer := usageBillingWorld(t, false)
		oneUsage(t, a.alpha, usageInput(customer, "under-the-threshold", 2))
		bill := usageDueAt(t, a.world, customer)
		require.NotNil(t, bill)
		require.True(t, bill.After(a.clock.Now()), "due at its bill date: %s", bill)
		// $30 of pending usage reaches the $30 credit line: the account is due
		// at once.
		oneUsage(t, a.alpha, usageInput(customer, "crossing", 1))
		now := a.clock.Now()
		eventually(t, func() bool {
			due := usageDueAt(t, a.world, customer)
			return due != nil && !due.After(now)
		}, 10*time.Second, 50*time.Millisecond, "the crossing pulls the account's check to now")
	})

	t.Run("OR-J24-S106/usage-dated-in-a-period-that-arrives-in-its-grace-hour-is-on-its-invoice", func(t *testing.T) {
		w := newWorld(t, calendarMonthsAtMonthEnd)
		usageMeter(t, w.alpha, 100)
		customer, _ := fundedCustomer(t, w)
		day := w.clock.Now().UTC()
		settleUsage(t, w.alpha, newStream(), numbered(1, usageInput(customer, "on-time", 2))...)
		fleet := startFleet(t, w)
		_, end := monthOf(day)
		// Half an hour after the period's end its invoice is still a draft.
		w.clock.advanceTo(end.Add(30 * time.Minute))
		postDays(t, fleet)
		require.Empty(t, usageDeductions(t, w.alpha, customer), "the period waits out its grace")
		late := usageInput(customer, "in-the-grace", 1)
		late.OccurredAt = end.Add(-time.Minute)
		settleUsage(t, w.alpha, newStream(), numbered(1, late)...)
		// An hour after it the period posts, the late usage on its invoice.
		w.clock.advanceTo(end.Add(UsageGrace + time.Minute))
		postDays(t, fleet)
		deductions := usageDeductions(t, w.alpha, customer)
		require.Len(t, deductions, 1)
		require.EqualValues(t, -300, deductions[0].Amount)
		invoice := postedOn(t, w.alpha, deductions[0])
		require.True(t, invoice.Usage.PeriodEndsAt.Equal(end), "the period's own invoice: %s", invoice.Usage.PeriodEndsAt)
		same(t, []meteredLine{{meter: "compute", quantity: 3, amount: 300}}, periodless(t, day, invoice))
		balance(t, w.alpha, customer, 700, 0, 700)
	})

	t.Run("OR-J24-S107/an-anchor-moved-mid-period-bills-the-periods-usage-once", func(t *testing.T) {
		a, _, customer := usageBillingWorld(t, true)
		bill := billDate(a.clock.Now())
		anchor := dayOfMonth(bill, 5)
		fleet := quietFleet(t, a.world)
		// $30 reaches the credit line: the period so far is billed at once.
		oneUsage(t, a.alpha, usageInput(customer, "before-the-move", 3))
		runUsageDue(t, fleet)
		require.Len(t, usageInvoices(t, a.alpha, customer), 1)
		// The anchor moves the period's end from the 25th to the 5th: later
		// usage of the period is stamped with the new end, the same start.
		_, err := a.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{UsageBilling: []billing.UsageBillingAccountUpdate{
			{Currency: "USD", BillingAnchor: catalog.Value(anchor)}}})
		require.NoError(t, err)
		oneUsage(t, a.alpha, usageInput(customer, "after-the-move", 1))
		a.clock.advanceTo(anchor.Add(time.Hour))
		runUsageDue(t, fleet)
		require.Len(t, usageInvoices(t, a.alpha, customer), 2)
		// A month on, past the moved period's old end and the read window
		// after it, the next period bills only its own usage.
		oneUsage(t, a.alpha, usageInput(customer, "next-period", 1))
		next := dayOfMonth(anchor.Add(24*time.Hour), 5)
		a.clock.advanceTo(next.Add(time.Hour))
		runUsageDue(t, fleet)
		invoices := usageInvoices(t, a.alpha, customer)
		require.Len(t, invoices, 3)
		require.EqualValues(t, 10_000_000, invoices[0].Total, "the next period's unit, and nothing of the moved period again")
		var billed int64
		for _, inv := range invoices {
			billed += inv.Total
		}
		require.EqualValues(t, 50_000_000, billed, "five units, each once")
	})

	t.Run("OR-J24-S108/an-envelope-whose-insert-may-have-landed-longer-ago-than-the-resend-horizon-is-parked-not-resent", func(t *testing.T) {
		w, conn := exactlyOnceWorld(t)
		customer, _ := fundedCustomer(t, w)
		stream := committedStream(t, w, unitItems(customer, 1, 3))
		args, _ := pendingDelivery(t, w, stream)
		// The store takes the envelope and the reply is lost: the attempt may
		// have counted, and the envelope keeps saying so.
		conn.loseAck.Store(1)
		require.Error(t, deliver(t.Context(), w, args))
		require.Equal(t, [4]uint64{3, 3, 3, 3}, storeCounts(t, w))
		ambiguous, parked := deliveryMarks(t, w, args)
		require.True(t, ambiguous, "an attempt that may have landed marks the envelope")
		require.False(t, parked)
		// Over an hour on, its tables may have forgotten its token: a resend
		// could count it again.
		_, err := w.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{w.schema, "usage_deliveries"}.Sanitize()+
			" SET ambiguous_since = ambiguous_since - interval '2 hours' WHERE merchant_id = $1 AND id = $2", args.MerchantID, args.DeliveryID)
		require.NoError(t, err)
		require.NoError(t, deliver(t.Context(), w, args))
		_, parked = deliveryMarks(t, w, args)
		require.True(t, parked, "it stays, parked, for a person")
		require.Equal(t, [4]uint64{3, 3, 3, 3}, storeCounts(t, w), "nothing is inserted again")
		incident := causeIncident(t, w.alpha, incidents.UsageDeliveryParked, stream.String()+":1-3")
		require.Equal(t, string(incidents.High), incident.Severity)
		require.True(t, incident.NeedsPerson)
		require.EqualValues(t, 3, incident.Evidence["events"])
		// Delivered again it stays parked, never inserted.
		require.NoError(t, deliver(t.Context(), w, args))
		require.Equal(t, [4]uint64{3, 3, 3, 3}, storeCounts(t, w))
		balance(t, w.alpha, customer, 1000, 0, 1000)
	})

	t.Run("OR-J24-S109/an-envelope-whose-attempts-could-not-reach-the-store-for-longer-than-the-resend-horizon-is-delivered-and-billed-once", func(t *testing.T) {
		var conn *downConn
		w := newWorld(t, meteredPolicy, func(w *world) {
			conn = &downConn{Conn: w.deps.ClickHouse}
			w.deps.ClickHouse = conn
		})
		usageMeter(t, w.alpha, 1)
		hourlyComputeLimit(t, w.alpha)
		holdMerges(t, w)
		customer, _ := fundedCustomer(t, w)
		args, _ := pendingDelivery(t, w, committedStream(t, w, unitItems(customer, 1, 3)))
		// The store is out of reach from the first attempt to past the
		// horizon: no attempt sent anything.
		conn.down.Store(true)
		require.Error(t, deliver(t.Context(), w, args))
		_, err := w.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{w.schema, "usage_deliveries"}.Sanitize()+
			" SET created_at = created_at - interval '2 hours' WHERE merchant_id = $1 AND id = $2", args.MerchantID, args.DeliveryID)
		require.NoError(t, err)
		require.Error(t, deliver(t.Context(), w, args))
		ambiguous, parked := deliveryMarks(t, w, args)
		require.False(t, ambiguous, "an attempt the store never answered marks nothing")
		require.False(t, parked)
		// The store returns: the envelope is delivered once, and billed.
		conn.down.Store(false)
		require.NoError(t, deliver(t.Context(), w, args))
		require.Zero(t, pendingDeliveries(t, w))
		require.Equal(t, [4]uint64{3, 3, 3, 3}, storeCounts(t, w))
		require.NoError(t, deliver(t.Context(), w, args))
		require.Equal(t, [4]uint64{3, 3, 3, 3}, storeCounts(t, w))
		balance(t, w.alpha, customer, 997, 3, 1000)
		require.Empty(t, incidentsOf(t, w.alpha, incidents.UsageDeliveryParked, "", ""))
	})

	t.Run("OR-J26-S85/an-anchor-moved-again-and-again-ends-its-period-within-62-days-of-its-start", func(t *testing.T) {
		a, _, customer := usageBillingWorld(t, true)
		oneUsage(t, a.alpha, usageInput(customer, "opens-the-period", 1))
		var start time.Time
		require.NoError(t, a.world.pool.QueryRow(t.Context(), "SELECT usage_period_starts_at FROM "+pgx.Identifier{a.world.schema, "money_accounts"}.Sanitize()+
			" WHERE customer_id = $1 AND currency = 'USD'", customer.UUID()).Scan(&start))
		limit := start.Add(62 * 24 * time.Hour)
		for i := range 3 {
			bill := nextUsageBill(t, a.alpha, customer)
			require.NotNil(t, bill)
			// Just before each bill date the anchor moves twenty days on.
			a.clock.advanceTo(bill.Add(-time.Hour))
			_, err := a.alpha.Customers().Update(t.Context(), customer, billing.UpdateCustomerParams{UsageBilling: []billing.UsageBillingAccountUpdate{
				{Currency: "USD", BillingAnchor: catalog.Value(a.clock.Now().Add(20 * 24 * time.Hour))}}})
			require.NoError(t, err)
			next := nextUsageBill(t, a.alpha, customer)
			require.NotNil(t, next)
			require.False(t, next.After(limit), "move %d: the bill date %s is past %s", i, next, limit)
		}
		sameInstant(t, limit, nextUsageBill(t, a.alpha, customer).UTC(), "the period ends 62 days after its start, however often its anchor moved")
	})
}

// deliveryMarks reads an envelope's marks: an attempt that may have reached
// the store, and parked.
func deliveryMarks(t *testing.T, w *world, args usagedelivery.Args) (ambiguous, parked bool) {
	t.Helper()
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT ambiguous_since IS NOT NULL, parked_at IS NOT NULL FROM "+pgx.Identifier{w.schema, "usage_deliveries"}.Sanitize()+
		" WHERE merchant_id = $1 AND id = $2", args.MerchantID, args.DeliveryID).Scan(&ambiguous, &parked))
	return ambiguous, parked
}

// UsageGrace is how long after a period's end its posting waits.
const UsageGrace = time.Hour
