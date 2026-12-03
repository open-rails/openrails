//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/usagedelivery"
)

// The store takes each delivery once in every table: an envelope is inserted
// under its token, and every table keeps the tokens it took. The rollups sum
// and name no event, so these read every table as stored, merges held.

// storeTables are the tables intake writes through usage_intake's views.
var storeTables = []string{"usage_events", "usage_periods", "usage_history", "limit_usage"}

// holdMerges stops the world's store merging its tables, so a copy a table
// took twice stays visible to a read without FINAL.
func holdMerges(t *testing.T, w *world) {
	t.Helper()
	for _, table := range storeTables {
		require.NoError(t, w.deps.ClickHouse.Exec(t.Context(), "SYSTEM STOP MERGES `"+w.schema+"`."+table))
	}
}

// pendingDelivery is the envelope a stream's committed sync left awaiting
// delivery, and its events.
func pendingDelivery(t *testing.T, w *world, stream billing.UsageStreamID) (usagedelivery.Args, []eventstore.UsageEvent) {
	t.Helper()
	args := usagedelivery.Args{MerchantID: w.alpha.MerchantID().UUID()}
	var payload []byte
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT id, events FROM "+pgx.Identifier{w.schema, "usage_deliveries"}.Sanitize()+
		" WHERE merchant_id = $1 AND stream_id = $2", args.MerchantID, stream.UUID()).Scan(&args.DeliveryID, &payload))
	var events []eventstore.UsageEvent
	require.NoError(t, json.Unmarshal(payload, &events))
	return args, events
}

// pendingDeliveries counts alpha's envelopes awaiting delivery.
func pendingDeliveries(t *testing.T, w *world) (n int) {
	t.Helper()
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema, "usage_deliveries"}.Sanitize()+
		" WHERE merchant_id = $1", w.alpha.MerchantID().UUID()).Scan(&n))
	return n
}

// deliver is one worker's delivery of an envelope, as River runs it.
func deliver(ctx context.Context, w *world, args usagedelivery.Args) error {
	database := engine.Graph(w.engine).Runtime.DB
	return database.RunInMerchantScope(ctx, billing.MerchantID(args.MerchantID), "critical usage delivery", func(ctx context.Context) error {
		return usagedelivery.Deliver(ctx, database, args)
	})
}

// committedStream syncs items on a new stream whose sync stops after its
// commit: their envelope awaits delivery.
func committedStream(t *testing.T, w *world, items []billing.UsageItem) billing.UsageStreamID {
	t.Helper()
	stream := newStream()
	failAfterCommit(t, stream)
	_, err := invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{StreamID: stream, Usage: items})
	require.Error(t, err)
	return stream
}

// exactlyOnceWorld meters compute at 1 a unit with an hourly limit on it,
// on a ClickHouse whose usage inserts can be refused or lose their
// acknowledgment, its merges held.
func exactlyOnceWorld(t *testing.T) (*world, *refusingInserts) {
	t.Helper()
	var conn *refusingInserts
	w := newWorld(t, meteredPolicy, func(w *world) {
		conn = &refusingInserts{Conn: w.deps.ClickHouse}
		w.deps.ClickHouse = conn
	})
	usageMeter(t, w.alpha, 1)
	hourlyComputeLimit(t, w.alpha)
	holdMerges(t, w)
	return w, conn
}

// hourlyComputeLimit grants the free tier an hourly limit on the compute
// meter: usage counts its units in limit_usage.
func hourlyComputeLimit(t *testing.T, client *openrails.Client) {
	t.Helper()
	_, err := invoke[*billing.Limit](t.Context(), client, "SetLimit", "hourly", billing.SetLimitParams{Meter: "compute", Capacity: 1_000_000,
		Reset: catalog.LimitReset{Kind: catalog.ResetRolling, WindowSeconds: 3600}})
	require.NoError(t, err)
	grantTierKeys(t, client, "free", "hourly")
}

