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
		m.UsageBilling = &billing.UsageBillingSettings{BillingDay: 1, Currencies: []billing.UsageBillingCurrency{{Currency: "USD", CreditLimit: decUSD(100_000_000), MinimumInvoiceAmount: decUSD(5_000_000)}}}
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	catalogFromFile(t, w)
	receipt, err := w.alpha.Catalog().Apply(t.Context(), feeDocument(t, "0"))
	require.NoError(t, err)
	require.Empty(t, receipt.Failed)
	return w
}

// feeDocument declares the fee meter and its price: unitAmount micros per
// 10,000 micros of volume.
func feeDocument(t *testing.T, unitAmount string) *catalog.Application {
	t.Helper()
	doc, err := catalog.ParseApplicationYAML([]byte(`schema_version: 1
meters:
  ` + feeMeter + `: {event_type: ` + feeEvent + `, value_property: amount_micros, aggregation: sum, unit: currency_micros}
products:
  usage:
    display_name: Usage
    prices:
      ` + feeMeter + `: {kind: metered, currency: USD, metered: {meter: ` + feeMeter + `, pricing: {model: per_unit, per_unit: {unit_amount: "` + writtenUSD(unitAmount) + `", divide_by: 10000}}}}
`))
	require.NoError(t, err)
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
func volume(customer billing.CustomerID, id string, amount int64, at time.Time) billing.UsageEvent {
	return billing.UsageEvent{CustomerID: customer, Invoker: customer.String(), Currency: "USD", EventType: feeEvent,
		Properties: billing.UsageProperties{"amount_micros": amount}, Source: "critical", ID: id, Timestamp: at}
}

func TestUsageReprice(t *testing.T) {
	t.Run("OR-J26-S86/a-repriced-fee-bills-its-period-once-at-the-new-price-and-a-period-that-cost-nothing-carries", func(t *testing.T) {
		t.Run("a-period-that-cost-nothing-carries", func(t *testing.T) {
			w := feeWorld(t)
			require.Zero(t, parseUSD(t, feePrice(t, w).Schedule[0].Metered.Pricing.PerUnit.UnitAmount), "the fee is priced at nothing")

			customer := billing.CustomerID(uuid.New())
			settleUsage(t, w.alpha, newStream(), volume(customer, "small", 17_000_000, w.clock.Now()))
			first := nextUsageBill(t, w.alpha, customer)
			require.NotNil(t, first)
			fleet := quietFleet(t, w)
			w.clock.advanceTo(first.Add(UsageGrace + time.Second))
			require.False(t, runPass(t, fleet))
			require.Empty(t, usageInvoices(t, w.alpha, customer), "a period that cost nothing issues no invoice: its draft carries")
		})

		t.Run("december-volume-bills-once-at-the-new-price-on-the-second-bill-date", func(t *testing.T) {
			w := feeWorld(t)
			cut := w.clock.Now().Add(time.Hour).UTC().Truncate(time.Microsecond)
			document := feeDocument(t, "100")
			product := document.Products["usage"]
			price := product.Prices[feeMeter]
			old := feePrice(t, w).Schedule[0]
			old.EffectiveUntil = catalog.Value(cut)
			product.Prices[feeMeter] = catalog.ApplyPrice{Kind: catalog.PriceMetered, Schedule: []catalog.MeteredPriceInterval{
				old,
				{EffectiveFrom: catalog.Value(cut), EffectiveUntil: catalog.Null[time.Time](), Currency: price.Currency, Metered: price.Metered},
			}}
			receipt, err := w.alpha.Catalog().Apply(t.Context(), document)
			require.NoError(t, err)
			require.Empty(t, receipt.Failed)
			require.Len(t, receipt.Changes, 1)
			require.EqualValues(t, 100, parseUSD(t, feePrice(t, w).Schedule[1].Metered.Pricing.PerUnit.UnitAmount))

			customer := billing.CustomerID(uuid.New())
			w.clock.advanceTo(cut)
			paid := w.clock.Now()
			settleUsage(t, w.alpha, newStream(), volume(customer, "small", 17_000_000, paid))
			b, err := invoke[*billing.CreditBalance](t.Context(), w.alpha, "GetCreditBalance", customer, billing.GetCreditBalanceParams{Currency: "USD"})
			require.NoError(t, err)
			require.EqualValues(t, 170_000, parseUSD(t, b.PendingAmount), "the volume is priced at the new version")

			// The first bill date carries the $0.17 below the $5 minimum.
			first := nextUsageBill(t, w.alpha, customer)
			require.NotNil(t, first)
			fleet := quietFleet(t, w)
			w.clock.advanceTo(first.Add(UsageGrace + time.Second))
			require.False(t, runPass(t, fleet))
			require.Empty(t, usageInvoices(t, w.alpha, customer), "the period's draft carries below the minimum")

			// A payment of the same period, recorded after its bill date.
			settleUsage(t, w.alpha, newStream(), volume(customer, "large", 600_000_000, paid.Add(time.Minute)))
			second := nextUsageBill(t, w.alpha, customer)
			require.NotNil(t, second)
			require.True(t, second.After(*first))
			w.clock.advanceTo(second.Add(UsageGrace + time.Second))
			require.False(t, runPass(t, fleet))
			invoices := usageInvoices(t, w.alpha, customer)
			require.Len(t, invoices, 1)
			require.EqualValues(t, 6_170_000, parseUSD(t, invoices[0].Total), "$6.17: 1% of both payments, each once")
			require.Equal(t, billing.InvoiceOpen, invoices[0].Status)
		})
	})
}
