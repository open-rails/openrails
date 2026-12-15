package ledger

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/catalogrules"
	"github.com/open-rails/openrails/internal/ratecard"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// Every usage price the catalog accepts prices: each model, a dynamic card at
// its stated amount; a volume price only as a discount.
func TestSettlementPricesEveryAcceptedUsageModel(t *testing.T) {
	// Quantities are micro-units: 4 units, a band up to 10 and packages of 3.
	ten := 10 * catalog.Unit
	stated := int64(450)
	for name, test := range map[string]struct {
		price ratecard.RatePrice
		cell  string
		want  int64
	}{
		"per_unit":  {price: ratecard.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &ratecard.PerUnitPrice{UnitAmount: 3}}, want: 12},
		"matrix":    {price: ratecard.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &ratecard.PerUnitPrice{Matrix: &ratecard.Matrix{Dimensions: []string{"model"}, Cells: map[string]ratecard.MatrixCell{"large": {UnitAmount: 5}}}}}, cell: "large", want: 20},
		"graduated": {price: ratecard.RatePrice{Model: catalog.ModelTiered, Tiered: &ratecard.TieredPrice{Mode: catalog.TierModeGraduated, Tiers: []ratecard.RateTier{{UpTo: &ten, UnitAmount: 2}, {UnitAmount: 1}}}}, want: 8},
		"package":   {price: ratecard.RatePrice{Model: catalog.ModelPackage, Package: &ratecard.PackagePrice{Amount: 7, PackageSize: 3 * catalog.Unit}}, want: 14},
		"dynamic":   {price: ratecard.RatePrice{Model: catalog.ModelDynamic}, want: stated},
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, catalogrules.ValidateUsagePrice(name, &test.price))
			u := usageQuantity{card: ratingCard{MeterKey: "work", Aggregation: catalog.AggregationSum, Price: test.price}, cell: test.cell, quantity: 4 * catalog.Unit, stated: &stated}
			require.NoError(t, u.priceable())
			got, err := u.price(0)
			require.NoError(t, err)
			require.Equal(t, test.want, got)
		})
	}
	discount := ratecard.RatePrice{Model: catalog.ModelTiered, Tiered: &ratecard.TieredPrice{Mode: catalog.TierModeVolume, Tiers: []ratecard.RateTier{{UpTo: &ten, UnitAmount: 2}, {UnitAmount: 1}}}}
	require.NoError(t, catalogrules.ValidateUsagePrice("volume", &discount))
	require.NoError(t, usageQuantity{card: ratingCard{MeterKey: "work", Price: discount}, quantity: 4 * catalog.Unit}.priceable())
	rising := ratecard.RatePrice{Model: catalog.ModelTiered, Tiered: &ratecard.TieredPrice{Mode: catalog.TierModeVolume, Tiers: []ratecard.RateTier{{UpTo: &ten, UnitAmount: 1}, {UnitAmount: 2}}}}
	require.Error(t, catalogrules.ValidateUsagePrice("volume", &rising))
	gradFlat := ratecard.RatePrice{Model: catalog.ModelTiered, Tiered: &ratecard.TieredPrice{Mode: catalog.TierModeGraduated, Tiers: []ratecard.RateTier{{UpTo: &ten, UnitAmount: 10_000, FlatAmount: 10_000_000}, {UnitAmount: 5_000}}}}
	require.Error(t, catalogrules.ValidateUsagePrice("graduated", &gradFlat))
}