// refuseRows makes a store table refuse every row until the returned func
// takes it back.
func refuseRows(t *testing.T, w *world, table string) (accept func()) {
	t.Helper()
	name := "`" + w.schema + "`." + table
	require.NoError(t, w.deps.ClickHouse.Exec(t.Context(), "ALTER TABLE "+name+" ADD CONSTRAINT critical_refuses CHECK 0"))
	return func() {
		require.NoError(t, w.deps.ClickHouse.Exec(t.Context(), "ALTER TABLE "+name+" DROP CONSTRAINT critical_refuses"))
	}
}

// deliverTogether delivers one envelope from two workers at once, the first
// insert's acknowledgment lost while the other waits on the envelope's lock:
// one fails, the other delivers it again.
func deliverTogether(t *testing.T, w *world, conn *refusingInserts, args usagedelivery.Args) {
	t.Helper()
	conn.loseAck.Store(1)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() { errs[i] = deliver(t.Context(), w, args) })
	}
	wg.Wait()
	require.True(t, (errs[0] == nil) != (errs[1] == nil), "one worker's acknowledgment is lost, the other's arrives: %v", errs)
	require.Zero(t, conn.loseAck.Load())
}

// storeRows are a query's rows, every column as text.
func storeRows(t *testing.T, w *world, query string) [][]string {
	t.Helper()
	query = strings.NewReplacer("{db}", "`"+w.schema+"`", "{m}", "toUUID('"+w.alpha.MerchantID().String()+"')").Replace(query)
	rows, err := w.deps.ClickHouse.Query(t.Context(), query)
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

// requireRollupsMatchRaw compares every rollup with the sums of the raw
// events it is made of (FINAL: one row an event): the periods and history by
// each of their keys, price version included, and the hourly limit's units
// with the events' quantities.
func requireRollupsMatchRaw(t *testing.T, w *world) {
	t.Helper()
	for _, c := range []struct{ what, rollup, raw string }{
		{"usage_periods' meter cells", `SELECT toString(customer_id), toString(period_starts_at), meter, cell, toString(price_id),
       toString(sum(quantity)), toString(sum(stated)), toString(sum(requests))
FROM {db}.usage_periods WHERE merchant_id = {m} AND meter != '' GROUP BY customer_id, period_starts_at, meter, cell, price_id ORDER BY ALL`,
			`SELECT toString(customer_id), toString(period_starts_at), charges.meter, charges.cell, toString(charges.price_id),
       toString(sum(toInt128(charges.quantity))), toString(sum(toInt128(charges.stated))), toString(count())
FROM {db}.usage_events FINAL ARRAY JOIN charges WHERE merchant_id = {m}
GROUP BY customer_id, period_starts_at, charges.meter, charges.cell, charges.price_id ORDER BY ALL`},
		{"usage_periods' events", `SELECT toString(customer_id), toString(period_starts_at), toString(sum(requests)), toString(sum(failed_requests)), toString(sum(stated))
FROM {db}.usage_periods WHERE merchant_id = {m} AND meter = '' GROUP BY customer_id, period_starts_at ORDER BY ALL`,
			`SELECT toString(customer_id), toString(period_starts_at), toString(count()), toString(countIf(outcome = 'failed')), toString(sum(toInt128(ifNull(stated, 0))))
FROM {db}.usage_events FINAL WHERE merchant_id = {m} GROUP BY customer_id, period_starts_at ORDER BY ALL`},
		{"usage_history", `SELECT toString(customer_id), toString(bucket_at), event_type, meter, cell, toString(price_id), toString(period_starts_at),
       toString(sum(requests)), toString(sum(quantity)), toString(sum(stated)),
       toString(sum(failed_requests)), toString(sum(failed_amount)), toString(sum(forgiven))
FROM {db}.usage_history WHERE merchant_id = {m} GROUP BY customer_id, bucket_at, event_type, meter, cell, price_id, period_starts_at ORDER BY ALL`,
			`SELECT toString(customer_id), toString(bucket_at), event_type, meter, cell, toString(price_id), toString(period_starts_at),
       toString(sum(requests)), toString(sum(quantity)), toString(sum(stated)),
       toString(sum(failed_requests)), toString(sum(failed_amount)), toString(sum(forgiven))
FROM (
    SELECT customer_id, toStartOfFifteenMinutes(toDateTime(occurred_at, 'UTC')) AS bucket_at, event_type, '' AS meter, '' AS cell,
           toUUID('00000000-0000-0000-0000-000000000000') AS price_id, period_starts_at, toInt64(1) AS requests, toInt128(0) AS quantity,
           toInt128(ifNull(stated, 0)) AS stated, toInt64(outcome = 'failed') AS failed_requests,
           charged AS failed_amount, forgiven
    FROM {db}.usage_events FINAL WHERE merchant_id = {m}
    UNION ALL
    SELECT customer_id, toStartOfFifteenMinutes(toDateTime(occurred_at, 'UTC')), event_type, charges.meter, charges.cell, charges.price_id,
           period_starts_at, toInt64(1), toInt128(charges.quantity), toInt128(charges.stated),
           toInt64(0), toInt64(0), toInt64(0)
    FROM {db}.usage_events FINAL ARRAY JOIN charges WHERE merchant_id = {m}
)
GROUP BY customer_id, bucket_at, event_type, meter, cell, price_id, period_starts_at ORDER BY ALL`},
		{"limit_usage's hourly limit", `SELECT toString(sum(units)) FROM {db}.limit_usage WHERE merchant_id = {m} AND limit_key = 'hourly'`,
			`SELECT toString(sum(toInt128(arraySum(charges.quantity)))) FROM {db}.usage_events FINAL WHERE merchant_id = {m} AND outcome = 'succeeded'`},
	} {
		raw := storeRows(t, w, c.raw)
		require.NotEmpty(t, raw, c.what)
		require.Equal(t, raw, storeRows(t, w, c.rollup), "%s equal the raw events' sums", c.what)
	}
}

func TestUsageExactlyOnce(t *testing.T) {
	t.Run("OR-J24-S94/an-envelope-whose-acknowledgment-was-lost-is-delivered-again-and-counts-once-in-every-table", func(t *testing.T) {
		w, conn := exactlyOnceWorld(t)
		customer, _ := fundedCustomer(t, w)
		args, _ := pendingDelivery(t, w, committedStream(t, w, unitItems(customer, 1, 3)))

		// ClickHouse takes the envelope into every table and the reply is
		// lost: the envelope stays.
		conn.loseAck.Store(1)
		require.Error(t, deliver(t.Context(), w, args))
		require.Equal(t, 1, pendingDeliveries(t, w))
		require.Equal(t, [4]uint64{3, 3, 3, 3}, storeCounts(t, w), "ClickHouse took it")

		// Delivered again, under the same token: every table already holds it.
		require.NoError(t, deliver(t.Context(), w, args))
		require.Zero(t, pendingDeliveries(t, w))
		require.Equal(t, [4]uint64{3, 3, 3, 3}, storeCounts(t, w))
		balance(t, w.alpha, customer, 997, 3, 1000)
	})

	t.Run("OR-J24-S95/a-delivery-that-failed-in-one-view-target-counts-once-in-each-when-retried", func(t *testing.T) {
		w, _ := exactlyOnceWorld(t)
		customer, _ := fundedCustomer(t, w)
		// Each table in turn refuses an envelope's rows: the delivery fails,
		// whatever the other tables took, and the retry adds the envelope to
		// each table once.
		for i, table := range storeTables {
			args, _ := pendingDelivery(t, w, committedStream(t, w, unitItems(customer, 1, 2)))
			accept := refuseRows(t, w, table)
			require.Error(t, deliver(t.Context(), w, args), "%s refuses the envelope", table)
			accept()
			require.NoError(t, deliver(t.Context(), w, args))
			n := uint64(2 * (i + 1))
			require.Equal(t, [4]uint64{n, n, n, n}, storeCounts(t, w), "after %s refused the envelope once", table)
		}
		require.Zero(t, pendingDeliveries(t, w))
		balance(t, w.alpha, customer, 992, 8, 1000)
	})

	t.Run("OR-J24-S96/two-workers-delivering-one-envelope-at-once-count-it-once", func(t *testing.T) {
		w, conn := exactlyOnceWorld(t)
		customer, _ := fundedCustomer(t, w)
		args, _ := pendingDelivery(t, w, committedStream(t, w, unitItems(customer, 1, 3)))
		deliverTogether(t, w, conn, args)
		require.Zero(t, pendingDeliveries(t, w))
		require.Equal(t, [4]uint64{3, 3, 3, 3}, storeCounts(t, w))

		// Two inserts of one envelope with no lock between them, as two
		// replicas make: stored once, and the worker's delivery adds nothing.
		args, events := pendingDelivery(t, w, committedStream(t, w, unitItems(customer, 1, 3)))
		store := engine.Graph(w.engine).Runtime.DB.EventStore()
		ctx := merchant.WithID(t.Context(), w.alpha.MerchantID())
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for i := range errs {
			wg.Go(func() { errs[i] = store.InsertUsage(ctx, args.Token(), events) })
		}
		wg.Wait()
		require.NoError(t, errors.Join(errs...))
		require.Equal(t, [4]uint64{6, 6, 6, 6}, storeCounts(t, w))
		require.NoError(t, deliver(t.Context(), w, args))
		require.Equal(t, [4]uint64{6, 6, 6, 6}, storeCounts(t, w))
		balance(t, w.alpha, customer, 994, 6, 1000)
	})

	t.Run("OR-J24-S97/after-a-fault-run-every-rollup-equals-the-raw-events-sums", func(t *testing.T) {
		w, conn := exactlyOnceWorld(t)
		alice, _ := fundedCustomer(t, w)
		bob, _ := fundedCustomer(t, w)

		// The sync's own delivery loses its acknowledgment and delivers again.
		conn.loseAck.Store(1)
		settleUsage(t, w.alpha, newStream(), unitItems(alice, 1, 4)...)
		require.Zero(t, conn.loseAck.Load())

		// The store refuses inserts; the resend delivers once it answers.
		stream := newStream()
		conn.refuse.Store(1 << 20)
		settleUsage(t, w.alpha, stream, unitItems(bob, 1, 3)...)
		conn.refuse.Store(0)
		settleUsage(t, w.alpha, stream, unitItems(bob, 1, 3)...)

		// A crash after the commit; the first delivery fails in history, and
		// two workers then deliver it together.
		args, _ := pendingDelivery(t, w, committedStream(t, w, append(unitItems(alice, 1, 2), unitItems(bob, 3, 2)...)))
		accept := refuseRows(t, w, "usage_history")
		require.Error(t, deliver(t.Context(), w, args))
		accept()
		deliverTogether(t, w, conn, args)
		require.Zero(t, pendingDeliveries(t, w))

		settleUsage(t, w.alpha, newStream(), numbered(1, usageInput(alice, "large", 40), usageInput(bob, "larger", 70))...)
		require.Equal(t, [4]uint64{13, 13, 13, 121}, storeCounts(t, w))
		requireRollupsMatchRaw(t, w)

		// The price version intake stamped is the meter's price row.
		var version string
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT id::text FROM "+pgx.Identifier{w.schema, "prices"}.Sanitize()+
			" WHERE merchant_id = $1 AND kind = 'metered' AND NOT archived", w.alpha.MerchantID().UUID()).Scan(&version))
		require.Equal(t, [][]string{{version}}, storeRows(t, w, "SELECT DISTINCT toString(price_id) FROM {db}.usage_periods WHERE merchant_id = {m} AND meter != ''"))
		balance(t, w.alpha, alice, 954, 46, 1000)
		balance(t, w.alpha, bob, 925, 75, 1000)
	})
}
