package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/catalogrules"
	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/customerkey"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
)

const meterQueryCustomerDimension = "customer_id"

// meterQueryCursor is the opaque keyset cursor bound to one meter query's
// canonical merchant-scoped fingerprint.
type meterQueryCursor struct {
	Fingerprint string   `json:"f"`
	WindowStart *int64   `json:"w,omitempty"`
	WindowDate  string   `json:"wd,omitempty"`
	Values      []string `json:"v"`
}

// QueryMeter aggregates a meter's deduplicated raw usage events over
// [params.From, params.To) grouped by declared dimensions (and optionally
// "customer_id") and optional calendar buckets.
func (s *Service) QueryMeter(ctx context.Context, key string, params billing.QueryMeterParams) (*billing.MeterQueryResult, error) {
	ctx, release, pinErr := s.pin(ctx)
	if pinErr != nil {
		return nil, pinErr
	}
	defer release()
	if s == nil || s.rt == nil {
		return nil, fmt.Errorf("service not initialized")
	}
	if err := syntax.ValidateApplicationKey(key, "meter"); err != nil {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeInvalidParam, err.Error()).WithParam("key")
	}
	if err := s.rt.RequireEventStore("meter query"); err != nil {
		return nil, err
	}

	req, err := validateMeterQueryBase(params)
	if err != nil {
		return nil, err
	}

	var out *billing.MeterQueryResult
	err = s.rt.DB.RunInMerchantConn(ctx, func(ctx context.Context) error {
		mid, err := merchant.Require(ctx)
		if err != nil {
			return err
		}
		meter, err := s.ledgerService().GetUsageMeterDefinition(ctx, key)
		if err != nil {
			if errors.Is(err, ledger.ErrUsageMeterNotFound) {
				return apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, fmt.Sprintf("meter %q not found", key)).WithParam("meter")
			}
			return err
		}

		customerID := req.customerID
		customerKey := ""
		if params.CustomerKey != "" {
			found, err := customerkey.Resolve(ctx, s.rt.DB.Gen(ctx), mid.UUID(), []string{params.CustomerKey})
			if err != nil {
				return err
			}
			id, ok := found[params.CustomerKey]
			if !ok {
				return apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "customer not found").WithParam("customer")
			}
			customerID = &id
			customerKey = params.CustomerKey
		} else if customerID != nil && !customerID.IsZero() {
			// Include the customer's key when present so unrated raw_usage_events
			// ingested by customer_key (customer_id NULL) also match.
			if custRow, err := s.rt.DB.Gen(ctx).GetCustomer(ctx, gen.GetCustomerParams{
				MerchantID: mid.UUID(),
				ID:         customerID.UUID(),
			}); err == nil && custRow.Key != nil {
				customerKey = *custRow.Key
			} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}

		zone := req.zone
		if zone == nil {
			zone, err = s.ledgerService().AccountingZone(ctx)
			if err != nil {
				return err
			}
		}

		var windowEnds map[time.Time]time.Time
		if req.interval != "" {
			starts, end := calendarutil.Buckets(req.from, req.to, string(req.interval), zone, billing.MaxUsageBuckets)
			if len(starts) > billing.MaxUsageBuckets {
				return apperr.New(http.StatusBadRequest, billing.CodeTooManyBuckets,
					fmt.Sprintf("from %s to %s by %s is more than %d buckets: shorten the window or widen the interval",
						req.from.Format(time.RFC3339), req.to.Format(time.RFC3339), req.interval, billing.MaxUsageBuckets)).WithParam("interval")
			}
			windowEnds = make(map[time.Time]time.Time, len(starts))
			for i, start := range starts {
				if i+1 < len(starts) {
					windowEnds[start] = starts[i+1]
				} else {
					windowEnds[start] = end
				}
			}
		}

		if err := s.rt.EventStore.RequireMeterEventsKept(s.now(), req.from); err != nil {
			return err
		}

		spec, groupNames, err := buildMeterQuerySpec(meter, customerID, req.from, req.to, req.interval, zone, params.GroupBy, params.Filter, req.limit)
		if err != nil {
			return err
		}
		spec.CustomerKey = customerKey

		fingerprint := meterQueryFingerprint(mid, meter.Key, spec)
		if params.Cursor != "" {
			after, err := decodeMeterQueryCursor(params.Cursor, fingerprint, spec)
			if err != nil {
				return err
			}
			spec.After = after
		}

		rows, err := s.rt.EventStore.QueryMeter(ctx, spec)
		if err != nil {
			return err
		}

		hasMore := len(rows) > req.limit
		if hasMore {
			rows = rows[:req.limit]
		}

		data := make([]billing.MeterQueryRow, 0, len(rows))
		for _, r := range rows {
			item := billing.MeterQueryRow{
				CustomerID: r.CustomerID,
				Dimensions: r.Dimensions,
				Value:      r.Value,
				EventCount: r.EventCount,
			}
			if item.Dimensions == nil {
				item.Dimensions = map[string]string{}
			}
			if r.WindowStart != nil {
				ws := r.WindowStart.UTC()
				item.WindowStart = &ws
				we := bucketEndFor(ws, req.interval, zone, windowEnds)
				item.WindowEnd = &we
			}
			data = append(data, item)
		}

		var nextCursor *string
		if hasMore {
			encoded := encodeMeterQueryCursor(fingerprint, spec, rows[len(rows)-1])
			nextCursor = &encoded
		}

		out = &billing.MeterQueryResult{
			MeterKey:    meter.Key,
			EventType:   meter.EventType,
			Aggregation: meter.Aggregation,
			Unit:        meter.Unit,
			From:        req.from,
			To:          req.to,
			Timezone:    zone.String(),
			Interval:    req.interval,
			GroupBy:     groupNames,
			Data:        data,
			HasMore:     hasMore,
			NextCursor:  nextCursor,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

type validatedMeterQueryBase struct {
	customerID *billing.CustomerID
	from       time.Time
	to         time.Time
	interval   billing.UsageInterval
	zone       *time.Location
	limit      int
}

func validateMeterQueryBase(params billing.QueryMeterParams) (validatedMeterQueryBase, error) {
	if params.From.IsZero() {
		return validatedMeterQueryBase{}, apperr.New(http.StatusBadRequest, billing.CodeInvalidParam, "from is required").WithParam("from")
	}
	if params.To.IsZero() {
		return validatedMeterQueryBase{}, apperr.New(http.StatusBadRequest, billing.CodeInvalidParam, "to is required").WithParam("to")
	}
	from, to := params.From.UTC(), params.To.UTC()
	if !from.Before(to) {
		return validatedMeterQueryBase{}, apperr.New(http.StatusBadRequest, billing.CodeInvalidParam, "from must be before to").WithParam("from")
	}

	var customerID *billing.CustomerID
	if params.CustomerID != nil {
		if params.CustomerID.IsZero() {
			return validatedMeterQueryBase{}, apperr.New(http.StatusBadRequest, billing.CodeInvalidParam, "customer_id must not be empty").WithParam("customer_id")
		}
		if params.CustomerKey != "" {
			return validatedMeterQueryBase{}, apperr.New(http.StatusBadRequest, billing.CodeInvalidParam, "name the customer by customer_id or customer_key, not both").WithParam("customer_key")
		}
		id := *params.CustomerID
		customerID = &id
	} else if params.CustomerKey != "" {
		if err := customerkey.Check(params.CustomerKey); err != nil {
			return validatedMeterQueryBase{}, apperr.New(http.StatusBadRequest, billing.CodeInvalidParam, err.Error()).WithParam("customer_key")
		}
	}

	switch params.Interval {
	case "", billing.UsageByHour, billing.UsageByDay, billing.UsageByWeek, billing.UsageByMonth:
	default:
		return validatedMeterQueryBase{}, apperr.New(http.StatusBadRequest, billing.CodeInvalidParam, "interval must be hour, day, week, or month").WithParam("interval")
	}

	var zone *time.Location
	if params.Timezone != "" {
		loc, err := time.LoadLocation(params.Timezone)
		if params.Timezone == "Local" || err != nil {
			return validatedMeterQueryBase{}, apperr.New(http.StatusBadRequest, billing.CodeInvalidParam, fmt.Sprintf("timezone %q is not an IANA time zone name", params.Timezone)).WithParam("timezone")
		}
		zone = loc
	}

	limit := params.Limit
	if limit == 0 {
		limit = billing.DefaultMeterQueryLimit
	} else if limit < 1 || limit > billing.MaxMeterQueryLimit {
		return validatedMeterQueryBase{}, apperr.New(http.StatusBadRequest, billing.CodeInvalidParam,
			fmt.Sprintf("limit must be between 1 and %d", billing.MaxMeterQueryLimit)).WithParam("limit")
	}

	return validatedMeterQueryBase{
		customerID: customerID,
		from:       from,
		to:         to,
		interval:   params.Interval,
		zone:       zone,
		limit:      limit,
	}, nil
}

func buildMeterQuerySpec(
	meter *billing.Meter,
	customerID *billing.CustomerID,
	from, to time.Time,
	interval billing.UsageInterval,
	zone *time.Location,
	rawGroupBy []string,
	rawFilter map[string][]string,
	limit int,
) (eventstore.MeterQuerySpec, []string, error) {
	if meter.Aggregation != catalog.AggregationCount {
		prop := strings.TrimSpace(meter.ValueProperty)
		if prop == "" {
			prop = catalogrules.DefaultValueProperty
		}
		if err := catalogrules.ValidateProperty(prop); err != nil {
			return eventstore.MeterQuerySpec{}, nil, fmt.Errorf("meter %q has invalid value_property: %w", meter.Key, err)
		}
	}

	groupNames := []string{}
	groups := make([]eventstore.MeterQueryGroup, 0, len(rawGroupBy))
	seenGroup := make(map[string]bool, len(rawGroupBy))
	for _, dim := range rawGroupBy {
		if dim == "" {
			return eventstore.MeterQuerySpec{}, nil, apperr.New(http.StatusBadRequest, billing.CodeInvalidParam, "group_by entries must be non-empty").WithParam("group_by")
		}
		if seenGroup[dim] {
			continue
		}
		seenGroup[dim] = true
		if len(groupNames) >= billing.MaxMeterQueryGroupBy {
			return eventstore.MeterQuerySpec{}, nil, apperr.New(http.StatusBadRequest, billing.CodeInvalidParam,
				fmt.Sprintf("group_by accepts at most %d dimensions", billing.MaxMeterQueryGroupBy)).WithParam("group_by")
		}
		if dim == meterQueryCustomerDimension {
			groupNames = append(groupNames, dim)
			groups = append(groups, eventstore.MeterQueryGroup{CustomerID: true, Dimension: dim})
			continue
		}
		prop, ok := meter.Dimensions[dim]
		if !ok {
			return eventstore.MeterQuerySpec{}, nil, apperr.New(http.StatusBadRequest, billing.CodeInvalidParam,
				fmt.Sprintf("group_by dimension %q is not declared on meter %q", dim, meter.Key)).WithParam("group_by")
		}
		if err := catalogrules.ValidateProperty(prop); err != nil {
			return eventstore.MeterQuerySpec{}, nil, fmt.Errorf("meter %q dimension %q has invalid property: %w", meter.Key, dim, err)
		}
		groupNames = append(groupNames, dim)
		groups = append(groups, eventstore.MeterQueryGroup{Dimension: dim, Property: prop})
	}

	if len(rawFilter) > billing.MaxMeterQueryFilterKeys {
		return eventstore.MeterQuerySpec{}, nil, apperr.New(http.StatusBadRequest, billing.CodeInvalidParam,
			fmt.Sprintf("filter accepts at most %d dimensions", billing.MaxMeterQueryFilterKeys)).WithParam("filter")
	}

	filterKeys := slices.Sorted(maps.Keys(rawFilter))
	filters := make([]eventstore.MeterQueryFilter, 0, len(filterKeys))
	totalFilterValues := 0
	for _, dim := range filterKeys {
		prop, ok := meter.Dimensions[dim]
		if !ok {
			return eventstore.MeterQuerySpec{}, nil, apperr.New(http.StatusBadRequest, billing.CodeInvalidParam,
				fmt.Sprintf("filter dimension %q is not declared on meter %q", dim, meter.Key)).WithParam("filter")
		}
		if err := catalogrules.ValidateProperty(prop); err != nil {
			return eventstore.MeterQuerySpec{}, nil, fmt.Errorf("meter %q dimension %q has invalid property: %w", meter.Key, dim, err)
		}
		vals := rawFilter[dim]
		if len(vals) == 0 {
			return eventstore.MeterQuerySpec{}, nil, apperr.New(http.StatusBadRequest, billing.CodeInvalidParam,
				fmt.Sprintf("filter %q must contain at least one value", dim)).WithParam("filter")
		}
		dedup := make([]string, 0, len(vals))
		seenVal := make(map[string]bool, len(vals))
		for _, v := range vals {
			if seenVal[v] {
				continue
			}
			seenVal[v] = true
			totalFilterValues++
			if totalFilterValues > billing.MaxMeterQueryFilterValues {
				return eventstore.MeterQuerySpec{}, nil, apperr.New(http.StatusBadRequest, billing.CodeInvalidParam,
					fmt.Sprintf("filter accepts at most %d total values", billing.MaxMeterQueryFilterValues)).WithParam("filter")
			}
			dedup = append(dedup, v)
		}
		slices.Sort(dedup)
		filters = append(filters, eventstore.MeterQueryFilter{
			Dimension: dim,
			Property:  prop,
			Values:    dedup,
		})
	}

	return eventstore.MeterQuerySpec{
		EventType:     meter.EventType,
		Aggregation:   meter.Aggregation,
		ValueProperty: meter.ValueProperty,
		CustomerID:    customerID,
		From:          from,
		To:            to,
		Interval:      interval,
		Zone:          zone,
		GroupBy:       groups,
		Filters:       filters,
		Limit:         limit,
	}, groupNames, nil
}

func meterQueryFingerprint(mid billing.MerchantID, meterKey string, spec eventstore.MeterQuerySpec) string {
	h := sha256.New()
	writePart := func(s string) {
		h.Write([]byte(strconv.Itoa(len(s))))
		h.Write([]byte{':'})
		h.Write([]byte(s))
		h.Write([]byte{'\n'})
	}
	writePart(mid.String())
	writePart(meterKey)
	writePart(spec.EventType)
	writePart(string(spec.Aggregation))
	writePart(spec.ValueProperty)
	if spec.CustomerID != nil {
		writePart(spec.CustomerID.String())
	} else {
		writePart("")
	}
	writePart(strconv.FormatInt(spec.From.UTC().UnixNano(), 10))
	writePart(strconv.FormatInt(spec.To.UTC().UnixNano(), 10))
	writePart(string(spec.Interval))
	if spec.Zone != nil {
		writePart(spec.Zone.String())
	} else {
		writePart("")
	}
	writePart(strconv.Itoa(len(spec.GroupBy)))
	for _, g := range spec.GroupBy {
		if g.CustomerID {
			writePart("C")
		} else {
			writePart("D")
			writePart(g.Dimension)
			writePart(g.Property)
		}
	}
	writePart(strconv.Itoa(len(spec.Filters)))
	for _, f := range spec.Filters {
		writePart(f.Dimension)
		writePart(f.Property)
		writePart(strconv.Itoa(len(f.Values)))
		for _, v := range f.Values {
			writePart(v)
		}
	}
	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:16])
}

