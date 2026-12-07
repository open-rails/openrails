//go:build integration

package critical_test

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

func TestAllowanceUnits(t *testing.T) {
	t.Run("OR-J23-S124/a-meter-allowance-counts-its-amount-in-the-meters-units-whole-or-decimal", func(t *testing.T) {
		w := newWorld(t)
		applyAllowances(t, w.alpha, `schema_version: 1
meters:
  api-calls: {event_type: api-call, aggregation: count}
  storage: {event_type: store, value_property: gb, aggregation: sum}
allowances:
  calls-per-minute: {meter: api-calls, amount: "10", usage_period: {interval: "1 minute"}}
  storage-weekly: {meter: storage, amount: "0.5", usage_period: {interval: "1 week"}}
`)
		customer := billing.CustomerID(uuid.New())

		// Ten calls a minute admit exactly ten one-unit calls: a counter.
		for i := range 10 {
			require.Nil(t, consumeOne(t, w.alpha, customer, fmt.Sprintf("call-%d", i), "api-call").Refusal, "call %d", i)
		}
		refused := consumeOne(t, w.alpha, customer, "call-10", "api-call").Refusal
		require.NotNil(t, refused, "the eleventh call")
		require.Equal(t, billing.DenyAllowanceExhausted, refused.DenyCode)
		calls := customerAllowance(t, w.alpha, customer, "calls-per-minute")
		require.Equal(t, decQty(10*catalog.Unit), calls.Capacity)
		require.Equal(t, decQty(10*catalog.Unit), calls.Used)

		// Half a GB a week admits half a unit: a balance.
		store := func(id, gb string) *billing.Reservation {
			t.Helper()
			p := strict(customer, id, "store")
			p.Usage.Properties = billing.UsageProperties{"gb": gb}
			out, err := invoke[*billing.Reservation](t.Context(), w.alpha, "CreateReservation", id, p)
			require.NoError(t, err)
			return out
		}
		first := store("store-0.3", "0.3")
		require.Nil(t, first.Refusal)
		require.Equal(t, map[string]catalog.Decimal{"storage": "0.3"}, first.Units)
		require.NotNil(t, store("store-0.25", "0.25").Refusal, "0.55 is past half a unit")
		require.Nil(t, store("store-0.2", "0.2").Refusal, "0.5 exactly")
		storage := customerAllowance(t, w.alpha, customer, "storage-weekly")
		require.Equal(t, catalog.Decimal("0.5"), storage.Capacity)
		require.Equal(t, catalog.Decimal("0.5"), storage.Used)
		require.Equal(t, catalog.Decimal("0"), storage.Remaining)

		// The catalog writes the amounts back as declared.
		for key, want := range map[string]catalog.AllowanceAmount{"calls-per-minute": "10", "storage-weekly": "0.5"} {
			got, err := invoke[*billing.Allowance](t.Context(), w.alpha, "GetAllowance", key)
			require.NoError(t, err)
			require.Equal(t, want, got.Amount, key)
		}
		document, err := invoke[*catalog.Application](t.Context(), w.alpha, "GetCatalogDocument")
		require.NoError(t, err)
		require.Equal(t, catalog.AllowanceAmount("0.5"), document.Allowances["storage-weekly"].Amount.Value)
	})
}
