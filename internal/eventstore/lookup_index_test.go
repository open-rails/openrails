package eventstore

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchant"
)

type execRecordingConn struct {
	recordingConn
	execs []string
}

func (c *execRecordingConn) Exec(_ context.Context, sql string, _ ...any) error {
	c.execs = append(c.execs, sql)
	return nil
}

func TestStoredSinceTwoStepLookup(t *testing.T) {
	mid := billing.MerchantID(uuid.New())
	c1 := billing.CustomerID(uuid.New())
	c2 := billing.CustomerID(uuid.New())
	e1 := uuid.New()
	e2 := uuid.New()
	since := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	occurred := time.Date(2026, 12, 1, 10, 5, 0, 0, time.UTC)
	ctx := merchant.WithID(t.Context(), mid)

	t.Run("miss skips usage_events completely", func(t *testing.T) {
		conn := &recordingConn{}
		s := &Store{conn: conn, database: "billing", downCh: make(chan struct{}, 1)}
		got, err := s.StoredSince(ctx, since, []uuid.UUID{e1, e2})
		require.NoError(t, err)
		require.Empty(t, got)
		require.Len(t, conn.queries, 1)
		require.Contains(t, conn.queries[0], "FROM `billing`.usage_events_by_id")
		require.Contains(t, conn.queries[0], "merchant_id = "+uuidLiteral(mid.UUID()))
		require.Contains(t, conn.queries[0], "'"+e1.String()+"'")
		require.Contains(t, conn.queries[0], "'"+e2.String()+"'")
		require.Contains(t, conn.queries[0], "ingested_at >= "+timeLiteral(since))
	})

	t.Run("hit resolves matched (customer_id, event_id) tuples by primary key", func(t *testing.T) {
		priceID := uuid.New()
		conn := &recordingConn{
			results: [][]func(dest ...any) error{
				{
					// Step 1 hits: e1 appears under two customers (cross-customer copy test).
					func(dest ...any) error {
						*(dest[0].(*uuid.UUID)) = e1
						*(dest[1].(*uuid.UUID)) = c1.UUID()
						*(dest[2].(*time.Time)) = occurred
						*(dest[3].(*string)) = string(UsageSucceeded)
						*(dest[4].(*string)) = ""
						return nil
					},
					func(dest ...any) error {
						*(dest[0].(*uuid.UUID)) = e1
						*(dest[1].(*uuid.UUID)) = c2.UUID()
						*(dest[2].(*time.Time)) = occurred.Add(time.Minute)
						*(dest[3].(*string)) = string(UsageSucceeded)
						*(dest[4].(*string)) = ""
						return nil
					},
				},
				{
					// Step 2 returns the winning earliest copy (c1).
					func(dest ...any) error {
						*(dest[0].(*uuid.UUID)) = e1
						*(dest[1].(*uuid.UUID)) = c1.UUID()
						*(dest[2].(*string)) = "USD"
						*(dest[3].(*string)) = "chat"
						*(dest[4].(*string)) = "invoker-1"
						*(dest[5].(*string)) = string(UsageSucceeded)
						*(dest[6].(*int8)) = 1
						*(dest[7].(*uint32)) = 0
						*(dest[8].(*uuid.UUID)) = uuid.Nil
						*(dest[9].(*string)) = ""
						*(dest[10].(*string)) = "api"
						*(dest[11].(*string)) = "evt-1"
						*(dest[12].(*uuid.UUID)) = uuid.Nil
						*(dest[13].(*time.Time)) = occurred
						*(dest[14].(*time.Time)) = occurred
						*(dest[15].(*time.Time)) = occurred
						*(dest[16].(*time.Time)) = since
						*(dest[17].(*string)) = `{}`
						*(dest[18].(**int64)) = nil
						*(dest[19].(*[]string)) = []string{"tokens"}
						*(dest[20].(*[]string)) = []string{""}
						*(dest[21].(*[]uuid.UUID)) = []uuid.UUID{priceID}
						*(dest[22].(*[]int64)) = []int64{1000}
						*(dest[23].(*[]int64)) = []int64{0}
						*(dest[24].(*[]string)) = nil
						*(dest[25].(*[]time.Time)) = nil
						*(dest[26].(*[]*time.Time)) = nil
						*(dest[27].(*[]int64)) = nil
						return nil
					},
				},
			},
		}
		s := &Store{conn: conn, database: "billing", downCh: make(chan struct{}, 1)}
		got, err := s.StoredSince(ctx, since, []uuid.UUID{e1, e2})
		require.NoError(t, err)
		require.Len(t, got, 1)
		require.Equal(t, c1, got[e1].CustomerID)
		require.Len(t, got[e1].Charges, 1)
		require.Equal(t, int64(1000), got[e1].Charges[0].Quantity)

		require.Len(t, conn.queries, 2)
		require.Contains(t, conn.queries[0], "FROM `billing`.usage_events_by_id")
		require.Contains(t, conn.queries[1], "FROM `billing`.usage_events")
		require.Contains(t, conn.queries[1], "(customer_id, event_id) IN (")
		require.Contains(t, conn.queries[1], "('"+c1.String()+"', '"+e1.String()+"')")
		require.Contains(t, conn.queries[1], "('"+c2.String()+"', '"+e1.String()+"')")
		require.Contains(t, conn.queries[1], "ORDER BY event_id, ingested_at LIMIT 1 BY event_id")
	})

	t.Run("expired raw row resolves from usage_events_by_id with outcome and refusal", func(t *testing.T) {
		conn := &recordingConn{
			results: [][]func(dest ...any) error{
				{
					// e1 succeeded (raw row expired from usage_events).
					func(dest ...any) error {
						*(dest[0].(*uuid.UUID)) = e1
						*(dest[1].(*uuid.UUID)) = c1.UUID()
						*(dest[2].(*time.Time)) = occurred
						*(dest[3].(*string)) = string(UsageSucceeded)
						*(dest[4].(*string)) = ""
						return nil
					},
					// e2 refused (raw row expired from usage_events).
					func(dest ...any) error {
						*(dest[0].(*uuid.UUID)) = e2
						*(dest[1].(*uuid.UUID)) = c2.UUID()
						*(dest[2].(*time.Time)) = occurred.Add(time.Minute)
						*(dest[3].(*string)) = string(UsageRefused)
						*(dest[4].(*string)) = string(billing.CodeInvalidParam)
						return nil
					},
				},
				// Step 2 returns zero rows from usage_events (expired past 7d raw TTL).
				nil,
			},
		}
		s := &Store{conn: conn, database: "billing", downCh: make(chan struct{}, 1)}
		got, err := s.StoredSince(ctx, since, []uuid.UUID{e1, e2})
		require.NoError(t, err)
		require.Len(t, got, 2)
		require.Equal(t, c1, got[e1].CustomerID)
		require.Equal(t, UsageSucceeded, got[e1].Outcome)
		require.Empty(t, got[e1].Refusal)
		require.Empty(t, got[e1].Currency)
		require.True(t, occurred.Equal(got[e1].IngestedAt))
		require.Equal(t, c2, got[e2].CustomerID)
		require.Equal(t, UsageRefused, got[e2].Outcome)
		require.Equal(t, billing.CodeInvalidParam, got[e2].Refusal)
		require.Empty(t, got[e2].Currency)

		// LookupUsageEvents ignores expired index-only rows (callers need full raw rows).
		connLookup := &recordingConn{
			results: [][]func(dest ...any) error{
				{
					func(dest ...any) error {
						*(dest[0].(*uuid.UUID)) = e1
						*(dest[1].(*uuid.UUID)) = c1.UUID()
						*(dest[2].(*time.Time)) = occurred
						*(dest[3].(*string)) = string(UsageSucceeded)
						*(dest[4].(*string)) = ""
						return nil
					},
				},
				nil,
			},
		}
		sLookup := &Store{conn: connLookup, database: "billing", downCh: make(chan struct{}, 1)}
		gotLookup, err := sLookup.LookupUsageEvents(ctx, []uuid.UUID{e1})
		require.NoError(t, err)
		require.Empty(t, gotLookup)
	})

	t.Run("pair chunking keeps same event_id copies in one Step 2 query", func(t *testing.T) {
		// Create storedPairChunk distinct event IDs plus a second customer copy
		// for the last event so the boundary falls right between its two copies.
		events := make([]uuid.UUID, storedPairChunk)
		for i := range events {
			events[i] = uuid.New()
		}
		slices.SortFunc(events, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
		lastEvent := events[len(events)-1]

		var step1Rows []func(dest ...any) error
		for _, id := range events {
			id := id
			step1Rows = append(step1Rows, func(dest ...any) error {
				*(dest[0].(*uuid.UUID)) = id
				*(dest[1].(*uuid.UUID)) = c1.UUID()
				*(dest[2].(*time.Time)) = occurred
				*(dest[3].(*string)) = string(UsageSucceeded)
				*(dest[4].(*string)) = ""
				return nil
			})
		}
		// Second copy of lastEvent under c2.
		step1Rows = append(step1Rows, func(dest ...any) error {
			*(dest[0].(*uuid.UUID)) = lastEvent
			*(dest[1].(*uuid.UUID)) = c2.UUID()
			*(dest[2].(*time.Time)) = occurred.Add(time.Minute)
			*(dest[3].(*string)) = string(UsageSucceeded)
			*(dest[4].(*string)) = ""
			return nil
		})
		conn := &recordingConn{
			results: [][]func(dest ...any) error{step1Rows, nil},
		}
		s := &Store{conn: conn, database: "billing", downCh: make(chan struct{}, 1)}
		_, err := s.StoredSince(ctx, since, events)
		require.NoError(t, err)
		// Both copies of lastEvent stayed in the first Step 2 batch instead of
		// splitting into a second query.
		require.Len(t, conn.queries, 2)
		require.Contains(t, conn.queries[1], "('"+c1.String()+"', '"+lastEvent.String()+"')")
		require.Contains(t, conn.queries[1], "('"+c2.String()+"', '"+lastEvent.String()+"')")
	})
}

func TestKeepEventsSynchronizesBothTablesTTL(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)

	t.Run("updates both tables when TTL differs", func(t *testing.T) {
		conn := &execRecordingConn{
			recordingConn: recordingConn{
				results: [][]func(dest ...any) error{
					{
						func(dest ...any) error {
							*(dest[0].(*string)) = "usage_events"
							*(dest[1].(*string)) = "ReplacingMergeTree(version) PARTITION BY toDate(ingested_at) ORDER BY (merchant_id, customer_id, event_id) TTL toDateTime(ingested_at) + toIntervalDay(7) SETTINGS ttl_only_drop_parts = 1"
							return nil
						},
						func(dest ...any) error {
							*(dest[0].(*string)) = "usage_events_by_id"
							*(dest[1].(*string)) = "MergeTree PARTITION BY toDate(ingested_at) ORDER BY (merchant_id, event_id) TTL toDateTime(ingested_at) + toIntervalDay(30) SETTINGS ttl_only_drop_parts = 1"
							return nil
						},
					},
				},
			},
		}
		s := &Store{conn: conn, database: "billing", eventsKept: 30}
		require.NoError(t, s.keepEvents(t.Context(), logger))
		require.Equal(t, []string{
			"ALTER TABLE `billing`.usage_events MODIFY TTL toDateTime(ingested_at) + INTERVAL 30 DAY",
			"ALTER TABLE `billing`.usage_events_by_id MODIFY TTL toDateTime(ingested_at) + INTERVAL 40 DAY",
		}, conn.execs)
	})

	t.Run("skips ALTER when both already match", func(t *testing.T) {
		conn := &execRecordingConn{
			recordingConn: recordingConn{
				results: [][]func(dest ...any) error{
					{
						func(dest ...any) error {
							*(dest[0].(*string)) = "usage_events"
							*(dest[1].(*string)) = "ReplacingMergeTree(version) TTL toDateTime(ingested_at) + toIntervalDay(7) SETTINGS ttl_only_drop_parts = 1"
							return nil
						},
						func(dest ...any) error {
							*(dest[0].(*string)) = "usage_events_by_id"
							*(dest[1].(*string)) = "MergeTree TTL toDateTime(ingested_at) + toIntervalDay(40)"
							return nil
						},
					},
				},
			},
		}
		s := &Store{conn: conn, database: "billing", eventsKept: 7}
		require.NoError(t, s.keepEvents(t.Context(), logger))
		require.Empty(t, conn.execs)
	})

	t.Run("handles baseline chain before usage_events_by_id exists", func(t *testing.T) {
		conn := &execRecordingConn{
			recordingConn: recordingConn{
				results: [][]func(dest ...any) error{
					{
						func(dest ...any) error {
							*(dest[0].(*string)) = "usage_events"
							*(dest[1].(*string)) = "ReplacingMergeTree(version) TTL toDateTime(ingested_at) + toIntervalDay(7) SETTINGS ttl_only_drop_parts = 1"
							return nil
						},
					},
				},
			},
		}
		s := &Store{conn: conn, database: "billing", eventsKept: 14}
		require.NoError(t, s.keepEvents(t.Context(), logger))
		require.Equal(t, []string{
			"ALTER TABLE `billing`.usage_events MODIFY TTL toDateTime(ingested_at) + INTERVAL 14 DAY",
		}, conn.execs)
	})

	t.Run("keeps usage_events_by_id at max(EventsKeptDays, 40) and raw_usage_events at max(EventsKeptDays, 30)", func(t *testing.T) {
		conn := &execRecordingConn{
			recordingConn: recordingConn{
				results: [][]func(dest ...any) error{
					{
						func(dest ...any) error {
							*(dest[0].(*string)) = "usage_events"
							*(dest[1].(*string)) = "ReplacingMergeTree(version) TTL toDateTime(ingested_at) + toIntervalDay(7) SETTINGS ttl_only_drop_parts = 1"
							return nil
						},
						func(dest ...any) error {
							*(dest[0].(*string)) = "usage_events_by_id"
							*(dest[1].(*string)) = "MergeTree TTL toDateTime(ingested_at) + toIntervalDay(30) SETTINGS ttl_only_drop_parts = 1"
							return nil
						},
						func(dest ...any) error {
							*(dest[0].(*string)) = "raw_usage_events"
							*(dest[1].(*string)) = "ReplacingMergeTree(version) TTL toDateTime(ingested_at) + toIntervalDay(30) SETTINGS index_granularity = 8192"
							return nil
						},
					},
				},
			},
		}
		s := &Store{conn: conn, database: "billing", eventsKept: 7}
		require.NoError(t, s.keepEvents(t.Context(), logger))
		require.Equal(t, []string{
			"ALTER TABLE `billing`.usage_events_by_id MODIFY TTL toDateTime(ingested_at) + INTERVAL 40 DAY",
		}, conn.execs)

		conn2 := &execRecordingConn{
			recordingConn: recordingConn{
				results: [][]func(dest ...any) error{
					{
						func(dest ...any) error {
							*(dest[0].(*string)) = "usage_events"
							*(dest[1].(*string)) = "ReplacingMergeTree(version) TTL toDateTime(ingested_at) + toIntervalDay(7)"
							return nil
						},
						func(dest ...any) error {
							*(dest[0].(*string)) = "usage_events_by_id"
							*(dest[1].(*string)) = "MergeTree TTL toDateTime(ingested_at) + toIntervalDay(40)"
							return nil
						},
						func(dest ...any) error {
							*(dest[0].(*string)) = "raw_usage_events"
							*(dest[1].(*string)) = "ReplacingMergeTree(version) TTL toDateTime(ingested_at) + toIntervalDay(30)"
							return nil
						},
					},
				},
			},
		}
		s2 := &Store{conn: conn2, database: "billing", eventsKept: 45}
		require.NoError(t, s2.keepEvents(t.Context(), logger))
		require.Equal(t, []string{
			"ALTER TABLE `billing`.usage_events MODIFY TTL toDateTime(ingested_at) + INTERVAL 45 DAY",
			"ALTER TABLE `billing`.usage_events_by_id MODIFY TTL toDateTime(ingested_at) + INTERVAL 45 DAY",
			"ALTER TABLE `billing`.raw_usage_events MODIFY TTL toDateTime(ingested_at) + INTERVAL 45 DAY",
		}, conn2.execs)
	})
}

