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
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantarchive"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"
)

// Usage lives in the event store; these read it there only to show what a
// scenario left, never as a business API.

// storeCount is a count the world's event store answers; {db} names its
// database and {m} the alpha merchant.
func storeCount(t *testing.T, w *world, query string) uint64 {
	t.Helper()
	query = strings.NewReplacer("{db}", "`"+w.schema+"`", "{m}", "toUUID('"+w.alpha.MerchantID().String()+"')").Replace(query)
	var n uint64
	require.NoError(t, w.deps.ClickHouse.QueryRow(t.Context(), query).Scan(&n))
	return n
}

// pricedMeter is the compute meter priced by price.
func pricedMeter(t *testing.T, client *openrails.Client, pricing catalog.RatePrice) {
	t.Helper()
	product, err := client.CreateProduct(t.Context(), billing.CreateProductParams{Key: "usage-compute", DisplayName: "Usage compute"})
	require.NoError(t, err)
	_, err = setMeterAndPrice(t.Context(), client, "compute", billing.SetMeterParams{EventType: "compute", ValueProperty: "units", Aggregation: catalog.AggregationSum},
		billing.CreatePriceParams{ProductID: product.ID, Kind: catalog.PriceMetered, Currency: "USD",
			Metered: &catalog.MeteredPrice{MeteredTerms: catalog.MeteredTerms{Pricing: pricing}}})
	require.NoError(t, err)
}

func tiers(mode catalog.TierMode, first, rest, upTo int64) catalog.RatePrice {
	return catalog.RatePrice{Model: catalog.ModelTiered, Tiered: &catalog.TieredPrice{Mode: mode,
		Tiers: []catalog.RateTier{{UpTo: &upTo, UnitAmount: first}, {UnitAmount: rest}}}}
}

