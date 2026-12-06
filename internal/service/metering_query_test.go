package service

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
)

func TestValidateMeterQueryBase(t *testing.T) {
	from := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC)
	cid := billing.CustomerID(uuid.New())
	zeroCID := billing.CustomerID{}

	t.Run("valid defaults", func(t *testing.T) {
		got, err := validateMeterQueryBase(billing.QueryMeterParams{From: from, To: to})
		require.NoError(t, err)
		require.Equal(t, billing.DefaultMeterQueryLimit, got.limit)
		require.Nil(t, got.zone)
		require.Nil(t, got.customerID)
	})

	cases := []struct {
		name      string
		params    billing.QueryMeterParams
		wantParam string
	}{
		{"missing from", billing.QueryMeterParams{To: to}, "from"},
		{"missing to", billing.QueryMeterParams{From: from}, "to"},
		{"from equals to", billing.QueryMeterParams{From: from, To: from}, "from"},
		{"from after to", billing.QueryMeterParams{From: to, To: from}, "from"},
		{"zero customer_id", billing.QueryMeterParams{From: from, To: to, CustomerID: &zeroCID}, "customer_id"},
		{"both customer_id and customer_key", billing.QueryMeterParams{From: from, To: to, CustomerID: &cid, CustomerKey: "acct-1"}, "customer_key"},
		{"invalid customer_key uuid", billing.QueryMeterParams{From: from, To: to, CustomerKey: uuid.NewString()}, "customer_key"},
		{"invalid interval", billing.QueryMeterParams{From: from, To: to, Interval: "minute"}, "interval"},
		{"invalid timezone", billing.QueryMeterParams{From: from, To: to, Timezone: "Mars/Olympus"}, "timezone"},
		{"local timezone refused", billing.QueryMeterParams{From: from, To: to, Timezone: "Local"}, "timezone"},
		{"negative limit", billing.QueryMeterParams{From: from, To: to, Limit: -1}, "limit"},
		{"limit over max", billing.QueryMeterParams{From: from, To: to, Limit: billing.MaxMeterQueryLimit + 1}, "limit"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := validateMeterQueryBase(tc.params)
			require.Error(t, err)
			refusal := RefusalOf(err)
			require.NotNil(t, refusal)
			require.Equal(t, billing.CodeInvalidParam, refusal.Code)
			require.NotNil(t, refusal.Param)
			require.Equal(t, tc.wantParam, *refusal.Param)
		})
	}
}

