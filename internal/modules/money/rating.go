package money

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/catalogrules"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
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
// pins it. Version is the price row: its terms are immutable, so posting
// prices usage with them.
type ratingCard struct {
	Version     uuid.UUID           `json:"-"`
	Currency    catalog.Currency    `json:"currency,omitempty"`
	PriceID     billing.PriceID     `json:"price_id,omitzero"`
	MeterKey    string              `json:"meter_key"`
	EventType   string              `json:"event_type,omitempty"`
	ValueKey    string              `json:"value_property"`
	Aggregation catalog.Aggregation `json:"aggregation"`
	GroupBy     map[string]string   `json:"group_by,omitempty"`
	Filter      map[string][]string `json:"filter,omitempty"`
	Included    int64               `json:"included,omitempty"`
	Price       catalog.RatePrice   `json:"price"`
}

// usageQuantity is what one meter takes from one event.
type usageQuantity struct {
	card     ratingCard
	cell     string
	quantity int64
	stated   *int64
}

// eventFields are the parts of an event a meter reads.
type eventFields struct {
	Dimensions map[string]int64
	Metadata   map[string]any
	Amount     *int64
}

// usageCards reads the rate cards that price eventType in currency. A card in
// another currency does not price the event, and a card naming no currency is
// money: it never prices a merchant's unit. An event type whose cards are all
// in other currencies is not priced at all.
func usageCards(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, eventType, currency string) ([]ratingCard, error) {
	rows, err := q.ListUsageRatingCards(ctx, gen.ListUsageRatingCardsParams{MerchantID: merchantID, EventType: eventType})
	if err != nil {
		return nil, fmt.Errorf("load rate cards: %w", err)
	}
	cards := make([]ratingCard, 0, len(rows))
	for _, r := range rows {
		card := ratingCard{Version: r.PriceVersion, PriceID: billing.PriceID(r.PriceID), MeterKey: r.MeterKey, EventType: eventType, ValueKey: propertyKey(r.ValueProperty), Aggregation: catalog.Aggregation(r.Aggregation)}
		if err := json.Unmarshal(r.GroupBy, &card.GroupBy); err != nil {
			return nil, fmt.Errorf("decode meter %q group_by: %w", r.MeterKey, err)
		}
		var terms catalog.MeteredTerms
		if err := json.Unmarshal(r.MeteredTerms, &terms); err != nil {
			return nil, fmt.Errorf("meter %q price: %w", r.MeterKey, err)
		}
		card.Filter, card.Included, card.Price = terms.Filter, terms.Included, terms.Pricing
		if r.Currency != nil {
			card.Currency = catalog.Currency(*r.Currency)
		}
		cards = append(cards, card)
	}
	priced := cards[:0:0]
	for _, card := range cards {
		if c := strings.ToUpper(strings.TrimSpace(string(card.Currency))); c == currency || c == "" && !IsMerchantUnit(currency) {
			priced = append(priced, card)
		}
	}
	if len(cards) > 0 && len(priced) == 0 {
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
		if !card.admits(ev) {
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
			property := card.property(m.Dimension)
			value, param := eventValue(ev, property)
			if _, ok := m.Cells[value]; !ok {
				return nil, usageNotPriced(param, "meter %q has no price for %s %q", card.MeterKey, m.Dimension, value)
			}
			cell = value
		}
		out = append(out, usageQuantity{card: card, cell: cell, quantity: quantity, stated: ev.Amount})
	}
	return out, nil
}

func (c ratingCard) matrix() *catalog.Matrix {
	if c.Price.PerUnit == nil {
		return nil
	}
	return c.Price.PerUnit.Matrix
}

// property is the event field a dimension of the meter reads.
func (c ratingCard) property(dimension string) string {
	if p := propertyKey(c.GroupBy[dimension]); p != "" {
		return p
	}
	return dimension
}

func (c ratingCard) admits(ev eventFields) bool {
	for dimension, allowed := range c.Filter {
		value, _ := eventValue(ev, c.property(dimension))
		ok := false
		for _, a := range allowed {
			if a == value {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

// quantity is 1 for a count meter and the value property for a sum meter,
// read from the dimensions, then the metadata.
func (c ratingCard) quantity(ev eventFields) (int64, error) {
	switch c.Aggregation {
	case catalog.AggregationCount:
		return 1, nil
	case catalog.AggregationSum:
	default:
		return 0, fmt.Errorf("meter %q: aggregation %q cannot be priced", c.MeterKey, c.Aggregation)
	}
	key := c.ValueKey
	if key == "" {
		key = c.MeterKey
	}
	if v, ok := ev.Dimensions[key]; ok {
		if v < 0 {
			return 0, apperr.Invalidf("dimensions.%s must not be negative", key).WithParam("dimensions." + key)
		}
		return v, nil
	}
	raw, ok := ev.Metadata[key]
	if !ok || raw == nil {
		return 0, nil
	}
	v, ok := integerOf(raw)
	if !ok || v < 0 {
		return 0, apperr.Invalidf("metadata.%s must be a nonnegative integer", key).WithParam("metadata." + key)
	}
	return v, nil
}

func integerOf(raw any) (int64, bool) {
	switch v := raw.(type) {
	case json.Number:
		n, err := v.Int64()
		return n, err == nil
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		return n, err == nil
	}
	// A decoded JSON number: its text, as the request spelled it.
	text, err := json.Marshal(raw)
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseInt(string(text), 10, 64)
	return n, err == nil
}

// eventValue is the text of an event field, from the metadata, then the
// dimensions, and the request parameter it came from.
func eventValue(ev eventFields, property string) (string, string) {
	if raw, ok := ev.Metadata[property]; ok && raw != nil {
		var s string
		switch v := raw.(type) {
		case string:
			s = v
		case json.Number:
			s = v.String()
		default:
			b, _ := json.Marshal(v)
			s = string(b)
		}
		if s != "" {
			return s, "metadata." + property
		}
	}
	if v, ok := ev.Dimensions[property]; ok {
		return strconv.FormatInt(v, 10), "dimensions." + property
	}
	return "", "metadata." + property
}

// periodPrice is R(quantity): what a card charges one cell for a whole
// period's quantity. An allowance's included units are in the price's units
// (divide_by units for per_unit) and are taken before the price applies. A
// volume tier's price falls when the total reaches a cheaper band.
func periodPrice(card ratingCard, cell string, quantity int64) (int64, error) {
	cm := catalogrules.Of(card.Price)
	if card.matrix() != nil {
		var ok bool
		if cm, ok = catalogrules.ForCell(card.Price, cell); !ok {
			return 0, fmt.Errorf("meter %q has no matrix cell %q", card.MeterKey, cell)
		}
	}
	if card.Included > 0 {
		included := big.NewInt(card.Included)
		if cm.Kind == catalog.ModelPerUnit && cm.DivideBy > 1 {
			included.Mul(included, big.NewInt(cm.DivideBy))
		}
		billable := new(big.Int).Sub(big.NewInt(quantity), included)
		if billable.Sign() <= 0 {
			return 0, nil
		}
		quantity = billable.Int64()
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
func (s *MoneyService) usagePeriodStart(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, currency string, occurred time.Time) (time.Time, error) {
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

func propertyKey(property string) string {
	property = strings.TrimSpace(property)
	property = strings.TrimPrefix(property, "$.")
	property = strings.TrimPrefix(property, "dimensions.")
	property = strings.TrimPrefix(property, "metadata.")
	return property
}
