package ledger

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
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/ratecard"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// A period's usage is priced from its total: in each meter cell, each price
// (a product's price key) rates its own usage from zero, so a plan change
// mid-period bills the old plan's usage on its terms and the new plan's from
// the change, each with its own tiers. A price's versions
// price version by version, in version order, each version its own quantity
// on top of the earlier versions' (R_v(Q_<v + q_v) - R_v(Q_<v)), so a new
// version mid-period bills each side at its own price and never grants a tier
// twice; a dynamic price charges what was stated. Within one
// version the order usage arrived in changes nothing, so late usage and
// concurrent gates price exactly and per-unit rounding happens once per
// total. A posting bills the price less what the period's earlier postings
// billed.

// versionCard is a rating interval's terms, price chain and order within it.
type versionCard struct {
	card     ratingCard
	termsID  uuid.UUID
	override bool
	price    priceChain
	revision int64
	edits    int64
}

// priceChain is a price: the versions of one product's price key.
type priceChain struct {
	product uuid.UUID
	key     string
}

// priceVersions are the terms applied under each rating interval.
type priceVersions map[uuid.UUID]versionCard

// PricesInForce are the metered prices in force now for customers' usage of
// eventTypes, as a gate's views price with them.
type PricesInForce struct {
	pricing   *usagePricing
	metered   map[string]bool
	at        time.Time
	viewCache map[string]cachedViewCards
}

type cachedViewCards struct {
	cards  []billing.ViewMeteredPrice
	bounds []billing.PriceBound
}

// PricesInForce reads what prices customers' usage of eventTypes now: the
// live metered prices, the plans the customers hold and which event types a
// declared meter reads.
func (s *Service) PricesInForce(ctx context.Context, q *gen.Queries, customers []uuid.UUID, eventTypes []string) (*PricesInForce, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	now := s.now()
	types := make([]string, 0, len(eventTypes))
	out := &PricesInForce{metered: map[string]bool{}, at: now}
	for _, eventType := range eventTypes {
		eventType = strings.TrimSpace(eventType)
		if slices.Contains(types, eventType) {
			continue
		}
		types = append(types, eventType)
		if out.metered[eventType], err = q.EventTypeMetered(ctx, gen.EventTypeMeteredParams{MerchantID: mid.UUID(), EventType: eventType}); err != nil {
			return nil, err
		}
	}
	policy, err := loadDunningAccessPolicy(ctx, s.db)
	if err != nil {
		return nil, err
	}
	if out.pricing, err = loadUsagePricing(ctx, q, mid.UUID(), types, customers, now, now, now, policy); err != nil {
		return nil, err
	}
	return out, nil
}

// Cards are the rate cards in force for the customer's usage of eventType in
// currency, nil when none prices it, and whether that usage is unpriced: a
// declared meter reads the event type and no metered price prices it in any
// currency, so it costs nothing. Usage the customer's prices refuse (a meter
// only plans it does not hold price, or prices only in other currencies) is
// neither priced nor unpriced: a gate refuses it (usage_not_priced), as it
// refuses an event type no meter reads.
func (p *PricesInForce) Cards(customer uuid.UUID, eventType, currency string) (cards []byte, unpriced bool, err error) {
	eventType = strings.TrimSpace(eventType)
	priced, err := p.pricing.cardsFor(customer, eventType, normalizeCurrency(currency), p.at)
	var coded *apperr.Error
	switch {
	case errors.As(err, &coded):
		return nil, false, nil
	case err != nil:
		return nil, false, err
	case len(priced) == 0:
		// No meter of the event type is priced.
		return nil, p.metered[eventType], nil
	}
	cards, err = json.Marshal(priced)
	return cards, false, err
}

