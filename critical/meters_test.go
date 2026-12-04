//go:build integration

package critical_test

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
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

// chatEvent is one chat usage item of the customer's carrying dimensions
// and metadata.
func chatEvent(customer billing.CustomerID, id string, dimensions map[string]int64, metadata map[string]any) billing.UsageItem {
	return billing.UsageItem{CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD", EventType: "chat",
		Dimensions: dimensions, Metadata: metadata, Source: "critical", SourceID: id}
}

func TestMeters(t *testing.T) {
	t.Run("OR-J24-S127/a-meter-whose-value-property-is-a-jsonpath-prices-the-nested-property-it-names", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		declareMetered(t, w.alpha, `tokens: {event_type: chat, aggregation: sum, value_property: $.usage.tokens}`,
			`{meter: tokens, pricing: {model: per_unit, per_unit: {unit_amount: '10'}}}`)
		// The top-level tokens is not the property the path names.
		oneUsage(t, w.alpha, chatEvent(customer, "nested", nil, map[string]any{"usage": map[string]any{"tokens": 12}, "tokens": 99}))
		balance(t, w.alpha, customer, 880, 120, 1000)
	})

	t.Run("OR-J24-S128/a-meter-naming-no-value-property-reads-value-as-a-number-or-a-numeric-string", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		declareMetered(t, w.alpha, `tokens: {event_type: chat, aggregation: sum}`,
			`{meter: tokens, pricing: {model: per_unit, per_unit: {unit_amount: '10'}}}`)
		meter, err := invoke[*billing.Meter](t.Context(), w.alpha, "GetMeter", "tokens")
		require.NoError(t, err)
		require.Equal(t, "value", meter.ValueProperty)
		settleUsage(t, w.alpha, newStream(), numbered(1,
			chatEvent(customer, "number", map[string]int64{"value": 7}, nil),
			chatEvent(customer, "string", nil, map[string]any{"value": "5"}),
			// The meter's key is no longer where it reads.
			chatEvent(customer, "keyed", map[string]int64{"tokens": 40}, nil))...)
		balance(t, w.alpha, customer, 880, 120, 1000)
	})

	t.Run("OR-J24-S129/a-count-meter-counts-each-event-whatever-value-it-carries", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		declareMetered(t, w.alpha, `requests: {event_type: chat, aggregation: count}`,
			`{meter: requests, pricing: {model: per_unit, per_unit: {unit_amount: '10'}}}`)
		meter, err := invoke[*billing.Meter](t.Context(), w.alpha, "GetMeter", "requests")
		require.NoError(t, err)
		require.Empty(t, meter.ValueProperty, "a count meter reads no value")
		settleUsage(t, w.alpha, newStream(), numbered(1,
			chatEvent(customer, "five", map[string]int64{"value": 5}, nil),
			chatEvent(customer, "zero", nil, map[string]any{"value": "0"}),
			chatEvent(customer, "none", nil, nil))...)
		balance(t, w.alpha, customer, 970, 30, 1000)
	})

	t.Run("OR-J24-S130/one-event-of-a-hundred-and-a-hundred-events-of-one-bill-the-same-on-a-sum-meter", func(t *testing.T) {
		w := newWorld(t, calendarMonths)
		aggregated, _ := fundedCustomer(t, w)
		individual, _ := fundedCustomer(t, w)
		declareMetered(t, w.alpha, `tokens: {event_type: chat, aggregation: sum}`,
			`{meter: tokens, pricing: {model: per_unit, per_unit: {unit_amount: '3'}}}`)
		oneUsage(t, w.alpha, chatEvent(aggregated, "window", nil, map[string]any{"value": 100}))
		var each []billing.UsageItem
		for i := range 100 {
			each = append(each, chatEvent(individual, fmt.Sprintf("request-%d", i), map[string]int64{"value": 1}, nil))
		}
		settleUsage(t, w.alpha, newStream(), numbered(1, each...)...)
		for _, customer := range []billing.CustomerID{aggregated, individual} {
			balance(t, w.alpha, customer, 700, 300, 1000)
		}

		fleet := startFleet(t, w)
		used := w.clock.Now()
		nextMonth(w)
		postDays(t, fleet)
		for _, customer := range []billing.CustomerID{aggregated, individual} {
			balance(t, w.alpha, customer, 700, 0, 700)
			deductions := usageDeductions(t, w.alpha, customer)
			require.Len(t, deductions, 1)
			same(t, []meteredLine{{meter: "tokens", quantity: 100, amount: 300}}, periodless(t, used, postedOn(t, w.alpha, deductions[0])))
		}
	})

	t.Run("OR-J24-S131/a-metered-prices-filter-and-matrix-price-by-the-dimensions-its-meter-declares", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		declareMetered(t, w.alpha, `tokens: {event_type: chat, aggregation: sum, value_property: tokens, dimensions: {model: model, tier: $.plan.tier}}`,
			`{meter: tokens, filter: {tier: [pro]}, pricing: {model: per_unit, per_unit: {matrix: {dimension: model, cells: {gpt-x: {unit_amount: '10'}, gpt-y: {unit_amount: '30'}}}}}}`)
		meter, err := invoke[*billing.Meter](t.Context(), w.alpha, "GetMeter", "tokens")
		require.NoError(t, err)
		require.Equal(t, map[string]string{"model": "model", "tier": "$.plan.tier"}, meter.Dimensions)
		pro := func(model string) map[string]any {
			return map[string]any{"model": model, "plan": map[string]any{"tier": "pro"}}
		}
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Usage: numbered(1,
			chatEvent(customer, "x", map[string]int64{"tokens": 5}, pro("gpt-x")),
			chatEvent(customer, "y", map[string]int64{"tokens": 2}, pro("gpt-y")),
			// The filter leaves the free tier out: it is not priced.
			chatEvent(customer, "free", map[string]int64{"tokens": 100}, map[string]any{"model": "gpt-x", "plan": map[string]any{"tier": "free"}}),
			chatEvent(customer, "unpriced", map[string]int64{"tokens": 1}, pro("gpt-z")))})
		require.EqualValues(t, 4, out.Usage.ThroughN)
		require.Len(t, out.Usage.Refused, 1)
		refused := refusedItem(t, out, 4)
		require.Equal(t, http.StatusUnprocessableEntity, refused.Status)
		require.Equal(t, billing.CodeUsageNotPriced, refused.Error.Code)
		require.Equal(t, "usage[3].metadata.model", *refused.Error.Param)
		balance(t, w.alpha, customer, 890, 110, 1000)
	})
}