func TestBaselineCreatesUsageEventsByID(t *testing.T) {
	migrations, err := Migrations()
	require.NoError(t, err)
	require.NotEmpty(t, migrations)
	m := migrations[0]
	require.Equal(t, uint32(1), m.Version)
	require.Equal(t, "0001_usage.sql", m.Name)

	var createStmt, mvStmt string
	for _, stmt := range m.Statements {
		switch {
		case strings.Contains(stmt, "CREATE TABLE IF NOT EXISTS {database}.usage_events_by_id"):
			createStmt = stmt
		case strings.Contains(stmt, "CREATE MATERIALIZED VIEW IF NOT EXISTS {database}.usage_events_by_id_mv TO {database}.usage_events_by_id"):
			mvStmt = stmt
		}
	}
	require.NotEmpty(t, createStmt)
	require.Contains(t, createStmt, "ENGINE = MergeTree")
	require.Contains(t, createStmt, "ORDER BY (merchant_id, event_id)")
	require.Contains(t, createStmt, "TTL toDateTime(ingested_at) + INTERVAL 30 DAY")
	require.Contains(t, createStmt, "index_granularity = 256")
	require.NotContains(t, strings.ToUpper(createStmt), "PROJECTION")

	require.NotEmpty(t, mvStmt)
	require.Contains(t, mvStmt, "WHERE erased = 0")
	require.Contains(t, usageTables, "usage_events_by_id")
}

