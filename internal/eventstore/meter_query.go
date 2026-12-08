package eventstore

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/catalogrules"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
)

var (
	minClickHouseDate = time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC)
	maxClickHouseDate = time.Date(2149, 6, 6, 0, 0, 0, 0, time.UTC)
)

// MeterQueryGroup is one grouping column of a meter query: either the event's
// customer_id or a declared dimension mapped to its validated JSON property
// path.
type MeterQueryGroup struct {
	CustomerID bool
	Dimension  string
	Property   string
}

// MeterQueryFilter restricts a meter query to events whose declared dimension
// matches one of Values.
type MeterQueryFilter struct {
	Dimension string
	Property  string
	Values    []string
}

// MeterQueryCursor is the exclusive keyset position to resume after. For hour
// intervals WindowStart is set; for day/week/month intervals WindowDate holds
// the canonical YYYY-MM-DD local calendar date.
type MeterQueryCursor struct {
	WindowStart *time.Time
	WindowDate  string
	Values      []string
}

// MeterQuerySpec is a validated meter dimension query against deduplicated
// usage_events and unrated raw_usage_events (anti-joined by event_id so every
// event counts exactly once).
type MeterQuerySpec struct {
	EventType     string
	Aggregation   catalog.Aggregation
	ValueProperty string
	CustomerID    *billing.CustomerID
	CustomerKey   string
	From          time.Time
	To            time.Time
	Interval      billing.UsageInterval
	Zone          *time.Location
	GroupBy       []MeterQueryGroup
	Filters       []MeterQueryFilter
	Limit         int
	After         *MeterQueryCursor
}

// MeterQueryRow is one aggregated row read from ClickHouse. WindowDate holds
// the canonical YYYY-MM-DD local calendar date for day/week/month intervals.
type MeterQueryRow struct {
	WindowStart *time.Time
	WindowDate  string
	CustomerID  *billing.CustomerID
	Dimensions  map[string]string
	Value       catalog.Decimal
	EventCount  int64
}

// IsMeterDateInterval reports whether interval groups by a local calendar Date
// in ClickHouse (day, week, month) rather than a UTC DateTime instant (hour).
func IsMeterDateInterval(interval billing.UsageInterval) bool {
	return interval == billing.UsageByDay || interval == billing.UsageByWeek || interval == billing.UsageByMonth
}

// ParseClickHouseDate parses a canonical YYYY-MM-DD date within ClickHouse's
// Date type bounds (1970-01-01..2149-06-06).
func ParseClickHouseDate(raw string) (time.Time, error) {
	d, err := time.Parse("2006-01-02", raw)
	if err != nil || d.Format("2006-01-02") != raw {
		return time.Time{}, fmt.Errorf("invalid date %q", raw)
	}
	if d.Before(minClickHouseDate) || d.After(maxClickHouseDate) {
		return time.Time{}, fmt.Errorf("date %q out of ClickHouse Date range", raw)
	}
	return d.UTC(), nil
}

// QueryMeter aggregates deduplicated raw usage events for a meter over
// [spec.From, spec.To), returning up to spec.Limit+1 rows ordered stably by
// (window_start?, group_by...) so the caller can determine HasMore and build a
// keyset cursor.
func (s *Store) QueryMeter(ctx context.Context, spec MeterQuerySpec) ([]MeterQueryRow, error) {
	mid, err := s.merchant(ctx)
	if err != nil {
		return nil, err
	}
	sql, err := buildMeterQuerySQL(mid, spec)
	if err != nil {
		return nil, err
	}
	hasWindow := spec.Interval != ""
	dateInterval := IsMeterDateInterval(spec.Interval)
	var out []MeterQueryRow
	err = s.query(ctx, "query meter", sql, func(rows interface{ Scan(...any) error }) error {
		var windowStart time.Time
		groupVals := make([]string, len(spec.GroupBy))
		var rawValue string
		var eventCount int64

		dest := make([]any, 0, 1+len(spec.GroupBy)+2)
		if hasWindow {
			dest = append(dest, &windowStart)
		}
		for i := range groupVals {
			dest = append(dest, &groupVals[i])
		}
		dest = append(dest, &rawValue, &eventCount)

		if err := rows.Scan(dest...); err != nil {
			return err
		}
		val, err := normalizeDecimal(rawValue)
		if err != nil {
			return fmt.Errorf("invalid aggregated decimal %q: %w", rawValue, err)
		}
		row := MeterQueryRow{
			Dimensions: map[string]string{},
			Value:      val,
			EventCount: eventCount,
		}
		if hasWindow {
			if dateInterval {
				y, m, d := windowStart.Date()
				ws := calendarutil.DayStart(y, m, d, spec.Zone).UTC()
				row.WindowStart = &ws
				row.WindowDate = fmt.Sprintf("%04d-%02d-%02d", y, int(m), d)
			} else {
				ws := windowStart.UTC()
				row.WindowStart = &ws
			}
		}
		for i, g := range spec.GroupBy {
			if g.CustomerID {
				if groupVals[i] != "" {
					cid, err := billing.ParseCustomerID(groupVals[i])
					if err != nil {
						return fmt.Errorf("invalid customer_id %q: %w", groupVals[i], err)
					}
					row.CustomerID = &cid
				}
			} else {
				row.Dimensions[g.Dimension] = groupVals[i]
			}
		}
		out = append(out, row)
		return nil
	})
	return out, err
}

