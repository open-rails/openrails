//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantarchive"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"
)

// Usage lives in the event store; these read it there only to show what a
// scenario left, never as a business API.

// storeSQL names the world's database ({db}) and a merchant ({m}) in a query.
func storeSQL(w *world, mid billing.MerchantID, query string) string {
	return strings.NewReplacer("{db}", "`"+w.schema+"`", "{m}", "toUUID('"+mid.String()+"')").Replace(query)
}

// storeCount is a count the world's event store answers; {db} names its
// database and {m} the alpha merchant.
func storeCount(t *testing.T, w *world, query string) uint64 {
	t.Helper()
	var n uint64
	require.NoError(t, w.deps.ClickHouse.QueryRow(t.Context(), storeSQL(w, w.alpha.MerchantID(), query)).Scan(&n))
	return n
}

// storeExec runs a statement on the world's event store, as storeCount names
// it.
func storeExec(t *testing.T, w *world, stmt string) {
	t.Helper()
	require.NoError(t, w.deps.ClickHouse.Exec(t.Context(), storeSQL(w, w.alpha.MerchantID(), stmt)))
}

// usageStore is the world's event store and a context of alpha.
// balancesChecked waits for the balance checks the world's usage syncs
// handed its replica: they run after the syncs answer.
func balancesChecked(t *testing.T, w *world) {
	t.Helper()
	money := engine.Graph(w.engine).Runtime.LedgerService
	eventually(t, money.BalanceChecksIdle, 15*time.Second, 5*time.Millisecond, "the replica checked the balances its syncs moved")
}

func usageStore(t *testing.T, w *world) (*eventstore.Store, context.Context) {
	t.Helper()
	store := engine.Graph(w.engine).Runtime.DB.EventStore()
	require.NotNil(t, store)
	return store, merchant.WithID(t.Context(), w.alpha.MerchantID())
}

// storeAnswers waits for the world's health probe to hear the event store
// again after a refused write marked it down.
func storeAnswers(t *testing.T, w *world) {
	t.Helper()
	store, _ := usageStore(t, w)
	eventually(t, func() bool { return store.Availability() == nil }, 15*time.Second, 20*time.Millisecond, "the event store probe clears transient unavailability")
}

// rollUp runs one pass of the rollup job, as openrails.usage_rollup does.
func rollUp(t *testing.T, w *world) {
	t.Helper()
	store, ctx := usageStore(t, w)
	require.NoError(t, store.RollUp(ctx))
}

// storeNow is ClickHouse's clock, which stamps ingested_at.
func storeNow(t *testing.T, w *world) time.Time {
	t.Helper()
	var now time.Time
	require.NoError(t, w.deps.ClickHouse.QueryRow(t.Context(), "SELECT now64(6)").Scan(&now))
	return now.UTC()
}

// ageUsage moves alpha's raw usage events that where selects back by, as if
// the store had taken them that much earlier: ingested_at is in the
// partition key, so each is taken again earlier and its copy deleted. A
// mutation waits while merges are held: age before holdMerges.
func ageUsage(t *testing.T, w *world, where string, by time.Duration) {
	t.Helper()
	rows := storeRows(t, w, "SELECT toString(min(ingested_at)), toString(count()) FROM {db}.usage_events WHERE merchant_id = {m} AND ("+where+")")
	require.NotEqual(t, "0", rows[0][1], "events to age")
	selected := "merchant_id = {m} AND (" + where + ") AND ingested_at >= toDateTime64('" + rows[0][0] + "', 6, 'UTC')"
	// The subquery selects them: a WHERE beside REPLACE would read the aged
	// ingested_at, and match nothing.
	storeExec(t, w, fmt.Sprintf("INSERT INTO {db}.usage_events SELECT * REPLACE (ingested_at - toIntervalMicrosecond(%d) AS ingested_at) FROM (SELECT * FROM {db}.usage_events WHERE %s)",
		by.Microseconds(), selected))
	storeExec(t, w, "ALTER TABLE {db}.usage_events DELETE WHERE "+selected+" SETTINGS mutations_sync = 2")
	storeExec(t, w, "ALTER TABLE {db}.usage_events_by_id DELETE WHERE merchant_id = {m} SETTINGS mutations_sync = 2")
	storeExec(t, w, "ALTER TABLE {db}.usage_periods_tail DELETE WHERE merchant_id = {m} SETTINGS mutations_sync = 2")
	storeExec(t, w, "ALTER TABLE {db}.limit_usage_tail DELETE WHERE merchant_id = {m} SETTINGS mutations_sync = 2")
	storeExec(t, w, `INSERT INTO {db}.usage_events_by_id (merchant_id, event_id, customer_id, ingested_at, outcome, refusal)
SELECT merchant_id, event_id, customer_id, ingested_at, outcome, refusal
FROM {db}.usage_events WHERE merchant_id = {m} AND erased = 0
ORDER BY merchant_id, customer_id, event_id, ingested_at ASC
LIMIT 1 BY merchant_id, customer_id, event_id`)
	storeExec(t, w, `INSERT INTO {db}.usage_periods_tail
SELECT toUInt32(intDiv(toUnixTimestamp(ingested_at), 60)), merchant_id, customer_id, currency, period_starts_at,
       `+"`charges.meter`, `charges.cell`, `charges.price_id`"+`, sum(toInt128(`+"`charges.quantity`"+`)), sum(toInt128(`+"`charges.stated`"+`)), toInt64(count())
FROM {db}.usage_events ARRAY JOIN charges WHERE merchant_id = {m} AND outcome != 'refused' AND erased = 0
GROUP BY 1, 2, 3, 4, 5, 6, 7, 8`)
	storeExec(t, w, `INSERT INTO {db}.limit_usage_tail
SELECT toUInt32(intDiv(toUnixTimestamp(ingested_at), 60)), merchant_id, customer_id,
       `+"`limits.key`, `limits.window_starts_at`, anyLast(`limits.window_ends_at`), sum(toInt128(`limits.units`))"+`
FROM {db}.usage_events ARRAY JOIN limits WHERE merchant_id = {m} AND outcome != 'refused' AND erased = 0
GROUP BY 1, 2, 3, 4, 5`)
}

// allTime is every quarter hour of usage history.
var allTime = eventstore.HistoryFilter{From: time.Unix(0, 0).UTC(), To: time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)}

// billedUsage is a merchant's usage as billing reads it, the rollups up to
// their mark and the raw events after it: history's requests (its event
// rows) and meter quantity, the pricing periods' quantity in dollars and
// walletUnit, and its allowances' units.
type billedUsage struct {
	Requests, Quantity, PeriodQuantity, Units int64
}

// readUsage reads a merchant's usage through the event store's reads.
func readUsage(t *testing.T, w *world, mid billing.MerchantID) billedUsage {
	t.Helper()
	return readUsageIn(t, t.Context(), w, mid)
}

func readUsageIn(t *testing.T, ctx context.Context, w *world, mid billing.MerchantID) billedUsage {
	t.Helper()
	store := engine.Graph(w.engine).Runtime.DB.EventStore()
	require.NotNil(t, store)
	ctx = merchant.WithID(ctx, mid)
	var out billedUsage
	history, err := store.UsageHistory(ctx, allTime)
	require.NoError(t, err)
	for _, b := range history {
		if b.Meter == "" {
			out.Requests += b.Requests
		} else {
			out.Quantity += b.Quantity
		}
	}
	rows, err := w.deps.ClickHouse.Query(ctx, storeSQL(w, mid, `SELECT DISTINCT toString(customer_id) FROM (
SELECT customer_id FROM {db}.usage_events WHERE merchant_id = {m}
UNION ALL SELECT customer_id FROM {db}.usage_periods WHERE ingest_window = 0 AND merchant_id = {m}
UNION ALL SELECT customer_id FROM {db}.limit_usage WHERE ingest_window = 0 AND merchant_id = {m})`))
	require.NoError(t, err)
	defer rows.Close()
	var customers []billing.CustomerID
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		customers = append(customers, billing.CustomerID(uuid.MustParse(id)))
	}
	require.NoError(t, rows.Err())
	for _, currency := range []string{"USD", walletUnit} {
		periods, err := store.UsagePeriods(ctx, customers, currency, time.Unix(0, 0).UTC())
		require.NoError(t, err)
		for _, p := range periods {
			out.PeriodQuantity += p.Quantity
		}
	}
	limits, err := store.LimitUsage(ctx, customers, time.Unix(0, 0).UTC())
	require.NoError(t, err)
	for _, l := range limits {
		if strings.HasPrefix(l.Key, "allowance:") {
			out.Units += l.Units
		}
	}
	return out
}

// pricedMeter is the compute meter priced by price.
func pricedMeter(t *testing.T, client *openrails.Client, pricing catalog.RatePrice) {
	t.Helper()
	pricedMeterIn(t, client, "USD", pricing)
}

// walletPricedMeter is pricedMeter in walletUnit.
func walletPricedMeter(t *testing.T, client *openrails.Client, pricing catalog.RatePrice) {
	t.Helper()
	pricedMeterIn(t, client, walletUnit, pricing)
}

