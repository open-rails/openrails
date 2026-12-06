//go:build integration

package critical_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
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
		walletMeter(t, w.alpha, 100)
		customer := billing.CustomerID(uuid.New())
		fund(t, w.alpha, customer, "funded", 10_000)
		stream, observer := newStream(), newStream()
		settleUsage(t, w.alpha, stream, walletInput(customer, "one", 2))
		// The replica reads an account's pending usage the first time a view
		// asks for it, and no more.
		var first, again billing.ViewAllowance
		require.NotZero(t, usageReads(t, w, func() { first = balanceView(t, w, observer, customer) }), "the first view reads the account")
		require.Zero(t, usageReads(t, w, func() { again = balanceView(t, w, observer, customer) }), "a view of an account the replica knows reads nothing from the event store")
		require.Equal(t, first.Remaining, again.Remaining)
		// What the replica's syncs commit counts at once.
		settleUsage(t, w.alpha, stream, walletInput(customer, "two", 3))
		require.Equal(t, parseCredits(t, first.Remaining)-300, parseCredits(t, balanceView(t, w, observer, customer).Remaining), "a view counts the usage the replica committed")
	})

	t.Run("OR-J24-S125/a-replica-reads-again-an-account-its-views-left-alone", func(t *testing.T) {
		w := newWorld(t, withRedis(t))
		walletMeter(t, w.alpha, 100)
		clients := replicaClients(t, newReplicaSet(t, w, 2, nil))
		customer := billing.CustomerID(uuid.New())
		fund(t, w.alpha, customer, "funded", 10_000)
		settleUsage(t, clients[0], newStream(), walletInput(customer, "one", 2))
		view := func(client *openrails.Client) billing.ViewAllowance {
			t.Helper()
			out := syncUsage(t, client, billing.SyncUsageParams{SessionID: newStream(), Views: []billing.ViewParams{walletView(customer)}})
			return lineOf(t, viewOf(t, out, customer), catalog.BalanceAllowance)
		}
		// The first replica knows the account; usage the other stores, while
		// no view of the first asks, reaches the first's next view.
		first := view(clients[0])
		settleUsage(t, clients[1], newStream(), walletInput(customer, "elsewhere", 3))
		time.Sleep(3 * time.Second)
		require.Equal(t, parseCredits(t, first.Remaining)-300, parseCredits(t, view(clients[0]).Remaining), "a replica answers from no read older than a few seconds")
	})
}