// buildMeterQuerySQL builds a ClickHouse query over deduplicated
// {database}.usage_events FINAL and unrated {database}.raw_usage_events FINAL
// using positional column aliases (w, c_id, d_0, d_1, ...) and strict quoting
// so no caller identifier ever enters SQL text.
func buildMeterQuerySQL(mid string, spec MeterQuerySpec) (string, error) {
	if spec.EventType == "" {
		return "", fmt.Errorf("eventstore: meter query requires event_type")
	}
	if !spec.From.Before(spec.To) {
		return "", fmt.Errorf("eventstore: meter query requires from < to")
	}
	if spec.Limit < 1 {
		return "", fmt.Errorf("eventstore: meter query limit must be positive")
	}

	var selectCols []string
	var groupCols []string
	var orderCols []string
	var cursorLiterals []string

	if spec.Interval != "" {
		if spec.Zone == nil {
			return "", fmt.Errorf("eventstore: meter query with interval requires timezone")
		}
		bucketExpr, err := meterBucketExpr(spec.Interval, spec.Zone)
		if err != nil {
			return "", err
		}
		selectCols = append(selectCols, bucketExpr+" AS w")
		groupCols = append(groupCols, "w")
		orderCols = append(orderCols, "w ASC")
		if spec.After != nil {
			if IsMeterDateInterval(spec.Interval) {
				if spec.After.WindowStart != nil || spec.After.WindowDate == "" {
					return "", fmt.Errorf("eventstore: meter query cursor missing window_date")
				}
				d, err := ParseClickHouseDate(spec.After.WindowDate)
				if err != nil {
					return "", fmt.Errorf("eventstore: meter query cursor invalid window_date: %w", err)
				}
				cursorLiterals = append(cursorLiterals, dateLiteral(d))
			} else {
				if spec.After.WindowStart == nil || spec.After.WindowDate != "" {
					return "", fmt.Errorf("eventstore: meter query cursor missing window_start")
				}
				sec := spec.After.WindowStart.UTC().Unix()
				if sec < 0 || sec > math.MaxUint32 {
					return "", fmt.Errorf("eventstore: meter query cursor window_start out of ClickHouse DateTime range")
				}
				cursorLiterals = append(cursorLiterals, dateTimeLiteral(*spec.After.WindowStart))
			}
		}
	} else if spec.After != nil && (spec.After.WindowStart != nil || spec.After.WindowDate != "") {
		return "", fmt.Errorf("eventstore: meter query cursor carries unexpected window")
	}

	dimAliasIdx := 0
	for i, g := range spec.GroupBy {
		if g.CustomerID {
			selectCols = append(selectCols, "toString(customer_id) AS c_id")
			groupCols = append(groupCols, "c_id")
			orderCols = append(orderCols, "c_id ASC")
			if spec.After != nil {
				if i >= len(spec.After.Values) {
					return "", fmt.Errorf("eventstore: meter query cursor value count mismatch")
				}
				if spec.After.Values[i] == "" {
					cursorLiterals = append(cursorLiterals, stringLiteral(""))
				} else {
					cid, err := billing.ParseCustomerID(spec.After.Values[i])
					if err != nil {
						return "", fmt.Errorf("eventstore: meter query cursor invalid customer_id: %w", err)
					}
					cursorLiterals = append(cursorLiterals, stringLiteral(cid.String()))
				}
			}
			continue
		}
		expr, err := jsonTextExpr(g.Property)
		if err != nil {
			return "", fmt.Errorf("eventstore: group_by dimension %q: %w", g.Dimension, err)
		}
		alias := fmt.Sprintf("d_%d", dimAliasIdx)
		dimAliasIdx++
		selectCols = append(selectCols, expr+" AS "+alias)
		groupCols = append(groupCols, alias)
		orderCols = append(orderCols, alias+" ASC")
		if spec.After != nil {
			if i >= len(spec.After.Values) {
				return "", fmt.Errorf("eventstore: meter query cursor value count mismatch")
			}
			cursorLiterals = append(cursorLiterals, stringLiteral(spec.After.Values[i]))
		}
	}

	if spec.After != nil {
		if len(spec.After.Values) != len(spec.GroupBy) {
			return "", fmt.Errorf("eventstore: meter query cursor value count mismatch")
		}
		if len(groupCols) == 0 {
			return "", fmt.Errorf("eventstore: meter query cursor not allowed without grouping or interval")
		}
	}

	baseWhere := []string{
		"merchant_id = " + mid,
		"event_type = " + stringLiteral(spec.EventType),
		"occurred_at >= " + timeLiteral(spec.From),
		"occurred_at < " + timeLiteral(spec.To),
	}
	usageWhere := append(append([]string{}, baseWhere...), "outcome != 'refused'")
	rawWhere := append(append([]string{}, baseWhere...), "erased = 0")
	if spec.CustomerID != nil && !spec.CustomerID.IsZero() {
		cidLit := uuidLiteral(uuid.UUID(*spec.CustomerID))
		usageWhere = append(usageWhere, "customer_id = "+cidLit)
		if spec.CustomerKey != "" {
			rawWhere = append(rawWhere, "(customer_id = "+cidLit+" OR (isNull(customer_id) AND customer_key = "+stringLiteral(spec.CustomerKey)+"))")
		} else {
			rawWhere = append(rawWhere, "customer_id = "+cidLit)
		}
	}

	rawKeyWhere := append([]string{}, rawWhere...)

	for _, f := range spec.Filters {
		if len(f.Values) == 0 {
			return "", fmt.Errorf("eventstore: filter %q must have at least one value", f.Dimension)
		}
		expr, err := jsonTextExpr(f.Property)
		if err != nil {
			return "", fmt.Errorf("eventstore: filter dimension %q: %w", f.Dimension, err)
		}
		lits := make([]string, len(f.Values))
		for i, v := range f.Values {
			lits[i] = stringLiteral(v)
		}
		pred := expr + " IN (" + strings.Join(lits, ", ") + ")"
		usageWhere = append(usageWhere, pred)
		rawWhere = append(rawWhere, pred)
	}

	aggExpr, extraWhere, err := meterAggExpr(spec.Aggregation, spec.ValueProperty)
	if err != nil {
		return "", err
	}
	if extraWhere != "" {
		usageWhere = append(usageWhere, extraWhere)
		rawWhere = append(rawWhere, extraWhere)
	}

	additive := spec.Aggregation == catalog.AggregationSum || spec.Aggregation == catalog.AggregationCount
	if !additive {
		// Non-additive aggregations (min, max, latest, unique_count) must
		// operate exclusively over active (non-superseded, non-voided) root or
		// replacement rows so voided/amended revisions never leak into results.
		// Because every compensating -1 row carries the exact event_type and
		// occurred_at of the revision it supersedes, pruning the subquery by
		// event_type and [From, To) is exact while keeping granule scans bounded.
		subWhere := "merchant_id = " + mid +
			" AND event_type = " + stringLiteral(spec.EventType) +
			" AND occurred_at >= " + timeLiteral(spec.From) +
			" AND occurred_at < " + timeLiteral(spec.To) +
			" AND sign = -1 AND outcome != 'refused' AND revision > 0"
		if spec.CustomerID != nil && !spec.CustomerID.IsZero() {
			subWhere += " AND customer_id = " + uuidLiteral(uuid.UUID(*spec.CustomerID))
		}
		usageWhere = append(usageWhere,
			"sign = 1",
			"(if(supersedes_event_id = "+zeroUUID+", event_id, supersedes_event_id), revision) NOT IN ("+
				"SELECT supersedes_event_id, toUInt32(revision - 1) FROM {database}.usage_events FINAL WHERE "+subWhere+")",
		)
	}

	// Exclude any raw_usage_events row whose event_id has already been rated
	// into usage_events (indexed by primary key in usage_events_by_id) so every
	// event_id is counted exactly once across unrated and rated storage.
	// Use LEFT ANTI JOIN so ClickHouse evaluates raw_usage_events FINAL +
	// properties decoding + LIMIT 1 BY event_id only once (never double-inlining
	// a CTE), while scoping usage_events_by_id by its (merchant_id, event_id)
	// primary key via a lightweight non-FINAL key-only scan of raw_usage_events
	// so high-volume merchants never materialize an unbounded anti-join hash table.
	antiJoinWhere := "merchant_id = " + mid + " AND event_id IN (SELECT event_id FROM {database}.raw_usage_events WHERE " + strings.Join(rawKeyWhere, " AND ") + ")"

	// When filtering by a single CustomerID, project that CustomerID for
	// unrated key-attributed rows (where raw_usage_events.customer_id IS NULL)
	// so rated and unrated rows merge into the same group_by=["customer_id"] bucket.
	rawCustFallback := "''"
	if spec.CustomerID != nil && !spec.CustomerID.IsZero() {
		rawCustFallback = stringLiteral(spec.CustomerID.String())
	}

	countExpr := "toInt64(count())"
	havingExpr := "count() > 0"
	if additive {
		countExpr = "sum(toInt64(sign))"
		havingExpr = "sum(toInt64(sign)) > 0"
	}

	selectCols = append(selectCols, aggExpr+" AS val", countExpr+" AS event_count")

	var b strings.Builder
	b.WriteString("SELECT ")
	b.WriteString(strings.Join(selectCols, ", "))
	b.WriteString(" FROM (SELECT event_id, c_str AS customer_id, occurred_at, ingested_at, properties, sign FROM (SELECT event_id, toString(customer_id) AS c_str, occurred_at, ingested_at, properties, sign FROM {database}.usage_events FINAL WHERE ")
	b.WriteString(strings.Join(usageWhere, " AND "))
	b.WriteString(" UNION ALL SELECT rt.event_id AS event_id, rt.c_str AS c_str, rt.occurred_at AS occurred_at, rt.ingested_at AS ingested_at, rt.properties AS properties, toInt8(1) AS sign FROM (SELECT event_id, ifNull(toString(customer_id), ")
	b.WriteString(rawCustFallback)
	b.WriteString(") AS c_str, occurred_at, ingested_at, properties FROM {database}.raw_usage_events FINAL WHERE ")
	b.WriteString(strings.Join(rawWhere, " AND "))
	b.WriteString(" ORDER BY event_id, ingested_at ASC LIMIT 1 BY event_id) AS rt LEFT ANTI JOIN (SELECT event_id FROM {database}.usage_events_by_id WHERE ")
	b.WriteString(antiJoinWhere)
	b.WriteString(") AS rated USING (event_id)))")
	if len(groupCols) > 0 {
		b.WriteString(" GROUP BY ")
		b.WriteString(strings.Join(groupCols, ", "))
	}
	b.WriteString(" HAVING ")
	b.WriteString(havingExpr)
	if spec.After != nil && len(groupCols) > 0 {
		b.WriteString(" AND tuple(")
		b.WriteString(strings.Join(groupCols, ", "))
		b.WriteString(") > tuple(")
		b.WriteString(strings.Join(cursorLiterals, ", "))
		b.WriteString(")")
	}
	if len(orderCols) > 0 {
		b.WriteString(" ORDER BY ")
		b.WriteString(strings.Join(orderCols, ", "))
	}
	fmt.Fprintf(&b, " LIMIT %d", spec.Limit+1)
	return b.String(), nil
}