func pricedMeterIn(t *testing.T, client *openrails.Client, currency catalog.Currency, pricing catalog.RatePrice) {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), client, "CreateProduct", billing.CreateProductParams{Key: "usage-compute", DisplayName: "Usage compute"})
	require.NoError(t, err)
	_, err = setMeterAndPrice(t.Context(), client, "compute", billing.SetMeterParams{EventType: "compute", ValueProperty: "units", Aggregation: catalog.AggregationSum},
		billing.CreatePriceParams{ProductID: product.ID, Kind: catalog.PriceMetered, Currency: currency,
			Metered: &catalog.MeteredPrice{MeteredTerms: catalog.MeteredTerms{Pricing: pricing}}})
	require.NoError(t, err)
}

// tiers is a two-band price in walletUnit, the first band up to upTo whole
// units; tiersIn names its currency.
func tiers(mode catalog.TierMode, first, rest, upTo int64) catalog.RatePrice {
	up := decQty(upTo * catalog.Unit)
	return catalog.RatePrice{Model: catalog.ModelTiered, Tiered: &catalog.TieredPrice{Mode: mode,
		Tiers: []catalog.RateTier{{UpTo: &up, UnitAmount: decCredits(first)}, {UnitAmount: decCredits(rest)}}}}
}

// owed is the customer's owed USD.
func owed(t *testing.T, client *openrails.Client, customer billing.CustomerID) int64 {
	t.Helper()
	b, err := invoke[*billing.CreditBalance](t.Context(), client, "GetCreditBalance", customer, billing.GetCreditBalanceParams{Currency: "USD"})
	require.NoError(t, err)
	return owedOf(b)
}

// downConn is the world's ClickHouse, out of reach while down is set.
type downConn struct {
	driver.Conn
	down atomic.Bool
}

var errStoreDown = errors.New("critical: ClickHouse is out of reach")

func (c *downConn) Query(ctx context.Context, query string, args ...any) (driver.Rows, error) {
	if c.down.Load() {
		return nil, errStoreDown
	}
	return c.Conn.Query(ctx, query, args...)
}

func (c *downConn) QueryRow(ctx context.Context, query string, args ...any) driver.Row {
	if c.down.Load() {
		return downRow{}
	}
	return c.Conn.QueryRow(ctx, query, args...)
}

func (c *downConn) Exec(ctx context.Context, query string, args ...any) error {
	if c.down.Load() {
		return errStoreDown
	}
	return c.Conn.Exec(ctx, query, args...)
}

func (c *downConn) PrepareBatch(ctx context.Context, query string, opts ...driver.PrepareBatchOption) (driver.Batch, error) {
	if c.down.Load() {
		return nil, errStoreDown
	}
	return c.Conn.PrepareBatch(ctx, query, opts...)
}

func (c *downConn) Ping(ctx context.Context) error {
	if c.down.Load() {
		return errStoreDown
	}
	return c.Conn.Ping(ctx)
}

// refusingInserts is the world's ClickHouse refusing its next refuse usage
// inserts, or losing the acknowledgment of its next loseAck once they
// landed, while it answers everything else. A sync's insert is the batch
// into usage_events; an erasure's copies are an Exec and pass.
type refusingInserts struct {
	driver.Conn
	refuse   atomic.Int64
	loseAck  atomic.Int64
	delayAck atomic.Int64
}

func (c *refusingInserts) PrepareBatch(ctx context.Context, query string, opts ...driver.PrepareBatchOption) (driver.Batch, error) {
	if !strings.HasPrefix(strings.TrimSpace(query), "INSERT INTO") || !strings.Contains(query, ".usage_events (") {
		return c.Conn.PrepareBatch(ctx, query, opts...)
	}
	for n := c.refuse.Load(); n > 0; n = c.refuse.Load() {
		if c.refuse.CompareAndSwap(n, n-1) {
			return nil, errStoreDown
		}
	}
	batch, err := c.Conn.PrepareBatch(ctx, query, opts...)
	if err != nil {
		return nil, err
	}
	return &usageAckBatch{Batch: batch, ctx: ctx, lose: &c.loseAck, delay: time.Duration(c.delayAck.Swap(0))}, nil
}

// refusable puts a refusingInserts in front of the world's ClickHouse.
func refusable(conn **refusingInserts) func(*world) {
	return func(w *world) {
		*conn = &refusingInserts{Conn: w.deps.ClickHouse}
		w.deps.ClickHouse = *conn
	}
}

type usageAckBatch struct {
	driver.Batch
	ctx   context.Context
	lose  *atomic.Int64
	delay time.Duration
}

func (b *usageAckBatch) Send() error {
	if err := b.Batch.Send(); err != nil {
		return err
	}
	if b.delay > 0 {
		timer := time.NewTimer(b.delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-b.ctx.Done():
			return b.ctx.Err()
		}
	}
	for n := b.lose.Load(); n > 0; n = b.lose.Load() {
		if b.lose.CompareAndSwap(n, n-1) {
			return errStoreDown
		}
	}
	return nil
}

// storeCounts are what counts alpha's usage: its raw copies as stored (with
// merges held, holdMerges, a second copy of an event shows), its raw events
// FINAL (one row an event), history's requests as billing reads them, and
// what syncs took of the compute quota (computeQuota), each event once, in
// whole units. Refused items count in none.
func storeCounts(t *testing.T, w *world) [4]uint64 {
	t.Helper()
	read := readUsage(t, w, w.alpha.MerchantID())
	return [4]uint64{storeCount(t, w, "SELECT count() FROM {db}.usage_events WHERE merchant_id = {m} AND outcome != 'refused'"),
		storeCount(t, w, "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = {m} AND outcome != 'refused'"),
		uint64(read.Requests), uint64(quotaTaken(t, w) / catalog.Unit)}
}

type downRow struct{}

func (downRow) Err() error           { return errStoreDown }
func (downRow) Scan(...any) error    { return errStoreDown }
func (downRow) ScanStruct(any) error { return errStoreDown }

func requireUnavailable(t *testing.T, err error) {
	t.Helper()
	failure := requireCode(t, err, billing.CodeServiceUnavailable)
	require.Equal(t, http.StatusServiceUnavailable, failure.Status)
}

