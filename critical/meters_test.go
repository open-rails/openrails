//go:build integration

package critical_test

import (
	"fmt"
	"net/http"
	"testing"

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
	return billing.UsageEvent{CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD", EventType: "chat",
		Properties: properties, Source: "critical", ID: id}
}

func TestMeters(t *testing.T) {
	t.Run("OR-J24-S127/a-meter-whose-value-property-is-a-jsonpath-prices-the-nested-property-it-names", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		declareMetered(t, w.alpha, `tokens: {event_type: chat, aggregation: sum, value_property: $.usage.tokens}`,
			`{meter: tokens, pricing: {model: per_unit, per_unit: {unit_amount: '0.00001 USD'}}}`)
		// The top-level tokens is not the property the path names.
		oneUsage(t, w.alpha, chatEvent(customer, "nested", billing.UsageProperties{"usage": map[string]any{"tokens": 12}, "tokens": 99}))
		walletBalance(t, w.alpha, customer, 880, 120, 1000)
	})

	t.Run("OR-J24-S128/a-meter-naming-no-value-property-reads-value-and-refuses-an-event-without-one", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		declareMetered(t, w.alpha, `tokens: {event_type: chat, aggregation: sum}`,
			`{meter: tokens, pricing: {model: per_unit, per_unit: {unit_amount: '0.00001 USD'}}}`)
		meter, err := invoke[*billing.Meter](t.Context(), w.alpha, "GetMeter", "tokens")
		require.NoError(t, err)
		require.Equal(t, "value", meter.ValueProperty)
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Events: []billing.UsageEvent{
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
		walletBalance(t, w.alpha, customer, 880, 120, 1000)
	})

	t.Run("OR-J24-S129/a-count-meter-counts-each-event-whatever-value-it-carries", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		declareMetered(t, w.alpha, `requests: {event_type: chat, aggregation: count}`,
			`{meter: requests, pricing: {model: per_unit, per_unit: {unit_amount: '0.00001 USD'}}}`)
		meter, err := invoke[*billing.Meter](t.Context(), w.alpha, "GetMeter", "requests")
		require.NoError(t, err)
		require.Empty(t, meter.ValueProperty, "a count meter reads no value")
		settleUsage(t, w.alpha, newStream(), chatEvent(customer, "five", billing.UsageProperties{"value": 5}),
			chatEvent(customer, "zero", billing.UsageProperties{"value": "0"}),
			chatEvent(customer, "none", nil))
		walletBalance(t, w.alpha, customer, 970, 30, 1000)
	})

	t.Run("OR-J24-S130/one-event-of-a-hundred-and-a-hundred-events-of-one-bill-the-same-on-a-sum-meter", func(t *testing.T) {
		w := newWorld(t, calendarMonths)
		aggregated, _ := fundedCustomer(t, w)
		individual, _ := fundedCustomer(t, w)
		declareMetered(t, w.alpha, `tokens: {event_type: chat, aggregation: sum}`,
			`{meter: tokens, pricing: {model: per_unit, per_unit: {unit_amount: '0.000003 USD'}}}`)
		oneUsage(t, w.alpha, chatEvent(aggregated, "window", billing.UsageProperties{"value": 100}))
		var each []billing.UsageEvent
		for i := range 100 {
			each = append(each, chatEvent(individual, fmt.Sprintf("request-%d", i), billing.UsageProperties{"value": 1}))
		}
		settleUsage(t, w.alpha, newStream(), each...)
		for _, customer := range []billing.CustomerID{aggregated, individual} {
			walletBalance(t, w.alpha, customer, 700, 300, 1000)
		}

		fleet := startFleet(t, w)
		used := w.clock.Now()
		nextMonth(w)
		postDays(t, fleet)
		for _, customer := range []billing.CustomerID{aggregated, individual} {
			walletBalance(t, w.alpha, customer, 700, 0, 700)
			deductions := usageDeductions(t, w.alpha, customer)
			require.Len(t, deductions, 1)
			same(t, []meteredLine{{meter: "tokens", quantity: 100 * catalog.Unit, amount: 300}}, periodless(t, used, postedOn(t, w.alpha, deductions[0])))
		}
	})

	t.Run("OR-J24-S131/a-metered-prices-filter-and-matrix-price-by-the-dimensions-its-meter-declares", func(t *testing.T) {
		w := newWorld(t)
		customer, _ := fundedCustomer(t, w)
		declareMetered(t, w.alpha, `tokens: {event_type: chat, aggregation: sum, value_property: tokens, dimensions: {model: model, tier: $.plan.tier}}`,
			`{meter: tokens, filter: {tier: [pro]}, pricing: {model: per_unit, per_unit: {matrix: {dimension: model, cells: {gpt-x: {unit_amount: '0.00001 USD'}, gpt-y: {unit_amount: '0.00003 USD'}}}}}}`)
		meter, err := invoke[*billing.Meter](t.Context(), w.alpha, "GetMeter", "tokens")
		require.NoError(t, err)
		require.Equal(t, map[string]string{"model": "model", "tier": "$.plan.tier"}, meter.Dimensions)
		pro := func(model string, tokens int64) billing.UsageProperties {
			return billing.UsageProperties{"tokens": tokens, "model": model, "plan": map[string]any{"tier": "pro"}}
		}
		out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Events: []billing.UsageEvent{chatEvent(customer, "x", pro("gpt-x", 5)),
			chatEvent(customer, "y", pro("gpt-y", 2)),
			// The filter leaves the free tier out: it is not priced.
			chatEvent(customer, "free", billing.UsageProperties{"tokens": 100, "model": "gpt-x", "plan": map[string]any{"tier": "free"}}),
			chatEvent(customer, "unpriced", pro("gpt-z", 1))}})
		require.Len(t, out.Refused, 1)
		refused := refusedItem(t, out, 3)
		require.Equal(t, http.StatusUnprocessableEntity, refused.Status)
		require.Equal(t, billing.CodeUsageNotPriced, refused.Error.Code)
		require.Equal(t, "events[3].properties.model", *refused.Error.Param)
		walletBalance(t, w.alpha, customer, 890, 110, 1000)
	})
}