// ViewCards returns the wire rate cards and price bounds in force for the
// customer's usage of eventType in currency, caching formatted wire cards per
// price-version ID set to avoid repeated JSON marshaling/unmarshaling and
// decimal formatting across views sharing the same plan prices.
func (p *PricesInForce) ViewCards(reg currency.Registry, customer uuid.UUID, eventType, cur string) (cards []billing.ViewMeteredPrice, bounds []billing.PriceBound, unpriced bool, err error) {
	eventType = strings.TrimSpace(eventType)
	normCur := normalizeCurrency(cur)
	priced, err := p.pricing.cardsFor(customer, eventType, normCur, p.at)
	var coded *apperr.Error
	switch {
	case errors.As(err, &coded):
		return []billing.ViewMeteredPrice{}, []billing.PriceBound{}, false, nil
	case err != nil:
		return nil, nil, false, err
	case len(priced) == 0:
		return []billing.ViewMeteredPrice{}, []billing.PriceBound{}, p.metered[eventType], nil
	}
	var keyBuf strings.Builder
	keyBuf.Grow(len(normCur) + 1 + len(priced)*16)
	keyBuf.WriteString(normCur)
	keyBuf.WriteByte(0)
	for _, c := range priced {
		keyBuf.Write(c.Version[:])
	}
	key := keyBuf.String()
	if cached, ok := p.viewCache[key]; ok {
		return cached.cards, cached.bounds, false, nil
	}
	cards, bounds, err = viewCardsFromRating(reg, priced)
	if err != nil {
		return nil, nil, false, err
	}
	if p.viewCache == nil {
		p.viewCache = map[string]cachedViewCards{}
	}
	p.viewCache[key] = cachedViewCards{cards: cards, bounds: bounds}
	return cards, bounds, false, nil
}

// loadVersions reads the terms of price versions across both metered catalog
// prices (and their reactivations) and customer price overrides.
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
		var terms ratecard.MeteredTerms
		if err := json.Unmarshal(r.MeteredTerms, &terms); err != nil {
			return nil, fmt.Errorf("price %s terms: %w", r.PublicID, err)
		}
		card := ratingCard{Version: r.VersionID, PriceID: billing.PriceID(r.PublicID), MeterKey: r.MeterKey, Price: terms.Pricing}
		if r.Currency != nil {
			card.Currency = catalog.Currency(*r.Currency)
		}
		out[r.VersionID] = versionCard{card: card, termsID: r.PriceID, price: priceChain{r.ProductID, r.Key},
			revision: r.AfterRevision, edits: r.KeyEdits}
	}
	var missing []uuid.UUID
	for _, id := range ids {
		if _, ok := out[id]; !ok {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		ovRows, err := q.ListUsageOverrideVersions(ctx, gen.ListUsageOverrideVersionsParams{MerchantID: merchantID, Ids: missing})
		if err != nil {
			return nil, err
		}
		for _, r := range ovRows {
			var pricing ratecard.RatePrice
			if err := json.Unmarshal(r.Pricing, &pricing); err != nil {
				return nil, fmt.Errorf("customer price override %s pricing: %w", r.ID, err)
			}
			card := ratingCard{
				Version:                 r.ID,
				CustomerPriceOverrideID: billing.CustomerPriceOverrideID(r.ID),
				MeterKey:                r.MeterKey,
				Price:                   pricing,
			}
			if r.Currency != nil {
				card.Currency = catalog.Currency(*r.Currency)
			}
			out[r.ID] = versionCard{
				card:     card,
				termsID:  r.ID,
				override: true,
				price:    priceChain{product: uuid.Nil, key: "cpo:" + r.ID.String()},
				revision: r.EffectiveFrom.UnixMicro(),
				edits:    r.CreatedAt.UnixMicro(),
			}
		}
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
// place: qs is sorted by price, then into version order, and the amounts are
// aligned with it. Each price starts from zero. A version not loaded is an
// error.
func (p priceVersions) cellPrice(cell string, qs []versionQuantity) ([]int64, error) {
	slices.SortFunc(qs, func(a, b versionQuantity) int {
		x, y := p[a.version], p[b.version]
		return cmp.Or(compareUUID(x.price.product, y.price.product), strings.Compare(x.price.key, y.price.key),
			cmp.Compare(x.revision, y.revision), cmp.Compare(x.edits, y.edits), compareUUID(a.version, b.version))
	})
	out := make([]int64, len(qs))
	var before int64
	for i, q := range qs {
		pc, ok := p[q.version]
		if !ok {
			return nil, fmt.Errorf("price version %s is not metered", q.version)
		}
		if i > 0 && p[qs[i-1].version].price != pc.price {
			before = 0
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