func TestBuildMeterQuerySpecAllowlistAndBounds(t *testing.T) {
	from := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC)

	dims := map[string]string{
		"model":  "model",
		"region": "$.meta.region",
		"tier":   "$.plan.tier",
	}
	for i := range 20 {
		dims[fmt.Sprintf("d%d", i)] = fmt.Sprintf("$.d.k%d", i)
	}
	meter := &billing.Meter{
		Key:           "tokens",
		EventType:     "chat",
		Aggregation:   catalog.AggregationSum,
		ValueProperty: "$.usage.tokens",
		Dimensions:    dims,
	}

	t.Run("deduplicates group_by preserving order and allows customer_id", func(t *testing.T) {
		spec, names, err := buildMeterQuerySpec(meter, nil, from, to, billing.UsageByDay, time.UTC,
			[]string{"region", "customer_id", "region", "model"},
			map[string][]string{"tier": {"pro", "pro", "enterprise"}},
			50,
		)
		require.NoError(t, err)
		require.Equal(t, []string{"region", "customer_id", "model"}, names)
		require.Len(t, spec.GroupBy, 3)
		require.Equal(t, "$.meta.region", spec.GroupBy[0].Property)
		require.True(t, spec.GroupBy[1].CustomerID)
		require.Equal(t, "model", spec.GroupBy[2].Property)
		require.Len(t, spec.Filters, 1)
		require.Equal(t, []string{"enterprise", "pro"}, spec.Filters[0].Values)
	})

	t.Run("refuses undeclared group_by", func(t *testing.T) {
		_, _, err := buildMeterQuerySpec(meter, nil, from, to, "", time.UTC, []string{"secret_prop"}, nil, 10)
		refusal := RefusalOf(err)
		require.NotNil(t, refusal)
		require.Equal(t, billing.CodeInvalidParam, refusal.Code)
		require.Equal(t, "group_by", *refusal.Param)
	})

	t.Run("refuses empty group_by entry", func(t *testing.T) {
		_, _, err := buildMeterQuerySpec(meter, nil, from, to, "", time.UTC, []string{""}, nil, 10)
		refusal := RefusalOf(err)
		require.NotNil(t, refusal)
		require.Equal(t, billing.CodeInvalidParam, refusal.Code)
		require.Equal(t, "group_by", *refusal.Param)
	})

	t.Run("refuses more than 8 group_by dimensions", func(t *testing.T) {
		tooMany := []string{"d0", "d1", "d2", "d3", "d4", "d5", "d6", "d7", "d8"}
		_, _, err := buildMeterQuerySpec(meter, nil, from, to, "", time.UTC, tooMany, nil, 10)
		refusal := RefusalOf(err)
		require.NotNil(t, refusal)
		require.Equal(t, billing.CodeInvalidParam, refusal.Code)
		require.Equal(t, "group_by", *refusal.Param)
	})

	t.Run("refuses undeclared filter key", func(t *testing.T) {
		_, _, err := buildMeterQuerySpec(meter, nil, from, to, "", time.UTC, nil, map[string][]string{"undeclared": {"x"}}, 10)
		refusal := RefusalOf(err)
		require.NotNil(t, refusal)
		require.Equal(t, billing.CodeInvalidParam, refusal.Code)
		require.Equal(t, "filter", *refusal.Param)
	})

	t.Run("refuses empty filter slice", func(t *testing.T) {
		_, _, err := buildMeterQuerySpec(meter, nil, from, to, "", time.UTC, nil, map[string][]string{"model": {}}, 10)
		refusal := RefusalOf(err)
		require.NotNil(t, refusal)
		require.Equal(t, billing.CodeInvalidParam, refusal.Code)
		require.Equal(t, "filter", *refusal.Param)
	})

	t.Run("refuses more than 16 filter keys", func(t *testing.T) {
		f := map[string][]string{}
		for i := range 17 {
			f[fmt.Sprintf("d%d", i)] = []string{"v"}
		}
		_, _, err := buildMeterQuerySpec(meter, nil, from, to, "", time.UTC, nil, f, 10)
		refusal := RefusalOf(err)
		require.NotNil(t, refusal)
		require.Equal(t, billing.CodeInvalidParam, refusal.Code)
		require.Equal(t, "filter", *refusal.Param)
	})

	t.Run("refuses more than 256 total filter values", func(t *testing.T) {
		vals := make([]string, 257)
		for i := range vals {
			vals[i] = fmt.Sprintf("v-%d", i)
		}
		_, _, err := buildMeterQuerySpec(meter, nil, from, to, "", time.UTC, nil, map[string][]string{"model": vals}, 10)
		refusal := RefusalOf(err)
		require.NotNil(t, refusal)
		require.Equal(t, billing.CodeInvalidParam, refusal.Code)
		require.Equal(t, "filter", *refusal.Param)
	})
}

