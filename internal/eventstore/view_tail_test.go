package eventstore

import (
	"context"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchant"
)

type recordingConn struct {
	driver.Conn
	queries []string
	results [][]func(dest ...any) error
}

func (c *recordingConn) Query(_ context.Context, sql string, _ ...any) (driver.Rows, error) {
	idx := len(c.queries)
	c.queries = append(c.queries, sql)
	var rows []func(dest ...any) error
	if idx < len(c.results) {
		rows = c.results[idx]
	}
	return &sliceRows{rows: rows}, nil
}

type sliceRows struct {
	driver.Rows
	rows []func(dest ...any) error
	pos  int
}

func (r *sliceRows) Next() bool {
	if r.pos >= len(r.rows) {
		return false
	}
	r.pos++
	return true
}

func (r *sliceRows) Scan(dest ...any) error { return r.rows[r.pos-1](dest...) }
func (*sliceRows) Err() error               { return nil }
func (*sliceRows) Close() error             { return nil }

func TestDedupedEventsUsesCTEAndLookupIndex(t *testing.T) {
	from := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	to := time.Date(2026, 12, 1, 10, 1, 0, 0, time.UTC)
	where := "merchant_id = toUUID('01938e4a-0000-7000-8000-000000000001')"

	q := dedupedEvents(where, from, to)
	require.True(t, strings.HasPrefix(q, "WITH tail AS (SELECT * FROM {database}.usage_events WHERE "+where))
	require.Contains(t, q, "LIMIT 1 BY merchant_id, customer_id, event_id)")
	require.Contains(t, q, "SELECT * FROM tail\nWHERE outcome != 'refused'")
	require.Contains(t, q, "FROM {database}.usage_events_by_id")
	require.Contains(t, q, "WHERE "+where+" AND ingested_at < "+timeLiteral(from))
	require.Contains(t, q, "AND (merchant_id, event_id) IN (SELECT merchant_id, event_id FROM tail)")
	require.NotContains(t, q, "(merchant_id, customer_id, event_id) IN (SELECT merchant_id, customer_id, event_id FROM tail)")
	// The tail CTE must be referenced only twice (outer SELECT and primary-key
	// lookup in usage_events_by_id), and its raw scan must appear only once.
	require.Equal(t, 2, strings.Count(q, "FROM tail"))
	require.Equal(t, 1, strings.Count(q, "ingested_at >= "+timeLiteral(from)))
	require.Equal(t, 1, strings.Count(q, "ingested_at < "+timeLiteral(to)))

	open := dedupedEvents("1", from, time.Time{})
	require.NotContains(t, open, "ingested_at < "+timeLiteral(to))
	require.Contains(t, open, "FROM {database}.usage_events_by_id")
	require.Contains(t, open, "WHERE 1 AND ingested_at < "+timeLiteral(from))
}

