package eventstore

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

func TestBuildMeterQuerySQLAllAggregations(t *testing.T) {
	mid := uuidLiteral(uuid.MustParse("11111111-1111-7111-8111-111111111111"))
	from := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC)

	cases := []struct {
		agg        catalog.Aggregation
		valueProp  string
		wantSelect string
		wantWhere  string
		wantHaving string
		additive   bool
	}{
		{
			agg:        catalog.AggregationSum,
			valueProp:  "$.usage.tokens",
			wantSelect: "toString(sum(if(sign < 0, -assumeNotNull(toDecimal128OrNull(",
			wantWhere:  "IS NOT NULL",
			wantHaving: "HAVING sum(toInt64(sign)) > 0",
			additive:   true,
		},
		{
			agg:        catalog.AggregationCount,
			valueProp:  "",
			wantSelect: "toString(sum(toInt64(sign))) AS val",
			wantHaving: "HAVING sum(toInt64(sign)) > 0",
			additive:   true,
		},
		{
			agg:        catalog.AggregationMin,
			valueProp:  "latency",
			wantSelect: "toString(min(assumeNotNull(toDecimal128OrNull(",
			wantWhere:  "IS NOT NULL",
			wantHaving: "HAVING count() > 0",
		},
		{
			agg:        catalog.AggregationMax,
			valueProp:  "$.cpu.cores",
			wantSelect: "toString(max(assumeNotNull(toDecimal128OrNull(",
			wantWhere:  "IS NOT NULL",
			wantHaving: "HAVING count() > 0",
		},
		{
			agg:        catalog.AggregationLatest,
			valueProp:  "$.seats.active",
			wantSelect: "toString(argMax(assumeNotNull(toDecimal128OrNull(",
			wantWhere:  "IS NOT NULL",
			wantHaving: "HAVING count() > 0",
		},
		{
			agg:        catalog.AggregationUniqueCount,
			valueProp:  "$.actor.id",
			wantSelect: "toString(uniqExact(multiIf(",
			wantWhere:  "!= ''",
			wantHaving: "HAVING count() > 0",
		},
	}

	for _, tc := range cases {
		t.Run(string(tc.agg), func(t *testing.T) {
			sql, err := buildMeterQuerySQL(mid, MeterQuerySpec{
				EventType:     "chat",
				Aggregation:   tc.agg,
				ValueProperty: tc.valueProp,
				From:          from,
				To:            to,
				Limit:         50,
			})
			require.NoError(t, err)
			require.Contains(t, sql, "FROM {database}.usage_events FINAL WHERE")
			require.Contains(t, sql, "merchant_id = "+mid)
			require.Contains(t, sql, "event_type = 'chat'")
			require.Contains(t, sql, "outcome != 'refused'")
			require.Contains(t, sql, tc.wantSelect)
			if tc.wantWhere != "" {
				require.Contains(t, sql, tc.wantWhere)
			}
			if tc.agg == catalog.AggregationLatest {
				require.Contains(t, sql, "tuple(occurred_at, ingested_at, event_id)")
			}
			if !tc.additive {
				require.Contains(t, sql, "sign = 1")
				require.Contains(t, sql, "SELECT supersedes_event_id, toUInt32(revision - 1) FROM {database}.usage_events FINAL WHERE merchant_id = "+mid+" AND event_type = 'chat' AND occurred_at >= ")
			}
			require.Contains(t, sql, tc.wantHaving)
			require.Contains(t, sql, "LIMIT 51")
		})
	}
}

func TestBuildMeterQuerySQLPositionalAliasesNestedPathsAndBucketing(t *testing.T) {
	mid := uuidLiteral(uuid.MustParse("11111111-1111-7111-8111-111111111111"))
	cust := billing.CustomerID(uuid.MustParse("22222222-2222-7222-8222-222222222222"))
	from := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 6, 3, 0, 0, 0, 0, time.UTC)
	ny, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)

	sql, err := buildMeterQuerySQL(mid, MeterQuerySpec{
		EventType:     "inference",
		Aggregation:   catalog.AggregationSum,
		ValueProperty: "$.usage.input_tokens",
		CustomerID:    &cust,
		From:          from,
		To:            to,
		Interval:      billing.UsageByDay,
		Zone:          ny,
		GroupBy: []MeterQueryGroup{
			{CustomerID: true, Dimension: "customer_id"},
			{Dimension: "arbitrary_user_dim_name", Property: "$.meta.region"},
			{Dimension: "another_dim", Property: "model"},
		},
		Filters: []MeterQueryFilter{
			{Dimension: "arbitrary_user_dim_name", Property: "$.meta.region", Values: []string{"us-east", "eu-west"}},
		},
		Limit: 25,
		After: &MeterQueryCursor{
			WindowDate: "2026-06-01",
			Values:     []string{cust.String(), "us-east", "gpt-4o"},
		},
	})
	require.NoError(t, err)

	// Dimension names must never appear as raw SQL identifiers; only positional aliases d_0, d_1, c_id, w are used.
	require.NotContains(t, sql, "arbitrary_user_dim_name")
	require.NotContains(t, sql, "another_dim")
	require.Contains(t, sql, "toDate(occurred_at, 'America/New_York') AS w")
	require.Contains(t, sql, "toString(customer_id) AS c_id")
	require.Contains(t, sql, "JSONExtractString(properties, 'meta', 'region')")
	require.Contains(t, sql, "AS d_0")
	require.Contains(t, sql, "JSONExtractString(properties, 'model')")
	require.Contains(t, sql, "AS d_1")
	require.Contains(t, sql, "IN ('us-east', 'eu-west')")
	require.Contains(t, sql, "GROUP BY w, c_id, d_0, d_1")
	require.Contains(t, sql, "HAVING sum(toInt64(sign)) > 0 AND tuple(w, c_id, d_0, d_1) > tuple(toDate('2026-06-01'), '22222222-2222-7222-8222-222222222222', 'us-east', 'gpt-4o')")
	require.Contains(t, sql, "ORDER BY w ASC, c_id ASC, d_0 ASC, d_1 ASC")
	require.Contains(t, sql, "LIMIT 26")
}