func TestMeterQueryCursorRoundTripAndTamperRejection(t *testing.T) {
	midA := billing.MerchantID(uuid.New())
	midB := billing.MerchantID(uuid.New())
	from := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 6, 3, 0, 0, 0, 0, time.UTC)
	cid := billing.CustomerID(uuid.New())

	daySpec := eventstore.MeterQuerySpec{
		EventType:     "chat",
		Aggregation:   catalog.AggregationSum,
		ValueProperty: "tokens",
		From:          from,
		To:            to,
		Interval:      billing.UsageByDay,
		Zone:          time.UTC,
		GroupBy: []eventstore.MeterQueryGroup{
			{CustomerID: true, Dimension: "customer_id"},
			{Dimension: "model", Property: "model"},
		},
		Filters: []eventstore.MeterQueryFilter{
			{Dimension: "model", Property: "model", Values: []string{"gpt-4o"}},
		},
		Limit: 10,
	}

	dayFP := meterQueryFingerprint(midA, "tokens", daySpec)
	dayCursor := encodeMeterQueryCursor(dayFP, daySpec, eventstore.MeterQueryRow{
		WindowDate: "2026-06-01",
		CustomerID: &cid,
		Dimensions: map[string]string{"model": "gpt-4o"},
	})

	decodedDay, err := decodeMeterQueryCursor(dayCursor, dayFP, daySpec)
	require.NoError(t, err)
	require.Nil(t, decodedDay.WindowStart)
	require.Equal(t, "2026-06-01", decodedDay.WindowDate)
	require.Equal(t, []string{cid.String(), "gpt-4o"}, decodedDay.Values)

	hourSpec := daySpec
	hourSpec.Interval = billing.UsageByHour
	hourFP := meterQueryFingerprint(midA, "tokens", hourSpec)
	ws := from
	hourCursor := encodeMeterQueryCursor(hourFP, hourSpec, eventstore.MeterQueryRow{
		WindowStart: &ws,
		CustomerID:  &cid,
		Dimensions:  map[string]string{"model": "gpt-4o"},
	})

	decodedHour, err := decodeMeterQueryCursor(hourCursor, hourFP, hourSpec)
	require.NoError(t, err)
	require.NotNil(t, decodedHour.WindowStart)
	require.True(t, ws.Equal(*decodedHour.WindowStart))
	require.Empty(t, decodedHour.WindowDate)
	require.Equal(t, []string{cid.String(), "gpt-4o"}, decodedHour.Values)

	t.Run("rejects cross-merchant cursor reuse", func(t *testing.T) {
		otherMerchantFP := meterQueryFingerprint(midB, "tokens", daySpec)
		require.NotEqual(t, dayFP, otherMerchantFP)

		_, err := decodeMeterQueryCursor(dayCursor, otherMerchantFP, daySpec)
		refusal := RefusalOf(err)
		require.NotNil(t, refusal)
		require.Equal(t, billing.CodeInvalidCursor, refusal.Code)
		require.Equal(t, "cursor", *refusal.Param)
	})

	t.Run("rejects tampered fingerprint when filter changes", func(t *testing.T) {
		other := daySpec
		other.Filters = []eventstore.MeterQueryFilter{{Dimension: "model", Property: "model", Values: []string{"model-b"}}}
		otherFP := meterQueryFingerprint(midA, "tokens", other)
		require.NotEqual(t, dayFP, otherFP)

		_, err := decodeMeterQueryCursor(dayCursor, otherFP, other)
		refusal := RefusalOf(err)
		require.NotNil(t, refusal)
		require.Equal(t, billing.CodeInvalidCursor, refusal.Code)
		require.Equal(t, "cursor", *refusal.Param)
	})

	t.Run("rejects out-of-range hour cursor timestamps", func(t *testing.T) {
		for _, badSec := range []int64{999999999999, -1, from.Add(-2 * time.Hour).Unix(), to.Unix()} {
			sec := badSec
			crafted := pagination.Encode(meterQueryCursor{
				Fingerprint: hourFP,
				WindowStart: &sec,
				Values:      []string{cid.String(), "gpt-4o"},
			})
			_, err := decodeMeterQueryCursor(crafted, hourFP, hourSpec)
			refusal := RefusalOf(err)
			require.NotNil(t, refusal, "w=%d", badSec)
			require.Equal(t, billing.CodeInvalidCursor, refusal.Code)
			require.Equal(t, "cursor", *refusal.Param)
		}
	})

	t.Run("rejects out-of-range or malformed date cursor windows", func(t *testing.T) {
		for _, badDate := range []string{"9999-12-31", "1969-12-31", "2026-05-31", "2026-06-03", "not-a-date"} {
			crafted := pagination.Encode(meterQueryCursor{
				Fingerprint: dayFP,
				WindowDate:  badDate,
				Values:      []string{cid.String(), "gpt-4o"},
			})
			_, err := decodeMeterQueryCursor(crafted, dayFP, daySpec)
			refusal := RefusalOf(err)
			require.NotNil(t, refusal, "wd=%q", badDate)
			require.Equal(t, billing.CodeInvalidCursor, refusal.Code)
			require.Equal(t, "cursor", *refusal.Param)
		}
	})

	t.Run("rejects corrupt base64 or garbage", func(t *testing.T) {
		for _, bad := range []string{"!!!not-base64!!!", "e30", dayCursor + "A", hourCursor + "A"} {
			_, err := decodeMeterQueryCursor(bad, dayFP, daySpec)
			refusal := RefusalOf(err)
			require.NotNil(t, refusal, bad)
			require.Equal(t, billing.CodeInvalidCursor, refusal.Code)
		}
	})

	t.Run("rejects cursor on ungrouped non-bucketed query", func(t *testing.T) {
		ungrouped := eventstore.MeterQuerySpec{
			EventType:   "chat",
			Aggregation: catalog.AggregationCount,
			From:        from,
			To:          to,
			Zone:        time.UTC,
			Limit:       10,
		}
		_, err := decodeMeterQueryCursor(dayCursor, meterQueryFingerprint(midA, "tokens", ungrouped), ungrouped)
		refusal := RefusalOf(err)
		require.NotNil(t, refusal)
		require.Equal(t, billing.CodeInvalidCursor, refusal.Code)
	})
}

