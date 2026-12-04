package ledger

import (
	"encoding/json"
	"fmt"
	"sort"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

// ViewCards are pinned money rate cards on the wire, and the highest
// marginal price of each meter cell they set. A dynamic card has no bound:
// its gate needs the stated amount.
func ViewCards(pinned []byte) ([]billing.ViewMeteredPrice, []billing.PriceBound, error) {
	cards := []billing.ViewMeteredPrice{}
	bounds := []billing.PriceBound{}
	if len(pinned) == 0 {
		return cards, bounds, nil
	}
	var rating []ratingCard
	if err := json.Unmarshal(pinned, &rating); err != nil {
		return nil, nil, fmt.Errorf("decode pinned rate cards: %w", err)
	}
	for _, c := range rating {
		cards = append(cards, billing.ViewMeteredPrice{Currency: c.Currency, PriceID: c.PriceID, Meter: c.MeterKey, EventType: c.EventType, ValueProperty: c.ValueProperty, Aggregation: c.Aggregation,
			Dimensions: c.Dimensions, Filter: c.Filter, Included: c.Included, Price: c.Price})
		bounds = append(bounds, priceBounds(c)...)
	}
	return cards, bounds, nil
}

// priceBounds is a card's highest marginal price per cell, per micro-unit:
// per_unit its unit amount per divide_by units, a graduated tier's highest
// unit amount per unit, a package's whole amount per started package.
func priceBounds(c ratingCard) []billing.PriceBound {
	p := c.Price
	switch {
	case p.PerUnit != nil:
		divide := max(p.PerUnit.DivideBy, 1) * catalog.Unit
		if p.PerUnit.Matrix == nil {
			return []billing.PriceBound{{Meter: c.MeterKey, UnitAmount: p.PerUnit.UnitAmount, DivideBy: divide, PackageSize: 1}}
		}
		cells := make([]string, 0, len(p.PerUnit.Matrix.Cells))
		for cell := range p.PerUnit.Matrix.Cells {
			cells = append(cells, cell)
		}
		sort.Strings(cells)
		out := make([]billing.PriceBound, 0, len(cells))
		for _, cell := range cells {
			name := cell
			out = append(out, billing.PriceBound{Meter: c.MeterKey, Cell: &name, UnitAmount: p.PerUnit.Matrix.Cells[cell].UnitAmount, DivideBy: divide, PackageSize: 1})
		}
		return out
	case p.Tiered != nil:
		var top int64
		for _, t := range p.Tiered.Tiers {
			top = max(top, t.UnitAmount)
		}
		return []billing.PriceBound{{Meter: c.MeterKey, UnitAmount: top, DivideBy: catalog.Unit, PackageSize: 1}}
	case p.Package != nil:
		size := max(p.Package.PackageSize, 1)
		return []billing.PriceBound{{Meter: c.MeterKey, UnitAmount: p.Package.Amount, DivideBy: size, PackageSize: size}}
	case p.Model == catalog.ModelDynamic:
		return nil
	}
	return nil
}