func TestBuildMeterQuerySQLIntervals(t *testing.T) {
	mid := uuidLiteral(uuid.MustParse("11111111-1111-7111-8111-111111111111"))
	from := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC)
	ist, err := time.LoadLocation("Asia/Kolkata")
	require.NoError(t, err)

	for interval, want := range map[billing.UsageInterval]string{
		billing.UsageByHour:  "toTimeZone(toStartOfHour(occurred_at, 'Asia/Kolkata'), 'UTC') AS w",
		billing.UsageByDay:   "toDate(occurred_at, 'Asia/Kolkata') AS w",
		billing.UsageByWeek:  "toStartOfWeek(occurred_at, 1, 'Asia/Kolkata') AS w",
		billing.UsageByMonth: "toStartOfMonth(occurred_at, 'Asia/Kolkata') AS w",
	} {
		sql, err := buildMeterQuerySQL(mid, MeterQuerySpec{
			EventType:   "chat",
			Aggregation: catalog.AggregationCount,
			From:        from,
			To:          to,
			Interval:    interval,
			Zone:        ist,
			Limit:       10,
		})
		require.NoError(t, err)
		require.Contains(t, sql, want)
	}
}

func TestBuildMeterQuerySQLInjectionDefenses(t *testing.T) {
	mid := uuidLiteral(uuid.MustParse("11111111-1111-7111-8111-111111111111"))
	from := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC)

	t.Run("filter and cursor injection payloads are strictly quoted", func(t *testing.T) {
		payloads := []string{
			`' OR 1=1 --`,
			`'; DROP TABLE usage_events; --`,
			`a\' OR '1'='1`,
			`foo{database}bar`,
			"null\x00line\ncarriage\r",
		}
		sql, err := buildMeterQuerySQL(mid, MeterQuerySpec{
			EventType:   "chat",
			Aggregation: catalog.AggregationCount,
			From:        from,
			To:          to,
			GroupBy:     []MeterQueryGroup{{Dimension: "model", Property: "model"}},
			Filters:     []MeterQueryFilter{{Dimension: "model", Property: "model", Values: payloads}},
			Limit:       10,
			After:       &MeterQueryCursor{Values: []string{`' OR 1=1 --`}},
		})
		require.NoError(t, err)

		for _, p := range payloads {
			require.Contains(t, sql, stringLiteral(p))
		}
		// Ensure {database} inside quoted filter value is preserved untouched by Store.resolve,
		// and NUL / CR / LF are escaped.
		s := &Store{database: "prod_events"}
		resolved := s.resolve(sql)
		require.Contains(t, resolved, "FROM `prod_events`.usage_events FINAL")
		require.Contains(t, resolved, "'foo{database}bar'")
		require.Contains(t, resolved, `'null\0line\ncarriage\r'`)
		require.Contains(t, resolved, `IN ('\' OR 1=1 --', '\'; DROP TABLE usage_events; --', 'a\\\' OR \'1\'=\'1', 'foo{database}bar', 'null\0line\ncarriage\r')`)
		require.Contains(t, resolved, `HAVING sum(toInt64(sign)) > 0 AND tuple(d_0) > tuple('\' OR 1=1 --')`)
	})

	t.Run("invalid property paths are rejected even inside eventstore", func(t *testing.T) {
		badPaths := []string{
			"",
			"$.a'b",
			"$.a b",
			"$.a[0]",
			"$.a..b",
			`$.a"b`,
			"$.*",
		}
		for _, bad := range badPaths {
			_, err := buildMeterQuerySQL(mid, MeterQuerySpec{
				EventType:   "chat",
				Aggregation: catalog.AggregationCount,
				From:        from,
				To:          to,
				GroupBy:     []MeterQueryGroup{{Dimension: "x", Property: bad}},
				Limit:       10,
			})
			require.Error(t, err, "expected error for invalid property path %q", bad)
		}
	})

	t.Run("cursor shape and range mismatches are rejected", func(t *testing.T) {
		ws := from
		_, err := buildMeterQuerySQL(mid, MeterQuerySpec{
			EventType:   "chat",
			Aggregation: catalog.AggregationCount,
			From:        from,
			To:          to,
			Limit:       10,
			After:       &MeterQueryCursor{WindowStart: &ws},
		})
		require.Error(t, err)

		huge := time.Unix(999999999999, 0).UTC()
		_, err = buildMeterQuerySQL(mid, MeterQuerySpec{
			EventType:   "chat",
			Aggregation: catalog.AggregationCount,
			From:        from,
			To:          to,
			Interval:    billing.UsageByHour,
			Zone:        time.UTC,
			Limit:       10,
			After:       &MeterQueryCursor{WindowStart: &huge},
		})
		require.Error(t, err)

		_, err = buildMeterQuerySQL(mid, MeterQuerySpec{
			EventType:   "chat",
			Aggregation: catalog.AggregationCount,
			From:        from,
			To:          to,
			Interval:    billing.UsageByDay,
			Zone:        time.UTC,
			Limit:       10,
			After:       &MeterQueryCursor{WindowDate: "9999-12-31"},
		})
		require.Error(t, err)

		_, err = buildMeterQuerySQL(mid, MeterQuerySpec{
			EventType:   "chat",
			Aggregation: catalog.AggregationCount,
			From:        from,
			To:          to,
			GroupBy:     []MeterQueryGroup{{CustomerID: true, Dimension: "customer_id"}},
			Limit:       10,
			After:       &MeterQueryCursor{Values: []string{"not-a-uuid"}},
		})
		require.Error(t, err)
	})
}