func TestHavanaFallBackMidnightDayBucketAlignment(t *testing.T) {
	havana, err := time.LoadLocation("America/Havana")
	require.NoError(t, err)

	// America/Havana fell back on 2025-11-02 at 01:00 CDT -> 00:00 CST
	// (historical tzdata): midnight repeated at 04:00Z CDT and 05:00Z CST, so
	// calendarutil.DayStart is 2025-11-02T05:00:00Z and ends 2025-11-03T05:00:00Z.
	from := time.Date(2025, 11, 2, 4, 0, 0, 0, time.UTC)
	to := time.Date(2025, 11, 3, 12, 0, 0, 0, time.UTC)

	starts, end := calendarutil.Buckets(from, to, string(billing.UsageByDay), havana, billing.MaxUsageBuckets)
	require.Len(t, starts, 2)
	wantNov2Start := time.Date(2025, 11, 2, 5, 0, 0, 0, time.UTC)
	wantNov3Start := time.Date(2025, 11, 3, 5, 0, 0, 0, time.UTC)
	require.True(t, wantNov2Start.Equal(starts[0]), "got %s", starts[0])
	require.True(t, wantNov3Start.Equal(starts[1]), "got %s", starts[1])

	windowEnds := map[time.Time]time.Time{
		starts[0]: starts[1],
		starts[1]: end,
	}

	// Simulate ClickHouse returning local Date 2025-11-02 converted via DayStart.
	chWindowStart := calendarutil.DayStart(2025, time.November, 2, havana).UTC()
	require.True(t, wantNov2Start.Equal(chWindowStart))
	gotEnd := bucketEndFor(chWindowStart, billing.UsageByDay, havana, windowEnds)
	require.True(t, wantNov3Start.Equal(gotEnd), "got %s", gotEnd)

	// Cursor for 2025-11-02 encodes and decodes cleanly inside [from, to).
	mid := billing.MerchantID(uuid.New())
	spec := eventstore.MeterQuerySpec{
		EventType:   "chat",
		Aggregation: catalog.AggregationCount,
		From:        from,
		To:          to,
		Interval:    billing.UsageByDay,
		Zone:        havana,
		Limit:       1,
	}
	fp := meterQueryFingerprint(mid, "requests", spec)
	cur := encodeMeterQueryCursor(fp, spec, eventstore.MeterQueryRow{
		WindowStart: &chWindowStart,
		WindowDate:  "2025-11-02",
	})
	decoded, err := decodeMeterQueryCursor(cur, fp, spec)
	require.NoError(t, err)
	require.Equal(t, "2025-11-02", decoded.WindowDate)
}