// meterBucketExpr returns the ClickHouse bucket expression for occurred_at in
// zone: DateTime('UTC') for hour, and local calendar Date for day/week/month so
// Go places each local date at calendarutil.DayStart(y, m, d, zone) without
// diverging on repeated DST midnights.
func meterBucketExpr(interval billing.UsageInterval, zone *time.Location) (string, error) {
	tz := stringLiteral(zone.String())
	switch interval {
	case billing.UsageByHour:
		return "toTimeZone(toStartOfHour(occurred_at, " + tz + "), 'UTC')", nil
	case billing.UsageByDay:
		return "toDate(occurred_at, " + tz + ")", nil
	case billing.UsageByWeek:
		return "toStartOfWeek(occurred_at, 1, " + tz + ")", nil
	case billing.UsageByMonth:
		return "toStartOfMonth(occurred_at, " + tz + ")", nil
	default:
		return "", fmt.Errorf("eventstore: unsupported interval %q", interval)
	}
}

// meterAggExpr returns the ClickHouse aggregate expression producing a String
// decimal and any optional WHERE predicate filtering rows without a valid
// value.
func meterAggExpr(agg catalog.Aggregation, valueProperty string) (expr, where string, err error) {
	if agg == catalog.AggregationCount {
		return "toString(sum(toInt64(sign)))", "", nil
	}
	prop := strings.TrimSpace(valueProperty)
	if prop == "" {
		prop = catalogrules.DefaultValueProperty
	}
	if agg == catalog.AggregationUniqueCount {
		textExpr, err := jsonTextExpr(prop)
		if err != nil {
			return "", "", fmt.Errorf("eventstore: value_property: %w", err)
		}
		return "toString(uniqExact(" + textExpr + "))", textExpr + " != ''", nil
	}
	numExpr, err := jsonDecimalExpr(prop)
	if err != nil {
		return "", "", fmt.Errorf("eventstore: value_property: %w", err)
	}
	where = numExpr + " IS NOT NULL"
	inner := "assumeNotNull(" + numExpr + ")"
	switch agg {
	case catalog.AggregationSum:
		return "toString(sum(if(sign < 0, -" + inner + ", " + inner + ")))", where, nil
	case catalog.AggregationMin:
		return "toString(min(" + inner + "))", where, nil
	case catalog.AggregationMax:
		return "toString(max(" + inner + "))", where, nil
	case catalog.AggregationLatest:
		return "toString(argMax(" + inner + ", tuple(occurred_at, ingested_at, event_id)))", where, nil
	default:
		return "", "", fmt.Errorf("eventstore: unsupported aggregation %q", agg)
	}
}