func TestMigration0003ExtendsEventDedupRetention(t *testing.T) {
	migrations, err := Migrations()
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(migrations), 3)
	m := migrations[2]
	require.Equal(t, uint32(3), m.Version)
	require.Equal(t, "0003_event_dedup.sql", m.Name)

	joined := strings.Join(m.Statements, "\n;\n")
	require.Contains(t, joined, "ADD COLUMN IF NOT EXISTS outcome Enum8('succeeded' = 1, 'refused' = 3) DEFAULT 'succeeded'")
	require.Contains(t, joined, "ADD COLUMN IF NOT EXISTS refusal LowCardinality(String) DEFAULT ''")
	require.Contains(t, joined, "MODIFY TTL toDateTime(ingested_at) + INTERVAL 40 DAY")
	require.Contains(t, joined, "DROP VIEW IF EXISTS {database}.usage_events_by_id_mv SYNC")
	require.Contains(t, joined, "CREATE MATERIALIZED VIEW IF NOT EXISTS {database}.usage_events_by_id_mv TO {database}.usage_events_by_id")
	require.Contains(t, joined, "outcome")
	require.Contains(t, joined, "refusal")
	require.NotContains(t, strings.ToUpper(joined), "DROP TABLE")
}

func TestMigrateDoesNotDowngradeUsageEventsByIDTTL(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)

	t.Run("eventsKept between 7 and 40 never downgrades usage_events_by_id below 40 days", func(t *testing.T) {
		conn := &execRecordingConn{
			recordingConn: recordingConn{
				results: [][]func(dest ...any) error{
					nil,
					{
						func(dest ...any) error {
							*(dest[0].(*string)) = "usage_events"
							*(dest[1].(*string)) = "ReplacingMergeTree(version) TTL toDateTime(ingested_at) + toIntervalDay(7) SETTINGS ttl_only_drop_parts = 1"
							return nil
						},
						func(dest ...any) error {
							*(dest[0].(*string)) = "usage_events_by_id"
							*(dest[1].(*string)) = "MergeTree TTL toDateTime(ingested_at) + toIntervalDay(40) SETTINGS ttl_only_drop_parts = 1"
							return nil
						},
						func(dest ...any) error {
							*(dest[0].(*string)) = "raw_usage_events"
							*(dest[1].(*string)) = "ReplacingMergeTree(version) TTL toDateTime(ingested_at) + toIntervalDay(30) SETTINGS ttl_only_drop_parts = 1"
							return nil
						},
					},
				},
			},
		}
		s := &Store{conn: conn, database: "billing", eventsKept: 14}
		require.NoError(t, s.migrate(t.Context(), logger, Chain()))

		for _, stmt := range conn.execs {
			require.NotContains(t, stmt, "usage_events_by_id MODIFY TTL", "migrate must not alter usage_events_by_id when it already meets max(eventsKept, 40)")
		}
		require.Contains(t, conn.execs, "ALTER TABLE `billing`.usage_events MODIFY TTL toDateTime(ingested_at) + INTERVAL 14 DAY")
	})

	t.Run("eventsKept above 40 raises all three tables via keepEvents", func(t *testing.T) {
		conn := &execRecordingConn{
			recordingConn: recordingConn{
				results: [][]func(dest ...any) error{
					nil,
					{
						func(dest ...any) error {
							*(dest[0].(*string)) = "usage_events"
							*(dest[1].(*string)) = "ReplacingMergeTree(version) TTL toDateTime(ingested_at) + toIntervalDay(7) SETTINGS ttl_only_drop_parts = 1"
							return nil
						},
						func(dest ...any) error {
							*(dest[0].(*string)) = "usage_events_by_id"
							*(dest[1].(*string)) = "MergeTree TTL toDateTime(ingested_at) + toIntervalDay(40) SETTINGS ttl_only_drop_parts = 1"
							return nil
						},
						func(dest ...any) error {
							*(dest[0].(*string)) = "raw_usage_events"
							*(dest[1].(*string)) = "ReplacingMergeTree(version) TTL toDateTime(ingested_at) + toIntervalDay(30) SETTINGS ttl_only_drop_parts = 1"
							return nil
						},
					},
				},
			},
		}
		s := &Store{conn: conn, database: "billing", eventsKept: 45}
		require.NoError(t, s.migrate(t.Context(), logger, Chain()))

		require.Contains(t, conn.execs, "ALTER TABLE `billing`.usage_events MODIFY TTL toDateTime(ingested_at) + INTERVAL 45 DAY")
		require.Contains(t, conn.execs, "ALTER TABLE `billing`.usage_events_by_id MODIFY TTL toDateTime(ingested_at) + INTERVAL 45 DAY")
		require.Contains(t, conn.execs, "ALTER TABLE `billing`.raw_usage_events MODIFY TTL toDateTime(ingested_at) + INTERVAL 45 DAY")
	})
}