// A customer's usage rates at the highest-ranked plan it held when the usage
// occurred that prices the meter, else at the meter's default. A meter only
// plans price refuses a customer holding none of them, and one priced only
// in another currency refuses its usage; a meter no price prices is free.
func TestUsageRatesAtThePlanHeldWhenItOccurred(t *testing.T) {
	at := func(hour int) time.Time { return time.Date(2026, 12, 4, hour, 0, 0, 0, time.UTC) }
	basic, pro, payg, euro := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	alice, bob, carol := uuid.New(), uuid.New(), uuid.New()
	card := func(meter string, product uuid.UUID, plan bool, rank int32, currency catalog.Currency) pricedCard {
		return pricedCard{ratingCard: ratingCard{Version: uuid.New(), MeterKey: meter, Currency: currency}, product: product, plan: plan, rank: rank}
	}
	tokensBasic, tokensPro, tokensDefault := card("tokens", basic, true, 1, "USD"), card("tokens", pro, true, 2, "USD"), card("tokens", payg, false, 0, "USD")
	imagesPro, imagesEuro, imagesDefault := card("images", pro, true, 2, "USD"), card("images", euro, true, 3, "EUR"), card("images", payg, false, 0, "USD")
	until := at(12)
	p := &usagePricing{
		cards: map[string][]pricedCard{"chat": {imagesPro, imagesEuro, imagesDefault, tokensBasic, tokensPro, tokensDefault}},
		held: map[uuid.UUID][]heldWindow{
			// Alice upgraded from Basic to Pro at 10:00.
			alice: {{product: basic, from: at(8), until: &until}, {product: pro, from: at(10)}},
			// Bob holds a product no meter is priced by.
			bob: {{product: uuid.New(), from: at(8)}},
			// Carol holds the EUR plan of images.
			carol: {{product: euro, from: at(8)}},
		},
	}
	versions := func(cards []ratingCard) []uuid.UUID {
		out := []uuid.UUID{}
		for _, c := range cards {
			out = append(out, c.Version)
		}
		return out
	}
	for name, test := range map[string]struct {
		customer uuid.UUID
		at       time.Time
		want     []uuid.UUID
	}{
		"before the upgrade, Basic":           {alice, at(9), []uuid.UUID{imagesDefault.Version, tokensBasic.Version}},
		"after it, Pro outranks Basic":        {alice, at(11), []uuid.UUID{imagesPro.Version, tokensPro.Version}},
		"after Basic ended, Pro":              {alice, at(13), []uuid.UUID{imagesPro.Version, tokensPro.Version}},
		"no plan price: the default":          {bob, at(11), []uuid.UUID{imagesDefault.Version, tokensDefault.Version}},
		"before holding anything: default":    {alice, at(7), []uuid.UUID{imagesDefault.Version, tokensDefault.Version}},
		"each meter its own plan and default": {carol, at(11), []uuid.UUID{imagesEuro.Version, tokensDefault.Version}},
	} {
		t.Run(name, func(t *testing.T) {
			chosen, err := p.meterPrices(test.customer, "chat", test.at)
			require.NoError(t, err)
			require.Equal(t, test.want, versions(chosen))
		})
	}
	usd, err := p.cardsFor(carol, "chat", "USD", at(11))
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{tokensDefault.Version}, versions(usd), "the EUR plan does not price USD usage")
	none, err := p.cardsFor(bob, "other", "USD", at(11))
	require.NoError(t, err)
	require.Empty(t, none, "no meter prices the event type")
	p.cards["eur-only"] = []pricedCard{card("credits", euro, true, 3, "EUR")}
	_, err = p.cardsFor(carol, "eur-only", "USD", at(11))
	require.ErrorContains(t, err, "no metered price prices USD usage")
	_, err = p.cardsFor(alice, "eur-only", "USD", at(11))
	var refused *apperr.Error
	require.ErrorAs(t, err, &refused, "a meter only plans price, with no default, refuses a customer holding none")
	require.Equal(t, billing.CodeUsageNotPriced, refused.Code)
}