func TestUsageStore(t *testing.T) {
	t.Run("OR-J24-S216/the-event-store-migrates-on-a-small-deployments-clickhouse", func(t *testing.T) {
		database := criticalSchema()
		conn := criticalClickHouse(t, database)
		// The fixture runs as a small deployment does (CI's clickhouse-small):
		// fewer merge tasks than MergeTree's built-in pool thresholds, up to
		// 25, which ClickHouse checks a projection against.
		var tasks float64
		require.NoError(t, conn.QueryRow(t.Context(), `SELECT toFloat64(anyIf(value, name = 'background_pool_size'))
    * toFloat64(anyIf(value, name = 'background_merges_mutations_concurrency_ratio')) FROM system.server_settings`).Scan(&tasks))
		require.Less(t, tasks, 25.0, "OPENRAILS_CRITICAL_CLICKHOUSE_ADDR names a ClickHouse configured by .github/actions/clickhouse-small/small.xml")
		require.NoError(t, eventstore.Migrate(t.Context(), conn, database, eventstore.Options{}))
	})

	t.Run("OR-J24-S47/committed-usage-survives-a-crash-and-counts-without-a-resend", func(t *testing.T) {
		w := newWorld(t, calendarMonthsAtMonthEnd)
		holdMerges(t, w)
		customer, _ := fundedCustomer(t, w)
		other, _ := fundedCustomer(t, w)
		walletMeter(t, w.alpha, 1)
		computeQuota(t, w.alpha)
		stream := newStream()
		items := walletItems(customer, 1, 3)
		// The sync commits and the process dies before it answers: the store
		// took its usage before the commit, so it counts at once.
		failAfterCommit(t, stream)
		_, err := invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{SessionID: stream, Events: items})
		require.Error(t, err)
		walletBalance(t, w.alpha, customer, 997, 3, 1000)
		require.Equal(t, [4]uint64{3, 3, 3, 3}, storeCounts(t, w))

		// Another stream's views of its customer and of another answer at once.
		views := syncUsage(t, w.alpha, billing.SyncUsageParams{SessionID: newStream(), Views: []billing.ViewParams{walletView(customer), walletView(other)}})
		require.NotNil(t, views.AllowanceSets[0])
		require.NotNil(t, views.AllowanceSets[1])
		require.Len(t, views.Views, 2)

		// The gate resends what it never heard settle, marked a resend: it
		// finds the copies, answers settled and the store takes nothing again.
		resendUsage(t, w.alpha, stream, items...)
		walletBalance(t, w.alpha, customer, 997, 3, 1000)
		require.Equal(t, [4]uint64{3, 3, 3, 3}, storeCounts(t, w))
		settleUsage(t, w.alpha, stream, walletInput(customer, "next", 1))
		require.Equal(t, [4]uint64{4, 4, 4, 4}, storeCounts(t, w))
		fleet := quietFleet(t, w)
		nextDay(w)
		postDays(t, fleet)
		walletBalance(t, w.alpha, customer, 996, 0, 996)
		deductions := usageDeductions(t, w.alpha, customer)
		require.Len(t, deductions, 1)
		require.EqualValues(t, -4, parseCredits(t, deductions[0].Amount))
	})

	t.Run("OR-J24-S86/a-missing-acknowledgment-and-an-outage-each-recover-once", func(t *testing.T) {
		var conn *refusingInserts
		w := newWorld(t, refusable(&conn))
		holdMerges(t, w)
		customer, _ := fundedCustomer(t, w)
		walletMeter(t, w.alpha, 1)
		computeQuota(t, w.alpha)
		stream := newStream()
		// ClickHouse takes the sync's usage and the reply is lost: the sync
		// answers 503 and commits nothing, but the store is the truth for
		// usage: what it took counts, the quota included. Its resend, marked
		// one as a gate marks a batch it sent without an answer, finds the
		// copies and takes none again.
		first := walletItems(customer, 1, 3)
		conn.loseAck.Store(1)
		_, err := invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{SessionID: stream, Events: first})
		requireUnavailable(t, err)
		require.Zero(t, conn.loseAck.Load())
		storeAnswers(t, w)
		require.Equal(t, [4]uint64{3, 3, 3, 3}, storeCounts(t, w), "the store took the attempt, and its quota lines with it")
		require.EqualValues(t, qty("3"), quotaUsed(t, w, customer), "the customer's quota counts what the store took")
		resendUsage(t, w.alpha, stream, first...)
		walletBalance(t, w.alpha, customer, 997, 3, 1000)
		require.Equal(t, [4]uint64{3, 3, 3, 3}, storeCounts(t, w), "its resend took nothing again")

		// The store refuses the insert: the sync answers 503 and stores
		// nothing; once the store answers, the resend settles it once.
		conn.refuse.Store(1 << 20)
		retry := walletItems(customer, 4, 2)
		_, err = invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{SessionID: stream, Events: retry})
		requireUnavailable(t, err)
		conn.refuse.Store(0)
		storeAnswers(t, w)
		require.Equal(t, [4]uint64{3, 3, 3, 3}, storeCounts(t, w))
		walletBalance(t, w.alpha, customer, 997, 3, 1000)
		resendUsage(t, w.alpha, stream, retry...)
		walletBalance(t, w.alpha, customer, 995, 5, 1000)
		require.Equal(t, [4]uint64{5, 5, 5, 5}, storeCounts(t, w))
	})

	t.Run("OR-J24-S48/while-clickhouse-is-out-of-reach-usage-settles-nothing-and-a-metered-balance-and-its-posting-wait", func(t *testing.T) {
		var conn *downConn
		w := newWorld(t, calendarMonthsAtMonthEnd, func(w *world) {
			conn = &downConn{Conn: w.deps.ClickHouse}
			w.deps.ClickHouse = conn
		})
		walletMeter(t, w.alpha, 100)
		user, _ := fundedCustomer(t, w)
		other := billing.CustomerID(uuid.New())
		fund(t, w.alpha, other, "other", 1000)
		stream := newStream()
		settleUsage(t, w.alpha, stream, walletInput(user, "before", 1))
		walletBalance(t, w.alpha, user, 900, 100, 1000)
		fleet := quietFleet(t, w)

		conn.down.Store(true)
		_, err := invoke[*billing.SyncUsageResult](t.Context(), w.alpha, "SyncUsage", billing.SyncUsageParams{SessionID: stream, Events: []billing.UsageEvent{walletInput(user, "during", 2)}})
		requireUnavailable(t, err)
		// Pending usage is the store's: a balance with usage to post waits
		// for it, while funding still moves it.
		_, err = invoke[*billing.CreditBalance](t.Context(), w.alpha, "GetCreditBalance", user, billing.GetCreditBalanceParams{Currency: walletUnit})
		requireUnavailable(t, err)
		fund(t, w.alpha, user, "top-up", 500)
		// A balance without usage to post is PostgreSQL's alone.
		fund(t, w.alpha, other, "other-top-up", 500)
		walletBalance(t, w.alpha, other, 1500, 0, 1500)
		// The period ends: its posting fails and is retried.
		nextDay(w)
		runRegisteredFails(t, fleet, "openrails.billing_pass")
		conn.down.Store(false)
		// The store answers again once the health probe hears it.
		eventually(t, func() bool {
			_, err := invoke[*billing.CreditBalance](t.Context(), w.alpha, "GetCreditBalance", user, billing.GetCreditBalanceParams{Currency: walletUnit})
			return err == nil
		}, 45*time.Second, 200*time.Millisecond, "usage resumes after the event store's next successful probe")
		require.Empty(t, usageDeductions(t, w.alpha, user), "nothing posted without the store")

		walletBalance(t, w.alpha, user, 1400, 100, 1500)
		postDays(t, fleet)
		deductions := usageDeductions(t, w.alpha, user)
		require.Len(t, deductions, 1)
		require.EqualValues(t, -100, parseCredits(t, deductions[0].Amount), "it posts once the store answers")
		postDays(t, fleet)
		require.Len(t, usageDeductions(t, w.alpha, user), 1, "and once")
		settleUsage(t, w.alpha, stream, walletInput(user, "during", 2))
		walletBalance(t, w.alpha, user, 1200, 200, 1400)
		require.EqualValues(t, 2, storeCount(t, w, "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = {m}"), "every item settled once")
	})

	t.Run("OR-J24-S49/a-period-posts-the-price-of-its-total", func(t *testing.T) {
		t.Run("graduated-across-two-postings", func(t *testing.T) {
			w := newWorld(t, calendarMonthsAtMonthEnd)
			walletPricedMeter(t, w.alpha, tiers(catalog.TierModeGraduated, 10, 5, 10))
			customer, _ := fundedCustomer(t, w)
			stream := newStream()
			day := w.clock.Now().UTC()
			settleUsage(t, w.alpha, stream, walletInput(customer, "first", 6))
			walletBalance(t, w.alpha, customer, 940, 60, 1000)
			fleet := startFleet(t, w)
			nextDay(w)
			postDays(t, fleet)
			walletBalance(t, w.alpha, customer, 940, 0, 940)
			// Six more of the same day, reported late, are pending at their
			// marginal price: 12 units cost 110.
			second := walletInput(customer, "second", 6)
			second.Timestamp = day.Add(time.Hour)
			settleUsage(t, w.alpha, stream, second)
			walletBalance(t, w.alpha, customer, 890, 50, 940)
			// The next period's end bills them on its invoice, on a line
			// naming their period.
			nextMonth(w)
			postDays(t, fleet)
			walletBalance(t, w.alpha, customer, 890, 0, 890)
			deductions := usageDeductions(t, w.alpha, customer)
			require.Len(t, deductions, 2)
			require.EqualValues(t, -50, parseCredits(t, deductions[0].Amount), "12 units cost 110; the first posting took 60")
			require.EqualValues(t, -60, parseCredits(t, deductions[1].Amount))
			late := postedOn(t, w.alpha, deductions[0])
			require.NotEqual(t, *deductions[1].InvoiceID, late.ID, "the next period's invoice")
			same(t, []meteredLine{{meter: "compute", quantity: qty("6"), amount: 50}}, periodless(t, day, late))
		})
		t.Run("a-volume-crossing-is-credited-at-the-posting-that-takes-it", func(t *testing.T) {
			w := newWorld(t, calendarMonthsAtMonthEnd)
			walletPricedMeter(t, w.alpha, tiers(catalog.TierModeVolume, 10, 5, 10))
			customer, _ := fundedCustomer(t, w)
			stream := newStream()
			day := w.clock.Now().UTC()
			settleUsage(t, w.alpha, stream, walletInput(customer, "first", 8))
			walletBalance(t, w.alpha, customer, 920, 80, 1000)
			fleet := startFleet(t, w)
			nextDay(w)
			postDays(t, fleet)
			walletBalance(t, w.alpha, customer, 920, 0, 920)
			// 12 units cost 60 at the cheaper band: 20 less than posted. Their
			// marginal price is never below zero, so nothing is pending.
			second := walletInput(customer, "second", 4)
			second.Timestamp = day.Add(time.Hour)
			settleUsage(t, w.alpha, stream, second)
			walletBalance(t, w.alpha, customer, 920, 0, 920)
			nextMonth(w)
			postDays(t, fleet)
			walletBalance(t, w.alpha, customer, 940, 0, 940)
			deductions := usageDeductions(t, w.alpha, customer)
			require.Len(t, deductions, 2)
			require.EqualValues(t, 20, parseCredits(t, deductions[0].Amount), "the posting that takes the crossing credits it")
			fall := postedOn(t, w.alpha, deductions[0])
			require.Equal(t, [2]any{int64(-20), billing.InvoicePaid}, [2]any{parseCredits(t, fall.Total), fall.Status})
			same(t, []meteredLine{{meter: "compute", quantity: 4 * catalog.Unit, amount: -20}}, periodless(t, day, fall))
			// Its late window closing changes nothing.
			w.clock.Advance(70 * 24 * time.Hour)
			postDays(t, fleet)
			walletBalance(t, w.alpha, customer, 940, 0, 940)
			require.Len(t, usageDeductions(t, w.alpha, customer), 2)
		})
		t.Run("a-card-revision-mid-period-is-priced-card-by-card", func(t *testing.T) {
			w := newWorld(t, earlyInMonth, calendarMonths)
			_, params := walletMeter(t, w.alpha, 100)
			customer, _ := fundedCustomer(t, w)
			stream := newStream()
			settleUsage(t, w.alpha, stream, walletInput(customer, "old-card", 2))
			params.Metered.Pricing.PerUnit.UnitAmount = decCredits(300)
			price, err := invoke[*billing.Price](t.Context(), w.alpha, "CreatePrice", params)
			require.NoError(t, err)
			w.clock.advanceTo(*price.EffectiveFrom)
			settleUsage(t, w.alpha, stream, walletInput(customer, "new-card", 1))
			fleet := quietFleet(t, w)
			used := w.clock.Now()
			nextMonth(w)
			postDays(t, fleet)
			deductions := usageDeductions(t, w.alpha, customer)
			require.Len(t, deductions, 1)
			require.EqualValues(t, -500, parseCredits(t, deductions[0].Amount))
			same(t, []meteredLine{{meter: "compute", quantity: 2 * catalog.Unit, amount: 200}, {meter: "compute", quantity: catalog.Unit, amount: 300}},
				sortedLines(periodless(t, used, postedOn(t, w.alpha, deductions[0]))), "a line per price version")
		})
	})

	t.Run("OR-J24-S84/a-posting-takes-the-stores-total-less-what-posted-across-two-gates-and-a-resend", func(t *testing.T) {
		w := newWorld(t, calendarMonthsAtMonthEnd)
		walletPricedMeter(t, w.alpha, tiers(catalog.TierModeGraduated, 10, 5, 10))
		customer, _ := fundedCustomer(t, w)
		positions := func() (rows, quantity int64) {
			t.Helper()
			require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*), coalesce(sum(quantity), 0)::bigint FROM "+pgx.Identifier{w.schema, "usage_totals"}.Sanitize()+
				" WHERE merchant_id = $1", w.alpha.MerchantID().UUID()).Scan(&rows, &quantity))
			return rows, quantity
		}
		// Two gates and a resend of the first gate's batch: the store counts
		// 12 units once, priced on the period's total (10 at 10, 2 at 5).
		first := []billing.UsageEvent{walletInput(customer, "first-gate", 6)}
		gate := newStream()
		settleUsage(t, w.alpha, gate, first...)
		settleUsage(t, w.alpha, newStream(), walletInput(customer, "second-gate", 6))
		settleUsage(t, w.alpha, gate, first...)
		walletBalance(t, w.alpha, customer, 890, 110, 1000)
		rows, _ := positions()
		require.Zero(t, rows, "intake writes no running total: the store keeps it")

		fleet := quietFleet(t, w)
		used := w.clock.Now()
		nextDay(w)
		postDays(t, fleet)
		walletBalance(t, w.alpha, customer, 890, 0, 890)
		deductions := usageDeductions(t, w.alpha, customer)
		require.Len(t, deductions, 1)
		require.EqualValues(t, -110, parseCredits(t, deductions[0].Amount), "R(12) less R(0)")
		same(t, []meteredLine{{meter: "compute", quantity: 12 * catalog.Unit, amount: 110}}, periodless(t, used, postedOn(t, w.alpha, deductions[0])))
		rows, quantity := positions()
		require.Equal(t, [2]int64{1, qty("12")}, [2]int64{rows, quantity}, "the posting recorded the total it took, in micro-units")
		queued := func() (n int) {
			t.Helper()
			require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema, "usage_accounts"}.Sanitize()+" WHERE merchant_id = $1 AND post_due_at IS NOT NULL",
				w.alpha.MerchantID().UUID()).Scan(&n))
			return n
		}
		// The account stays queued, marked checked, until a check a read lag
		// later finds nothing either: a lagging read cannot dequeue usage.
		require.Equal(t, 1, queued())
		w.clock.Advance(ledger.UsageReadLag)
		postDays(t, fleet)
		require.Zero(t, queued(), "nothing is left to post")

		// Three more of that day, reported late: R(15) less R(12), once.
		late := walletInput(customer, "late", 3)
		late.Timestamp = used.Add(time.Hour)
		settleUsage(t, w.alpha, newStream(), late)
		walletBalance(t, w.alpha, customer, 875, 15, 890)
		nextMonth(w)
		postDays(t, fleet)
		postDays(t, fleet)
		deductions = usageDeductions(t, w.alpha, customer)
		require.Len(t, deductions, 2)
		require.EqualValues(t, -15, parseCredits(t, deductions[0].Amount))
		same(t, []meteredLine{{meter: "compute", quantity: 3 * catalog.Unit, amount: 15}}, periodless(t, used, postedOn(t, w.alpha, deductions[0])),
			"on the next invoice, its line naming its period")
		_, quantity = positions()
		require.EqualValues(t, qty("15"), quantity)
	})

	t.Run("OR-J24-S56/usage-is-billed-in-the-utc-period-it-falls-in-whatever-the-accounting-zone", func(t *testing.T) {
		ny, err := time.LoadLocation("America/New_York")
		require.NoError(t, err)
		w := newWorld(t, calendarMonths, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.Accounting = &billing.AccountingSettings{Timezone: "America/New_York"}
			setCfgMerchant(&w.cfg, "alpha", m)
			// 02:00 UTC on the 1st is still the month's last evening in New York.
			now := w.clock.Now().UTC()
			w.clock.Advance(time.Date(now.Year(), now.Month()+1, 1, 2, 0, 0, 0, time.UTC).Sub(now))
		})
		walletMeter(t, w.alpha, 100)
		customer, _ := fundedCustomer(t, w)
		month, end := monthOf(w.clock.Now())
		settleUsage(t, w.alpha, newStream(), walletInput(customer, "last-evening", 2))
		fleet := quietFleet(t, w)
		postDays(t, fleet)
		require.Empty(t, usageDeductions(t, w.alpha, customer), "its period has just begun")
		// New York's month ends: its day and month are not the period.
		local := w.clock.Now().In(ny)
		midnight := time.Date(local.Year(), local.Month()+1, 1, 0, 0, 0, 0, ny)
		w.clock.advanceTo(midnight.Add(time.Minute))
		postDays(t, fleet)
		require.Empty(t, usageDeductions(t, w.alpha, customer), "New York's midnight posts nothing")
		nextMonth(w)
		postDays(t, fleet)
		deductions := usageDeductions(t, w.alpha, customer)
		require.Len(t, deductions, 1)
		require.EqualValues(t, -200, parseCredits(t, deductions[0].Amount))
		invoice := postedOn(t, w.alpha, deductions[0])
		require.True(t, invoice.Usage.PeriodStartsAt.Equal(month) && invoice.Usage.PeriodEndsAt.Equal(end), "the UTC month that holds it: %s to %s",
			invoice.Usage.PeriodStartsAt, invoice.Usage.PeriodEndsAt)
	})

	t.Run("OR-J24-S57/usage-history-folds-into-the-merchants-days-and-regroups-when-its-zone-changes", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		// Usage is priced by calendar month: the next month's start ends its
		// period.
		_, err := a.alphaRemote.Merchant().Update(t.Context(), billing.UpdateMerchantConfigurationParams{
			MerchantSettings: &billing.MerchantSettings{BillingPeriodBoundary: "calendar_month"}})
		require.NoError(t, err)
		zone := func(name string) {
			t.Helper()
			_, err := a.alphaRemote.Merchant().Update(t.Context(), billing.UpdateMerchantConfigurationParams{
				MerchantSettings: &billing.MerchantSettings{Accounting: &billing.AccountingSettings{Timezone: name}}})
			require.NoError(t, err)
		}
		zone("Asia/Kolkata")
		kolkata, err := time.LoadLocation("Asia/Kolkata")
		require.NoError(t, err)
		pricedMeter(t, a.alphaRemote, tiersIn("USD", catalog.TierModeGraduated, 100, 50, 3))
		alice := billing.CustomerID(uuid.MustParse(a.alice.ID))
		// 23:30 on the 10th in Kolkata is 18:00 UTC; 00:30 on the 11th is
		// 19:00 UTC, the same UTC day.
		now := a.clock.Now().In(kolkata)
		evening := time.Date(now.Year(), now.Month()+1, 10, 23, 30, 0, 0, kolkata)
		a.clock.advanceTo(evening)
		stream := newStream()
		settleUsage(t, a.alphaRemote, stream, usageInput(alice, "late-evening", 2))
		a.clock.Advance(time.Hour)
		settleUsage(t, a.alphaRemote, stream, usageInput(alice, "after-midnight", 4))
		report := func(day time.Time) billing.UsageRow {
			t.Helper()
			q := url.Values{"currency": {"USD"}, "from": {day.Format(time.RFC3339)}, "to": {day.Add(time.Minute).Format(time.RFC3339)}}
			status, raw := a.request(t, http.MethodGet, "/v1/me/usage?"+q.Encode(), a.aliceToken, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			var page billing.Usage
			require.NoError(t, json.Unmarshal(raw, &page))
			require.Len(t, page.Data, 1)
			return page.Data[0]
		}
		// 2 units at 100; then 1 more at 100 and 3 at 50.
		first, second := report(evening), report(evening.Add(time.Hour))
		require.Equal(t, [2]int64{1, 200}, [2]int64{first.EventCount, parseUSD(t, first.Amount)}, "23:30 is the 10th in Kolkata")
		require.Equal(t, [2]int64{1, 250}, [2]int64{second.EventCount, parseUSD(t, second.Amount)}, "00:30 is the 11th")

		// The same history read in UTC is one day.
		zone("UTC")
		utc := report(evening)
		require.Equal(t, [2]int64{2, 450}, [2]int64{utc.EventCount, parseUSD(t, utc.Amount)}, "a zone change regroups the past")

		fleet := quietFleet(t, a.world)
		nextMonth(a.world)
		postDays(t, fleet)
		require.EqualValues(t, parseUSD(t, first.Amount)+parseUSD(t, second.Amount), owed(t, a.alphaRemote, alice), "the days sum to what posts")
	})

	t.Run("OR-J24-S50/late-usage-after-its-period-posted-posts-the-difference-on-the-next-invoice", func(t *testing.T) {
		w := newWorld(t, earlyInMonth, calendarMonths)
		usageMeter(t, w.alpha, 100)
		customer := billing.CustomerID(uuid.New())
		fleet := quietFleet(t, w)
		stream := newStream()
		occurred := w.clock.Now().UTC()
		settleUsage(t, w.alpha, stream, usageInput(customer, "in-month", 2))
		nextMonth(w)
		postDays(t, fleet)
		require.EqualValues(t, 200, owed(t, w.alpha, customer))
		// Late, and still within the 35-day ingest window of its occurrence.
		w.clock.Advance(2 * 24 * time.Hour)
		late := usageInput(customer, "late", 1)
		late.Timestamp = occurred
		settleUsage(t, w.alpha, stream, late)
		postDays(t, fleet)
		require.EqualValues(t, 200, owed(t, w.alpha, customer), "the late item waits for the next period's end")
		nextMonth(w)
		postDays(t, fleet)
		require.EqualValues(t, 300, owed(t, w.alpha, customer))
		invoices := periodUsageInvoices(t, w.alpha, customer)
		require.Len(t, invoices, 2)
		require.Equal(t, [2]int64{200, 100}, [2]int64{parseUSD(t, invoices[0].Total), parseUSD(t, invoices[1].Total)})
		same(t, []meteredLine{{meter: "compute", quantity: catalog.Unit, amount: 100}}, periodless(t, occurred, &invoices[1]), "its line names its own period")
	})

	t.Run("OR-J24-S51/every-allowance-kind-takes-synced-usage-in-the-window-it-was-admitted-in", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
  work-fixed: {event_type: work, value_property: units, aggregation: sum}
  work-week: {event_type: work, value_property: units, aggregation: sum}
  work-period: {event_type: work, value_property: units, aggregation: sum}
  work-ever: {event_type: work, value_property: units, aggregation: sum}
allowances:
  fixed: {meter: work-fixed, amount: "0", levels: [{entitlement: plan, amount: "100"}], usage_period: {interval: "1 hour"}}
  week: {meter: work-week, amount: "0", levels: [{entitlement: plan, amount: "100"}], usage_period: {interval: "1 week"}}
  rolling: {meter: work, amount: "0", levels: [{entitlement: plan, amount: "100"}], usage_period: {interval: "10 minutes", kind: rolling}}
  rate: {meter: work, amount: "0", levels: [{entitlement: plan, amount: "600"}], usage_period: {interval: "10 minutes", kind: rate}}
  period: {meter: work-period, amount: "0", levels: [{entitlement: plan, amount: "100"}], usage_period: {interval: billing_period}}
  ever: {meter: work-ever, amount: "0", levels: [{entitlement: plan, amount: "100"}]}
products:
  plan: {display_name: Plan, entitlements: [plan]}
`)
		customer := clearCustomer(t, w.clock.Now(), 2*time.Hour, "1 week")
		grantAllowanceProduct(t, w.alpha, customer, "plan", 24*90)
		stream := newStream()
		admitted := w.clock.Now().UTC()
		settleUsage(t, w.alpha, stream, workReport(customer, "first", 10))
		for _, key := range []string{"fixed", "week", "rolling", "rate", "period", "ever"} {
			require.EqualValues(t, 10*catalog.Unit, parseQty(t, customerAllowance(t, w.alpha, customer, key).Used), key)
		}
		// The metered entitlements read it from the store's windows, one line
		// each, and PostgreSQL stores nothing of it; the counters (the hour,
		// rolling and rate) counted it in Redis.
		require.Empty(t, storedBalances(t, w, customer))
		require.EqualValues(t, qty("30"), readUsage(t, w, w.alpha.MerchantID()).Units)
		// The rate allowance drains at its capacity per window: 600 in 600 s.
		w.clock.Advance(2 * time.Minute)
		require.Zero(t, parseQty(t, customerAllowance(t, w.alpha, customer, "rate").Used))
		require.EqualValues(t, 10*catalog.Unit, parseQty(t, customerAllowance(t, w.alpha, customer, "rolling").Used))
		// Past the customer's hour, an item admitted before it is taken in the
		// window it was admitted in, not from the next one's refill.
		w.clock.Advance(time.Hour)
		before := workReport(customer, "admitted-before-the-reset", 5)
		before.AdmittedAt = &admitted
		settleUsage(t, w.alpha, stream, before)
		require.Zero(t, parseQty(t, customerAllowance(t, w.alpha, customer, "fixed").Used), "the new window")
		require.Equal(t, decQty(qty("15")), customerAllowance(t, w.alpha, customer, "week").Used, "the week it was admitted in")
		require.EqualValues(t, 15*catalog.Unit, parseQty(t, customerAllowance(t, w.alpha, customer, "ever").Used))
		require.Zero(t, parseQty(t, customerAllowance(t, w.alpha, customer, "rolling").Used), "the rolling window passed")
	})

	t.Run("OR-J24-S52/a-database-starts-without-its-store-and-its-usage-waits-for-the-store-to-post-once", func(t *testing.T) {
		w := newWorld(t, calendarMonthsAtMonthEnd)
		walletMeter(t, w.alpha, 100)
		customer, _ := fundedCustomer(t, w)
		settleUsage(t, w.alpha, newStream(), walletInput(customer, "pending", 2))
		other := billing.CustomerID(uuid.New())
		fund(t, w.alpha, other, "funded", 500)
		ctx := t.Context()
		require.NoError(t, w.engine.Close(context.Background()))
		w.engine = nil

		// Without its store the deployment starts: new usage is refused, and
		// usage not yet posted is the store's alone, so its customer's
		// balance and posting wait for it; another balance reads as before.
		without := w.deps
		without.ClickHouse = nil
		degraded, err := embedded.New(ctx, w.cfg, without)
		require.NoError(t, err)
		client, err := declaredMerchant(degraded, "alpha")
		require.NoError(t, err)
		// Applying an unrelated document without ClickHouse must preserve the
		// dormant meter and its terms for the next store attachment.
		applied, err := declare(t, client, &catalog.Application{
			SchemaVersion: catalog.ApplicationSchemaVersion,
			Products:      map[string]catalog.ApplyProduct{"standalone": {DisplayName: catalog.Value("Standalone product")}},
		})
		require.NoError(t, err)
		require.Empty(t, applied.Failed)
		require.Equal(t, 1, applied.ProductsChanged)
		_, err = invoke[*billing.SyncUsageResult](ctx, client, "SyncUsage", billing.SyncUsageParams{SessionID: newStream(), Events: []billing.UsageEvent{walletInput(other, "metered", 1)}})
		requireNoStore(t, err)
		_, err = invoke[*billing.CreditBalance](ctx, client, "GetCreditBalance", customer, billing.GetCreditBalanceParams{Currency: walletUnit})
		requireNoStore(t, err)
		walletBalance(t, client, other, 500, 0, 500)
		w.engine = degraded
		fleet := quietFleet(t, w)
		nextDay(w)
		require.True(t, runPass(t, fleet), "the period's posting needs the store")
		require.Empty(t, usageDeductions(t, client, customer))
		var queued bool
		require.NoError(t, w.pool.QueryRow(ctx, "SELECT post_due_at IS NOT NULL FROM "+pgx.Identifier{w.schema, "usage_accounts"}.Sanitize()+
			" WHERE merchant_id = $1 AND customer_id = $2 AND currency = $3", w.alpha.MerchantID().UUID(), customer.UUID(), walletUnit).Scan(&queued))
		require.True(t, queued, "the account stays queued")
		_, err = client.UsageSessions().Start(ctx, billing.StartUsageSessionParams{Reference: "without-the-store", CustomerID: other, Currency: walletUnit, RatePerHour: decCredits(3600)})
		require.NoError(t, err, "running charges need only PostgreSQL")
		require.NoError(t, fleet.Stop(ctx))
		require.NoError(t, degraded.Close(context.Background()))
		w.engine = nil

		// Back with its store, the usage posts once.
		restored, err := embedded.New(ctx, w.cfg, w.deps)
		require.NoError(t, err)
		w.engine = restored
		client, err = declaredMerchant(restored, "alpha")
		require.NoError(t, err)
		fleet = quietFleet(t, w)
		require.False(t, runPass(t, fleet))
		walletBalance(t, client, customer, 800, 0, 800)
		deductions := usageDeductions(t, client, customer)
		require.Len(t, deductions, 1)
		require.EqualValues(t, -200, parseCredits(t, deductions[0].Amount))
		require.NoError(t, fleet.Stop(ctx))
		require.NoError(t, restored.Close(context.Background()))
		w.engine = nil

		// A lost store: an empty one is refused until usage attach records it.
		emptied := w.cfg
		emptied.ClickHouse.Database = w.schema + "_replacement"
		require.ErrorContains(t, openrailsNewErr(ctx, emptied, w.deps), "empty or different ClickHouse")
		attach := map[string]any{"clickhouse": map[string]string{"url": "clickhouse://" + os.Getenv("OPENRAILS_CRITICAL_CLICKHOUSE_ADDR") + "/" + emptied.ClickHouse.Database}}
		t.Cleanup(func() {
			_ = w.deps.ClickHouse.Exec(context.Background(), "DROP DATABASE IF EXISTS `"+emptied.ClickHouse.Database+"` SYNC")
		})
		out, err := hostCLICommand(t, w, attach, "usage", "attach").CombinedOutput()
		require.NoError(t, err, string(out))
		engine, err := embedded.New(ctx, emptied, w.deps)
		require.NoError(t, err)
		w.engine = engine
		client, err = declaredMerchant(engine, "alpha")
		require.NoError(t, err)
		settleUsage(t, client, newStream(), walletInput(other, "after-the-attach", 1))
		walletBalance(t, client, other, 400, 100, 500)
	})

	t.Run("OR-J24-S53/erasure-clears-invoker-and-properties-and-keeps-quantities-and-money", func(t *testing.T) {
		a := newAuthorityWorld(t, func(w *world) { w.deps.UserInfo = nil })
		walletMeter(t, a.alpha, 100)
		customer := keptCustomer(t, a, "erased")
		fund(t, a.alpha, customer, "erased-funds", 1000)
		settleUsage(t, a.alpha, newStream(), walletInput(customer, "personal", 2))
		walletBalance(t, a.alpha, customer, 800, 200, 1000)
		w := a.world
		require.EqualValues(t, 1, storeCount(t, w, "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = {m} AND invoker != '' AND properties != ''"))

		// A sync's commit fails after the store took its usage: its copy,
		// personal too, waits for the gate's resend.
		stream := newStream()
		queued := []billing.UsageEvent{walletInput(customer, "queued-personal", 1)}
		failAfterStore(t, stream)
		_, err := invoke[*billing.SyncUsageResult](t.Context(), a.alpha, "SyncUsage", billing.SyncUsageParams{SessionID: stream, Events: queued})
		require.Error(t, err)

		// The store's part is a job River retries until the store answers; it
		// clears every copy the store holds.
		events := erasureEvents(t, w)
		{
			_, err := a.alphaRemote.Customers().Delete(t.Context(), customer)
			require.NoError(t, err)
		}
		for kind := awaitErasure(t, events); kind != river.EventKindJobCompleted; kind = awaitErasure(t, events) {
			require.Equal(t, river.EventKindJobSnoozed, kind)
			w.clock.Advance(time.Minute)
		}
		personal := "SELECT count() FROM {db}.usage_events WHERE merchant_id = {m} AND (invoker != '' OR properties != '')"
		require.Zero(t, storeCount(t, w, personal), "no copy as stored keeps them")

		// The gate resends what it carried, invoker and properties included: the
		// sync finds the erased copy and takes nothing again.
		resendUsage(t, a.alpha, stream, queued...)
		require.Zero(t, storeCount(t, w, personal), "the resend stored nothing personal again")
		require.EqualValues(t, 2, storeCount(t, w, "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = {m}"))
		require.EqualValues(t, qty("3"), readUsage(t, w, w.alpha.MerchantID()).Quantity, "quantities stay")
		walletBalance(t, a.alpha, customer, 700, 300, 1000)
	})

	t.Run("OR-J24-S233/a-copy-erased-before-its-resend-counts-what-it-measured-in-every-allowance", func(t *testing.T) {
		// An event is measured once, when the store takes it: its rate
		// allowances count then, and its other allowances read the windows
		// stamped on it. The erasure clears the copy's properties, which
		// carry the units the meter reads; its resend still counts them.
		a := newAuthorityWorld(t, func(w *world) { w.deps.UserInfo = nil })
		applyAllowances(t, a.alpha, `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
  work-ever: {event_type: work, value_property: units, aggregation: sum}
allowances:
  rolling: {meter: work, amount: "0", levels: [{entitlement: plan, amount: "100"}], usage_period: {interval: "1 hour", kind: rolling}}
  ever: {meter: work-ever, amount: "0", levels: [{entitlement: plan, amount: "100"}]}
products:
  plan: {display_name: Plan, entitlements: [plan]}
`)
		customer := keptCustomer(t, a, "erased-work")
		grantAllowanceProduct(t, a.alpha, customer, "plan", 24*90)
		w := a.world
		stream := newStream()
		queued := []billing.UsageEvent{workReport(customer, "erased-work", 10)}
		failAfterStore(t, stream)
		_, err := invoke[*billing.SyncUsageResult](t.Context(), a.alpha, "SyncUsage", billing.SyncUsageParams{SessionID: stream, Events: queued})
		require.Error(t, err)

		events := erasureEvents(t, w)
		{
			_, err := a.alphaRemote.Customers().Delete(t.Context(), customer)
			require.NoError(t, err)
		}
		for kind := awaitErasure(t, events); kind != river.EventKindJobCompleted; kind = awaitErasure(t, events) {
			require.Equal(t, river.EventKindJobSnoozed, kind)
			w.clock.Advance(time.Minute)
		}
		require.Zero(t, storeCount(t, w, "SELECT count() FROM {db}.usage_events WHERE merchant_id = {m} AND properties != ''"), "the copy keeps no units to measure")

		resendUsage(t, a.alpha, stream, queued...)
		for _, key := range []string{"rolling", "ever"} {
			require.EqualValues(t, 10*catalog.Unit, parseQty(t, customerAllowance(t, a.alpha, customer, key).Used), "%s counts the erased copy's units", key)
		}
	})

	t.Run("OR-J24-S54/an-archive-carries-the-merchants-usage-and-restores-it-into-an-empty-store", func(t *testing.T) {
		source := newWorld(t)
		product, _ := walletMeter(t, source.alpha, 100)
		computeQuota(t, source.alpha)
		fixed, err := invoke[*billing.Price](t.Context(), source.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "checkout",
			Kind: catalog.PriceFixed, Currency: "USD", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(123)}})
		require.NoError(t, err)
		meter, err := invoke[*billing.Meter](t.Context(), source.alpha, "GetMeter", "compute")
		require.NoError(t, err)
		require.NotNil(t, meter.PriceID)
		initial, err := invoke[*billing.Price](t.Context(), source.alpha, "GetPrice", *meter.PriceID)
		require.NoError(t, err)
		customer, _ := fundedCustomer(t, source)
		// A live stream refuses the archive: this one closes.
		syncUsage(t, source.alpha, billing.SyncUsageParams{SessionID: newStream(), Close: true, Events: []billing.UsageEvent{walletInput(customer, "archived", 3)}})
		walletBalance(t, source.alpha, customer, 700, 300, 1000)
		withdrawn, err := invoke[*billing.Price](t.Context(), source.alpha, "UpdatePrice", initial.ID, billing.UpdatePriceParams{
			Archived: catalog.Value(true), ExpectedRevision: &initial.Revision})
		require.NoError(t, err)
		require.Greater(t, withdrawn.Revision, initial.Revision)
		archive := archiveBytes(t, source.alpha)

		_, refused := archiveTarget(t, source, withoutEventStore)
		_, err = importArchive(t.Context(), refused, bytes.NewReader(archive))
		require.Error(t, err, "usage needs an event store")

		// Leftover ClickHouse usage with an empty PostgreSQL destination and no
		// completed restore receipt is treated as an orphan of a crashed restore
		// (whether raw events or limit rollups alone), deleted, and replaced.
		orphanEvents, client := archiveTarget(t, source)
		require.NoError(t, orphanEvents.deps.ClickHouse.Exec(t.Context(), "INSERT INTO `"+orphanEvents.schema+"`.usage_events (merchant_id, event_id, customer_id, currency, event_type, outcome, occurred_at, admitted_at, ingested_at) VALUES (toUUID(?), generateUUIDv4(), toUUID(?), 'USD', 'compute', 'succeeded', now64(6), now64(6), now64(6))",
			source.alpha.MerchantID().String(), customer.String()))
		_, err = importArchive(t.Context(), client, bytes.NewReader(archive))
		require.NoError(t, err, "orphan ClickHouse usage with empty Postgres is cleaned and retried")
		require.EqualValues(t, 1, storeCount(t, orphanEvents, "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = toUUID('"+source.alpha.MerchantID().String()+"')"))

		orphanLimits, client := archiveTarget(t, source)
		require.NoError(t, orphanLimits.deps.ClickHouse.Exec(t.Context(), "INSERT INTO `"+orphanLimits.schema+"`.limit_usage (merchant_id, customer_id, limit_key, window_starts_at, units) VALUES (toUUID(?), toUUID(?), 'compute-quota', now64(6), 7000000)",
			source.alpha.MerchantID().String(), customer.String()))
		_, err = importArchive(t.Context(), client, bytes.NewReader(archive))
		require.NoError(t, err, "orphan limit_usage rollup with empty Postgres is cleaned and replaced")
		require.EqualValues(t, 3*catalog.Unit, parseQty(t, customerAllowance(t, client, customer, "compute-quota").Used), "orphan limit_usage must not remain after restore")

		occupied, client := archiveTarget(t, source)
		_, err = client.Customers().Create(t.Context(), billing.CreateCustomerParams{CustomerID: billing.CustomerID(uuid.New())})
		require.NoError(t, err)
		require.NoError(t, occupied.deps.ClickHouse.Exec(t.Context(), "INSERT INTO `"+occupied.schema+"`.usage_events (merchant_id, event_id, customer_id, currency, event_type, outcome, occurred_at, admitted_at, ingested_at) VALUES (toUUID(?), generateUUIDv4(), toUUID(?), 'USD', 'compute', 'succeeded', now64(6), now64(6), now64(6))",
			source.alpha.MerchantID().String(), customer.String()))
		_, err = importArchive(t.Context(), client, bytes.NewReader(archive))
		var refusedArchive *billing.StatusError
		require.ErrorAs(t, err, &refusedArchive)
		require.Equal(t, billing.CodeBillingArchiveNotEmpty, refusedArchive.Code, "occupied Postgres refuses restore without clearing ClickHouse")
		require.EqualValues(t, 1, storeCount(t, occupied, "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = toUUID('"+source.alpha.MerchantID().String()+"')"))

		target, client := archiveTarget(t, source)
		merchantLiteral := "toUUID('" + source.alpha.MerchantID().String() + "')"
		events := "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = " + merchantLiteral
		otherMerchantUsage := "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = {m}"
		require.NoError(t, target.deps.ClickHouse.Exec(t.Context(), "INSERT INTO `"+target.schema+"`.usage_events (merchant_id, event_id, customer_id, currency, event_type, outcome, occurred_at, admitted_at, ingested_at) VALUES (toUUID(?), generateUUIDv4(), toUUID(?), 'USD', 'compute', 'succeeded', now64(6), now64(6), now64(6))",
			target.alpha.MerchantID().String(), customer.String()))
		controlChanges := func() (n int) {
			require.NoError(t, target.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{target.schema, "merchant_config_changes"}.Sanitize()+
				" WHERE merchant_id=$1", client.MerchantID().UUID()).Scan(&n))
			return n
		}
		changesBefore := controlChanges()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ctx = db.WithCommitGuard(ctx, func(context.Context, pgx.Tx) error {
			require.EqualValues(t, 1, storeCount(t, target, events), "the batch has reached ClickHouse before PostgreSQL commits")
			cancel()
			return context.Canceled
		})
		runtime := engine.Graph(target.engine).Runtime
		_, err = merchantarchive.Restore(ctx, runtime.DB, runtime.Clock, client.MerchantID(), bytes.NewReader(archive))
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, changesBefore, controlChanges(), "a canceled restore leaves the controls as they were")
		require.Zero(t, storeCount(t, target, events), "a canceled restore leaves no imported usage")
		require.EqualValues(t, 1, storeCount(t, target, otherMerchantUsage), "cleanup preserves another merchant's usage")

		_, err = importArchive(t.Context(), client, bytes.NewReader(archive))
		require.NoError(t, err)
		restored, err := invoke[*billing.Price](t.Context(), client, "GetPrice", withdrawn.ID)
		require.NoError(t, err)
		require.Equal(t, withdrawn.Revision, restored.Revision)
		require.False(t, restored.Archived)
		require.NotNil(t, withdrawn.EffectiveUntil)
		require.NotNil(t, restored.EffectiveUntil)
		sameInstant(t, *withdrawn.EffectiveUntil, *restored.EffectiveUntil)
		require.Equal(t, withdrawn.Metered, restored.Metered)
		restoredFixed, err := invoke[*billing.Price](t.Context(), client, "GetPrice", fixed.ID)
		require.NoError(t, err)
		require.Equal(t, fixed.FixedPriceTerms, restoredFixed.FixedPriceTerms)
		// The restored key keeps its revision for the next prospective version.
		start := target.clock.Now().Add(time.Hour).UTC().Truncate(time.Microsecond)
		next := billing.CreatePriceParams{
			ProductID: restored.ProductID, Key: restored.Key, Kind: restored.Kind, Currency: restored.Currency,
			Metered: restored.Metered, EffectiveFrom: &start, ExpectedRevision: &initial.Revision,
		}
		_, err = client.Catalog().CreatePrice(t.Context(), next)
		require.ErrorIs(t, err, billing.ErrConflict)
		next.ExpectedRevision = &restored.Revision
		successor, err := client.Catalog().CreatePrice(t.Context(), next)
		require.NoError(t, err)
		require.NotEqual(t, restored.ID, successor.ID)
		sameInstant(t, start, *successor.EffectiveFrom)
		walletBalance(t, client, customer, 700, 300, 1000)
		require.EqualValues(t, 1, storeCount(t, target, events))
		// The destination reads the usage the source does, and still does once
		// its rollup job has run: the restored events are dated before any
		// window the job passes over.
		mid := source.alpha.MerchantID()
		billed := readUsage(t, source, mid)
		require.Equal(t, billedUsage{Requests: 1, Quantity: qty("3"), PeriodQuantity: qty("3"), Units: qty("3")}, billed, "the quota's usage is its limit units in the store")
		quota := customerAllowance(t, source.alpha, customer, "compute-quota")
		require.EqualValues(t, 3*catalog.Unit, parseQty(t, quota.Used))
		same(t, quota, customerAllowance(t, client, customer, "compute-quota"), "the quota's balance moved with the book")
		require.Equal(t, billed, readUsage(t, target, mid))
		rollUp(t, target)
		require.Equal(t, billed, readUsage(t, target, mid), "after the destination's rollup job")
		walletBalance(t, client, customer, 700, 300, 1000)
		var positions int64
		require.NoError(t, target.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{target.schema, "usage_totals"}.Sanitize()+" WHERE merchant_id = $1",
			source.alpha.MerchantID().UUID()).Scan(&positions))
		require.Zero(t, positions, "nothing posted: the pending 300 is the restored store's total")
	})

	t.Run("OR-J24-S55/equal-stream-ids-and-numbers-under-two-merchants-stay-apart", func(t *testing.T) {
		w := newWorld(t)
		walletMeter(t, w.alpha, 100)
		walletMeter(t, w.beta, 100)
		customer := billing.CustomerID(uuid.New())
		fund(t, w.alpha, customer, "alpha", 1000)
		_, err := w.beta.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(1000), Source: "critical", SourceID: "beta"}})
		require.NoError(t, err)
		stream := newStream()
		settleUsage(t, w.alpha, stream, walletInput(customer, "same", 2))
		settleUsage(t, w.beta, stream, walletInput(customer, "same", 3))
		walletBalance(t, w.alpha, customer, 800, 200, 1000)
		walletBalance(t, w.beta, customer, 700, 300, 1000)
		require.EqualValues(t, 1, storeCount(t, w, "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = {m}"))
		require.EqualValues(t, 2, storeCount(t, w, "SELECT count() FROM {db}.usage_events FINAL"), "each merchant's item is its own event")
	})

	t.Run("OR-J24-S67/history-is-utc-quarter-hours-grouped-into-the-zones-days-as-read-a-25-hour-day-a-zone-change-and-burn-included", func(t *testing.T) {
		newYork, err := time.LoadLocation("America/New_York")
		require.NoError(t, err)
		// The next New York day of 25 hours, when its clocks fall back.
		day := calendarDayStart(time.Now().Add(24*time.Hour), newYork)
		for day.AddDate(0, 0, 1).Sub(day) != 25*time.Hour {
			day = day.AddDate(0, 0, 1)
		}
		next := day.AddDate(0, 0, 1)
		a, _ := newPSPWorld(t)
		zone := func(name string) {
			t.Helper()
			_, err := a.alphaRemote.Merchant().Update(t.Context(), billing.UpdateMerchantConfigurationParams{
				MerchantSettings: &billing.MerchantSettings{Accounting: &billing.AccountingSettings{Timezone: name}}})
			require.NoError(t, err)
		}
		zone("America/New_York")
		a.clock.advanceTo(next.Add(time.Hour))
		walletMeter(t, a.alpha, 100)
		customer, _ := fundedCustomer(t, a.world)
		// Its first and 25th hours, an hour between, and the next day's first.
		at := []time.Time{day.Add(30 * time.Minute), day.Add(12 * time.Hour), next.Add(-30 * time.Minute), next.Add(30 * time.Minute)}
		units := []int64{2, 3, 4, 2}
		var items []billing.UsageEvent
		for i := range at {
			u := walletInput(customer, fmt.Sprintf("hour-%d", i), units[i])
			u.Timestamp = at[i]
			items = append(items, u)
		}
		// A stream minted now by the world's clock, a year ahead of the real one.
		settleUsage(t, a.alpha, streamMintedAt(a.clock.Now()), items...)
		w := a.world
		store, ctx := usageStore(t, w)
		history, err := store.UsageHistory(ctx, allTime)
		require.NoError(t, err)
		buckets := map[time.Time]bool{}
		for _, b := range history {
			require.True(t, b.BucketAt.Equal(b.BucketAt.Truncate(eventstore.HistoryBucket)), "buckets are whole UTC quarter hours: %s", b.BucketAt)
			if b.Meter == "" {
				buckets[b.BucketAt] = true
			}
		}
		require.Len(t, buckets, 4, "one row a quarter hour")

		// Read by day, an hour counts on the day of the zone it starts in.
		days := func(in *time.Location) map[string]int64 {
			t.Helper()
			out := map[string]int64{}
			q := billing.QueryMetricsParams{Measures: []string{"usage_units", "usage_charged"}, By: []string{"time"}, Grain: "day",
				Range: &billing.MetricsRange{From: day.In(in).AddDate(0, 0, -1).Format(time.DateOnly), To: next.In(in).AddDate(0, 0, 2).Format(time.DateOnly)}}
			for _, row := range metricTable(t, a.alpha, q) {
				for _, measure := range q.Measures {
					if v := whole(t, row[measure]); v != 0 {
						out[fmt.Sprint(row["time"], " ", measure)] = v
					}
				}
			}
			return out
		}
		want := func(in *time.Location) map[string]int64 {
			out := map[string]int64{}
			for i := range at {
				key := calendarDayStart(at[i].Truncate(15*time.Minute), in).UTC().Format(time.RFC3339)
				out[key+" usage_units"]++
				out[key+" usage_charged"] += units[i] * 100
			}
			return out
		}
		first, second := day.UTC().Format(time.RFC3339), next.UTC().Format(time.RFC3339)
		require.Equal(t, map[string]int64{first + " usage_units": 3, first + " usage_charged": 900, second + " usage_units": 1, second + " usage_charged": 200},
			days(newYork), "the 25-hour day holds its 25th hour")
		require.Equal(t, want(newYork), days(newYork))

		// Burn reads the same days: 1,100 used in a week leaves the 1,000 funded
		// under a week.
		risk := metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"customers_at_depletion_risk"},
			Range: &billing.MetricsRange{From: day.Format(time.DateOnly), To: next.AddDate(0, 0, 1).Format(time.DateOnly)}})
		require.EqualValues(t, 1, whole(t, only(t, risk)["customers_at_depletion_risk"]))

		// A zone change regroups all of it.
		zone("UTC")
		require.Equal(t, want(time.UTC), days(time.UTC))
		require.NotEqual(t, want(newYork), want(time.UTC), "New York's days and UTC's differ here")
	})

	t.Run("OR-J24-S68/usage-properties-past-4-kib-of-compact-json-are-refused-alone", func(t *testing.T) {
		w := newWorld(t)
		walletMeter(t, w.alpha, 100)
		customer, _ := fundedCustomer(t, w)
		room := billing.MaxUsagePropertiesBytes - len(`{"note":"","units":1}`)
		fits, over := walletInput(customer, "fits", 1), walletInput(customer, "over", 2)
		fits.Properties, over.Properties = billing.UsageProperties{"units": 1, "note": strings.Repeat("a", room)}, billing.UsageProperties{"units": 2, "note": strings.Repeat("a", room+1)}
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{SessionID: newStream(), Events: []billing.UsageEvent{fits, over}})
		require.Len(t, out.Refused, 1)
		refused := refusedItem(t, out, 1)
		require.Equal(t, http.StatusBadRequest, refused.Status)
		require.Equal(t, billing.CodeInvalidParam, refused.Error.Code)
		require.Equal(t, "events[1].properties", *refused.Error.Param)
		require.EqualValues(t, 1, storeCount(t, w, "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = {m} AND outcome != 'refused'"), "the event that fits is stored")
		require.EqualValues(t, billing.MaxUsagePropertiesBytes, storeCount(t, w, "SELECT toUInt64(max(length(properties))) FROM {db}.usage_events FINAL WHERE merchant_id = {m}"))
		require.EqualValues(t, 1, storeCount(t, w, "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = {m} AND outcome = 'refused' AND refusal = 'invalid_param' AND properties = ''"),
			"the store keeps the refused event with its code and without what made it too large")
		walletBalance(t, w.alpha, customer, 900, 100, 1000)
	})
}

func TestUsageRestoreCrashRecovery(t *testing.T) {
	t.Run("OR-J31-S33/a-restore-cleans-orphan-clickhouse-usage-of-a-crashed-restore-while-occupied-postgres-still-refuses", func(t *testing.T) {
		source := newWorld(t)
		walletMeter(t, source.alpha, 100)
		computeQuota(t, source.alpha)
		customer, _ := fundedCustomer(t, source)
		syncUsage(t, source.alpha, billing.SyncUsageParams{SessionID: newStream(), Close: true, Events: []billing.UsageEvent{walletInput(customer, "archived", 3)}})
		walletBalance(t, source.alpha, customer, 700, 300, 1000)
		archive := archiveBytes(t, source.alpha)

		// Part A: simulate a crashed restore that wrote partial usage rows
		// into ClickHouse (both usage_events and limit_usage) before exiting
		// while PostgreSQL rolled back, leaving no billing rows and no
		// completed restore receipt. Another merchant's usage must stay intact.
		crashed, client := archiveTarget(t, source)
		mid := source.alpha.MerchantID()
		merchantLiteral := "toUUID('" + mid.String() + "')"
		events := "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = " + merchantLiteral
		otherMerchantUsage := "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = {m}"
		require.NoError(t, crashed.deps.ClickHouse.Exec(t.Context(), "INSERT INTO `"+crashed.schema+"`.usage_events (merchant_id, event_id, customer_id, currency, event_type, outcome, occurred_at, admitted_at, ingested_at) VALUES (toUUID(?), generateUUIDv4(), toUUID(?), 'USD', 'compute', 'succeeded', now64(6), now64(6), now64(6))",
			crashed.alpha.MerchantID().String(), customer.String()))
		require.NoError(t, crashed.deps.ClickHouse.Exec(t.Context(), "INSERT INTO `"+crashed.schema+"`.usage_events (merchant_id, event_id, customer_id, currency, event_type, outcome, occurred_at, admitted_at, ingested_at) VALUES (toUUID(?), generateUUIDv4(), toUUID(?), 'USD', 'compute', 'succeeded', now64(6), now64(6), now64(6))",
			mid.String(), customer.String()))
		require.NoError(t, crashed.deps.ClickHouse.Exec(t.Context(), "INSERT INTO `"+crashed.schema+"`.limit_usage (merchant_id, customer_id, limit_key, window_starts_at, units) VALUES (toUUID(?), toUUID(?), 'compute-quota', now64(6), 77000000)",
			mid.String(), customer.String()))

		_, err := importArchive(t.Context(), client, bytes.NewReader(archive))
		require.NoError(t, err, "orphan ClickHouse usage with empty Postgres and no completed restore receipt must be cleaned and retried")
		require.EqualValues(t, 1, storeCount(t, crashed, events), "only the archive's event remains after orphan cleanup")
		require.EqualValues(t, 1, storeCount(t, crashed, otherMerchantUsage), "orphan cleanup preserves another merchant's usage")
		billed := readUsage(t, crashed, mid)
		require.Equal(t, billedUsage{Requests: 1, Quantity: qty("3"), PeriodQuantity: qty("3"), Units: qty("3")}, billed)
		quota := customerAllowance(t, client, customer, "compute-quota")
		require.EqualValues(t, 3*catalog.Unit, parseQty(t, quota.Used), "orphan limit_usage rows must not inflate the restored quota")

		// Part B: once a completed restore receipt exists, restoring a
		// different archive is refused not_empty without touching ClickHouse.
		hostCLI(t, source, "merchant", "writes", "full", "--merchant", "id:"+mid.String(), "--by", "critical", "--reason", "reopen-for-second-archive")
		syncUsage(t, source.alpha, billing.SyncUsageParams{SessionID: newStream(), Close: true, Events: []billing.UsageEvent{walletInput(customer, "second", 2)}})
		secondArchive := archiveBytes(t, source.alpha)
		_, err = importArchive(t.Context(), client, bytes.NewReader(secondArchive))
		var refused *billing.StatusError
		require.ErrorAs(t, err, &refused)
		require.Equal(t, billing.CodeBillingArchiveNotEmpty, refused.Code, "a completed restore receipt still refuses a different archive")
		require.EqualValues(t, 1, storeCount(t, crashed, events), "refused restore must preserve committed ClickHouse usage")

		// Part C: when PostgreSQL holds merchant billing data (even without a
		// completed restore receipt), restore refuses not_empty and leaves
		// ClickHouse usage untouched.
		occupiedPG, occupiedClient := archiveTarget(t, source)
		_, err = occupiedClient.Customers().Create(t.Context(), billing.CreateCustomerParams{CustomerID: billing.CustomerID(uuid.New())})
		require.NoError(t, err)
		require.NoError(t, occupiedPG.deps.ClickHouse.Exec(t.Context(), "INSERT INTO `"+occupiedPG.schema+"`.usage_events (merchant_id, event_id, customer_id, currency, event_type, outcome, occurred_at, admitted_at, ingested_at) VALUES (toUUID(?), generateUUIDv4(), toUUID(?), 'USD', 'compute', 'succeeded', now64(6), now64(6), now64(6))",
			mid.String(), customer.String()))
		_, err = importArchive(t.Context(), occupiedClient, bytes.NewReader(archive))
		refused = nil
		require.ErrorAs(t, err, &refused)
		require.Equal(t, billing.CodeBillingArchiveNotEmpty, refused.Code, "occupied Postgres still refuses not_empty")
		require.EqualValues(t, 1, storeCount(t, occupiedPG, events), "occupied Postgres refusal must not delete ClickHouse usage")
	})
}

// calendarDayStart is the first instant of t's day in zone.
func calendarDayStart(t time.Time, zone *time.Location) time.Time {
	l := t.In(zone)
	return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, zone)
}
