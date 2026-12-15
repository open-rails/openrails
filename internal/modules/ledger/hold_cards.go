package ledger

import (
	"encoding/json"
	"fmt"
	"sort"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/ratecard"
)

// ViewCards are pinned money rate cards on the wire, and the highest
// marginal price of each meter cell they set, each card's money at its
// currency's scale in reg. A dynamic card has no bound: its gate needs the
// stated amount.
func ViewCards(reg currency.Registry, pinned []byte) ([]billing.ViewMeteredPrice, []billing.PriceBound, error) {
	if len(pinned) == 0 {
		return []billing.ViewMeteredPrice{}, []billing.PriceBound{}, nil
	}
	var rating []ratingCard
	if err := json.Unmarshal(pinned, &rating); err != nil {
		return nil, nil, fmt.Errorf("decode pinned rate cards: %w", err)
	}
	return viewCardsFromRating(reg, rating)
}

func viewCardsFromRating(reg currency.Registry, rating []ratingCard) ([]billing.ViewMeteredPrice, []billing.PriceBound, error) {
	cards := make([]billing.ViewMeteredPrice, 0, len(rating))
	bounds := []billing.PriceBound{}
	for _, c := range rating {
		var decimals int
		if c.Currency == "" && c.Price.Model == catalog.ModelDynamic {
			decimals = 0
		} else {
			u, ok := reg.Lookup(string(c.Currency))
			if !ok {
				ref := c.PriceID.String()
				if ref == "" {
					ref = c.CustomerPriceOverrideID.String()
				}
				return nil, nil, fmt.Errorf("pinned rate card %s: unknown currency %q", ref, c.Currency)
			}
			decimals = u.Decimals
		}
		cards = append(cards, billing.ViewMeteredPrice{
			Currency:                c.Currency,
			PriceID:                 c.PriceID,
			CustomerPriceOverrideID: c.CustomerPriceOverrideID,
			Meter:                   c.MeterKey,
			EventType:               c.EventType,
			ValueProperty:           c.ValueProperty,
			Aggregation:             c.Aggregation,
			Dimensions:              c.Dimensions,
			Filter:                  c.Filter,
			Price:                   ratecard.PriceToWire(c.Price, decimals),
		})
		for _, b := range priceBounds(c) {
			bounds = append(bounds, billing.PriceBound{Meter: b.meter, Cell: b.cell, UnitAmount: catalog.FormatDecimal(b.unitAmount, decimals),
				DivideBy: catalog.FormatQuantity(b.divideBy), PackageSize: catalog.FormatQuantity(b.packageSize)})
		}
	}
	return cards, bounds, nil
}

// priceBound is a cell's highest marginal price in native units: unitAmount
// per divideBy micro-units, charged per started packageSize micro-units.
type priceBound struct {
	meter                             string
	cell                              *string
	unitAmount, divideBy, packageSize int64
}

// priceBounds is a card's highest marginal price per cell, per micro-unit:
// per_unit its unit amount per divide_by units, a graduated tier's highest
// unit amount per unit, a package's whole amount per started package.
func priceBounds(c ratingCard) []priceBound {
	p := c.Price
	switch {
	case p.PerUnit != nil:
		divide := max(p.PerUnit.DivideBy, 1) * catalog.Unit
		if p.PerUnit.Matrix == nil {
			return []priceBound{{meter: c.MeterKey, unitAmount: p.PerUnit.UnitAmount, divideBy: divide, packageSize: 1}}
		}
		cells := make([]string, 0, len(p.PerUnit.Matrix.Cells))
		for cell := range p.PerUnit.Matrix.Cells {
			cells = append(cells, cell)
		}
		sort.Strings(cells)
		out := make([]priceBound, 0, len(cells))
		for _, cell := range cells {
			name := cell
			out = append(out, priceBound{meter: c.MeterKey, cell: &name, unitAmount: p.PerUnit.Matrix.Cells[cell].UnitAmount, divideBy: divide, packageSize: 1})
		}
		return out
	case p.Tiered != nil:
		var top int64
		for _, t := range p.Tiered.Tiers {
			top = max(top, t.UnitAmount)
		}
		return []priceBound{{meter: c.MeterKey, unitAmount: top, divideBy: catalog.Unit, packageSize: 1}}
	case p.Package != nil:
		size := max(p.Package.PackageSize, 1)
		return []priceBound{{meter: c.MeterKey, unitAmount: p.Package.Amount, divideBy: size, packageSize: size}}
	case p.Model == catalog.ModelDynamic:
		return nil
	}
	return nil
}
