package ledger

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/catalogrules"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// Every usage price the catalog accepts prices: each model, a dynamic card at
// its stated amount; a volume price only as a discount.
func TestSettlementPricesEveryAcceptedUsageModel(t *testing.T) {
	// Quantities are micro-units: 4 units, a band up to 10 and packages of 3.
	ten := catalog.Decimal("10")
	stated := int64(450)
	for name, test := range map[string]struct {
		price catalog.RatePrice
		cell  string
		want  int64
	}{
		"per_unit":  {price: catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: "3"}}, want: 12},
		"matrix":    {price: catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{Matrix: &catalog.Matrix{Dimension: "model", Cells: map[string]catalog.MatrixCell{"large": {UnitAmount: "5"}}}}}, cell: "large", want: 20},
		"graduated": {price: catalog.RatePrice{Model: catalog.ModelTiered, Tiered: &catalog.TieredPrice{Mode: catalog.TierModeGraduated, Tiers: []catalog.RateTier{{UpTo: &ten, UnitAmount: "2"}, {UnitAmount: "1"}}}}, want: 8},
		"package":   {price: catalog.RatePrice{Model: catalog.ModelPackage, Package: &catalog.PackagePrice{Amount: "7", PackageSize: "3"}}, want: 14},
		"dynamic":   {price: catalog.RatePrice{Model: catalog.ModelDynamic}, want: stated},
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, catalogrules.ValidateUsagePrice(name, &test.price, 0))
			u := usageQuantity{card: ratingCard{MeterKey: "work", Aggregation: catalog.AggregationSum, Price: test.price}, cell: test.cell, quantity: 4 * catalog.Unit, stated: &stated}
			require.NoError(t, u.priceable())
			got, err := u.price(0)
			require.NoError(t, err)
			require.Equal(t, test.want, got)
		})
	}
	discount := catalog.RatePrice{Model: catalog.ModelTiered, Tiered: &catalog.TieredPrice{Mode: catalog.TierModeVolume, Tiers: []catalog.RateTier{{UpTo: &ten, UnitAmount: "2"}, {UnitAmount: "1"}}}}
	require.NoError(t, catalogrules.ValidateUsagePrice("volume", &discount, 0))
	require.NoError(t, usageQuantity{card: ratingCard{MeterKey: "work", Price: discount}, quantity: 4 * catalog.Unit}.priceable())
	rising := catalog.RatePrice{Model: catalog.ModelTiered, Tiered: &catalog.TieredPrice{Mode: catalog.TierModeVolume, Tiers: []catalog.RateTier{{UpTo: &ten, UnitAmount: "1"}, {UnitAmount: "2"}}}}
	require.Error(t, catalogrules.ValidateUsagePrice("volume", &rising, 0))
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