func TestUsagePeriodsForViewReadsRollupAndPreAggregatedTail(t *testing.T) {
	mid := billing.MerchantID(uuid.New())
	c1 := billing.CustomerID(uuid.New())
	priceID := uuid.New()
	period := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ctx := merchant.WithID(t.Context(), mid)

	t.Run("customer-scoped with rollup mark sums window 0 and tail", func(t *testing.T) {
		conn := &recordingConn{
			results: [][]func(dest ...any) error{
				{
					// Mark row (merchant zero)
					func(dest ...any) error {
						*(dest[0].(*uuid.UUID)) = uuid.Nil
						*(dest[9].(*uint32)) = 29940000
						return nil
					},
					// Rolled-up total
					func(dest ...any) error {
						*(dest[0].(*uuid.UUID)) = mid.UUID()
						*(dest[1].(*uuid.UUID)) = c1.UUID()
						*(dest[2].(*string)) = "USD"
						*(dest[3].(*time.Time)) = period
						*(dest[4].(*string)) = "tokens"
						*(dest[5].(*string)) = "gpt"
						*(dest[6].(*uuid.UUID)) = priceID
						*(dest[7].(*big.Int)) = *big.NewInt(100)
						*(dest[8].(*big.Int)) = *big.NewInt(10)
						*(dest[9].(*uint32)) = 0
						return nil
					},
				},
				{
					// Tail total
					func(dest ...any) error {
						*(dest[0].(*uuid.UUID)) = mid.UUID()
						*(dest[1].(*uuid.UUID)) = c1.UUID()
						*(dest[2].(*string)) = "USD"
						*(dest[3].(*time.Time)) = period
						*(dest[4].(*string)) = "tokens"
						*(dest[5].(*string)) = "gpt"
						*(dest[6].(*uuid.UUID)) = priceID
						*(dest[7].(*big.Int)) = *big.NewInt(40)
						*(dest[8].(*big.Int)) = *big.NewInt(5)
						*(dest[9].(*uint32)) = 0
						return nil
					},
				},
			},
		}
		s := &Store{conn: conn, database: "billing", downCh: make(chan struct{}, 1)}
		got, err := s.UsagePeriodsForView(ctx, []billing.CustomerID{c1}, "USD", period)
		require.NoError(t, err)
		require.Len(t, got, 1)
		require.Equal(t, int64(140), got[0].Quantity)
		require.Equal(t, int64(15), got[0].Stated)

		require.Len(t, conn.queries, 2)
		require.Contains(t, conn.queries[0], "`billing`.usage_periods WHERE ingest_window = 0")
		require.Contains(t, conn.queries[0], "OR merchant_id = "+zeroUUID)
		require.Contains(t, conn.queries[1], "`billing`.usage_periods_tail WHERE ingest_window > 29940000")
		require.NotContains(t, conn.queries[1], "usage_events")
		require.NotContains(t, conn.queries[1], "OR merchant_id = "+zeroUUID)
	})

	t.Run("merchant-wide when customers is empty and unmarked", func(t *testing.T) {
		conn := &recordingConn{}
		s := &Store{conn: conn, database: "billing", downCh: make(chan struct{}, 1)}
		_, err := s.UsagePeriodsForView(ctx, nil, "USD", period)
		require.NoError(t, err)
		require.Len(t, conn.queries, 2)
		require.NotContains(t, conn.queries[0], "customer_id IN")
		require.Contains(t, conn.queries[0], "merchant_id = "+uuidLiteral(mid.UUID()))
		require.Contains(t, conn.queries[1], "`billing`.usage_periods_tail WHERE ingest_window >= 0")
		require.NotContains(t, conn.queries[1], "customer_id IN")
		require.NotContains(t, conn.queries[1], "usage_events")
	})
}

func TestAllowanceUsageForViewReadsLimitTail(t *testing.T) {
	mid := billing.MerchantID(uuid.New())
	c1 := billing.CustomerID(uuid.New())
	winStart := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ctx := merchant.WithID(t.Context(), mid)

	conn := &recordingConn{
		results: [][]func(dest ...any) error{
			{
				func(dest ...any) error {
					*(dest[0].(*uuid.UUID)) = uuid.Nil
					*(dest[5].(*uint32)) = 29940010
					return nil
				},
				func(dest ...any) error {
					*(dest[0].(*uuid.UUID)) = mid.UUID()
					*(dest[1].(*uuid.UUID)) = c1.UUID()
					*(dest[2].(*string)) = "allowance:daily"
					*(dest[3].(*time.Time)) = winStart
					*(dest[4].(*big.Int)) = *big.NewInt(25)
					*(dest[5].(*uint32)) = 0
					return nil
				},
			},
			{
				func(dest ...any) error {
					*(dest[0].(*uuid.UUID)) = mid.UUID()
					*(dest[1].(*uuid.UUID)) = c1.UUID()
					*(dest[2].(*string)) = "allowance:daily"
					*(dest[3].(*time.Time)) = winStart
					*(dest[4].(*big.Int)) = *big.NewInt(17)
					*(dest[5].(*uint32)) = 0
					return nil
				},
			},
		},
	}
	s := &Store{conn: conn, database: "billing", downCh: make(chan struct{}, 1)}
	got, err := s.AllowanceUsageForView(ctx, map[billing.CustomerID]time.Time{c1: winStart})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, int64(42), got[0].Units)
	require.Len(t, conn.queries, 2)
	require.Contains(t, conn.queries[0], "`billing`.limit_usage WHERE ingest_window = 0")
	require.Contains(t, conn.queries[1], "`billing`.limit_usage_tail WHERE ingest_window > 29940010")
	require.NotContains(t, conn.queries[1], "usage_events")
}

