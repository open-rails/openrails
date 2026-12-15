package ledger

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/catalogrules"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/ratecard"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// Usage is priced at intake provisionally and posted from its period's
// total (usage_price.go). Each meter of the usage's event type that has a
// rate card takes its quantity from each item; R is the card's price for a
// whole period's quantity of a meter cell. A dynamic card instead charges
// each item's stated amount for a positive quantity.

func usageNotPriced(param, format string, args ...any) error {
	return &apperr.Error{Status: http.StatusUnprocessableEntity, Code: billing.CodeUsageNotPriced, Message: fmt.Sprintf(format, args...), Param: param}
}

// ratingCard is a meter and the rate card that prices it, as an admission
// pins it. Version names the active interval of immutable price terms (a
// metered price version or a customer price override).
type ratingCard struct {
	Version                 uuid.UUID                       `json:"-"`
	Currency                catalog.Currency                `json:"currency,omitempty"`
	PriceID                 billing.PriceID                 `json:"price_id,omitzero"`
	CustomerPriceOverrideID billing.CustomerPriceOverrideID `json:"customer_price_override_id,omitzero"`
	MeterKey                string                          `json:"meter_key"`
	EventType               string                          `json:"event_type,omitempty"`
	ValueProperty           string                          `json:"value_property"`
	Aggregation             catalog.Aggregation             `json:"aggregation"`
	Dimensions              map[string]string               `json:"dimensions,omitempty"`
	Filter                  map[string][]string             `json:"filter,omitempty"`
	Price                   ratecard.RatePrice              `json:"price"`
}

// meter is the card's meter, which reads its events.
func (c ratingCard) meter() catalogrules.Meter {
	return catalogrules.Meter{Key: c.MeterKey, EventType: c.EventType, ValueProperty: c.ValueProperty, Aggregation: c.Aggregation, Dimensions: c.Dimensions}
}

// usageQuantity is what one meter takes from one event.
type usageQuantity struct {
	card     ratingCard
	cell     string
	quantity int64
	stated   *int64
}

// eventFields are the parts of an event a card reads: what its meter reads
// and the stated amount.
type eventFields struct {
	catalogrules.Event
	Amount *int64
}

// pricedCard is a live metered price as rating chooses among a meter's: a
// price on a product in a tier group (a plan) rates the usage of the plan's
// holders, and the meter's one price on a product outside any (its default)
// the usage of every other customer. Effective window is [effectiveFrom,
// effectiveUntil) (nil means unbounded).
type pricedCard struct {
	ratingCard
	product        uuid.UUID
	plan           bool
	rank           int32
	effectiveFrom  *time.Time
	effectiveUntil *time.Time
	createdAt      time.Time
}

func (c *pricedCard) effectiveAt(at time.Time) bool {
	if c.effectiveFrom != nil && at.Before(*c.effectiveFrom) {
		return false
	}
	if c.effectiveUntil != nil && !at.Before(*c.effectiveUntil) {
		return false
	}
	return true
}

// overrideCard is a bi-temporal per-customer negotiated rate override for one
// meter. Precedence over other overrides is by specificity (most filter
// dimensions, fewest total filter values), then effective_from DESC,
// created_at DESC, id DESC.
type overrideCard struct {
	ratingCard
	customer       uuid.UUID
	effectiveFrom  time.Time
	effectiveUntil *time.Time
	createdAt      time.Time
}

func (o *overrideCard) effectiveAt(at time.Time) bool {
	return !at.Before(o.effectiveFrom) && (o.effectiveUntil == nil || at.Before(*o.effectiveUntil))
}

func filterSpecificity(filter map[string][]string) (dims, values int) {
	dims = len(filter)
	for _, vs := range filter {
		values += len(vs)
	}
	return dims, values
}

// compareOverridePrecedence orders higher-precedence overrides BEFORE lower:
// 1. len(filter) desc
// 2. total value count asc
// 3. effective_from desc
// 4. created_at desc
// 5. id desc
func compareOverridePrecedence(a, b overrideCard) int {
	aDims, aVals := filterSpecificity(a.Filter)
	bDims, bVals := filterSpecificity(b.Filter)
	return cmp.Or(
		cmp.Compare(bDims, aDims),
		cmp.Compare(aVals, bVals),
		b.effectiveFrom.Compare(a.effectiveFrom),
		b.createdAt.Compare(a.createdAt),
		compareUUID(b.Version, a.Version),
	)
}