func TestUsageQuantitiesMultiDimensionMatrix(t *testing.T) {
	card := ratingCard{
		MeterKey:      "tokens",
		EventType:     "llm",
		ValueProperty: "tokens",
		Aggregation:   catalog.AggregationSum,
		Dimensions: map[string]string{
			"model":  "model",
			"region": "$.meta.region",
			"tier":   "tier",
		},
		Price: ratecard.RatePrice{
			Model: catalog.ModelPerUnit,
			PerUnit: &ratecard.PerUnitPrice{
				Matrix: &ratecard.Matrix{
					Dimensions: []string{"model", "region", "tier"},
					Cells: map[string]ratecard.MatrixCell{
						"gpt-4o|us-east|batch": {UnitAmount: 2},
						"gpt-4o|us-east|*":     {UnitAmount: 4},
						"gpt-4o|*|batch":       {UnitAmount: 5},
						"*|us-east|batch":      {UnitAmount: 6},
						`a\|b|*|*`:             {UnitAmount: 9},
					},
				},
			},
		},
	}
	require.NoError(t, catalogrules.ValidateUsagePrice("tokens", &card.Price))
	require.NoError(t, catalogrules.ValidateDimensions("tokens", card.Dimensions, nil, &card.Price))

	rateEvent := func(props map[string]any) (string, int64, error) {
		qs, err := usageQuantities([]ratingCard{card}, eventFields{Event: catalogrules.Event{Properties: props}})
		if err != nil {
			return "", 0, err
		}
		require.Len(t, qs, 1)
		cost, err := qs[0].price(0)
		return qs[0].cell, cost, err
	}

	// Exact 3D match: 3 tokens * 2 = 6.
	cell, cost, err := rateEvent(map[string]any{"tokens": 3, "model": "gpt-4o", "meta": map[string]any{"region": "us-east"}, "tier": "batch"})
	require.NoError(t, err)
	require.Equal(t, "gpt-4o|us-east|batch", cell)
	require.Equal(t, int64(6), cost)

	// 2-exact wildcard: gpt-4o|us-east|* wins for unknown tier (3 * 4 = 12).
	cell, cost, err = rateEvent(map[string]any{"tokens": 3, "model": "gpt-4o", "meta": map[string]any{"region": "us-east"}, "tier": "realtime"})
	require.NoError(t, err)
	require.Equal(t, "gpt-4o|us-east|*", cell)
	require.Equal(t, int64(12), cost)

	// 2-exact wildcard: gpt-4o|*|batch wins for other region (3 * 5 = 15).
	cell, cost, err = rateEvent(map[string]any{"tokens": 3, "model": "gpt-4o", "meta": map[string]any{"region": "eu-west"}, "tier": "batch"})
	require.NoError(t, err)
	require.Equal(t, "gpt-4o|*|batch", cell)
	require.Equal(t, int64(15), cost)

	// 2-exact wildcard: *|us-east|batch wins for other model (3 * 6 = 18).
	cell, cost, err = rateEvent(map[string]any{"tokens": 3, "model": "claude", "meta": map[string]any{"region": "us-east"}, "tier": "batch"})
	require.NoError(t, err)
	require.Equal(t, "*|us-east|batch", cell)
	require.Equal(t, int64(18), cost)

	// Escaped pipe in dimension value matches `a\|b|*|*` (3 * 9 = 27).
	cell, cost, err = rateEvent(map[string]any{"tokens": 3, "model": "a|b", "meta": map[string]any{"region": "ap-south"}, "tier": "realtime"})
	require.NoError(t, err)
	require.Equal(t, `a\|b|*|*`, cell)
	require.Equal(t, int64(27), cost)

	// Unpriced event refused with usage_not_priced; missing dimension names its field.
	_, _, err = rateEvent(map[string]any{"tokens": 3, "model": "claude", "tier": "realtime"})
	var refused *apperr.Error
	require.ErrorAs(t, err, &refused)
	require.Equal(t, billing.CodeUsageNotPriced, refused.Code)
	require.Equal(t, "properties.meta.region", refused.Param)
	require.ErrorContains(t, err, `meter "tokens" has no price for model|region|tier`)
}
