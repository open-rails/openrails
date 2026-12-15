package ledger

import (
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
// pins it. Version names the active interval of immutable price terms.
type ratingCard struct {
	Version       uuid.UUID           `json:"-"`
	Currency      catalog.Currency    `json:"currency,omitempty"`
	PriceID       billing.PriceID     `json:"price_id,omitzero"`
	MeterKey      string              `json:"meter_key"`
	EventType     string              `json:"event_type,omitempty"`
	ValueProperty string              `json:"value_property"`
	Aggregation   catalog.Aggregation `json:"aggregation"`
	Dimensions    map[string]string   `json:"dimensions,omitempty"`
	Filter        map[string][]string `json:"filter,omitempty"`
	Price         ratecard.RatePrice  `json:"price"`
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
// the usage of every other customer.
type pricedCard struct {
	ratingCard
	product uuid.UUID
	plan    bool
	rank    int32
}

// heldWindow is when a customer held a product: from, until its end (nil:
// still held).
type heldWindow struct {
	product uuid.UUID
	from    time.Time
	until   *time.Time
}

// usagePricing is the live metered prices of some event types, in meter
// order, and when the customers rated held the plans among them.
type usagePricing struct {
	cards map[string][]pricedCard
	held  map[uuid.UUID][]heldWindow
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

// loadUsagePricing reads the live metered prices of eventTypes and, when a
// plan prices one of their meters, the customers' windows of those plans
// that overlap [since, until]: two statements however many items rate.
func loadUsagePricing(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, eventTypes []string, customers []uuid.UUID, since, until time.Time, policy allowances.AccessPolicy) (*usagePricing, error) {
	p := &usagePricing{cards: map[string][]pricedCard{}, held: map[uuid.UUID][]heldWindow{}}
	if len(eventTypes) == 0 {
		return p, nil
	}
	rows, err := q.ListUsageRatingCards(ctx, gen.ListUsageRatingCardsParams{MerchantID: merchantID, EventTypes: eventTypes})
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
		p.cards[r.EventType] = append(p.cards[r.EventType], pricedCard{ratingCard: card, product: r.ProductID, plan: r.TierGroup != nil, rank: r.TierRank})
		if r.TierGroup != nil && !slices.Contains(plans, r.ProductID) {
			plans = append(plans, r.ProductID)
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

// meterPrices are the prices a customer's usage of eventType at at rates
// at, one per priced meter: the price of the highest-ranked plan it held
// then that prices the meter, else the meter's default. A meter only plans
// price refuses a customer that held none of them (usage_not_priced), as an
// event type no meter reads is refused; a meter no price prices costs
// nothing.
func (p *usagePricing) meterPrices(customer uuid.UUID, eventType string, at time.Time) ([]ratingCard, error) {
	var out []ratingCard
	cards := p.cards[eventType]
	for i := 0; i < len(cards); {
		var plan, fallback *pricedCard
		j := i
		for ; j < len(cards) && cards[j].MeterKey == cards[i].MeterKey; j++ {
			c := &cards[j]
			switch {
			case !c.plan:
				if fallback == nil {
					fallback = c
				}
			case (plan == nil || c.rank > plan.rank) && p.holds(customer, c.product, at):
				plan = c
			}
		}
		if plan == nil {
			plan = fallback
		}
		if plan == nil {
			return nil, usageNotPriced("customer_id", "meter %q is priced only by plans the customer did not hold at %s", cards[i].MeterKey, at.UTC().Format(time.RFC3339))
		}
		out = append(out, plan.ratingCard)
		i = j
	}
	return out, nil
}

func (p *usagePricing) holds(customer, product uuid.UUID, at time.Time) bool {
	return slices.ContainsFunc(p.held[customer], func(w heldWindow) bool {
		return w.product == product && !at.Before(w.from) && (w.until == nil || at.Before(*w.until))
	})
}

// cardsFor are the price versions a customer's usage of eventType in
// currency at at is stamped with: its meters' prices (meterPrices) in that
// currency. A price in another currency does not price the usage, and one
// naming no currency is money: it never prices a merchant's unit. Usage
// whose meters' prices are all in other currencies is not priced at all.
func (p *usagePricing) cardsFor(customer uuid.UUID, eventType, currency string, at time.Time) ([]ratingCard, error) {
	chosen, err := p.meterPrices(customer, eventType, at)
	if err != nil {
		return nil, err
	}
	priced := chosen[:0:0]
	for _, card := range chosen {
		if c := strings.ToUpper(strings.TrimSpace(string(card.Currency))); c == currency || c == "" && !IsMerchantUnit(currency) {
			priced = append(priced, card)
		}
	}
	if len(chosen) > 0 && len(priced) == 0 {
		return nil, usageNotPriced("currency", "no metered price prices %s usage of event type %q", currency, eventType)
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