func cardMatchesCurrency(card ratingCard, cur string) bool {
	c := strings.ToUpper(strings.TrimSpace(string(card.Currency)))
	return c == cur || (c == "" && !IsMerchantUnit(cur))
}

// heldWindow is when a customer held a product: from, until its end (nil:
// still held).
type heldWindow struct {
	product uuid.UUID
	from    time.Time
	until   *time.Time
}

// usagePricing is the live metered prices and customer price overrides of some
// event types, in meter order, and when the customers rated held the plans
// among them.
type usagePricing struct {
	cards     map[string][]pricedCard
	overrides map[string][]overrideCard
	held      map[uuid.UUID][]heldWindow
}

// loadDunningAccessPolicy reads the merchant's dunning/held access rules
// directly from merchantconfig without depending on the entitlements package.
func loadDunningAccessPolicy(ctx context.Context, d *db.DB) (allowances.AccessPolicy, error) {
	if d == nil || d.MerchantConfig() == nil {
		return allowances.AccessPolicy{}, nil
	}
	cfg, _, err := merchantconfig.NewStore(d).Get(ctx)
	if err != nil {
		if errors.Is(err, merchantconfig.ErrNoSettings) {
			return allowances.AccessPolicy{}, nil
		}
		return allowances.AccessPolicy{}, fmt.Errorf("load dunning policy for access read: %w", err)
	}
	pol, err := collection.PolicyOf(cfg.DunningPolicy)
	if err != nil {
		return allowances.AccessPolicy{}, fmt.Errorf("parse dunning policy for access read: %w", err)
	}
	return allowances.AccessPolicy{
		SuspendDuringDunning: pol.SuspendAccess,
		SuspendWhenHeld:      pol.SuspendWhenHeld,
	}, nil
}

