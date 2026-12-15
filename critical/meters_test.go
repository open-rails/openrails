//go:build integration

package critical_test

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/stretchr/testify/require"
)

// A meter reads an event as OpenMeter's and Stripe's do: its value from the
// property value_property names (a key or a JSONPath, `value` when it names
// none), its dimensions from the properties `dimensions` names, compared as
// text; a count meter counts events whatever they carry.

// declareMetered applies a document of one meter, declared as meter writes
// it, and the USD metered price on it, priced as pricing writes it.
func declareMetered(t *testing.T, client *openrails.Client, meter, pricing string) {
	t.Helper()
	applyAllowances(t, client, fmt.Sprintf(`schema_version: 1
meters:
  %s
products:
  metered:
    display_name: Metered
    prices:
      usage: {kind: metered, currency: USD, metered: %s}
`, meter, pricing))
}

// chatEvent is one chat usage event of the customer's carrying properties.
func chatEvent(customer billing.CustomerID, id string, properties billing.UsageProperties) billing.UsageEvent {
	return billing.UsageEvent{CustomerID: customer, Invoker: customer.String(), Currency: "USD", EventType: "chat",
		Properties: properties, Source: "critical", ID: id}
}

func TestMeters(t *testing.T) {
	t.Run("OR-J24-S127/a-meter-whose-value-property-is-a-jsonpath-prices-the-nested-property-it-names", func(t *testing.T) {
		w := newWorld(t)
		customer := billing.CustomerID(uuid.New())
		declareMetered(t, w.alpha, `tokens: {event_type: chat, aggregation: sum, value_property: $.usage.tokens}`,
			`{meter: tokens, pricing: {model: per_unit, per_unit: {unit_amount: '0.00001 USD'}}}`)
		// The top-level tokens is not the property the path names.
		oneUsage(t, w.alpha, chatEvent(customer, "nested", billing.UsageProperties{"usage": map[string]any{"tokens": 12}, "tokens": 99}))
		dollars(t, w.alpha, customer, 120, 0)
	})

	t.Run("OR-J24-S128/a-meter-naming-no-value-property-reads-value-and-refuses-an-event-without-one", func(t *testing.T) {
		w := newWorld(t)
		customer := billing.CustomerID(uuid.New())
		declareMetered(t, w.alpha, `tokens: {event_type: chat, aggregation: sum}`,
			`{meter: tokens, pricing: {model: per_unit, per_unit: {unit_amount: '0.00001 USD'}}}`)
		meter, err := invoke[*billing.Meter](t.Context(), w.alpha, "GetMeter", "tokens")
		require.NoError(t, err)
		require.Equal(t, "value", meter.ValueProperty)
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{SessionID: newStream(), Events: []billing.UsageEvent{
			chatEvent(customer, "number", billing.UsageProperties{"value": 7}),
			chatEvent(customer, "string", billing.UsageProperties{"value": "5"}),
			// The meter's key is not where it reads: with no value the event
			// is refused, never counted as zero.
			chatEvent(customer, "keyed", billing.UsageProperties{"tokens": 40})}})
		require.Len(t, out.Refused, 1)
		refused := refusedItem(t, out, 2)
		require.Equal(t, http.StatusUnprocessableEntity, refused.Status)
		require.Equal(t, billing.CodeUsageValueMissing, refused.Error.Code)
		require.Equal(t, "events[2].properties.value", *refused.Error.Param)
		dollars(t, w.alpha, customer, 120, 0)
	})

	t.Run("OR-J24-S129/a-count-meter-counts-each-event-whatever-value-it-carries", func(t *testing.T) {
		w := newWorld(t)
		customer := billing.CustomerID(uuid.New())
		declareMetered(t, w.alpha, `requests: {event_type: chat, aggregation: count}`,
			`{meter: requests, pricing: {model: per_unit, per_unit: {unit_amount: '0.00001 USD'}}}`)
		meter, err := invoke[*billing.Meter](t.Context(), w.alpha, "GetMeter", "requests")
		require.NoError(t, err)
		require.Empty(t, meter.ValueProperty, "a count meter reads no value")
		settleUsage(t, w.alpha, newStream(), chatEvent(customer, "five", billing.UsageProperties{"value": 5}),
			chatEvent(customer, "zero", billing.UsageProperties{"value": "0"}),
			chatEvent(customer, "none", nil))
		dollars(t, w.alpha, customer, 30, 0)
	})

	t.Run("OR-J24-S130/one-event-of-a-hundred-and-a-hundred-events-of-one-bill-the-same-on-a-sum-meter", func(t *testing.T) {
		w := newWorld(t, calendarMonths)
		aggregated, individual := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		declareMetered(t, w.alpha, `tokens: {event_type: chat, aggregation: sum}`,
			`{meter: tokens, pricing: {model: per_unit, per_unit: {unit_amount: '0.000003 USD'}}}`)
		oneUsage(t, w.alpha, chatEvent(aggregated, "window", billing.UsageProperties{"value": 100}))
		var each []billing.UsageEvent
		for i := range 100 {
			each = append(each, chatEvent(individual, fmt.Sprintf("request-%d", i), billing.UsageProperties{"value": 1}))
		}
		settleUsage(t, w.alpha, newStream(), each...)
		for _, customer := range []billing.CustomerID{aggregated, individual} {
			dollars(t, w.alpha, customer, 300, 0)
		}

		fleet := quietFleet(t, w)
		used := w.clock.Now()
		nextMonth(w)
		postDays(t, fleet)
		for _, customer := range []billing.CustomerID{aggregated, individual} {
			dollars(t, w.alpha, customer, 0, 300)
			invoices := periodUsageInvoices(t, w.alpha, customer)
			require.Len(t, invoices, 1)
			same(t, []meteredLine{{meter: "tokens", quantity: qty("100"), amount: 300}}, periodless(t, used, &invoices[0]))
		}
	})

	t.Run("OR-J24-S131/a-metered-prices-filter-and-matrix-price-by-the-dimensions-its-meter-declares", func(t *testing.T) {
		w := newWorld(t)
		customer := billing.CustomerID(uuid.New())
		declareMetered(t, w.alpha, `tokens: {event_type: chat, aggregation: sum, value_property: tokens, dimensions: {model: model, tier: $.plan.tier}}`,
			`{meter: tokens, filter: {tier: [pro]}, pricing: {model: per_unit, per_unit: {matrix: {dimensions: [model], cells: {gpt-x: {unit_amount: '0.00001 USD'}, gpt-y: {unit_amount: '0.00003 USD'}}}}}}`)
		meter, err := invoke[*billing.Meter](t.Context(), w.alpha, "GetMeter", "tokens")
		require.NoError(t, err)
		require.Equal(t, map[string]string{"model": "model", "tier": "$.plan.tier"}, meter.Dimensions)
		pro := func(model string, tokens int64) billing.UsageProperties {
			return billing.UsageProperties{"tokens": tokens, "model": model, "plan": map[string]any{"tier": "pro"}}
		}
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{SessionID: newStream(), Events: []billing.UsageEvent{chatEvent(customer, "x", pro("gpt-x", 5)),
			chatEvent(customer, "y", pro("gpt-y", 2)),
			// The filter leaves the free tier out: it is not priced.
			chatEvent(customer, "free", billing.UsageProperties{"tokens": 100, "model": "gpt-x", "plan": map[string]any{"tier": "free"}}),
			chatEvent(customer, "unpriced", pro("gpt-z", 1))}})
		require.Len(t, out.Refused, 1)
		refused := refusedItem(t, out, 3)
		require.Equal(t, http.StatusUnprocessableEntity, refused.Status)
		require.Equal(t, billing.CodeUsageNotPriced, refused.Error.Code)
		require.Equal(t, "events[3].properties.model", *refused.Error.Param)
		dollars(t, w.alpha, customer, 110, 0)
	})

	t.Run("meter-dimension-queries-all-aggregations-nested-paths-filters-and-bucketing", func(t *testing.T) {
		w := newWorld(t)
		custA := billing.CustomerID(uuid.New())
		custB := billing.CustomerID(uuid.New())
		_, err := w.alpha.Customers().Update(t.Context(), custA, billing.UpdateCustomerParams{Key: catalog.Value("acct-alpha")})
		require.NoError(t, err)
		_, err = w.alpha.Customers().Update(t.Context(), custB, billing.UpdateCustomerParams{Key: catalog.Value("acct-beta")})
		require.NoError(t, err)

		applyAllowances(t, w.alpha, `schema_version: 1
meters:
  tok_sum: {event_type: ai_call, aggregation: sum, value_property: $.usage.tokens, unit: token, dimensions: {model: model, region: $.meta.region, tier: $.plan.tier}}
  tok_count: {event_type: ai_call, aggregation: count, dimensions: {model: model, region: $.meta.region}}
  tok_min: {event_type: ai_call, aggregation: min, value_property: $.usage.tokens, dimensions: {model: model}}
  tok_max: {event_type: ai_call, aggregation: max, value_property: $.usage.tokens, dimensions: {model: model}}
  tok_latest: {event_type: ai_call, aggregation: latest, value_property: $.usage.tokens, dimensions: {model: model}}
  actor_uniq: {event_type: ai_call, aggregation: unique_count, value_property: $.actor.id, dimensions: {region: $.meta.region}}
products:
  metered:
    display_name: Metered
    prices:
      usage: {kind: metered, currency: USD, metered: {meter: tok_sum, pricing: {model: per_unit, per_unit: {unit_amount: '0.00001 USD'}}}}
`)

		base := w.clock.Now().UTC().Truncate(time.Hour)
		t1 := base.Add(-3 * time.Hour)
		t2 := base.Add(-2 * time.Hour)
		t3 := base.Add(-1 * time.Hour)

		ev := func(cust billing.CustomerID, id string, at time.Time, tokens any, model, region, tier, actor string) billing.UsageEvent {
			return billing.UsageEvent{
				CustomerID: cust,
				Invoker:    cust.String(),
				Currency:   "USD",
				EventType:  "ai_call",
				Timestamp:  at,
				Source:     "critical",
				ID:         id,
				Properties: billing.UsageProperties{
					"model": model,
					"usage": map[string]any{"tokens": tokens},
					"meta":  map[string]any{"region": region},
					"plan":  map[string]any{"tier": tier},
					"actor": map[string]any{"id": actor},
				},
			}
		}

		settleUsage(t, w.alpha, newStream(),
			ev(custA, "e1", t1, 10.5, "gpt-x", "us-east", "pro", "u1"),
			ev(custA, "e2", t2, "4.25", "gpt-x", "us-east", "pro", "u2"),
			ev(custA, "e3", t3, 25, "gpt-x", "eu-west", "free", "u1"),
			ev(custB, "e4", t2, 7.5, "gpt-y", "us-east", "pro", "u3"),
			ev(custB, "e5", t3, 12, "gpt-y", "us-east", "pro", "u3"),
		)

		from, to := base.Add(-4*time.Hour), base.Add(time.Hour)

		// 1. Sum with multi-dim group_by + filter + nested JSONPaths.
		sumRes, err := w.alpha.Usage().QueryMeter(t.Context(), "tok_sum", billing.QueryMeterParams{
			From:    from,
			To:      to,
			GroupBy: []string{"model", "region"},
			Filter:  map[string][]string{"tier": {"pro"}},
		})
		require.NoError(t, err)
		require.Equal(t, "tok_sum", sumRes.MeterKey)
		require.Equal(t, "ai_call", sumRes.EventType)
		require.Equal(t, catalog.AggregationSum, sumRes.Aggregation)
		require.Equal(t, "token", sumRes.Unit)
		require.Equal(t, []string{"model", "region"}, sumRes.GroupBy)
		require.False(t, sumRes.HasMore)
		require.Nil(t, sumRes.NextCursor)
		require.Len(t, sumRes.Data, 2)
		require.Equal(t, map[string]string{"model": "gpt-x", "region": "us-east"}, sumRes.Data[0].Dimensions)
		require.Equal(t, catalog.Decimal("14.75"), sumRes.Data[0].Value)
		require.Equal(t, int64(2), sumRes.Data[0].EventCount)
		require.Equal(t, map[string]string{"model": "gpt-y", "region": "us-east"}, sumRes.Data[1].Dimensions)
		require.Equal(t, catalog.Decimal("19.5"), sumRes.Data[1].Value)
		require.Equal(t, int64(2), sumRes.Data[1].EventCount)

		// 2. Count grouped by customer_id + model, filtered by customer_key.
		cntRes, err := w.alpha.Usage().QueryMeter(t.Context(), "tok_count", billing.QueryMeterParams{
			CustomerKey: "acct-alpha",
			From:        from,
			To:          to,
			GroupBy:     []string{"customer_id", "model"},
		})
		require.NoError(t, err)
		require.Len(t, cntRes.Data, 1)
		require.NotNil(t, cntRes.Data[0].CustomerID)
		require.Equal(t, custA, *cntRes.Data[0].CustomerID)
		require.Equal(t, catalog.Decimal("3"), cntRes.Data[0].Value)
		require.Equal(t, int64(3), cntRes.Data[0].EventCount)

		// 3. Min, Max, Latest across gpt-x (10.5 @ t1, 4.25 @ t2, 25 @ t3).
		minRes, err := w.alpha.Usage().QueryMeter(t.Context(), "tok_min", billing.QueryMeterParams{
			From: from, To: to, GroupBy: []string{"model"}, Filter: map[string][]string{"model": {"gpt-x"}},
		})
		require.NoError(t, err)
		require.Len(t, minRes.Data, 1)
		require.Equal(t, catalog.Decimal("4.25"), minRes.Data[0].Value)

		maxRes, err := w.alpha.Usage().QueryMeter(t.Context(), "tok_max", billing.QueryMeterParams{
			From: from, To: to, GroupBy: []string{"model"}, Filter: map[string][]string{"model": {"gpt-x"}},
		})
		require.NoError(t, err)
		require.Len(t, maxRes.Data, 1)
		require.Equal(t, catalog.Decimal("25"), maxRes.Data[0].Value)

		latestRes, err := w.alpha.Usage().QueryMeter(t.Context(), "tok_latest", billing.QueryMeterParams{
			From: from, To: to, GroupBy: []string{"model"}, Filter: map[string][]string{"model": {"gpt-x"}},
		})
		require.NoError(t, err)
		require.Len(t, latestRes.Data, 1)
		require.Equal(t, catalog.Decimal("25"), latestRes.Data[0].Value)

		// 4. UniqueCount by nested actor.id grouped by region (us-east has u1, u2, u3 -> 3 unique across 4 events; eu-west has u1 -> 1).
		uniqRes, err := w.alpha.Usage().QueryMeter(t.Context(), "actor_uniq", billing.QueryMeterParams{
			From: from, To: to, GroupBy: []string{"region"},
		})
		require.NoError(t, err)
		require.Len(t, uniqRes.Data, 2)
		require.Equal(t, "eu-west", uniqRes.Data[0].Dimensions["region"])
		require.Equal(t, catalog.Decimal("1"), uniqRes.Data[0].Value)
		require.Equal(t, int64(1), uniqRes.Data[0].EventCount)
		require.Equal(t, "us-east", uniqRes.Data[1].Dimensions["region"])
		require.Equal(t, catalog.Decimal("3"), uniqRes.Data[1].Value)
		require.Equal(t, int64(4), uniqRes.Data[1].EventCount)

		// 5. Time bucketing by hour in America/New_York.
		bucketRes, err := w.alpha.Usage().QueryMeter(t.Context(), "tok_sum", billing.QueryMeterParams{
			CustomerID: &custA,
			From:       from,
			To:         to,
			Interval:   billing.UsageByHour,
			Timezone:   "America/New_York",
		})
		require.NoError(t, err)
		require.Equal(t, "America/New_York", bucketRes.Timezone)
		require.Len(t, bucketRes.Data, 3)
		for i, want := range []struct {
			start time.Time
			val   catalog.Decimal
		}{
			{t1, "10.5"},
			{t2, "4.25"},
			{t3, "25"},
		} {
			require.NotNil(t, bucketRes.Data[i].WindowStart)
			require.NotNil(t, bucketRes.Data[i].WindowEnd)
			require.True(t, want.start.Equal(*bucketRes.Data[i].WindowStart))
			require.True(t, want.start.Add(time.Hour).Equal(*bucketRes.Data[i].WindowEnd))
			require.Equal(t, want.val, bucketRes.Data[i].Value)
		}

		// 6. Keyset pagination across multiple pages (limit 2 across 4 distinct (window, model) rows) + cursor tamper refusal.
		var collected []billing.MeterQueryRow
		var firstCursor string
		cursor := ""
		for pages := 0; pages < 10; pages++ {
			page, err := w.alpha.Usage().QueryMeter(t.Context(), "tok_sum", billing.QueryMeterParams{
				From:     from,
				To:       to,
				Interval: billing.UsageByHour,
				Timezone: "UTC",
				GroupBy:  []string{"model"},
				Limit:    2,
				Cursor:   cursor,
			})
			require.NoError(t, err)
			collected = append(collected, page.Data...)
			if !page.HasMore {
				require.Nil(t, page.NextCursor)
				break
			}
			require.NotNil(t, page.NextCursor)
			if firstCursor == "" {
				firstCursor = *page.NextCursor
			}
			cursor = *page.NextCursor
		}
		require.NotEmpty(t, firstCursor)
		require.Len(t, collected, 5)
		// Passing firstCursor with a different filter must fail 400 invalid_cursor.
		_, err = w.alpha.Usage().QueryMeter(t.Context(), "tok_sum", billing.QueryMeterParams{
			From:     from,
			To:       to,
			Interval: billing.UsageByHour,
			Timezone: "UTC",
			GroupBy:  []string{"model"},
			Filter:   map[string][]string{"model": {"gpt-x"}},
			Limit:    2,
			Cursor:   firstCursor,
		})
		var refusal *billing.StatusError
		require.ErrorAs(t, err, &refusal)
		require.Equal(t, http.StatusBadRequest, refusal.Status)
		require.Equal(t, billing.CodeInvalidCursor, refusal.Code)

		// 7. SQL injection payload in filter value is treated strictly as a literal (returns 0 rows, never errors or leaks).
		injRes, err := w.alpha.Usage().QueryMeter(t.Context(), "tok_sum", billing.QueryMeterParams{
			From:   from,
			To:     to,
			Filter: map[string][]string{"model": {"' OR 1=1 --", "'; DROP TABLE usage_events; --"}},
		})
		require.NoError(t, err)
		require.Empty(t, injRes.Data)

		// 8. Undeclared dimensions in group_by and filter are refused with 400 invalid_param.
		_, err = w.alpha.Usage().QueryMeter(t.Context(), "tok_sum", billing.QueryMeterParams{
			From: from, To: to, GroupBy: []string{"not_declared"},
		})
		require.ErrorAs(t, err, &refusal)
		require.Equal(t, http.StatusBadRequest, refusal.Status)
		require.Equal(t, billing.CodeInvalidParam, refusal.Code)
		require.Equal(t, "group_by", *refusal.Param)

		_, err = w.alpha.Usage().QueryMeter(t.Context(), "tok_sum", billing.QueryMeterParams{
			From: from, To: to, Filter: map[string][]string{"not_declared": {"x"}},
		})
		require.ErrorAs(t, err, &refusal)
		require.Equal(t, http.StatusBadRequest, refusal.Status)
		require.Equal(t, billing.CodeInvalidParam, refusal.Code)
		require.Equal(t, "filter", *refusal.Param)

		// 9. Unknown meter -> 404 resource_not_found (param: meter); unknown customer_key -> 404 resource_not_found (param: customer).
		_, err = w.alpha.Usage().QueryMeter(t.Context(), "no-such-meter", billing.QueryMeterParams{From: from, To: to})
		require.ErrorAs(t, err, &refusal)
		require.Equal(t, http.StatusNotFound, refusal.Status)
		require.Equal(t, billing.CodeResourceNotFound, refusal.Code)
		require.Equal(t, "meter", *refusal.Param)

		_, err = w.alpha.Usage().QueryMeter(t.Context(), "tok_sum", billing.QueryMeterParams{CustomerKey: "no-such-customer", From: from, To: to})
		require.ErrorAs(t, err, &refusal)
		require.Equal(t, http.StatusNotFound, refusal.Status)
		require.Equal(t, billing.CodeResourceNotFound, refusal.Code)
		require.Equal(t, "customer", *refusal.Param)

		// 10. Window before raw retention -> 400 usage_events_expired with meter-query wording.
		_, err = w.alpha.Usage().QueryMeter(t.Context(), "tok_sum", billing.QueryMeterParams{
			From: w.clock.Now().UTC().Add(-10 * 24 * time.Hour),
			To:   to,
		})
		require.ErrorAs(t, err, &refusal)
		require.Equal(t, http.StatusBadRequest, refusal.Status)
		require.Equal(t, billing.CodeUsageEventsExpired, refusal.Code)
		require.Contains(t, refusal.Message, "meter queries")
		require.NotContains(t, refusal.Message, "invoker")
	})

	t.Run("meter-dimension-queries-havana-fallback-midnight-day-buckets-and-date-cursor", func(t *testing.T) {
		havana, err := time.LoadLocation("America/Havana")
		require.NoError(t, err)

		var shift time.Time
		w := newWorld(t, func(w *world) {
			shift = w.clock.nextZoneShift(havana, -time.Hour).UTC()
			w.clock.advanceTo(shift.Add(36 * time.Hour))
		})
		customer := billing.CustomerID(uuid.New())
		declareMetered(t, w.alpha, `tokens: {event_type: chat, aggregation: sum, value_property: tokens}`,
			`{meter: tokens, pricing: {model: per_unit, per_unit: {unit_amount: '0.00001 USD'}}}`)

		// shift is the repeated 00:00 CST (05:00Z) on America/Havana's fall-back day.
		// Events at 00:30 CDT (shift-30m) and 02:00 CST (shift+2h) both belong to the
		// fall-back day [shift, shift+24h); shift+26h belongs to the next day.
		evAt := func(id string, at time.Time, tokens int64) billing.UsageEvent {
			e := chatEvent(customer, id, billing.UsageProperties{"tokens": tokens})
			e.Timestamp = at
			return e
		}
		res, err := w.alpha.Usage().Create(t.Context(), billing.CreateUsageEventsParams{
			Events: []billing.UsageEvent{
				evAt("havana-first-midnight", shift.Add(-30*time.Minute), 3),
				evAt("havana-after-fallback", shift.Add(2*time.Hour), 7),
				evAt("havana-next-day", shift.Add(26*time.Hour), 5),
			},
		})
		require.NoError(t, err)
		require.Empty(t, res.Refused)

		from, to := shift.Add(-time.Hour), shift.Add(30*time.Hour)
		page1, err := w.alpha.Usage().QueryMeter(t.Context(), "tokens", billing.QueryMeterParams{
			From:     from,
			To:       to,
			Interval: billing.UsageByDay,
			Timezone: "America/Havana",
			Limit:    1,
		})
		require.NoError(t, err)
		require.True(t, page1.HasMore)
		require.NotNil(t, page1.NextCursor)
		require.Len(t, page1.Data, 1)
		require.NotNil(t, page1.Data[0].WindowStart)
		require.NotNil(t, page1.Data[0].WindowEnd)
		require.True(t, shift.Equal(*page1.Data[0].WindowStart), "want %s got %s", shift, *page1.Data[0].WindowStart)
		require.True(t, shift.Add(24*time.Hour).Equal(*page1.Data[0].WindowEnd), "want %s got %s", shift.Add(24*time.Hour), *page1.Data[0].WindowEnd)
		require.Equal(t, catalog.Decimal("10"), page1.Data[0].Value)
		require.Equal(t, int64(2), page1.Data[0].EventCount)

		page2, err := w.alpha.Usage().QueryMeter(t.Context(), "tokens", billing.QueryMeterParams{
			From:     from,
			To:       to,
			Interval: billing.UsageByDay,
			Timezone: "America/Havana",
			Limit:    1,
			Cursor:   *page1.NextCursor,
		})
		require.NoError(t, err)
		require.False(t, page2.HasMore)
		require.Nil(t, page2.NextCursor)
		require.Len(t, page2.Data, 1)
		require.True(t, shift.Add(24*time.Hour).Equal(*page2.Data[0].WindowStart))
		require.True(t, shift.Add(48*time.Hour).Equal(*page2.Data[0].WindowEnd))
		require.Equal(t, catalog.Decimal("5"), page2.Data[0].Value)
		require.Equal(t, int64(1), page2.Data[0].EventCount)
	})

	t.Run("meter-dimension-queries-rbac-requires-usage-read", func(t *testing.T) {
		a := newAuthorityWorld(t)
		customer := billing.CustomerID(uuid.New())
		declareMetered(t, a.alpha, `tokens: {event_type: chat, aggregation: sum, value_property: tokens, dimensions: {model: model}}`,
			`{meter: tokens, pricing: {model: per_unit, per_unit: {unit_amount: '0.00001 USD'}}}`)
		oneUsage(t, a.alpha, chatEvent(customer, "rbac-1", billing.UsageProperties{"tokens": 5, "model": "gpt-x"}))

		params := billing.QueryMeterParams{
			From:    a.clock.Now().UTC().Add(-time.Hour),
			To:      a.clock.Now().UTC().Add(time.Hour),
			GroupBy: []string{"model"},
		}

		// Caller with only merchant:catalog:read (no merchant:usage:read) is refused 403 permission_required.
		catalogOnly := a.remote(t, a.alpha.MerchantID(), roleKey(t, a, "catalog-only", billing.MerchantCatalogRead))
		_, err := catalogOnly.Usage().QueryMeter(t.Context(), "tokens", params)
		var refusal *billing.StatusError
		require.ErrorAs(t, err, &refusal)
		require.Equal(t, http.StatusForbidden, refusal.Status)
		require.Equal(t, billing.CodePermissionRequired, refusal.Code)

		// Caller with merchant:usage:read succeeds over HTTP.
		usageReader := a.remote(t, a.alpha.MerchantID(), roleKey(t, a, "usage-reader", billing.MerchantUsageRead))
		res, err := usageReader.Usage().QueryMeter(t.Context(), "tokens", params)
		require.NoError(t, err)
		require.Len(t, res.Data, 1)
		require.Equal(t, catalog.Decimal("5"), res.Data[0].Value)
		require.Equal(t, "gpt-x", res.Data[0].Dimensions["model"])
	})
}
