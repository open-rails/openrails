//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

func TestBitemporalPricingAndOverrides(t *testing.T) {
	t.Run("OR-J24-S255/multi-dimension-matrix-price-rates-exact-and-wildcard-cells-onto-usage-invoice-lines", multiDimMatrixMeteredPrice)
	t.Run("OR-J24-S256/scheduled-future-metered-price-closes-prior-window-and-splits-usage-across-effective-boundary", scheduledFutureMeteredPrice)
	t.Run("OR-J24-S257/customer-price-override-lifecycle-beats-catalog-plans-on-file-catalog-and-preserves-bitemporal-history", customerPriceOverrideLifecycle)
}

// A 2D matrix metered price matches exact dimension pairs ahead of wildcard
// fallback cells, refuses unpriced dimension combinations, and bills each
// matched cell as its own usage invoice line carrying the canonical cell key.
func multiDimMatrixMeteredPrice(t *testing.T) {
	a := newAuthorityWorld(t, calendarMonths, withRedis(t))
	earlyInMonth(a.world)
	ctx := t.Context()

	meter, err := invoke[*billing.Meter](ctx, a.alphaRemote, "SetMeter", "gpu_hours", billing.SetMeterParams{
		EventType:     "gpu_usage",
		ValueProperty: "hours",
		Aggregation:   catalog.AggregationSum,
		Dimensions:    map[string]string{"model": "model", "region": "region"},
	})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"model": "model", "region": "region"}, meter.Dimensions)

	prod, err := invoke[*billing.Product](ctx, a.alphaRemote, "CreateProduct", billing.CreateProductParams{
		Key:         "gpu-compute",
		DisplayName: "GPU Compute",
	})
	require.NoError(t, err)

	matrixPrice, err := a.alphaRemote.Catalog().CreatePrice(ctx, billing.CreatePriceParams{
		ProductID: prod.ID,
		Key:       "gpu-matrix",
		Kind:      catalog.PriceMetered,
		Currency:  "USD",
		Metered: &catalog.MeteredPrice{
			Meter: "gpu_hours",
			MeteredTerms: catalog.MeteredTerms{
				Pricing: catalog.RatePrice{
					Model: catalog.ModelPerUnit,
					PerUnit: &catalog.PerUnitPrice{
						DivideBy: 1,
						Matrix: &catalog.Matrix{
							Dimensions: []string{"model", "region"},
							Cells: map[string]catalog.MatrixCell{
								"h100|us-east": {UnitAmount: decUSD(2_000_000)},
								"h100|*":       {UnitAmount: decUSD(2_500_000)},
							},
						},
					},
				},
			},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, matrixPrice.Metered)
	require.NotNil(t, matrixPrice.Metered.Pricing.PerUnit)
	require.NotNil(t, matrixPrice.Metered.Pricing.PerUnit.Matrix)
	require.Equal(t, []string{"model", "region"}, matrixPrice.Metered.Pricing.PerUnit.Matrix.Dimensions)
	require.Equal(t, decUSD(2_000_000), matrixPrice.Metered.Pricing.PerUnit.Matrix.Cells["h100|us-east"].UnitAmount)
	require.Equal(t, decUSD(2_500_000), matrixPrice.Metered.Pricing.PerUnit.Matrix.Cells["h100|*"].UnitAmount)

	customer := customerOf(a.alice)
	require.NoError(t, a.alphaRemote.Customers().Ensure(ctx, []billing.CustomerID{customer}))

	gpuEvent := func(id string, hours int64, model, region string) billing.UsageEvent {
		return billing.UsageEvent{
			CustomerID: customer,
			Invoker:    customer.String(),
			Currency:   "USD",
			EventType:  "gpu_usage",
			Properties: billing.UsageProperties{"hours": hours, "model": model, "region": region},
			Source:     "critical",
			ID:         id,
		}
	}

	// Exact cell h100|us-east (3h @ $2.00 = $6.00), two wildcard fallback regions
	// aggregating into h100|* (2h + 4h = 6h @ $2.50 = $15.00), and one unpriced model.
	out := createEvents(t, a.alphaRemote,
		gpuEvent("exact-east", 3, "h100", "us-east"),
		gpuEvent("wild-eu", 2, "h100", "eu-west"),
		gpuEvent("wild-ap", 4, "h100", "ap-south"),
		gpuEvent("unpriced-a100", 1, "a100", "us-east"),
	)
	require.Len(t, out.Refused, 1)
	refused := refusedAt(t, out.Refused, 3)
	require.Equal(t, http.StatusUnprocessableEntity, refused.Status)
	require.Equal(t, billing.CodeUsageNotPriced, refused.Error.Code)

	dollars(t, a.alphaRemote, customer, 21_000_000, 0)

	fleet := quietFleet(t, a.world)
	nextMonth(a.world)
	postDays(t, fleet)

	dollars(t, a.alphaRemote, customer, 0, 21_000_000)

	invoices := periodUsageInvoices(t, a.alphaRemote, customer)
	require.Len(t, invoices, 1)
	require.Equal(t, decUSD(21_000_000), invoices[0].Total)
	require.Len(t, invoices[0].Lines, 2)

	byCell := map[string]billing.InvoiceLine{}
	for _, line := range invoices[0].Lines {
		require.NotNil(t, line.Usage)
		require.NotNil(t, line.Usage.MeterKey)
		require.Equal(t, "gpu_hours", *line.Usage.MeterKey)
		require.NotNil(t, line.Usage.Cell)
		require.NotNil(t, line.PriceID)
		require.Equal(t, matrixPrice.ID, *line.PriceID)
		require.True(t, line.CustomerPriceOverrideID.IsZero())
		byCell[*line.Usage.Cell] = line
	}

	exactLine, ok := byCell["h100|us-east"]
	require.True(t, ok, "expected exact cell line h100|us-east")
	require.NotNil(t, exactLine.Usage.Quantity)
	require.Equal(t, catalog.Decimal("3"), *exactLine.Usage.Quantity)
	require.Equal(t, decUSD(6_000_000), exactLine.Amount)

	wildLine, ok := byCell["h100|*"]
	require.True(t, ok, "expected wildcard fallback cell line h100|*")
	require.NotNil(t, wildLine.Usage.Quantity)
	require.Equal(t, catalog.Decimal("6"), *wildLine.Usage.Quantity)
	require.Equal(t, decUSD(15_000_000), wildLine.Amount)
}

// Scheduling a future metered price version closes the prior open-ended
// version's effective_until at T_future without archiving it, keeps meter and
// price reads unambiguous, and bills events before vs at/after T_future onto
// separate lines at their respective versions.
func scheduledFutureMeteredPrice(t *testing.T) {
	a := newAuthorityWorld(t, calendarMonths, withRedis(t))
	earlyInMonth(a.world)
	ctx := t.Context()

	_, err := invoke[*billing.Meter](ctx, a.alphaRemote, "SetMeter", "tokens", billing.SetMeterParams{
		EventType:     "token_usage",
		ValueProperty: "units",
		Aggregation:   catalog.AggregationSum,
	})
	require.NoError(t, err)

	prod, err := invoke[*billing.Product](ctx, a.alphaRemote, "CreateProduct", billing.CreateProductParams{
		Key:         "metered-tokens",
		DisplayName: "Metered Tokens",
	})
	require.NoError(t, err)

	v1, err := a.alphaRemote.Catalog().CreatePrice(ctx, billing.CreatePriceParams{
		ProductID: prod.ID,
		Key:       "tokens-usage",
		Kind:      catalog.PriceMetered,
		Currency:  "USD",
		Metered: &catalog.MeteredPrice{
			Meter: "tokens",
			MeteredTerms: catalog.MeteredTerms{
				Pricing: catalog.RatePrice{
					Model:   catalog.ModelPerUnit,
					PerUnit: &catalog.PerUnitPrice{UnitAmount: decUSD(1_000_000), DivideBy: 1},
				},
			},
		},
	})
	require.NoError(t, err)
	require.False(t, v1.Archived)
	require.Nil(t, v1.EffectiveFrom)
	require.Nil(t, v1.EffectiveUntil)

	tBefore := a.clock.Now().UTC().Truncate(time.Microsecond)
	tFuture := tBefore.Add(2 * time.Hour)

	// Schedule future v2 ($2.00/unit effective at T_future) over HTTP.
	status, raw := a.request(t, http.MethodPost, "/v1/prices", a.alphaKey.Secret, billing.CreatePriceParams{
		ProductID:     prod.ID,
		Key:           "tokens-usage",
		Kind:          catalog.PriceMetered,
		Currency:      "USD",
		EffectiveFrom: &tFuture,
		Metered: &catalog.MeteredPrice{
			Meter: "tokens",
			MeteredTerms: catalog.MeteredTerms{
				Pricing: catalog.RatePrice{
					Model:   catalog.ModelPerUnit,
					PerUnit: &catalog.PerUnitPrice{UnitAmount: decUSD(2_000_000), DivideBy: 1},
				},
			},
		},
	})
	require.Equal(t, http.StatusCreated, status, string(raw))
	var v2 billing.Price
	require.NoError(t, json.Unmarshal(raw, &v2))
	require.NotEqual(t, v1.ID, v2.ID)
	require.False(t, v2.Archived)
	require.NotNil(t, v2.EffectiveFrom)
	sameInstant(t, tFuture, *v2.EffectiveFrom)
	require.Nil(t, v2.EffectiveUntil)

	// Verify v1 stayed unarchived with effective_until == T_future.
	status, raw = a.request(t, http.MethodGet, "/v1/prices/"+v1.ID.String(), a.alphaKey.Secret, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var gotV1 billing.Price
	require.NoError(t, json.Unmarshal(raw, &gotV1))
	require.False(t, gotV1.Archived)
	require.Nil(t, gotV1.EffectiveFrom)
	require.NotNil(t, gotV1.EffectiveUntil)
	sameInstant(t, tFuture, *gotV1.EffectiveUntil)

	// GetMeter and ListMeters succeed cleanly with v1 as the currently active default price.
	gotMeter, err := invoke[*billing.Meter](ctx, a.alphaRemote, "GetMeter", "tokens")
	require.NoError(t, err)
	require.NotNil(t, gotMeter.PriceID)
	require.Equal(t, v1.ID, *gotMeter.PriceID)

	status, raw = a.request(t, http.MethodGet, "/v1/meters", a.alphaKey.Secret, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var metersPage billing.ListPage[billing.Meter]
	require.NoError(t, json.Unmarshal(raw, &metersPage))
	require.Len(t, metersPage.Items, 1)
	require.Equal(t, "tokens", metersPage.Items[0].Key)
	require.NotNil(t, metersPage.Items[0].PriceID)
	require.Equal(t, v1.ID, *metersPage.Items[0].PriceID)

	// ListPrices returns both unarchived versions without duplicates and filters accurately by effective_at.
	activePrices := collect(t, a.alphaRemote.Catalog().ListPrices(ctx, billing.PriceListParams{
		ProductID: prod.ID,
		Key:       "tokens-usage",
		Archived:  ptr(false),
	}))
	require.Len(t, activePrices, 2)
	activeIDs := map[billing.PriceID]bool{}
	for _, p := range activePrices {
		activeIDs[p.ID] = true
	}
	require.True(t, activeIDs[v1.ID])
	require.True(t, activeIDs[v2.ID])

	atBefore := collect(t, a.alphaRemote.Catalog().ListPrices(ctx, billing.PriceListParams{
		ProductID:   prod.ID,
		Key:         "tokens-usage",
		EffectiveAt: &tBefore,
	}))
	require.Len(t, atBefore, 1)
	require.Equal(t, v1.ID, atBefore[0].ID)

	atFuture := collect(t, a.alphaRemote.Catalog().ListPrices(ctx, billing.PriceListParams{
		ProductID:   prod.ID,
		Key:         "tokens-usage",
		EffectiveAt: &tFuture,
	}))
	require.Len(t, atFuture, 1)
	require.Equal(t, v2.ID, atFuture[0].ID)

	customer := customerOf(a.alice)
	require.NoError(t, a.alphaRemote.Customers().Ensure(ctx, []billing.CustomerID{customer}))

	tokenEvent := func(id string, at time.Time, units int64) billing.UsageEvent {
		return billing.UsageEvent{
			CustomerID: customer,
			Invoker:    customer.String(),
			Currency:   "USD",
			EventType:  "token_usage",
			Timestamp:  at,
			Properties: billing.UsageProperties{"units": units},
			Source:     "critical",
			ID:         id,
		}
	}

	// Event before T_future rates at v1 ($1.00 * 3 = $3.00).
	require.Empty(t, createEvents(t, a.alphaRemote, tokenEvent("before-v2", tBefore, 3)).Refused)
	dollars(t, a.alphaRemote, customer, 3_000_000, 0)

	// Advance past T_future; events at/after T_future rate at v2 ($2.00 * (4 + 2) = $12.00),
	// while a late-arriving event dated before T_future still rates at v1 ($1.00 * 1 = $1.00).
	a.clock.advanceTo(tFuture.Add(20 * time.Minute))
	require.Empty(t, createEvents(t, a.alphaRemote,
		tokenEvent("at-v2", tFuture, 4),
		tokenEvent("after-v2", tFuture.Add(15*time.Minute), 2),
		tokenEvent("late-before-v2", tFuture.Add(-5*time.Minute), 1),
	).Refused)
	dollars(t, a.alphaRemote, customer, 16_000_000, 0)

	fleet := quietFleet(t, a.world)
	nextMonth(a.world)
	postDays(t, fleet)

	dollars(t, a.alphaRemote, customer, 0, 16_000_000)

	invoices := periodUsageInvoices(t, a.alphaRemote, customer)
	require.Len(t, invoices, 1)
	require.Equal(t, decUSD(16_000_000), invoices[0].Total)
	require.Len(t, invoices[0].Lines, 2)

	byPrice := map[billing.PriceID]billing.InvoiceLine{}
	for _, line := range invoices[0].Lines {
		require.NotNil(t, line.PriceID)
		require.True(t, line.CustomerPriceOverrideID.IsZero())
		require.NotNil(t, line.Usage)
		require.NotNil(t, line.Usage.MeterKey)
		require.Equal(t, "tokens", *line.Usage.MeterKey)
		byPrice[*line.PriceID] = line
	}

	lineV1, ok := byPrice[v1.ID]
	require.True(t, ok, "expected usage invoice line for v1")
	require.NotNil(t, lineV1.Usage.Quantity)
	require.Equal(t, catalog.Decimal("4"), *lineV1.Usage.Quantity)
	require.Equal(t, decUSD(4_000_000), lineV1.Amount)

	lineV2, ok := byPrice[v2.ID]
	require.True(t, ok, "expected usage invoice line for v2")
	require.NotNil(t, lineV2.Usage.Quantity)
	require.Equal(t, catalog.Decimal("6"), *lineV2.Usage.Quantity)
	require.Equal(t, decUSD(12_000_000), lineV2.Amount)
}

// Negotiated customer price overrides work on catalog_source = file merchants,
// take precedence over plan-tier and default catalog prices, enforce non-overlap
// with 409 resource_conflict, support atomic superseding that preserves
// historical rating, populate customer_price_override_id on usage invoice lines,
// and expose accurate bi-temporal history via ListPriceOverrides.
func customerPriceOverrideLifecycle(t *testing.T) {
	a := newAuthorityWorld(t, calendarMonths, withRedis(t))
	earlyInMonth(a.world)
	ctx := t.Context()

	// Switch merchant to catalog_source = file and apply a catalog with both a
	// default metered price ($2.00/unit) and a Pro plan price ($1.00/unit).
	catalogFrom(t, a.alpha, billing.CatalogSourceFile)
	receipt, err := a.alphaRemote.Catalog().Apply(ctx, catalogFile(t, `schema_version: 1
meters:
  gpu_tokens: {event_type: gpu_call, aggregation: sum, value_property: units, dimensions: {model: model}}
products:
  payg:
    display_name: Pay As You Go
    prices:
      gpu_usage: {kind: metered, currency: USD, metered: {meter: gpu_tokens, pricing: {model: per_unit, per_unit: {unit_amount: '2 USD'}}}}
  pro:
    display_name: Pro Plan
    tier_group: plans
    tier_rank: 2
    prices:
      gpu_usage: {kind: metered, currency: USD, metered: {meter: gpu_tokens, pricing: {model: per_unit, per_unit: {unit_amount: '1 USD'}}}}
`))
	require.NoError(t, err)
	require.Empty(t, receipt.Failed)

	paygPrice := priceByKey(t, a.alphaRemote, "payg", "gpu_usage")
	proProduct := productByKey(t, a.alphaRemote, "pro")
	proPrice := priceByKey(t, a.alphaRemote, "pro", "gpu_usage")

	// Confirm catalog writes are blocked on catalog_source = file while
	// per-customer price overrides remain writable.
	_, err = a.alphaRemote.Catalog().CreatePrice(ctx, billing.CreatePriceParams{
		ProductID: proProduct.ID,
		Key:       "blocked-dashboard-price",
		Kind:      catalog.PriceMetered,
		Currency:  "USD",
		Metered: &catalog.MeteredPrice{
			Meter: "gpu_tokens",
			MeteredTerms: catalog.MeteredTerms{
				Pricing: catalog.RatePrice{
					Model:   catalog.ModelPerUnit,
					PerUnit: &catalog.PerUnitPrice{UnitAmount: decUSD(900_000), DivideBy: 1},
				},
			},
		},
	})
	requireCode(t, err, billing.CodeCatalogManagedByFile)

	alice := customerOf(a.alice)
	bob := customerOf(a.bob)
	require.NoError(t, a.alphaRemote.Customers().Ensure(ctx, []billing.CustomerID{alice, bob}))

	// Grant Alice the Pro plan ($1.00/unit) so the override must beat both Pro and default ($2.00/unit).
	_, err = a.alphaRemote.Entitlements().Grant(ctx, []billing.CreateEntitlementGrantParams{{
		CustomerID: alice,
		ProductID:  proProduct.ID,
		Reason:     billing.GrantReasonComp,
	}}, openrails.WithIdempotencyKey("grant-pro-alice-s257"))
	require.NoError(t, err)

	t0 := a.clock.Now().UTC().Truncate(time.Microsecond)

	// Create negotiated override ($0.50/unit for model=h100) via HTTP POST /v1/customers/{id}/price-overrides.
	createPath := "/v1/customers/" + alice.String() + "/price-overrides"
	status, raw := a.request(t, http.MethodPost, createPath, a.alphaKey.Secret, billing.CreateCustomerPriceOverrideParams{
		MeterKey:        "gpu_tokens",
		Currency:        "USD",
		DimensionFilter: map[string][]string{"model": {"h100"}},
		Pricing: catalog.RatePrice{
			Model:   catalog.ModelPerUnit,
			PerUnit: &catalog.PerUnitPrice{UnitAmount: decUSD(500_000), DivideBy: 1},
		},
		EffectiveFrom: t0,
		Reason:        ptr("Negotiated H100 discount"),
	})
	require.Equal(t, http.StatusCreated, status, string(raw))
	var ov1 billing.CustomerPriceOverride
	require.NoError(t, json.Unmarshal(raw, &ov1))
	require.False(t, ov1.ID.IsZero())
	require.True(t, strings.HasPrefix(ov1.ID.String(), "cpo_"), "override id prefix: %s", ov1.ID)
	require.Equal(t, alice, ov1.CustomerID)
	require.Equal(t, "gpu_tokens", ov1.MeterKey)
	require.Equal(t, catalog.Currency("USD"), ov1.Currency)
	require.Equal(t, map[string][]string{"model": {"h100"}}, ov1.DimensionFilter)
	require.NotNil(t, ov1.Pricing.PerUnit)
	require.Equal(t, decUSD(500_000), ov1.Pricing.PerUnit.UnitAmount)
	sameInstant(t, t0, ov1.EffectiveFrom)
	require.Nil(t, ov1.EffectiveUntil)
	require.Nil(t, ov1.SupersededAt)
	require.Nil(t, ov1.SupersededBy)

	// Verify SDK GetPriceOverride round-trips the created override.
	gotOv1, err := a.alphaRemote.Customers().GetPriceOverride(ctx, alice, ov1.ID)
	require.NoError(t, err)
	require.Equal(t, ov1.ID, gotOv1.ID)
	require.Equal(t, decUSD(500_000), gotOv1.Pricing.PerUnit.UnitAmount)

	// Overlapping active override for the same meter/currency/dimension_filter returns 409 resource_conflict.
	overlapReq := billing.CreateCustomerPriceOverrideParams{
		MeterKey:        "gpu_tokens",
		Currency:        "USD",
		DimensionFilter: map[string][]string{"model": {"h100"}},
		Pricing: catalog.RatePrice{
			Model:   catalog.ModelPerUnit,
			PerUnit: &catalog.PerUnitPrice{UnitAmount: decUSD(600_000), DivideBy: 1},
		},
		EffectiveFrom: t0.Add(30 * time.Minute),
	}
	status, raw = a.request(t, http.MethodPost, createPath, a.alphaKey.Secret, overlapReq)
	require.Equal(t, http.StatusConflict, status, string(raw))
	var conflictResp struct {
		Error billing.ErrorDetails `json:"error"`
	}
	require.NoError(t, json.Unmarshal(raw, &conflictResp))
	require.Equal(t, billing.CodeResourceConflict, conflictResp.Error.Code)

	_, err = a.alphaRemote.Customers().CreatePriceOverride(ctx, alice, overlapReq)
	requireCode(t, err, billing.CodeResourceConflict)

	gpuCall := func(cust billing.CustomerID, id string, at time.Time, units int64, model string) billing.UsageEvent {
		return billing.UsageEvent{
			CustomerID: cust,
			Invoker:    cust.String(),
			Currency:   "USD",
			EventType:  "gpu_call",
			Timestamp:  at,
			Properties: billing.UsageProperties{"units": units, "model": model},
			Source:     "critical",
			ID:         id,
		}
	}

	// At t1: Alice's h100 usage beats Pro ($1.00) and default ($2.00) at $0.50 (4 * $0.50 = $2.00);
	// Alice's a100 usage does not match the override filter and falls back to Pro ($1.00 * 3 = $3.00);
	// Bob (no plan, no override) rates at default ($2.00 * 2 = $4.00).
	t1 := t0.Add(10 * time.Minute)
	a.clock.advanceTo(t1)
	require.Empty(t, createEvents(t, a.alphaRemote,
		gpuCall(alice, "alice-h100-ov1", t1, 4, "h100"),
		gpuCall(alice, "alice-a100-pro", t1, 3, "a100"),
		gpuCall(bob, "bob-h100-default", t1, 2, "h100"),
	).Refused)
	dollars(t, a.alphaRemote, alice, 5_000_000, 0)
	dollars(t, a.alphaRemote, bob, 4_000_000, 0)

	// Atomically supersede ov1 at t2 with a $0.75/unit replacement via HTTP POST .../supersede.
	t2 := t0.Add(time.Hour)
	a.clock.advanceTo(t2)
	supersedePath := createPath + "/" + ov1.ID.String() + "/supersede"
	status, raw = a.request(t, http.MethodPost, supersedePath, a.alphaKey.Secret, billing.SupersedeCustomerPriceOverrideParams{
		Reason: ptr("Mid-quarter H100 rate adjustment"),
		Replacement: &billing.CreateCustomerPriceOverrideParams{
			MeterKey:        "gpu_tokens",
			Currency:        "USD",
			DimensionFilter: map[string][]string{"model": {"h100"}},
			Pricing: catalog.RatePrice{
				Model:   catalog.ModelPerUnit,
				PerUnit: &catalog.PerUnitPrice{UnitAmount: decUSD(750_000), DivideBy: 1},
			},
			EffectiveFrom: t2,
		},
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	var superseded billing.CustomerPriceOverride
	require.NoError(t, json.Unmarshal(raw, &superseded))
	require.Equal(t, ov1.ID, superseded.ID)
	require.NotNil(t, superseded.SupersededAt)
	sameInstant(t, t2, *superseded.SupersededAt)
	require.NotNil(t, superseded.SupersededBy)
	require.False(t, superseded.SupersededBy.IsZero())

	ov2ID := *superseded.SupersededBy
	ov2, err := a.alphaRemote.Customers().GetPriceOverride(ctx, alice, ov2ID)
	require.NoError(t, err)
	require.Equal(t, ov2ID, ov2.ID)
	require.Nil(t, ov2.SupersededAt)
	require.Nil(t, ov2.SupersededBy)
	require.NotNil(t, ov2.Pricing.PerUnit)
	require.Equal(t, decUSD(750_000), ov2.Pricing.PerUnit.UnitAmount)
	sameInstant(t, t2, ov2.EffectiveFrom)

	// Re-superseding an already superseded override returns 409 resource_conflict.
	_, err = a.alphaRemote.Customers().SupersedePriceOverride(ctx, alice, ov1.ID, billing.SupersedeCustomerPriceOverrideParams{})
	requireCode(t, err, billing.CodeResourceConflict)

	// New usage at t3 rates at replacement ov2 ($0.75 * 4 = $3.00), bringing Alice to $8.00 total.
	t3 := t2.Add(10 * time.Minute)
	a.clock.advanceTo(t3)
	require.Empty(t, createEvents(t, a.alphaRemote,
		gpuCall(alice, "alice-h100-ov2", t3, 4, "h100"),
	).Refused)
	dollars(t, a.alphaRemote, alice, 8_000_000, 0)

	// Post usage period and verify every line's amount, price_id, and customer_price_override_id.
	fleet := quietFleet(t, a.world)
	nextMonth(a.world)
	postDays(t, fleet)

	dollars(t, a.alphaRemote, alice, 0, 8_000_000)
	dollars(t, a.alphaRemote, bob, 0, 4_000_000)

	aliceInvs := periodUsageInvoices(t, a.alphaRemote, alice)
	require.Len(t, aliceInvs, 1)
	require.Equal(t, decUSD(8_000_000), aliceInvs[0].Total)
	require.Len(t, aliceInvs[0].Lines, 3)

	var gotOv1Line, gotOv2Line, gotProLine *billing.InvoiceLine
	for i := range aliceInvs[0].Lines {
		line := &aliceInvs[0].Lines[i]
		require.NotNil(t, line.Usage)
		require.NotNil(t, line.Usage.MeterKey)
		require.Equal(t, "gpu_tokens", *line.Usage.MeterKey)
		switch {
		case line.CustomerPriceOverrideID == ov1.ID:
			gotOv1Line = line
		case line.CustomerPriceOverrideID == ov2.ID:
			gotOv2Line = line
		case line.PriceID != nil && *line.PriceID == proPrice.ID:
			gotProLine = line
		default:
			require.Failf(t, "unexpected invoice line", "price_id=%v override_id=%s amount=%s", line.PriceID, line.CustomerPriceOverrideID, line.Amount)
		}
	}

	require.NotNil(t, gotOv1Line, "historical h100 usage must bill on ov1 at $0.50/unit")
	require.Nil(t, gotOv1Line.PriceID)
	require.Equal(t, catalog.Decimal("4"), *gotOv1Line.Usage.Quantity)
	require.Equal(t, decUSD(2_000_000), gotOv1Line.Amount)

	require.NotNil(t, gotOv2Line, "new h100 usage must bill on replacement ov2 at $0.75/unit")
	require.Nil(t, gotOv2Line.PriceID)
	require.Equal(t, catalog.Decimal("4"), *gotOv2Line.Usage.Quantity)
	require.Equal(t, decUSD(3_000_000), gotOv2Line.Amount)

	require.NotNil(t, gotProLine, "non-matching a100 usage must fall back to Pro plan at $1.00/unit")
	require.True(t, gotProLine.CustomerPriceOverrideID.IsZero())
	require.Equal(t, catalog.Decimal("3"), *gotProLine.Usage.Quantity)
	require.Equal(t, decUSD(3_000_000), gotProLine.Amount)

	// Verify customer_price_override_id round-trips cleanly on raw HTTP GET /v1/invoices/{id}.
	status, raw = a.request(t, http.MethodGet, "/v1/invoices/"+aliceInvs[0].ID.String(), a.alphaKey.Secret, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	require.Contains(t, string(raw), `"customer_price_override_id":"`+ov1.ID.String()+`"`)
	require.Contains(t, string(raw), `"customer_price_override_id":"`+ov2.ID.String()+`"`)

	// Verify Bob was unaffected by Alice's overrides and billed on default payg ($2.00 * 2 = $4.00).
	bobInvs := periodUsageInvoices(t, a.alphaRemote, bob)
	require.Len(t, bobInvs, 1)
	require.Equal(t, decUSD(4_000_000), bobInvs[0].Total)
	require.Len(t, bobInvs[0].Lines, 1)
	require.NotNil(t, bobInvs[0].Lines[0].PriceID)
	require.Equal(t, paygPrice.ID, *bobInvs[0].Lines[0].PriceID)
	require.True(t, bobInvs[0].Lines[0].CustomerPriceOverrideID.IsZero())

	// Verify ListPriceOverrides bi-temporal queries: active-only, include_superseded, and as_of.
	activeOnly := collect(t, a.alphaRemote.Customers().ListPriceOverrides(ctx, alice, billing.CustomerPriceOverrideListParams{
		MeterKey: "gpu_tokens",
	}))
	require.Len(t, activeOnly, 1)
	require.Equal(t, ov2.ID, activeOnly[0].ID)

	withSuperseded := collect(t, a.alphaRemote.Customers().ListPriceOverrides(ctx, alice, billing.CustomerPriceOverrideListParams{
		MeterKey:          "gpu_tokens",
		IncludeSuperseded: true,
	}))
	require.Len(t, withSuperseded, 2)
	require.Equal(t, ov2.ID, withSuperseded[0].ID)
	require.Nil(t, withSuperseded[0].SupersededAt)
	require.Equal(t, ov1.ID, withSuperseded[1].ID)
	require.NotNil(t, withSuperseded[1].SupersededAt)
	sameInstant(t, t2, *withSuperseded[1].SupersededAt)
	require.NotNil(t, withSuperseded[1].SupersededBy)
	require.Equal(t, ov2.ID, *withSuperseded[1].SupersededBy)

	asOfBefore := collect(t, a.alphaRemote.Customers().ListPriceOverrides(ctx, alice, billing.CustomerPriceOverrideListParams{
		MeterKey: "gpu_tokens",
		AsOf:     &t1,
	}))
	require.Len(t, asOfBefore, 1)
	require.Equal(t, ov1.ID, asOfBefore[0].ID)

	asOfAfter := collect(t, a.alphaRemote.Customers().ListPriceOverrides(ctx, alice, billing.CustomerPriceOverrideListParams{
		MeterKey: "gpu_tokens",
		AsOf:     &t3,
	}))
	require.Len(t, asOfAfter, 1)
	require.Equal(t, ov2.ID, asOfAfter[0].ID)
}