func TestBaselineCreatesViewTailTablesAndViews(t *testing.T) {
	migrations, err := Migrations()
	require.NoError(t, err)
	require.NotEmpty(t, migrations)
	m := migrations[0]
	require.Equal(t, uint32(1), m.Version)
	require.Equal(t, "0001_usage.sql", m.Name)

	joined := strings.Join(m.Statements, "\n;\n")
	require.Contains(t, joined, "erased UInt8 DEFAULT 0")
	require.Contains(t, joined, "CREATE TABLE IF NOT EXISTS {database}.usage_periods_tail")
	require.Contains(t, joined, "INTERVAL 7 DAY DELETE")
	require.Contains(t, joined, "CREATE MATERIALIZED VIEW IF NOT EXISTS {database}.usage_periods_tail_mv TO {database}.usage_periods_tail")
	require.Contains(t, joined, "WHERE outcome != 'refused' AND erased = 0")
	require.Contains(t, joined, "CREATE TABLE IF NOT EXISTS {database}.limit_usage_tail")
	require.Contains(t, joined, "CREATE MATERIALIZED VIEW IF NOT EXISTS {database}.limit_usage_tail_mv TO {database}.limit_usage_tail")
}

func TestMigration0002HardensTailTablesTTLAndSkipIndexes(t *testing.T) {
	migrations, err := Migrations()
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(migrations), 2)
	m := migrations[1]
	require.Equal(t, uint32(2), m.Version)
	require.Equal(t, "0002_usage_indexes_and_ttl.sql", m.Name)

	joined := strings.Join(m.Statements, "\n;\n")
	require.Contains(t, joined, "ALTER TABLE {database}.raw_usage_events MODIFY SETTING ttl_only_drop_parts = 1")

	// Each tail MV must be dropped before its target table, and the target
	// table recreated with UTC daily partitioning and ttl_only_drop_parts = 1,
	// backfilled for unrolled windows, and then its MV recreated.
	for _, base := range []string{"usage_periods_tail", "limit_usage_tail"} {
		idxDropMV, idxDropTbl, idxCreateTbl, idxBackfill, idxCreateMV := -1, -1, -1, -1, -1
		for i, stmt := range m.Statements {
			switch {
			case stmt == "DROP VIEW IF EXISTS {database}."+base+"_mv SYNC":
				idxDropMV = i
			case stmt == "DROP TABLE IF EXISTS {database}."+base+" SYNC":
				idxDropTbl = i
			case strings.HasPrefix(stmt, "CREATE TABLE IF NOT EXISTS {database}."+base+" "):
				idxCreateTbl = i
				require.Contains(t, stmt, "PARTITION BY toDate(toDateTime(toUInt64(ingest_window) * 60, 'UTC'))")
				require.Contains(t, stmt, "ttl_only_drop_parts = 1")
			case strings.HasPrefix(stmt, "INSERT INTO {database}."+base+"\n"):
				idxBackfill = i
				require.Contains(t, stmt, "WHERE outcome != 'refused'")
				require.Contains(t, stmt, "AND erased = 0")
				require.Contains(t, stmt, "max(rolled_through)")
			case strings.HasPrefix(stmt, "CREATE MATERIALIZED VIEW IF NOT EXISTS {database}."+base+"_mv TO {database}."+base):
				idxCreateMV = i
			}
		}
		require.GreaterOrEqual(t, idxDropMV, 0, base)
		require.Greater(t, idxDropTbl, idxDropMV, base)
		require.Greater(t, idxCreateTbl, idxDropTbl, base)
		require.Greater(t, idxBackfill, idxCreateTbl, base)
		require.Greater(t, idxCreateMV, idxBackfill, base)
	}

	require.Contains(t, joined, "ALTER TABLE {database}.usage_events ADD INDEX IF NOT EXISTS by_occurred occurred_at TYPE minmax GRANULARITY 1")
	require.Contains(t, joined, "ALTER TABLE {database}.usage_events ADD INDEX IF NOT EXISTS by_event_type event_type TYPE set(1000) GRANULARITY 1")
	require.Contains(t, joined, "ALTER TABLE {database}.usage_history ADD INDEX IF NOT EXISTS by_bucket bucket_at TYPE minmax GRANULARITY 1")
	require.Contains(t, joined, "ALTER TABLE {database}.usage_history ADD INDEX IF NOT EXISTS by_event_type event_type TYPE set(1000) GRANULARITY 1")
	require.Contains(t, joined, "ALTER TABLE {database}.raw_usage_events ADD INDEX IF NOT EXISTS by_customer_id customer_id TYPE bloom_filter(0.01) GRANULARITY 4")
	require.Contains(t, joined, "ALTER TABLE {database}.raw_usage_events ADD INDEX IF NOT EXISTS by_customer_key customer_key TYPE bloom_filter(0.01) GRANULARITY 4")
}