// loadUsagePricing reads the metered prices and customer price overrides of
// eventTypes whose effective windows overlap [since, until] as known at asOf
// (zero means current active state), and when a plan prices one of their
// meters, the customers' held windows of those plans.
func loadUsagePricing(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, eventTypes []string, customers []uuid.UUID, since, until, asOf time.Time, policy allowances.AccessPolicy) (*usagePricing, error) {
	p := &usagePricing{
		cards:     map[string][]pricedCard{},
		overrides: map[string][]overrideCard{},
		held:      map[uuid.UUID][]heldWindow{},
	}
	if len(eventTypes) == 0 {
		return p, nil
	}
	var asOfPtr *time.Time
	if !asOf.IsZero() {
		t := asOf.UTC()
		asOfPtr = &t
	}
	rows, err := q.ListUsageRatingCards(ctx, gen.ListUsageRatingCardsParams{
		MerchantID: merchantID,
		EventTypes: eventTypes,
		Since:      since,
		Until:      until,
		AsOf:       asOfPtr,
	})
	if err != nil {
		return nil, fmt.Errorf("load rate cards: %w", err)
	}
	var plans []uuid.UUID
	for _, r := range rows {
		card := ratingCard{Version: r.PriceVersion, PriceID: billing.PriceID(r.PriceID), MeterKey: r.MeterKey, EventType: r.EventType, ValueProperty: r.ValueProperty, Aggregation: catalog.Aggregation(r.Aggregation)}
		if err := json.Unmarshal(r.Dimensions, &card.Dimensions); err != nil {
			return nil, fmt.Errorf("decode meter %q dimensions: %w", r.MeterKey, err)
		}
		var terms ratecard.MeteredTerms
		if err := json.Unmarshal(r.MeteredTerms, &terms); err != nil {
			return nil, fmt.Errorf("meter %q price: %w", r.MeterKey, err)
		}
		card.Filter, card.Price = terms.Filter, terms.Pricing
		if r.Currency != nil {
			card.Currency = catalog.Currency(*r.Currency)
		}
		p.cards[r.EventType] = append(p.cards[r.EventType], pricedCard{
			ratingCard:     card,
			product:        r.ProductID,
			plan:           r.TierGroup != nil,
			rank:           r.TierRank,
			effectiveFrom:  r.EffectiveFrom,
			effectiveUntil: r.EffectiveUntil,
			createdAt:      r.CreatedAt,
		})
		if r.TierGroup != nil && !slices.Contains(plans, r.ProductID) {
			plans = append(plans, r.ProductID)
		}
	}
	if len(customers) > 0 {
		ovRows, err := q.ListCustomerPriceOverridesForRating(ctx, gen.ListCustomerPriceOverridesForRatingParams{
			MerchantID:  merchantID,
			EventTypes:  eventTypes,
			CustomerIds: customers,
			Since:       since,
			Until:       until,
			AsOf:        asOfPtr,
		})
		if err != nil {
			return nil, fmt.Errorf("load customer price overrides: %w", err)
		}
		for _, r := range ovRows {
			card := ratingCard{
				Version:                 r.ID,
				CustomerPriceOverrideID: billing.CustomerPriceOverrideID(r.ID),
				MeterKey:                r.MeterKey,
				EventType:               r.EventType,
				ValueProperty:           r.ValueProperty,
				Aggregation:             catalog.Aggregation(r.Aggregation),
			}
			if err := json.Unmarshal(r.Dimensions, &card.Dimensions); err != nil {
				return nil, fmt.Errorf("decode meter %q dimensions: %w", r.MeterKey, err)
			}
			if len(r.DimensionFilter) > 0 {
				var filter map[string][]string
				if err := json.Unmarshal(r.DimensionFilter, &filter); err != nil {
					return nil, fmt.Errorf("decode override %s dimension_filter: %w", r.ID, err)
				}
				if len(filter) > 0 {
					card.Filter = filter
				}
			}
			if err := json.Unmarshal(r.Pricing, &card.Price); err != nil {
				return nil, fmt.Errorf("decode override %s pricing: %w", r.ID, err)
			}
			if r.Currency != nil {
				card.Currency = catalog.Currency(*r.Currency)
			}
			p.overrides[r.EventType] = append(p.overrides[r.EventType], overrideCard{
				ratingCard:     card,
				customer:       r.CustomerID,
				effectiveFrom:  r.EffectiveFrom,
				effectiveUntil: r.EffectiveUntil,
				createdAt:      r.CreatedAt,
			})
		}
	}
	if len(plans) == 0 || len(customers) == 0 {
		return p, nil
	}
	windows, err := q.ListHeldProductWindows(ctx, gen.ListHeldProductWindowsParams{
		MerchantID:           merchantID,
		CustomerIds:          customers,
		ProductIds:           plans,
		Since:                since,
		Until:                until,
		SuspendDuringDunning: policy.SuspendDuringDunning,
		SuspendWhenHeld:      policy.SuspendWhenHeld,
	})
	if err != nil {
		return nil, fmt.Errorf("load held plans: %w", err)
	}
	for _, w := range windows {
		end := w.EndsAt
		if w.RevokedAt != nil && (end == nil || w.RevokedAt.Before(*end)) {
			end = w.RevokedAt
		}
		p.held[w.CustomerID] = append(p.held[w.CustomerID], heldWindow{product: w.ProductID, from: w.StartsAt, until: end})
	}
	return p, nil
}

// metersForEvent returns the sorted distinct meter keys with any catalog price
// or customer override for (customer, eventType).
func (p *usagePricing) metersForEvent(customer uuid.UUID, eventType string) []string {
	var meters []string
	for _, c := range p.cards[eventType] {
		if !slices.Contains(meters, c.MeterKey) {
			meters = append(meters, c.MeterKey)
		}
	}
	for _, ov := range p.overrides[eventType] {
		if ov.customer == customer && !slices.Contains(meters, ov.MeterKey) {
			meters = append(meters, ov.MeterKey)
		}
	}
	slices.Sort(meters)
	return meters
}