// owed is the customer's owed USD.
func owed(t *testing.T, client *openrails.Client, customer billing.CustomerID) int64 {
	t.Helper()
	b, err := client.GetBalance(t.Context(), customer, billing.GetBalanceParams{Currency: "USD"})
	require.NoError(t, err)
	return b.OwedAmount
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
// inserts, while it answers everything else.
type refusingInserts struct {
	driver.Conn
	refuse  atomic.Int64
	loseAck atomic.Int64
}

func (c *refusingInserts) PrepareBatch(ctx context.Context, query string, opts ...driver.PrepareBatchOption) (driver.Batch, error) {
	if !strings.Contains(query, ".usage_intake") {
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
	return &usageAckBatch{Batch: batch, lose: &c.loseAck}, nil
}

type usageAckBatch struct {
	driver.Batch
	lose *atomic.Int64
}

func (b *usageAckBatch) Send() error {
	if err := b.Batch.Send(); err != nil {
		return err
	}
	for n := b.lose.Load(); n > 0; n = b.lose.Load() {
		if b.lose.CompareAndSwap(n, n-1) {
			return errStoreDown
		}
	}
	return nil
}

// meteredPolicy binds every customer of alpha to an hourly grace of 100
// for failed usage.
func meteredPolicy(w *world) {
	m := cfgMerchant(w.cfg, "alpha")
	m.BillingPolicies = []billing.BillingPolicy{{Name: "metered",
		BadSpendWindows: []billing.BudgetWindow{{Key: "hourly", WindowSeconds: 3600, Limit: 100, Currency: "USD"}}}}
	m.BillingPolicyBindings = []billing.BillingPolicyBinding{{PolicyName: "metered"}}
	setCfgMerchant(&w.cfg, "alpha", m)
}

// storeCounts are what the store counts of alpha's usage: raw events,
// history's requests and the metered spend units.
func storeCounts(t *testing.T, w *world) [3]uint64 {
	t.Helper()
	return [3]uint64{storeCount(t, w, "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = {m}"),
		storeCount(t, w, "SELECT toUInt64(sum(requests)) FROM {db}.usage_history FINAL WHERE merchant_id = {m} AND meter = ''"),
		storeCount(t, w, "SELECT toUInt64(sum(units)) FROM {db}.limit_usage FINAL WHERE merchant_id = {m} AND limit_key = 'hourly'")}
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
	t.Run("OR-J24-S47/committed-usage-survives-a-crash-and-recovers-without-a-resend", func(t *testing.T) {
		w := newWorld(t, meteredPolicy)
		customer, _ := fundedCustomer(t, w)
		other, _ := fundedCustomer(t, w)
		setTierSpendLimit(t, w.alpha, "hourly", "free", "USD", 1_000_000, catalog.LimitReset{Kind: catalog.ResetRolling, WindowSeconds: 3600})
		usageMeter(t, w.alpha, 1)
		lease := newLease()
		items := unitItems(customer, 1, 3)
		failAfterCommit(t, lease)
		_, err := w.alpha.SyncLeases(t.Context(), billing.SyncLeasesParams{LeaseID: lease, Usage: items})
		require.Error(t, err)
		balance(t, w.alpha, customer, 997, 3, 1000)
		require.Equal(t, [3]uint64{}, storeCounts(t, w))

		// A separate lease cannot read an incomplete allowance. Its other
		// customer still gets a view.
		query := billing.SyncLeasesParams{LeaseID: newLease(), Views: []billing.ViewParams{computeView(customer), computeView(other)}}
		pending := syncLease(t, w.alpha, query)
		require.Nil(t, pending.LimitSets[0])
		require.NotNil(t, pending.LimitSets[1])
		require.Len(t, pending.Views, 1)
		require.Equal(t, other, pending.Views[0].CustomerID)
		failed := usageInput(customer, "wait-for-grace", 1)
		failed.Outcome, failed.Amount = billing.UsageFailed, ptr(int64(25))
		_, err = w.alpha.SyncLeases(t.Context(), billing.SyncLeasesParams{LeaseID: newLease(), Usage: numbered(1, failed)})
		requireUnavailable(t, err)

		// Deliver part of the committed payload in a different batch before
		// the worker retries the full envelope.
		var payload []byte
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT events FROM "+pgx.Identifier{w.schema, "usage_deliveries"}.Sanitize()+
			" WHERE merchant_id=$1 AND lease_id=$2", w.alpha.MerchantID().UUID(), lease.UUID()).Scan(&payload))
		var events []eventstore.UsageEvent
		require.NoError(t, json.Unmarshal(payload, &events))
		require.Len(t, events, 3)
		store := engine.Graph(w.engine).Runtime.DB.EventStore()
		require.NoError(t, store.InsertUsage(merchant.WithID(t.Context(), w.alpha.MerchantID()), events[:2]))
		fleet := quietFleet(t, w)
		require.Eventually(t, func() bool {
			var pending int
			err := w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema, "usage_deliveries"}.Sanitize()+
				" WHERE merchant_id=$1 AND lease_id=$2", w.alpha.MerchantID().UUID(), lease.UUID()).Scan(&pending)
			return err == nil && pending == 0
		}, 10*time.Second, 20*time.Millisecond, "the worker acknowledges delivery without a client resend")
		require.Equal(t, [3]uint64{3, 3, 3}, storeCounts(t, w))
		count := storeCount(t, w, "SELECT toUInt64(sum(amount)) FROM {db}.usage_history FINAL WHERE merchant_id = {m}")
		require.EqualValues(t, 3, count)

		settleUsage(t, w.alpha, lease, items...)
		balance(t, w.alpha, customer, 997, 3, 1000)
		require.Equal(t, [3]uint64{3, 3, 3}, storeCounts(t, w))
		recovered := syncLease(t, w.alpha, query)
		require.NotNil(t, recovered.LimitSets[0])
		settleUsage(t, w.alpha, lease, numbered(4, usageInput(customer, "next", 1))...)
		require.Equal(t, [3]uint64{4, 4, 4}, storeCounts(t, w))
		nextDay(w)
		postDays(t, fleet)
		balance(t, w.alpha, customer, 996, 0, 996)
		deductions := usageDeductions(t, w.alpha, customer)
		require.Len(t, deductions, 1)
		require.EqualValues(t, -4, deductions[0].Amount)
	})

	t.Run("OR-J24-S86/a-missing-acknowledgment-and-an-outage-each-recover-once", func(t *testing.T) {
		var conn *refusingInserts
		w := newWorld(t, meteredPolicy, func(w *world) {
			conn = &refusingInserts{Conn: w.deps.ClickHouse}
			w.deps.ClickHouse = conn
		})
		customer, _ := fundedCustomer(t, w)
		setTierSpendLimit(t, w.alpha, "hourly", "free", "USD", 1_000_000, catalog.LimitReset{Kind: catalog.ResetRolling, WindowSeconds: 3600})
		usageMeter(t, w.alpha, 1)
		lease := newLease()
		// ClickHouse applies the projections, then the client loses its
		// acknowledgment. The request retries the same accepted usage.
		conn.loseAck.Store(1)
		settleUsage(t, w.alpha, lease, unitItems(customer, 1, 3)...)
		require.Zero(t, conn.loseAck.Load())
		balance(t, w.alpha, customer, 997, 3, 1000)
		require.Equal(t, [3]uint64{3, 3, 3}, storeCounts(t, w))

		conn.refuse.Store(1 << 20)
		retry := unitItems(customer, 4, 2)
		settleUsage(t, w.alpha, lease, retry...)
		balance(t, w.alpha, customer, 995, 5, 1000)
		require.Equal(t, [3]uint64{3, 3, 3}, storeCounts(t, w))
		conn.refuse.Store(0)
		settleUsage(t, w.alpha, lease, retry...)
		balance(t, w.alpha, customer, 995, 5, 1000)
		require.Equal(t, [3]uint64{5, 5, 5}, storeCounts(t, w))
	})

	t.Run("OR-J24-S48/while-clickhouse-is-out-of-reach-usage-settles-nothing-and-balances-read-and-move", func(t *testing.T) {
		var conn *downConn
		w := newWorld(t, func(w *world) {
			conn = &downConn{Conn: w.deps.ClickHouse}
			w.deps.ClickHouse = conn
		})
		usageMeter(t, w.alpha, 100)
		user, _ := fundedCustomer(t, w)
		other := billing.CustomerID(uuid.New())
		fund(t, w.alpha, other, "other", 1000)
		lease := newLease()
		settleUsage(t, w.alpha, lease, numbered(1, usageInput(user, "before", 1))...)

		conn.down.Store(true)
		_, err := w.alpha.SyncLeases(t.Context(), billing.SyncLeasesParams{LeaseID: lease, Usage: numbered(2, usageInput(user, "during", 2))})
		requireUnavailable(t, err)
		// A balance is PostgreSQL's alone: it reads and moves, its pending
		// usage included.
		balance(t, w.alpha, user, 900, 100, 1000)
		fund(t, w.alpha, user, "top-up", 500)
		balance(t, w.alpha, user, 1400, 100, 1500)
		fund(t, w.alpha, other, "other-top-up", 500)
		balance(t, w.alpha, other, 1500, 0, 1500)

		conn.down.Store(false)
		out := settleUsage(t, w.alpha, lease, numbered(2, usageInput(user, "during", 2))...)
		require.EqualValues(t, 2, out.Usage.ThroughN)
		balance(t, w.alpha, user, 1200, 300, 1500)
		require.EqualValues(t, 2, storeCount(t, w, "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = {m}"), "every item settled once")
	})

	t.Run("OR-J24-S49/a-period-posts-the-price-of-its-total", func(t *testing.T) {
		t.Run("graduated-across-two-postings", func(t *testing.T) {
			w := newWorld(t, earlyInMonth)
			pricedMeter(t, w.alpha, tiers(catalog.TierModeGraduated, 10, 5, 10))
			customer, _ := fundedCustomer(t, w)
			lease := newLease()
			day := w.clock.Now().UTC()
			settleUsage(t, w.alpha, lease, numbered(1, usageInput(customer, "first", 6))...)
			balance(t, w.alpha, customer, 940, 60, 1000)
			fleet := startFleet(t, w)
			nextDay(w)
			postDays(t, fleet)
			balance(t, w.alpha, customer, 940, 0, 940)
			// Six more of the same day, reported late, are pending at their
			// marginal price: 12 units cost 110.
			second := usageInput(customer, "second", 6)
			second.OccurredAt = day.Add(time.Hour)
			settleUsage(t, w.alpha, lease, numbered(2, second)...)
			balance(t, w.alpha, customer, 890, 50, 940)
			nextDay(w)
			postDays(t, fleet)
			balance(t, w.alpha, customer, 890, 0, 890)
			deductions := usageDeductions(t, w.alpha, customer)
			require.Len(t, deductions, 2)
			require.EqualValues(t, -50, deductions[0].Amount, "12 units cost 110; the first posting took 60")
			require.EqualValues(t, -60, deductions[1].Amount)
		})
		t.Run("a-volume-crossing-is-credited-at-the-posting-that-takes-it", func(t *testing.T) {
			w := newWorld(t, earlyInMonth)
			pricedMeter(t, w.alpha, tiers(catalog.TierModeVolume, 10, 5, 10))
			customer, _ := fundedCustomer(t, w)
			lease := newLease()
			day := w.clock.Now().UTC()
			settleUsage(t, w.alpha, lease, numbered(1, usageInput(customer, "first", 8))...)
			balance(t, w.alpha, customer, 920, 80, 1000)
			fleet := startFleet(t, w)
			nextDay(w)
			postDays(t, fleet)
			balance(t, w.alpha, customer, 920, 0, 920)
			// 12 units cost 60 at the cheaper band: 20 less than posted. Their
			// marginal price is never below zero, so nothing is pending.
			second := usageInput(customer, "second", 4)
			second.OccurredAt = day.Add(time.Hour)
			settleUsage(t, w.alpha, lease, numbered(2, second)...)
			balance(t, w.alpha, customer, 920, 0, 920)
			nextDay(w)
			postDays(t, fleet)
			balance(t, w.alpha, customer, 940, 0, 940)
			deductions := usageDeductions(t, w.alpha, customer)
			require.Len(t, deductions, 2)
			require.EqualValues(t, 20, deductions[0].Amount, "the posting that takes the crossing credits it")
			require.EqualValues(t, -20, deductions[0].Usage.Amount)
			// Its late window closing changes nothing.
			w.clock.Advance(70 * 24 * time.Hour)
			postDays(t, fleet)
			balance(t, w.alpha, customer, 940, 0, 940)
			require.Len(t, usageDeductions(t, w.alpha, customer), 2)
		})
		t.Run("a-card-revision-mid-period-is-priced-card-by-card", func(t *testing.T) {
			w := newWorld(t, earlyInMonth)
			_, params := usageMeter(t, w.alpha, 100)
			customer, _ := fundedCustomer(t, w)
			lease := newLease()
			settleUsage(t, w.alpha, lease, numbered(1, usageInput(customer, "old-card", 2))...)
			params.Metered.Pricing.PerUnit.UnitAmount = 300
			_, err := w.alpha.CreatePrice(t.Context(), params)
			require.NoError(t, err)
			settleUsage(t, w.alpha, lease, numbered(2, usageInput(customer, "new-card", 1))...)
			fleet := startFleet(t, w)
			used := w.clock.Now()
			nextMonth(w)
			postDays(t, fleet)
			deductions := usageDeductions(t, w.alpha, customer)
			require.Len(t, deductions, 1)
			require.EqualValues(t, -500, deductions[0].Amount)
			require.Equal(t, []billing.UsageReceiptLine{{MeterKey: "compute", Requests: 2, Quantity: 3, Amount: 500}}, periodless(t, used, deductions[0].Usage.Lines))
		})
	})

	t.Run("OR-J24-S84/a-posting-takes-exactly-what-is-pending-priced-on-the-periods-total", func(t *testing.T) {
		w := newWorld(t, earlyInMonth)
		pricedMeter(t, w.alpha, tiers(catalog.TierModeGraduated, 10, 5, 10))
		customer, _ := fundedCustomer(t, w)
		// Two gates, one after the other: the second prices from where the
		// first left the period, 4 units at 10 and 2 at 5.
		settleUsage(t, w.alpha, newLease(), numbered(1, usageInput(customer, "first-gate", 6))...)
		settleUsage(t, w.alpha, newLease(), numbered(1, usageInput(customer, "second-gate", 6))...)
		balance(t, w.alpha, customer, 890, 110, 1000)
		totals := pgx.Identifier{w.schema, "usage_totals"}.Sanitize()
		rows := func() (unposted, posted, quantity int64) {
			t.Helper()
			require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FILTER (WHERE lease_id <> $2), count(*) FILTER (WHERE lease_id = $2), "+
				"coalesce(sum(quantity) FILTER (WHERE lease_id = $2), 0)::bigint FROM "+totals+" WHERE merchant_id = $1",
				w.alpha.MerchantID().UUID(), uuid.Nil).Scan(&unposted, &posted, &quantity))
			return unposted, posted, quantity
		}
		unposted, posted, _ := rows()
		require.Equal(t, [2]int64{2, 0}, [2]int64{unposted, posted}, "each gate's usage is its lease's running total")

		fleet := startFleet(t, w)
		used := w.clock.Now()
		nextDay(w)
		postDays(t, fleet)
		balance(t, w.alpha, customer, 890, 0, 890)
		deductions := usageDeductions(t, w.alpha, customer)
		require.Len(t, deductions, 1)
		require.EqualValues(t, -110, deductions[0].Amount, "the posting took what was pending")
		require.Equal(t, []billing.UsageReceiptLine{{MeterKey: "compute", Requests: 2, Quantity: 12, Amount: 110}}, periodless(t, used, deductions[0].Usage.Lines))
		unposted, posted, quantity := rows()
		require.Equal(t, [3]int64{0, 1, 12}, [3]int64{unposted, posted, quantity}, "it folded the gates' totals into the period's posted row")
		var queued int
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema, "money_accounts"}.Sanitize()+" WHERE merchant_id = $1 AND usage_post_due_at IS NOT NULL",
			w.alpha.MerchantID().UUID()).Scan(&queued))
		require.Zero(t, queued, "nothing is left to post")
	})

	t.Run("OR-J24-S56/a-day-posts-once-it-ends-in-the-merchants-accounting-zone", func(t *testing.T) {
		ny, err := time.LoadLocation("America/New_York")
		require.NoError(t, err)
		w := newWorld(t, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.Accounting = &billing.AccountingSettings{Timezone: "America/New_York"}
			setCfgMerchant(&w.cfg, "alpha", m)
			// 02:00 UTC on the 1st is still the month's last evening in New York.
			now := w.clock.Now().UTC()
			w.clock.Advance(time.Date(now.Year(), now.Month()+1, 1, 2, 0, 0, 0, time.UTC).Sub(now))
		})
		usageMeter(t, w.alpha, 100)
		customer, _ := fundedCustomer(t, w)
		settleUsage(t, w.alpha, newLease(), numbered(1, usageInput(customer, "last-evening", 2))...)
		fleet := startFleet(t, w)
		postDays(t, fleet)
		require.Empty(t, usageDeductions(t, w.alpha, customer), "New York's day has not ended")
		local := w.clock.Now().In(ny)
		end := time.Date(local.Year(), local.Month()+1, 1, 0, 0, 0, 0, ny)
		w.clock.Advance(end.Add(time.Minute).Sub(w.clock.Now()))
		postDays(t, fleet)
		deductions := usageDeductions(t, w.alpha, customer)
		require.Len(t, deductions, 1)
		require.EqualValues(t, -200, deductions[0].Amount)
		require.True(t, deductions[0].Usage.Through.After(end), "posted once New York's day ended: %s", deductions[0].Usage.Through)
	})

	t.Run("OR-J24-S57/usage-history-folds-into-the-merchants-days-and-regroups-when-its-zone-changes", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		zone := func(name string) {
			t.Helper()
			_, err := a.alphaRemote.UpdateMerchantConfiguration(t.Context(), billing.UpdateMerchantConfigurationParams{
				MerchantSettings: &billing.MerchantSettings{Accounting: &billing.AccountingSettings{Timezone: name}}})
			require.NoError(t, err)
		}
		zone("Asia/Kolkata")
		kolkata, err := time.LoadLocation("Asia/Kolkata")
		require.NoError(t, err)
		pricedMeter(t, a.alphaRemote, tiers(catalog.TierModeGraduated, 100, 50, 3))
		alice := billing.CustomerID(uuid.MustParse(a.alice.ID))
		// 23:30 on the 10th in Kolkata is 18:00 UTC; 00:30 on the 11th is
		// 19:00 UTC, the same UTC day.
		now := a.clock.Now().In(kolkata)
		evening := time.Date(now.Year(), now.Month()+1, 10, 23, 30, 0, 0, kolkata)
		a.clock.Advance(evening.Sub(a.clock.Now()))
		lease := newLease()
		settleUsage(t, a.alphaRemote, lease, numbered(1, usageInput(alice, "late-evening", 2))...)
		a.clock.Advance(time.Hour)
		settleUsage(t, a.alphaRemote, lease, numbered(2, usageInput(alice, "after-midnight", 4))...)
		report := func(day time.Time) billing.UsageRow {
			t.Helper()
			q := url.Values{"currency": {"USD"}, "from": {day.Format(time.RFC3339)}, "to": {day.Add(time.Minute).Format(time.RFC3339)}}
			status, raw := a.request(t, http.MethodGet, "/v1/me/usage?"+q.Encode(), a.aliceToken, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			var page billing.Usage
			require.NoError(t, json.Unmarshal(raw, &page))
			require.Len(t, page.Rows, 1)
			return page.Rows[0]
		}
		// 2 units at 100; then 1 more at 100 and 3 at 50.
		first, second := report(evening), report(evening.Add(time.Hour))
		require.Equal(t, [2]int64{1, 200}, [2]int64{first.EventCount, first.Amount}, "23:30 is the 10th in Kolkata")
		require.Equal(t, [2]int64{1, 250}, [2]int64{second.EventCount, second.Amount}, "00:30 is the 11th")

		// The same history read in UTC is one day.
		zone("UTC")
		utc := report(evening)
		require.Equal(t, [2]int64{2, 450}, [2]int64{utc.EventCount, utc.Amount}, "a zone change regroups the past")

		fleet := startFleet(t, a.world)
		nextMonth(a.world)
		postDays(t, fleet)
		require.EqualValues(t, first.Amount+second.Amount, owed(t, a.alphaRemote, alice), "the days sum to what posts")
	})

	t.Run("OR-J24-S50/late-usage-after-its-day-posted-posts-the-difference", func(t *testing.T) {
		w := newWorld(t, earlyInMonth)
		usageMeter(t, w.alpha, 100)
		customer := billing.CustomerID(uuid.New())
		fleet := startFleet(t, w)
		lease := newLease()
		occurred := w.clock.Now().UTC()
		settleUsage(t, w.alpha, lease, numbered(1, usageInput(customer, "in-month", 2))...)
		nextMonth(w)
		postDays(t, fleet)
		require.EqualValues(t, 200, owed(t, w.alpha, customer))
		// Late, and still within the 35-day ingest window of its occurrence.
		w.clock.Advance(2 * 24 * time.Hour)
		late := usageInput(customer, "late", 1)
		late.OccurredAt = occurred
		settleUsage(t, w.alpha, lease, numbered(2, late)...)
		postDays(t, fleet)
		require.EqualValues(t, 300, owed(t, w.alpha, customer), "the late item posts at once: its day ended")
		require.Len(t, usageDeductions(t, w.alpha, customer), 2)
	})

	t.Run("OR-J24-S51/every-limit-kind-reads-its-use-from-the-event-store", func(t *testing.T) {
		w := newWorld(t)
		applyLimits(t, w.alpha, `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
limits:
  fixed:
    product: plan
    capacity: '100'
    meter: work
    unit: units
    reset: {kind: fixed, window_seconds: 3600, anchor: first_use}
  session:
    product: plan
    capacity: '100'
    meter: work
    unit: units
    reset: {kind: session, window_seconds: 3600}
  rolling:
    product: plan
    capacity: '100'
    meter: work
    unit: units
    reset: {kind: rolling, window_seconds: 600}
  rate:
    product: plan
    capacity: '600'
    meter: work
    unit: units
    reset: {kind: rate, window_seconds: 600}
  period:
    product: plan
    capacity: '100'
    meter: work
    unit: units
    reset: {kind: billing_period}
  ever:
    product: plan
    capacity: '100'
    meter: work
    unit: units
    reset: {kind: lifetime}
products:
  plan: {display_name: Plan}
`)
		customer := billing.CustomerID(uuid.New())
		grantLimitProduct(t, w.alpha, customer, "plan", 24*90)
		lease := newLease()
		admitted := w.clock.Now().UTC()
		settleUsage(t, w.alpha, lease, numbered(1, workReport(customer, "first", 10))...)
		for _, key := range []string{"fixed", "session", "rolling", "rate", "period", "ever"} {
			require.EqualValues(t, 10, customerLimit(t, w.alpha, customer, key).Used, key)
		}
		// The rate limit drains at its capacity per window: 600 in 600 s.
		w.clock.Advance(2 * time.Minute)
		require.Zero(t, customerLimit(t, w.alpha, customer, "rate").Used)
		require.EqualValues(t, 10, customerLimit(t, w.alpha, customer, "rolling").Used)
		// Past the fixed window's end, an item admitted before it counts in the
		// window it was admitted in.
		w.clock.Advance(time.Hour)
		before := workReport(customer, "admitted-before-the-reset", 5)
		before.AdmittedAt = &admitted
		settleUsage(t, w.alpha, lease, numbered(2, before)...)
		require.Zero(t, customerLimit(t, w.alpha, customer, "fixed").Used, "the new window")
		require.EqualValues(t, 15, customerLimit(t, w.alpha, customer, "ever").Used)
		require.Zero(t, customerLimit(t, w.alpha, customer, "rolling").Used, "the rolling window passed")
	})

	t.Run("OR-J24-S52/a-database-with-pending-usage-starts-without-its-store-and-posts-it", func(t *testing.T) {
		w := newWorld(t)
		usageMeter(t, w.alpha, 100)
		customer, _ := fundedCustomer(t, w)
		settleUsage(t, w.alpha, newLease(), numbered(1, usageInput(customer, "pending", 2))...)
		other := billing.CustomerID(uuid.New())
		fund(t, w.alpha, other, "funded", 500)
		ctx := t.Context()
		require.NoError(t, w.engine.Close(context.Background()))
		w.engine = nil

		// Without its store the deployment starts: new usage is refused, and
		// the pending usage is PostgreSQL's: it reads and posts as before.
		without := w.deps
		without.ClickHouse = nil
		degraded, err := openrails.New(ctx, w.cfg, without)
		require.NoError(t, err)
		client, err := declaredMerchant(degraded, "alpha")
		require.NoError(t, err)
		// Applying an unrelated document without ClickHouse must preserve the
		// dormant meter and its terms for the next store attachment.
		applied, err := client.ApplyCatalog(ctx, &catalog.Application{
			SchemaVersion: catalog.ApplicationSchemaVersion,
			Products:      map[string]catalog.ApplyProduct{"standalone": {DisplayName: catalog.Value("Standalone product")}},
		})
		require.NoError(t, err)
		require.Empty(t, applied.Conflicts)
		require.Equal(t, 1, applied.ProductsChanged)
		_, err = client.SyncLeases(ctx, billing.SyncLeasesParams{LeaseID: newLease(), Usage: numbered(1, usageInput(other, "metered", 1))})
		requireNoStore(t, err)
		balance(t, client, customer, 800, 200, 1000)
		balance(t, client, other, 500, 0, 500)
		// The ordinary daily posting needs only PostgreSQL.
		w.engine = degraded
		fleet := quietFleet(t, w)
		nextDay(w)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		balance(t, client, customer, 800, 0, 800)
		deductions := usageDeductions(t, client, customer)
		require.Len(t, deductions, 1)
		require.EqualValues(t, -200, deductions[0].Amount)
		_, err = client.StartRunningCharge(ctx, billing.StartRunningChargeParams{Reference: "without-the-store", CustomerID: other, Currency: "USD", RatePerHour: 3600})
		require.NoError(t, err, "running charges need only PostgreSQL")
		require.NoError(t, degraded.Close(context.Background()))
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
		engine, err := openrails.New(ctx, emptied, w.deps)
		require.NoError(t, err)
		w.engine = engine
		client, err = declaredMerchant(engine, "alpha")
		require.NoError(t, err)
		settleUsage(t, client, newLease(), numbered(1, usageInput(other, "after-the-attach", 1))...)
		balance(t, client, other, 400, 100, 500)
	})

	t.Run("OR-J24-S53/erasure-clears-invoker-and-metadata-and-keeps-quantities-and-money", func(t *testing.T) {
		var conn *refusingInserts
		a := newAuthorityWorld(t, func(w *world) {
			w.deps.UserInfo = nil
			conn = &refusingInserts{Conn: w.deps.ClickHouse}
			w.deps.ClickHouse = conn
		})
		usageMeter(t, a.alpha, 100)
		provisioner, err := a.alphaRemote.CreateProvisioningToken(t.Context(), billing.CreateProvisioningTokenParams{Name: "erasure"})
		require.NoError(t, err)
		id := uuid.NewString()
		user := map[string]any{"schemas": []string{hostSCIMUserSchema}, "externalId": id, "userName": "erased", "displayName": "Erased", "active": true}
		status, raw := a.request(t, "POST", "/v1/app/scim/v2/Users", provisioner.Token, user)
		require.Equal(t, http.StatusCreated, status, string(raw))
		customer := billing.CustomerID(uuid.MustParse(id))
		fund(t, a.alpha, customer, "erased-funds", 1000)
		settleUsage(t, a.alpha, newLease(), numbered(1, usageInput(customer, "personal", 2))...)
		balance(t, a.alpha, customer, 800, 200, 1000)
		w := a.world
		require.EqualValues(t, 1, storeCount(t, w, "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = {m} AND invoker != '' AND metadata != ''"))

		lease := newLease()
		queued := numbered(1, usageInput(customer, "queued-personal", 1))
		conn.refuse.Store(1 << 20)
		failAfterCommit(t, lease)
		_, err = a.alpha.SyncLeases(t.Context(), billing.SyncLeasesParams{LeaseID: lease, Usage: queued})
		require.Error(t, err)
		balance(t, a.alpha, customer, 700, 300, 1000)
		var payload []byte
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT events FROM "+pgx.Identifier{w.schema, "usage_deliveries"}.Sanitize()+
			" WHERE merchant_id=$1 AND lease_id=$2", w.alpha.MerchantID().UUID(), lease.UUID()).Scan(&payload))
		var delayed []eventstore.UsageEvent
		require.NoError(t, json.Unmarshal(payload, &delayed))
		require.Len(t, delayed, 1)

		// The store's part is a job River retries until the store answers.
		events := erasureEvents(t, w)
		status, raw = a.request(t, "DELETE", "/v1/app/scim/v2/Users/"+id, provisioner.Token, nil)
		require.Equal(t, http.StatusNoContent, status, string(raw))
		require.Equal(t, river.EventKindJobCompleted, awaitErasure(t, events))
		conn.refuse.Store(0)
		settleUsage(t, a.alpha, lease, queued...)
		store := engine.Graph(w.engine).Runtime.DB.EventStore()
		require.NoError(t, store.InsertUsage(merchant.WithID(t.Context(), w.alpha.MerchantID()), delayed), "an older attempt reaches the store late")
		require.EqualValues(t, 2, storeCount(t, w, "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = {m}"))
		require.Zero(t, storeCount(t, w, "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = {m} AND (invoker != '' OR metadata != '')"))
		require.EqualValues(t, 3, storeCount(t, w, "SELECT toUInt64(sum(quantity)) FROM {db}.usage_history FINAL WHERE merchant_id = {m}"), "quantities stay")
		require.EqualValues(t, 300, storeCount(t, w, "SELECT toUInt64(sum(amount)) FROM {db}.usage_history FINAL WHERE merchant_id = {m}"), "and what it cost")
		balance(t, a.alpha, customer, 700, 300, 1000)
	})

	t.Run("OR-J24-S54/an-archive-carries-the-merchants-usage-and-restores-it-into-an-empty-store", func(t *testing.T) {
		source := newWorld(t, meteredPolicy)
		setTierSpendLimit(t, source.alpha, "hourly", "free", "USD", 1_000_000, catalog.LimitReset{Kind: catalog.ResetRolling, WindowSeconds: 3600})
		product, _ := usageMeter(t, source.alpha, 100)
		fixed, err := source.alpha.CreatePrice(t.Context(), billing.CreatePriceParams{ProductID: product.ID, Key: "checkout",
			Kind: catalog.PriceFixed, Currency: "USD", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 123}})
		require.NoError(t, err)
		meter, err := source.alpha.GetMeter(t.Context(), "compute")
		require.NoError(t, err)
		require.NotNil(t, meter.PriceID)
		initial, err := source.alpha.GetPrice(t.Context(), *meter.PriceID)
		require.NoError(t, err)
		customer, _ := fundedCustomer(t, source)
		lease := newLease()
		usage := numbered(1, usageInput(customer, "archived", 3))
		failAfterCommit(t, lease)
		_, err = source.alpha.SyncLeases(t.Context(), billing.SyncLeasesParams{LeaseID: lease, Close: true, Usage: usage})
		require.Error(t, err)
		var partial bytes.Buffer
		err = source.alpha.ExportBillingArchive(t.Context(), &partial)
		var pending *billing.StatusError
		require.ErrorAs(t, err, &pending)
		require.Equal(t, "usage_deliveries", pending.Metadata["table"])
		var payload []byte
		require.NoError(t, source.pool.QueryRow(t.Context(), "SELECT events FROM "+pgx.Identifier{source.schema, "usage_deliveries"}.Sanitize()+
			" WHERE merchant_id=$1 AND lease_id=$2", source.alpha.MerchantID().UUID(), lease.UUID()).Scan(&payload))
		var committed []eventstore.UsageEvent
		require.NoError(t, json.Unmarshal(payload, &committed))
		require.Len(t, committed, 1)
		settleUsage(t, source.alpha, lease, usage...)
		balance(t, source.alpha, customer, 700, 300, 1000)
		archived, err := source.alpha.UpdatePrice(t.Context(), initial.ID, billing.UpdatePriceParams{
			Archived: catalog.Value(true), ExpectedRevision: &initial.Revision})
		require.NoError(t, err)
		require.Greater(t, archived.Revision, initial.Revision)
		archive := archiveBytes(t, source.alpha)

		_, refused := archiveTarget(t, source, withoutEventStore)
		_, err = refused.ImportBillingArchive(t.Context(), bytes.NewReader(archive))
		require.Error(t, err, "usage needs an event store")

		occupied, client := archiveTarget(t, source)
		require.NoError(t, occupied.deps.ClickHouse.Exec(t.Context(), "INSERT INTO `"+occupied.schema+"`.usage_events (merchant_id, event_id, customer_id, currency, event_type, outcome, occurred_at, admitted_at, ingested_at) VALUES (toUUID(?), generateUUIDv4(), toUUID(?), 'USD', 'compute', 'succeeded', now64(6), now64(6), now64(6))",
			source.alpha.MerchantID().String(), customer.String()))
		_, err = client.ImportBillingArchive(t.Context(), bytes.NewReader(archive))
		require.Error(t, err, "a merchant with usage in the store is not empty")

		limitsOnly, client := archiveTarget(t, source)
		require.NoError(t, limitsOnly.deps.ClickHouse.Exec(t.Context(), "INSERT INTO `"+limitsOnly.schema+"`.limit_usage (merchant_id, customer_id, limit_key, window_starts_at, units) VALUES (toUUID(?), toUUID(?), 'compute', now64(6), 7)",
			source.alpha.MerchantID().String(), customer.String()))
		_, err = client.ImportBillingArchive(t.Context(), bytes.NewReader(archive))
		var refusedArchive *billing.StatusError
		require.ErrorAs(t, err, &refusedArchive)
		require.Equal(t, billing.CodeBillingArchiveNotEmpty, refusedArchive.Code, "a usage rollup alone occupies the destination")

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
		_, err = merchantarchive.Restore(ctx, runtime.DB, client.MerchantID(), bytes.NewReader(archive))
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, changesBefore, controlChanges(), "a canceled restore leaves the controls as they were")
		require.Zero(t, storeCount(t, target, events), "a canceled restore leaves no imported usage")
		require.EqualValues(t, 1, storeCount(t, target, otherMerchantUsage), "cleanup preserves another merchant's usage")

		_, err = client.ImportBillingArchive(t.Context(), bytes.NewReader(archive))
		require.NoError(t, err)
		restored, err := client.GetPrice(t.Context(), archived.ID)
		require.NoError(t, err)
		require.Equal(t, archived.Revision, restored.Revision)
		require.True(t, restored.Archived)
		require.Equal(t, archived.Metered, restored.Metered)
		restoredFixed, err := client.GetPrice(t.Context(), fixed.ID)
		require.NoError(t, err)
		require.Equal(t, fixed.FixedPriceTerms, restoredFixed.FixedPriceTerms)
		stale := &catalog.Application{
			SchemaVersion: catalog.ApplicationSchemaVersion,
			Products: map[string]catalog.ApplyProduct{product.Key: {
				Prices: map[string]catalog.ApplyPrice{restored.Key: {
					Kind: catalog.PriceMetered, ID: restored.ID.String(),
					Archived: catalog.Value(false), ExpectedRevision: &initial.Revision,
				}},
			}},
		}
		refusedReceipt, err := client.ApplyCatalog(t.Context(), stale)
		require.NoError(t, err)
		require.Empty(t, refusedReceipt.Changes)
		require.Equal(t, []billing.CatalogConflict{{
			Object: billing.CatalogObjectPrice, ProductKey: &product.Key, Key: restored.Key,
			ExpectedRevision: &initial.Revision, CurrentRevision: &restored.Revision,
		}}, refusedReceipt.Conflicts)
		stillArchived, err := client.GetPrice(t.Context(), restored.ID)
		require.NoError(t, err)
		require.Equal(t, restored, stillArchived)
		_, err = client.UpdatePrice(t.Context(), archived.ID, billing.UpdatePriceParams{
			Archived: catalog.Value(false), ExpectedRevision: &initial.Revision})
		require.ErrorIs(t, err, billing.ErrConflict)
		_, err = client.UpdatePrice(t.Context(), archived.ID, billing.UpdatePriceParams{
			Archived: catalog.Value(false), ExpectedRevision: &restored.Revision})
		require.NoError(t, err)
		balance(t, client, customer, 700, 300, 1000)
		require.EqualValues(t, 1, storeCount(t, target, events))
		store := engine.Graph(target.engine).Runtime.DB.EventStore()
		require.NoError(t, store.InsertUsage(merchant.WithID(t.Context(), client.MerchantID()), committed))
		require.EqualValues(t, 1, storeCount(t, target, events))
		// Restored contributions keep their identity through another delivery.
		for _, q := range []string{
			"SELECT toUInt64(sum(requests)) FROM {db}.usage_history FINAL WHERE meter = '' AND merchant_id = ",
			"SELECT toUInt64(sum(quantity)) FROM {db}.usage_history FINAL WHERE merchant_id = ",
			"SELECT toUInt64(sum(amount)) FROM {db}.usage_history FINAL WHERE merchant_id = ",
			"SELECT toUInt64(sum(units)) FROM {db}.limit_usage FINAL WHERE merchant_id = ",
		} {
			require.Equal(t, storeCount(t, source, q+merchantLiteral), storeCount(t, target, q+merchantLiteral), q)
		}
		var settled int64
		require.NoError(t, target.pool.QueryRow(t.Context(), "SELECT sum(quantity)::bigint FROM "+pgx.Identifier{target.schema, "usage_totals"}.Sanitize()+" WHERE merchant_id = $1",
			source.alpha.MerchantID().UUID()).Scan(&settled))
		require.EqualValues(t, 3, settled, "the running totals arrive with PostgreSQL's tables")
	})

	t.Run("OR-J24-S55/equal-lease-ids-and-numbers-under-two-merchants-stay-apart", func(t *testing.T) {
		w := newWorld(t)
		usageMeter(t, w.alpha, 100)
		usageMeter(t, w.beta, 100)
		customer := billing.CustomerID(uuid.New())
		fund(t, w.alpha, customer, "alpha", 1000)
		_, err := w.beta.CreateCreditGrants(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: "USD", Amount: 1000, Source: "critical", SourceID: "beta"}})
		require.NoError(t, err)
		lease := newLease()
		settleUsage(t, w.alpha, lease, numbered(1, usageInput(customer, "same", 2))...)
		settleUsage(t, w.beta, lease, numbered(1, usageInput(customer, "same", 3))...)
		balance(t, w.alpha, customer, 800, 200, 1000)
		balance(t, w.beta, customer, 700, 300, 1000)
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
			_, err := a.alphaRemote.UpdateMerchantConfiguration(t.Context(), billing.UpdateMerchantConfigurationParams{
				MerchantSettings: &billing.MerchantSettings{Accounting: &billing.AccountingSettings{Timezone: name}}})
			require.NoError(t, err)
		}
		zone("America/New_York")
		a.clock.Advance(next.Add(time.Hour).Sub(a.clock.Now()))
		usageMeter(t, a.alpha, 100)
		customer, _ := fundedCustomer(t, a.world)
		// Its first and 25th hours, an hour between, and the next day's first.
		at := []time.Time{day.Add(30 * time.Minute), day.Add(12 * time.Hour), next.Add(-30 * time.Minute), next.Add(30 * time.Minute)}
		units := []int64{2, 3, 4, 2}
		var items []billing.LeaseUsage
		for i := range at {
			u := usageInput(customer, fmt.Sprintf("hour-%d", i), units[i])
			u.OccurredAt = at[i]
			items = append(items, u)
		}
		// A lease minted now by the world's clock, a year ahead of the real one.
		settleUsage(t, a.alpha, leaseMintedAt(a.clock.Now()), numbered(1, items...)...)
		w := a.world
		require.EqualValues(t, 4, storeCount(t, w, "SELECT uniqExact(bucket_at) FROM {db}.usage_history FINAL WHERE merchant_id = {m} AND meter = ''"), "one row a quarter hour")
		require.Zero(t, storeCount(t, w, "SELECT countIf(toMinute(bucket_at) % 15 != 0 OR toSecond(bucket_at) != 0) FROM {db}.usage_history WHERE merchant_id = {m}"), "buckets are whole UTC quarter hours")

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

	t.Run("OR-J24-S68/usage-metadata-past-1024-bytes-of-compact-json-is-refused-alone", func(t *testing.T) {
		w := newWorld(t)
		usageMeter(t, w.alpha, 100)
		customer, _ := fundedCustomer(t, w)
		room := billing.MaxUsageMetadataBytes - len(`{"note":""}`)
		fits, over := usageInput(customer, "fits", 1), usageInput(customer, "over", 2)
		fits.Metadata, over.Metadata = map[string]any{"note": strings.Repeat("a", room)}, map[string]any{"note": strings.Repeat("a", room+1)}
		out := syncLease(t, w.alpha, billing.SyncLeasesParams{LeaseID: newLease(), Usage: numbered(1, fits, over)})
		require.EqualValues(t, 2, out.Usage.ThroughN)
		require.Len(t, out.Usage.Refused, 1)
		refused := out.Usage.Refused[0]
		require.EqualValues(t, 2, refused.N)
		require.Equal(t, http.StatusBadRequest, refused.Status)
		require.Equal(t, billing.CodeInvalidParam, refused.Error.Code)
		require.Equal(t, "usage[1].metadata", *refused.Error.Param)
		require.EqualValues(t, 1, storeCount(t, w, "SELECT count() FROM {db}.usage_events FINAL WHERE merchant_id = {m}"), "the item that fits settles")
		require.EqualValues(t, billing.MaxUsageMetadataBytes, storeCount(t, w, "SELECT toUInt64(max(length(metadata))) FROM {db}.usage_events FINAL WHERE merchant_id = {m}"))
		balance(t, w.alpha, customer, 900, 100, 1000)
	})
}

// calendarDayStart is the first instant of t's day in zone.
func calendarDayStart(t time.Time, zone *time.Location) time.Time {
	l := t.In(zone)
	return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, zone)
}