func encodeMeterQueryCursor(fingerprint string, spec eventstore.MeterQuerySpec, row eventstore.MeterQueryRow) string {
	cur := meterQueryCursor{
		Fingerprint: fingerprint,
		Values:      make([]string, len(spec.GroupBy)),
	}
	if spec.Interval != "" {
		if eventstore.IsMeterDateInterval(spec.Interval) {
			cur.WindowDate = row.WindowDate
		} else if row.WindowStart != nil {
			sec := row.WindowStart.UTC().Unix()
			cur.WindowStart = &sec
		}
	}
	for i, g := range spec.GroupBy {
		if g.CustomerID {
			if row.CustomerID != nil {
				cur.Values[i] = row.CustomerID.String()
			}
		} else {
			cur.Values[i] = row.Dimensions[g.Dimension]
		}
	}
	return pagination.Encode(cur)
}

func decodeMeterQueryCursor(raw, fingerprint string, spec eventstore.MeterQuerySpec) (*eventstore.MeterQueryCursor, error) {
	if spec.Interval == "" && len(spec.GroupBy) == 0 {
		return nil, pagination.ErrInvalidCursor
	}
	var cur meterQueryCursor
	present, err := pagination.Decode(raw, &cur)
	if err != nil || !present || pagination.Encode(cur) != raw {
		return nil, pagination.ErrInvalidCursor
	}
	if cur.Fingerprint != fingerprint {
		return nil, pagination.ErrInvalidCursor
	}
	if len(cur.Values) != len(spec.GroupBy) {
		return nil, pagination.ErrInvalidCursor
	}
	for i, g := range spec.GroupBy {
		if g.CustomerID && cur.Values[i] != "" {
			if _, err := billing.ParseCustomerID(cur.Values[i]); err != nil {
				return nil, pagination.ErrInvalidCursor
			}
		}
	}

	out := &eventstore.MeterQueryCursor{Values: cur.Values}
	switch {
	case spec.Interval == "":
		if cur.WindowStart != nil || cur.WindowDate != "" {
			return nil, pagination.ErrInvalidCursor
		}
	case eventstore.IsMeterDateInterval(spec.Interval):
		if cur.WindowStart != nil || cur.WindowDate == "" || spec.Zone == nil {
			return nil, pagination.ErrInvalidCursor
		}
		d, err := eventstore.ParseClickHouseDate(cur.WindowDate)
		if err != nil {
			return nil, pagination.ErrInvalidCursor
		}
		minY, minM, minD := calendarutil.BucketStart(spec.From, string(spec.Interval), spec.Zone).In(spec.Zone).Date()
		maxY, maxM, maxD := calendarutil.BucketStart(spec.To.Add(-time.Nanosecond), string(spec.Interval), spec.Zone).In(spec.Zone).Date()
		minDate := time.Date(minY, minM, minD, 0, 0, 0, 0, time.UTC)
		maxDate := time.Date(maxY, maxM, maxD, 0, 0, 0, 0, time.UTC)
		if d.Before(minDate) || d.After(maxDate) {
			return nil, pagination.ErrInvalidCursor
		}
		out.WindowDate = cur.WindowDate
	default:
		if cur.WindowStart == nil || cur.WindowDate != "" || spec.Zone == nil {
			return nil, pagination.ErrInvalidCursor
		}
		if *cur.WindowStart < 0 || *cur.WindowStart > math.MaxUint32 {
			return nil, pagination.ErrInvalidCursor
		}
		ws := time.Unix(*cur.WindowStart, 0).UTC()
		minStart := calendarutil.BucketStart(spec.From, string(spec.Interval), spec.Zone)
		if ws.Before(minStart) || !ws.Before(spec.To) {
			return nil, pagination.ErrInvalidCursor
		}
		out.WindowStart = &ws
	}
	return out, nil
}

func bucketEndFor(start time.Time, interval billing.UsageInterval, zone *time.Location, known map[time.Time]time.Time) time.Time {
	if end, ok := known[start]; ok {
		return end
	}
	_, end := calendarutil.Buckets(start, start.Add(time.Second), string(interval), zone, 2)
	return end
}