// catalogCardForMeter resolves the catalog metered price (plan-tier, else
// default) effective at at for (customer, eventType, meterKey).
// Returns (card, hasEffectivePlanOnly, ok).
func (p *usagePricing) catalogCardForMeter(customer uuid.UUID, eventType, meterKey string, at time.Time) (ratingCard, bool, bool) {
	var plan, fallback *pricedCard
	hasEffectivePlan := false
	cards := p.cards[eventType]
	for i := range cards {
		c := &cards[i]
		if c.MeterKey != meterKey || !c.effectiveAt(at) {
			continue
		}
		switch {
		case !c.plan:
			if fallback == nil || pricedCardNewer(c, fallback) {
				fallback = c
			}
		default:
			hasEffectivePlan = true
			if p.holds(customer, c.product, at) && (plan == nil || c.rank > plan.rank || (c.rank == plan.rank && pricedCardNewer(c, plan))) {
				plan = c
			}
		}
	}
	if plan != nil {
		return plan.ratingCard, false, true
	}
	if fallback != nil {
		return fallback.ratingCard, false, true
	}
	return ratingCard{}, hasEffectivePlan, false
}

func pricedCardNewer(a, b *pricedCard) bool {
	if a.effectiveFrom != nil && b.effectiveFrom != nil {
		if !a.effectiveFrom.Equal(*b.effectiveFrom) {
			return a.effectiveFrom.After(*b.effectiveFrom)
		}
	} else if a.effectiveFrom != nil && b.effectiveFrom == nil {
		return true
	} else if a.effectiveFrom == nil && b.effectiveFrom != nil {
		return false
	}
	if !a.createdAt.Equal(b.createdAt) {
		return a.createdAt.After(b.createdAt)
	}
	return compareUUID(a.Version, b.Version) > 0
}

// meterPrices are the catalog prices a customer's usage of eventType at at
// rates at, one per priced meter: the price of the highest-ranked plan it held
// then that prices the meter, else the meter's default. A meter only plans
// price refuses a customer that held none of them (usage_not_priced), as an
// event type no meter reads is refused; a meter no price prices costs
// nothing.
func (p *usagePricing) meterPrices(customer uuid.UUID, eventType string, at time.Time) ([]ratingCard, error) {
	var out []ratingCard
	for _, meterKey := range p.metersForEvent(customer, eventType) {
		card, planOnly, ok := p.catalogCardForMeter(customer, eventType, meterKey, at)
		if ok {
			out = append(out, card)
			continue
		}
		if planOnly {
			return nil, usageNotPriced("customer_id", "meter %q is priced only by plans the customer did not hold at %s", meterKey, at.UTC().Format(time.RFC3339))
		}
	}
	return out, nil
}

func (p *usagePricing) holds(customer, product uuid.UUID, at time.Time) bool {
	return slices.ContainsFunc(p.held[customer], func(w heldWindow) bool {
		return w.product == product && !at.Before(w.from) && (w.until == nil || at.Before(*w.until))
	})
}

// resolveForEvent selects the exact winning rate card per meter for one event
// at at in currency with strict precedence:
//  1. Most specific matching customer_price_overrides (len(filter) desc,
//     total value count asc, effective_from desc, created_at desc, id desc)
//  2. Highest-rank plan-tier metered price effective at at
//  3. Meter default metered price effective at at
func (p *usagePricing) resolveForEvent(customer uuid.UUID, eventType, cur string, at time.Time, ev catalogrules.Event) ([]ratingCard, error) {
	meters := p.metersForEvent(customer, eventType)
	if len(meters) == 0 {
		return nil, nil
	}
	var out []ratingCard
	anyPricedInOtherCurrency := false
	for _, meterKey := range meters {
		// 1. Most specific matching customer price override effective at at.
		var bestOverride *overrideCard
		overrideInOtherCurrency := false
		for i := range p.overrides[eventType] {
			ov := &p.overrides[eventType][i]
			if ov.customer != customer || ov.MeterKey != meterKey || !ov.effectiveAt(at) {
				continue
			}
			if !ov.meter().Admits(ov.Filter, ev) {
				continue
			}
			if !cardMatchesCurrency(ov.ratingCard, cur) {
				overrideInOtherCurrency = true
				continue
			}
			if bestOverride == nil || compareOverridePrecedence(*ov, *bestOverride) < 0 {
				bestOverride = ov
			}
		}
		if bestOverride != nil {
			out = append(out, bestOverride.ratingCard)
			continue
		}

		// 2 & 3. Plan-tier metered price, else meter default, effective at at.
		card, planOnly, ok := p.catalogCardForMeter(customer, eventType, meterKey, at)
		if ok {
			if cardMatchesCurrency(card, cur) {
				out = append(out, card)
			} else {
				anyPricedInOtherCurrency = true
			}
			continue
		}
		if overrideInOtherCurrency {
			anyPricedInOtherCurrency = true
			continue
		}
		if planOnly {
			return nil, usageNotPriced("customer_id", "meter %q is priced only by plans the customer did not hold at %s", meterKey, at.UTC().Format(time.RFC3339))
		}
	}
	if len(out) == 0 && anyPricedInOtherCurrency {
		return nil, usageNotPriced("currency", "no metered price prices %s usage of event type %q", cur, eventType)
	}
	return out, nil
}

