package money

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// A period's usage is priced from its total: each meter cell is priced price
// version by version, in version order, each version pricing its own
// quantity on top of the earlier versions' (R_v(Q_<v + q_v) - R_v(Q_<v)), so a
// change mid-period bills each side at its own price and never grants an
// allowance or tier twice; a dynamic price charges what was stated. Within one
// version the order usage arrived in changes nothing, so late usage and
// concurrent gates price exactly and per-unit rounding happens once per
// total. A posting bills the price less what the period's earlier postings
// billed.

// versionCard is a price version's terms and when it was made.
type versionCard struct {
	card  ratingCard
	order time.Time
}

// priceVersions are the price versions usage was priced under, by price row.
type priceVersions map[uuid.UUID]versionCard

// CardsInForce are the rate cards in force for an event type in a currency,
// as a gate's view prices with them; nil when none prices it.
func (s *MoneyService) CardsInForce(ctx context.Context, q *gen.Queries, eventType, currency string) ([]byte, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	cards, err := usageCards(ctx, q, mid.UUID(), strings.TrimSpace(eventType), normalizeCurrency(currency))
	var coded *apperr.Error
	switch {
	case errors.As(err, &coded):
		return nil, nil
	case err != nil:
		return nil, err
	case len(cards) == 0:
		return nil, nil
	}
	return json.Marshal(cards)
}

// Unpriced reports an event type a declared meter reads and no metered
// price prices in any currency: its usage costs nothing. One no meter reads
// is not: a gate refuses it (usage_not_priced), so a mistyped event type is
// never free.
func (s *MoneyService) Unpriced(ctx context.Context, q *gen.Queries, eventType string) (bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	eventType = strings.TrimSpace(eventType)
	metered, err := q.EventTypeMetered(ctx, gen.EventTypeMeteredParams{MerchantID: mid.UUID(), EventType: eventType})
	if err != nil || !metered {
		return false, err
	}
	rows, err := q.ListUsageRatingCards(ctx, gen.ListUsageRatingCardsParams{MerchantID: mid.UUID(), EventType: eventType})
	return len(rows) == 0, err
}

// loadVersions reads the terms of price versions.
func loadVersions(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, ids []uuid.UUID) (priceVersions, error) {
	out := priceVersions{}
	slices.SortFunc(ids, compareUUID)
	ids = slices.Compact(ids)
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.ListUsagePriceVersions(ctx, gen.ListUsagePriceVersionsParams{MerchantID: merchantID, Ids: ids})
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		var terms catalog.MeteredTerms
		if err := json.Unmarshal(r.MeteredTerms, &terms); err != nil {
			return nil, fmt.Errorf("price %s terms: %w", r.PublicID, err)
		}
		card := ratingCard{Version: r.ID, PriceID: billing.PriceID(r.PublicID), MeterKey: r.MeterKey, Included: terms.Included, Price: terms.Pricing}
		if r.Currency != nil {
			card.Currency = catalog.Currency(*r.Currency)
		}
		out[r.ID] = versionCard{card: card, order: r.CreatedAt}
	}
	return out, nil
}

// versionQuantity is one price version's quantity of a meter cell.
type versionQuantity struct {
	version          uuid.UUID
	quantity, stated int64
}

// dynamic reports a version priced by its stated amounts.
func (p priceVersions) dynamic(version uuid.UUID) bool {
	pc, ok := p[version]
	return ok && pc.card.Price.Model == catalog.ModelDynamic
}

// cellPrice prices a period's quantities of one meter cell, by version, in
// place: qs is sorted into version order and the amounts are aligned with it.
// A version not loaded is an error.
func (p priceVersions) cellPrice(cell string, qs []versionQuantity) ([]int64, error) {
	slices.SortFunc(qs, func(a, b versionQuantity) int {
		return cmp.Or(p[a.version].order.Compare(p[b.version].order), compareUUID(a.version, b.version))
	})
	out := make([]int64, len(qs))
	var before int64
	for i, q := range qs {
		pc, ok := p[q.version]
		if !ok {
			return nil, fmt.Errorf("price version %s is not metered", q.version)
		}
		if before > maxQuantity-q.quantity || q.quantity < 0 {
			return nil, fmt.Errorf("meter %q: period quantity out of range", pc.card.MeterKey)
		}
		if pc.card.Price.Model == catalog.ModelDynamic {
			out[i] = q.stated
		} else {
			amount, err := marginalPrice(pc.card, cell, before, q.quantity)
			if err != nil {
				return nil, err
			}
			out[i] = amount
		}
		before += q.quantity
	}
	return out, nil
}

// cellKey names a meter cell of a pricing period.
type cellKey struct {
	period      time.Time
	meter, cell string
}

// lineKey names a meter cell under one price version.
type lineKey struct {
	meter, cell string
	version     uuid.UUID
}

func compareLineKeys(a, b lineKey) int {
	return cmp.Or(strings.Compare(a.meter, b.meter), strings.Compare(a.cell, b.cell), compareUUID(a.version, b.version))
}

// periodLines are each period's priced lines, by meter cell and version.
type periodLines map[time.Time]map[lineKey]*postingLine

// periodQuantity is a customer's settled usage of one meter cell under one
// price version in a pricing period.
type periodQuantity struct {
	period           time.Time
	key              lineKey
	quantity, stated int64
}

// priceQuantities prices a customer's period quantities: the price of each
// period's total, line by line.
func (p priceVersions) priceQuantities(rows []periodQuantity) (periodLines, error) {
	cells := map[cellKey][]versionQuantity{}
	for _, r := range rows {
		k := cellKey{r.period, r.key.meter, r.key.cell}
		cells[k] = append(cells[k], versionQuantity{version: r.key.version, quantity: r.quantity, stated: r.stated})
	}
	out := periodLines{}
	for k, qs := range cells {
		amounts, err := p.cellPrice(k.cell, qs)
		if err != nil {
			return nil, err
		}
		lines := out[k.period]
		if lines == nil {
			lines = map[lineKey]*postingLine{}
			out[k.period] = lines
		}
		for i, q := range qs {
			key := lineKey{k.meter, k.cell, q.version}
			lines[key] = &postingLine{key: key, Quantity: q.quantity, Stated: q.stated, Amount: amounts[i]}
		}
	}
	return out, nil
}

// postingLine is what a posting added for one meter cell under one price
// version: usage's quantity and stated amounts, and its price.
type postingLine struct {
	key      lineKey
	Quantity int64
	Stated   int64
	Amount   int64
}
