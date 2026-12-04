//go:build integration

package critical_test

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/stretchr/testify/require"
)

// queryLogTime formats an instant as ClickHouse's query log compares it.
const queryLogTime = "2006-01-02 15:04:05.000000"

// usageReads counts the world's reads of its usage in the event store while
// run runs.
func usageReads(t *testing.T, w *world, run func()) uint64 {
	t.Helper()
	from := storeNow(t, w)
	run()
	to := storeNow(t, w)
	storeExec(t, w, "SYSTEM FLUSH LOGS")
	return storeCount(t, w, fmt.Sprintf(`SELECT count() FROM system.query_log WHERE type = 'QueryFinish' AND query_kind = 'Select'
  AND has(databases, '%s') AND event_time_microseconds BETWEEN toDateTime64('%s', 6, 'UTC') AND toDateTime64('%s', 6, 'UTC')
  AND match(query, 'usage_(events|periods|history)|limit_usage')`, w.schema, from.Format(queryLogTime), to.Format(queryLogTime)))
}

func TestViewPending(t *testing.T) {
	t.Run("OR-J24-S123/a-view-of-an-account-the-replica-knows-reads-nothing-from-the-event-store-and-counts-what-it-committed", func(t *testing.T) {
		w := newWorld(t)
		usageMeter(t, w.alpha, 100)
		customer := billing.CustomerID(uuid.New())
		fund(t, w.alpha, customer, "funded", 10_000)
		stream, observer := newStream(), newStream()
		settleUsage(t, w.alpha, stream, numbered(1, usageInput(customer, "one", 2))...)
		// The replica reads an account's pending usage the first time a view
		// asks for it, and no more.
		var first, again billing.ViewLimit
		require.NotZero(t, usageReads(t, w, func() { first = balanceView(t, w, observer, customer) }), "the first view reads the account")
		require.Zero(t, usageReads(t, w, func() { again = balanceView(t, w, observer, customer) }), "a view of an account the replica knows reads nothing from the event store")
		require.Equal(t, first.Remaining, again.Remaining)
		// What the replica's syncs commit counts at once.
		settleUsage(t, w.alpha, stream, numbered(2, usageInput(customer, "two", 3))...)
		require.Equal(t, first.Remaining-300, balanceView(t, w, observer, customer).Remaining, "a view counts the usage the replica committed")
	})
}