// cardsFor are the price versions a customer's usage of eventType in currency
// at at may be stamped with (used by Gate views where event properties are not
// yet known). For each meter, matching customer overrides are returned first in
// descending specificity order; if no catch-all (unfiltered) override matches,
// the catalog fallback card (plan or default) follows.
func (p *usagePricing) cardsFor(customer uuid.UUID, eventType, cur string, at time.Time) ([]ratingCard, error) {
	meters := p.metersForEvent(customer, eventType)
	if len(meters) == 0 {
		return nil, nil
	}
	var priced []ratingCard
	anyPricedInOtherCurrency := false
	for _, meterKey := range meters {
		var meterOverrides []overrideCard
		overrideOtherCurrency := false
		hasCatchAllOverride := false
		for _, ov := range p.overrides[eventType] {
			if ov.customer != customer || ov.MeterKey != meterKey || !ov.effectiveAt(at) {
				continue
			}
			if !cardMatchesCurrency(ov.ratingCard, cur) {
				overrideOtherCurrency = true
				continue
			}
			meterOverrides = append(meterOverrides, ov)
			if len(ov.Filter) == 0 {
				hasCatchAllOverride = true
			}
		}
		slices.SortFunc(meterOverrides, compareOverridePrecedence)
		for _, ov := range meterOverrides {
			priced = append(priced, ov.ratingCard)
		}
		if hasCatchAllOverride {
			continue
		}
		card, planOnly, ok := p.catalogCardForMeter(customer, eventType, meterKey, at)
		if ok {
			if cardMatchesCurrency(card, cur) {
				priced = append(priced, card)
			} else {
				anyPricedInOtherCurrency = true
			}
			continue
		}
		if len(meterOverrides) > 0 {
			continue
		}
		if overrideOtherCurrency {
			anyPricedInOtherCurrency = true
			continue
		}
		if planOnly {
			return nil, usageNotPriced("customer_id", "meter %q is priced only by plans the customer did not hold at %s", meterKey, at.UTC().Format(time.RFC3339))
		}
	}
	if len(priced) == 0 && anyPricedInOtherCurrency {
		return nil, usageNotPriced("currency", "no metered price prices %s usage of event type %q", cur, eventType)
	}
	return priced, nil
}

// usageQuantities is what each card takes from an event. A card whose filter
// excludes the event, or which takes nothing from it, is left out; a matrix
// with no cell for the event's value refuses it.
func usageQuantities(cards []ratingCard, ev eventFields) ([]usageQuantity, error) {
	out := make([]usageQuantity, 0, len(cards))
	for _, card := range cards {
		meter := card.meter()
		if !meter.Admits(card.Filter, ev.Event) {
			continue
		}
		quantity, err := card.quantity(ev)
		if err != nil {
			return nil, err
		}
		if quantity == 0 {
			continue
		}
		cell := ""
		if m := card.matrix(); m != nil {
			values := make([]string, len(m.Dimensions))
			field, missingField := "", ""
			for i, dim := range m.Dimensions {
				v, f := ev.Text(meter.Property(dim))
				values[i] = v
				if i == 0 {
					field = f
				}
				if v == "" && missingField == "" {
					missingField = f
				}
			}
			if missingField != "" {
				field = missingField
			}
			matched, _, ok := catalog.MatchMatrixCell(m.Cells, values)
			if !ok {
				return nil, usageNotPriced(field, "meter %q has no price for %s %q", card.MeterKey, strings.Join(m.Dimensions, "|"), catalog.EncodeMatrixCellKey(values...))
			}
			cell = matched
		}
		out = append(out, usageQuantity{card: card, cell: cell, quantity: quantity, stated: ev.Amount})
	}
	return out, nil
}