func TestNormalizeDecimal(t *testing.T) {
	for raw, want := range map[string]catalog.Decimal{
		"0":                              "0",
		"0.000000":                       "0",
		"-0.000000":                      "0",
		"100.000000":                     "100",
		"12.500000":                      "12.5",
		"0.000001":                       "0.000001",
		"-5.250000":                      "-5.25",
		"99999999999999999999999.123456": "99999999999999999999999.123456",
	} {
		got, err := normalizeDecimal(raw)
		require.NoError(t, err, raw)
		require.Equal(t, want, got, raw)
		require.True(t, got.Valid(), raw)
	}
	for _, bad := range []string{"", "NaN", "1e5", "abc"} {
		_, err := normalizeDecimal(bad)
		require.Error(t, err, bad)
		require.False(t, strings.Contains(bad, ".") && err == nil)
	}
}

func TestBuildMeterQuerySQLIncludesUnratedRawUsageWithAntiJoin(t *testing.T) {
	mid := uuidLiteral(uuid.MustParse("11111111-1111-7111-8111-111111111111"))
	cust := billing.CustomerID(uuid.MustParse("22222222-2222-7222-8222-222222222222"))
	from := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC)

	sql, err := buildMeterQuerySQL(mid, MeterQuerySpec{
		EventType:     "tokens",
		Aggregation:   catalog.AggregationSum,
		ValueProperty: "tokens",
		CustomerID:    &cust,
		CustomerKey:   "acme-1",
		From:          from,
		To:            to,
		Limit:         10,
	})
	require.NoError(t, err)
	require.Contains(t, sql, "FROM {database}.usage_events FINAL WHERE")
	require.Contains(t, sql, "UNION ALL")
	require.Contains(t, sql, "FROM {database}.raw_usage_events FINAL WHERE")
	require.Equal(t, 1, strings.Count(sql, "{database}.raw_usage_events FINAL"))
	require.NotContains(t, sql, "WITH raw_tail AS")
	require.Contains(t, sql, "AND erased = 0")
	require.Contains(t, sql, "ifNull(toString(customer_id), '"+cust.String()+"') AS c_str")
	require.Contains(t, sql, "LEFT ANTI JOIN (SELECT event_id FROM {database}.usage_events_by_id WHERE merchant_id = "+mid+" AND event_id IN (SELECT event_id FROM {database}.raw_usage_events WHERE ")
	require.Contains(t, sql, ") AS rated USING (event_id)")
	require.Contains(t, sql, "(customer_id = "+uuidLiteral(uuid.UUID(cust))+" OR (isNull(customer_id) AND customer_key = 'acme-1'))")
	require.Contains(t, sql, "ORDER BY event_id, ingested_at ASC LIMIT 1 BY event_id")

	// Count aggregation has no JSON property predicate, so erased = 0 on
	// raw_usage_events is essential to keep erased unrated events from inflating
	// counts.
	countSQL, err := buildMeterQuerySQL(mid, MeterQuerySpec{
		EventType:   "tokens",
		Aggregation: catalog.AggregationCount,
		From:        from,
		To:          to,
		Limit:       10,
	})
	require.NoError(t, err)
	_, rawPart, found := strings.Cut(countSQL, "FROM {database}.raw_usage_events FINAL WHERE ")
	require.True(t, found)
	require.Contains(t, rawPart, "AND erased = 0")
}
