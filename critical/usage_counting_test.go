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
		started := time.Now() //openrails:clock the lock wait is real time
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
		require.Eventually(t, func() bool { return lowNotices(t, w, customer) == 1 }, 10*time.Second, 50*time.Millisecond, "the crossing is told")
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
		require.Eventually(t, func() bool {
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
		advanceTo(w, end.Add(30*time.Minute))
		postDays(t, fleet)
		require.Empty(t, usageDeductions(t, w.alpha, customer), "the period waits out its grace")
		late := usageInput(customer, "in-the-grace", 1)
		late.OccurredAt = end.Add(-time.Minute)
		settleUsage(t, w.alpha, newStream(), numbered(1, late)...)
		// An hour after it the period posts, the late usage on its invoice.
		advanceTo(w, end.Add(UsageGrace+time.Minute))
		postDays(t, fleet)
		deductions := usageDeductions(t, w.alpha, customer)
		require.Len(t, deductions, 1)
		require.EqualValues(t, -300, deductions[0].Amount)
		invoice := postedOn(t, w.alpha, deductions[0])
		require.True(t, invoice.Usage.PeriodEndsAt.Equal(end), "the period's own invoice: %s", invoice.Usage.PeriodEndsAt)
		require.Equal(t, []meteredLine{{meter: "compute", quantity: 3, amount: 300}}, periodless(t, day, invoice))
		balance(t, w.alpha, customer, 700, 0, 700)
	})
}

// UsageGrace is how long after a period's end its posting waits.
const UsageGrace = time.Hour