func (c ratingCard) matrix() *ratecard.Matrix {
	if c.Price.PerUnit == nil {
		return nil
	}
	return c.Price.PerUnit.Matrix
}

// quantity is what a count or sum card's meter takes from an event.
func (c ratingCard) quantity(ev eventFields) (int64, error) {
	switch c.Aggregation {
	case catalog.AggregationCount, catalog.AggregationSum:
	default:
		return 0, fmt.Errorf("meter %q: aggregation %q cannot be priced", c.MeterKey, c.Aggregation)
	}
	return c.meter().Quantity(ev.Event)
}

// periodPrice is R(quantity): what a card charges one cell for a whole
// period's quantity, in micro-units. A volume tier's price falls when the
// total reaches a
// cheaper band.
func periodPrice(card ratingCard, cell string, quantity int64) (int64, error) {
	cm := catalogrules.Of(card.Price)
	if card.matrix() != nil {
		var ok bool
		if cm, ok = catalogrules.ForCell(card.Price, cell); !ok {
			return 0, fmt.Errorf("meter %q has no matrix cell %q", card.MeterKey, cell)
		}
	}
	return cm.Rate(quantity)
}

// marginalPrice is R(before + quantity) - R(before): negative where a
// volume tier's price fell.
func marginalPrice(card ratingCard, cell string, before, quantity int64) (int64, error) {
	if before < 0 || quantity < 0 || before > maxQuantity-quantity {
		return 0, fmt.Errorf("meter %q: period quantity out of range", card.MeterKey)
	}
	prior, err := periodPrice(card, cell, before)
	if err != nil {
		return 0, err
	}
	after, err := periodPrice(card, cell, before+quantity)
	if err != nil {
		return 0, err
	}
	return after - prior, nil
}

// maxQuantity bounds a period's quantity, which sums events of at most
// billing.MaxUsageValue each.
const maxQuantity = int64(^uint64(0) >> 1)

// price takes a dynamic card's amount from the event; catalog cards ignore
// that field and price the quantity marginally.
func (u usageQuantity) price(before int64) (int64, error) {
	if u.card.Price.Model == catalog.ModelDynamic {
		if before < 0 || u.quantity < 0 || before > maxQuantity-u.quantity {
			return 0, fmt.Errorf("meter %q: period quantity out of range", u.card.MeterKey)
		}
		if u.quantity == 0 || u.stated == nil {
			return 0, nil
		}
		return *u.stated, nil
	}
	return marginalPrice(u.card, u.cell, before, u.quantity)
}

// priceable refuses a quantity its card cannot price alone (a matrix
// without its cell); every model prices through price.
func (u usageQuantity) priceable() error {
	_, err := u.price(0)
	return err
}

// usagePeriodStart is the billing period an event dated occurred belongs
// to: the one usage invoices close, under the merchant's boundary and anchored
// on the customer's first activity.
func (s *Service) usagePeriodStart(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, currency string, occurred time.Time) (time.Time, error) {
	cfg, cur, err := s.usageBillingConfig(ctx, currency)
	if err != nil {
		return time.Time{}, err
	}
	if cur != nil {
		row, err := s.ensureUsageBillingAccount(ctx, q, customerID, currency, cfg)
		if err != nil {
			return time.Time{}, err
		}
		start, _, err := usageScheduleOf(ctx, q, row, cfg).period(occurred)
		return start, err
	}
	boundary, err := s.billingPeriodBoundary(ctx)
	if err != nil && !errors.Is(err, merchantconfig.ErrNoSettings) {
		return time.Time{}, err
	}
	var anchor time.Time
	if boundary == BillingBoundaryAnniversary {
		if anchor, err = q.GetCustomerPeriodAnchor(ctx, gen.GetCustomerPeriodAnchorParams{MerchantID: merchantID, CustomerID: customerID, Currency: currency}); err != nil {
			return time.Time{}, fmt.Errorf("customer period anchor: %w", err)
		}
	}
	return CurrentBillingPeriodStart(occurred, anchor, boundary)
}
