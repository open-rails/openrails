//go:build integration

package critical_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

// A platform fee on payment volume: a metered price applied by catalog
// document, repriced by applying it again with other terms.

const (
	feeMeter = "successful-payment-volume"
	feeEvent = "platform.payment_volume.succeeded"
)

// feeWorld bills usage on the first of the month, under a $5 minimum invoice,
// with the business clock two days behind the wall; the fee is priced at
// nothing.
func feeWorld(t *testing.T) *world {
	t.Helper()
	w := newWorld(t, behindWall(48*time.Hour, "PostgreSQL stamps the rows it defaults by its own clock"), func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		m.UsageBilling = &billing.UsageBillingSettings{BillingDay: 1, Currencies: []billing.UsageBillingCurrency{{Currency: "USD", CreditLimit: 100_000_000, MinimumInvoiceAmount: 5_000_000}}}
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	receipt, err := w.alpha.Catalog().Apply(t.Context(), feeDocument(t, "0", nil))
	require.NoError(t, err)
	require.Empty(t, receipt.Conflicts)
	return w
}

// feeDocument declares the fee meter and its price: unitAmount micros per
// 10,000 micros of volume, at the price's revision expected when given.
func feeDocument(t *testing.T, unitAmount string, expected *int64) *catalog.Application {
	t.Helper()
	doc, err := catalog.ParseApplicationYAML([]byte(`schema_version: 1
meters:
  ` + feeMeter + `: {event_type: ` + feeEvent + `, value_property: amount_micros, aggregation: sum, unit: currency_micros}
products:
  usage:
    display_name: Usage
    prices:
      ` + feeMeter + `: {kind: metered, currency: USD, metered: {meter: ` + feeMeter + `, pricing: {model: per_unit, per_unit: {unit_amount: "` + unitAmount + `", divide_by: 10000}}}}
`))
	require.NoError(t, err)
	price := doc.Products["usage"].Prices[feeMeter]
	price.ExpectedRevision = expected
	doc.Products["usage"].Prices[feeMeter] = price
	return doc
}

// feePrice is the fee price as the catalog holds it now.
func feePrice(t *testing.T, w *world) catalog.ApplyPrice {
	t.Helper()
	live, err := invoke[*catalog.Application](t.Context(), w.alpha, "GetCatalogDocument")
	require.NoError(t, err)
	price, ok := live.Products["usage"].Prices[feeMeter]
	require.True(t, ok)
	return price
}

// volume is one settled payment's volume, as a fee input.
func volume(customer billing.CustomerID, id string, amount int64, at time.Time) billing.UsageItem {
	return billing.UsageItem{CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD", EventType: feeEvent,
		Dimensions: map[string]int64{"amount_micros": amount}, Source: "critical", SourceID: id, OccurredAt: at}
}

func TestUsageReprice(t *testing.T) {
	t.Run("OR-J26-S86/a-repriced-fee-bills-its-period-once-at-the-new-price-and-a-period-that-cost-nothing-carries", func(t *testing.T) {
		t.Run("a-reprice-the-document-does-not-expect-is-a-conflict-and-the-period-that-cost-nothing-carries", func(t *testing.T) {
			w := feeWorld(t)
			// The price exists: changing its terms needs the revision the
			// document saw. Without it the apply reports a conflict and
			// changes nothing.
			receipt, err := w.alpha.Catalog().Apply(t.Context(), feeDocument(t, "100", nil))
			require.NoError(t, err)
			require.Len(t, receipt.Conflicts, 1)
			require.Equal(t, billing.CatalogObjectPrice, receipt.Conflicts[0].Object)
			require.Equal(t, feeMeter, receipt.Conflicts[0].Key)
			require.Zero(t, feePrice(t, w).Metered.Pricing.PerUnit.UnitAmount, "the fee is still priced at nothing")

			customer := billing.CustomerID(uuid.New())
			settleUsage(t, w.alpha, newStream(), numbered(1, volume(customer, "small", 17_000_000, w.clock.Now()))...)
			first := nextUsageBill(t, w.alpha, customer)
			require.NotNil(t, first)
			fleet := quietFleet(t, w)
			w.clock.advanceTo(first.Add(UsageGrace + time.Second))
			require.False(t, runPass(t, fleet))
			require.Empty(t, usageInvoices(t, w.alpha, customer), "a period that cost nothing issues no invoice: its draft carries")
		})

		t.Run("december-volume-bills-once-at-the-new-price-on-the-second-bill-date", func(t *testing.T) {
			w := feeWorld(t)
			receipt, err := w.alpha.Catalog().Apply(t.Context(), feeDocument(t, "100", feePrice(t, w).ExpectedRevision))
			require.NoError(t, err)
			require.Empty(t, receipt.Conflicts)
			require.EqualValues(t, 100, feePrice(t, w).Metered.Pricing.PerUnit.UnitAmount)

			customer := billing.CustomerID(uuid.New())
			paid := w.clock.Now()
			settleUsage(t, w.alpha, newStream(), numbered(1, volume(customer, "small", 17_000_000, paid))...)
			b, err := invoke[*billing.Balance](t.Context(), w.alpha, "GetBalance", customer, billing.GetBalanceParams{Currency: "USD"})
			require.NoError(t, err)
			require.EqualValues(t, 170_000, b.PendingAmount, "the volume is priced at the new version")

			// The first bill date carries the $0.17 below the $5 minimum.
			first := nextUsageBill(t, w.alpha, customer)
			require.NotNil(t, first)
			fleet := quietFleet(t, w)
			w.clock.advanceTo(first.Add(UsageGrace + time.Second))
			require.False(t, runPass(t, fleet))
			require.Empty(t, usageInvoices(t, w.alpha, customer), "the period's draft carries below the minimum")

			// A payment of the same period, recorded after its bill date.
			settleUsage(t, w.alpha, newStream(), numbered(1, volume(customer, "large", 600_000_000, paid.Add(time.Minute)))...)
			second := nextUsageBill(t, w.alpha, customer)
			require.NotNil(t, second)
			require.True(t, second.After(*first))
			w.clock.advanceTo(second.Add(UsageGrace + time.Second))
			require.False(t, runPass(t, fleet))
			invoices := usageInvoices(t, w.alpha, customer)
			require.Len(t, invoices, 1)
			require.EqualValues(t, 6_170_000, invoices[0].Total, "$6.17: 1% of both payments, each once")
			require.Equal(t, billing.InvoiceOpen, invoices[0].Status)
		})
	})
}