// jsonPathArgs returns comma-separated ClickHouse string literals for every
// validated segment of property.
func jsonPathArgs(property string) (string, error) {
	segs, err := catalogrules.PropertyPath(property)
	if err != nil {
		return "", err
	}
	lits := make([]string, len(segs))
	for i, seg := range segs {
		lits[i] = stringLiteral(seg)
	}
	return strings.Join(lits, ", "), nil
}

// jsonTextExpr extracts a scalar JSON value as text matching
// catalogrules.Event.Text: strings unquoted, numbers and booleans as raw text,
// missing/null/objects/arrays as ”.
func jsonTextExpr(property string) (string, error) {
	args, err := jsonPathArgs(property)
	if err != nil {
		return "", err
	}
	return "multiIf(ifNull(JSONType(properties, " + args + "), '') = 'String', JSONExtractString(properties, " + args + "), " +
		"ifNull(JSONType(properties, " + args + "), '') IN ('Int64', 'UInt64', 'Double', 'Bool'), JSONExtractRaw(properties, " + args + "), '')", nil
}

// jsonDecimalExpr extracts a JSON number or numeric string as exact
// Nullable(Decimal128(6)).
func jsonDecimalExpr(property string) (string, error) {
	args, err := jsonPathArgs(property)
	if err != nil {
		return "", err
	}
	raw := "multiIf(ifNull(JSONType(properties, " + args + "), '') = 'String', JSONExtractString(properties, " + args + "), " +
		"ifNull(JSONType(properties, " + args + "), '') IN ('Int64', 'UInt64', 'Double'), JSONExtractRaw(properties, " + args + "), '')"
	return "toDecimal128OrNull(" + raw + ", 6)", nil
}

func dateTimeLiteral(t time.Time) string {
	return "toDateTime('" + t.UTC().Format("2006-01-02 15:04:05") + "', 'UTC')"
}

func dateLiteral(d time.Time) string {
	return "toDate('" + d.UTC().Format("2006-01-02") + "')"
}

// normalizeDecimal trims trailing fractional zeros and normalizes -0 to 0 so
// values match catalog.Decimal's canonical shortest exact decimal form.
func normalizeDecimal(raw string) (catalog.Decimal, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("empty decimal")
	}
	neg := strings.HasPrefix(s, "-")
	digits := strings.TrimPrefix(s, "-")
	whole, frac, hasDot := strings.Cut(digits, ".")
	if hasDot {
		frac = strings.TrimRight(frac, "0")
	}
	whole = strings.TrimLeft(whole, "0")
	if whole == "" {
		whole = "0"
	}
	var out string
	if frac == "" {
		out = whole
	} else {
		out = whole + "." + frac
	}
	if neg && (whole != "0" || frac != "") {
		out = "-" + out
	}
	dec := catalog.Decimal(out)
	if !dec.Valid() {
		return "", fmt.Errorf("not a valid decimal %q", raw)
	}
	return dec, nil
}
