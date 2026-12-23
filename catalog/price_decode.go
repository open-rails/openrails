package catalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"

	"github.com/open-rails/openrails/internal/catalogrules/syntax"
)

// UnmarshalJSON reads a price as a document writes it: every amount written
// with its currency ("9.99 USD"), the price's currency when it names none,
// and readable durations. The declaration holds native units.
func (p *ApplyPrice) UnmarshalJSON(raw []byte) error {
	type price ApplyPrice
	var decoded struct {
		price
		Schedule json.RawMessage `json:"schedule"`
		Fixed    json.RawMessage `json:"fixed"`
		Metered  json.RawMessage `json:"metered"`
		Meter    json.RawMessage `json:"meter"`
		Filter   json.RawMessage `json:"filter"`
		Pricing  json.RawMessage `json:"pricing"`
		Model    json.RawMessage `json:"model"`
		PerUnit  json.RawMessage `json:"per_unit"`
		Tiered   json.RawMessage `json:"tiered"`
		Package  json.RawMessage `json:"package"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&decoded); err != nil {
		return err
	}
	flatMetered := map[string]json.RawMessage{}
	for name, field := range map[string]json.RawMessage{
		"meter":    decoded.Meter,
		"filter":   decoded.Filter,
		"pricing":  decoded.Pricing,
		"model":    decoded.Model,
		"per_unit": decoded.PerUnit,
		"tiered":   decoded.Tiered,
		"package":  decoded.Package,
	} {
		if len(field) > 0 {
			flatMetered[name] = field
		}
	}
	if len(decoded.Schedule) > 0 {
		if !present(decoded.Schedule) {
			return fmt.Errorf("schedule must be a nonempty list")
		}
		if len(decoded.Metered) > 0 || len(decoded.Fixed) > 0 || len(flatMetered) > 0 {
			return fmt.Errorf("schedule cannot be combined with singleton price fields")
		}
		if err := json.Unmarshal(decoded.Schedule, &decoded.price.Schedule); err != nil {
			return err
		}
	}
	if len(decoded.Metered) > 0 && len(flatMetered) > 0 {
		return fmt.Errorf("metered cannot be combined with top-level metered fields (meter, filter, pricing, model, per_unit, tiered, package)")
	}
	if len(flatMetered) > 0 {
		if decoded.price.Kind == PriceFixed {
			return fmt.Errorf("fixed price cannot have metered terms")
		}
		flatRaw, err := json.Marshal(flatMetered)
		if err != nil {
			return fmt.Errorf("metered: %w", err)
		}
		metered, err := decodeMetered(flatRaw, &decoded.Currency)
		if err != nil {
			return fmt.Errorf("metered: %w", err)
		}
		decoded.price.Metered = metered
	} else if present(decoded.Metered) {
		metered, err := decodeMetered(decoded.Metered, &decoded.Currency)
		if err != nil {
			return fmt.Errorf("metered: %w", err)
		}
		decoded.price.Metered = metered
	}
	if !present(decoded.Fixed) {
		*p = ApplyPrice(decoded.price)
		return nil
	}
	var fixed struct {
		ApplyFixedPrice
		UnitAmount      json.RawMessage               `json:"unit_amount"`
		Amount          json.RawMessage               `json:"amount"`
		CustomerAmount  Field[customerAmountDocument] `json:"customer_amount,omitzero"`
		AccessDuration  Field[string]                 `json:"access_duration,omitzero"`
		BillingInterval Field[string]                 `json:"billing_interval,omitzero"`
	}
	decoder = json.NewDecoder(bytes.NewReader(decoded.Fixed))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&fixed); err != nil {
		return err
	}
	if len(fixed.UnitAmount) > 0 {
		hint := Field[Currency]{}
		if decoded.Currency.Set {
			hint = decoded.Currency
		}
		return refuseUnitAmount("fixed: ", "fixed price", fixed.UnitAmount, hint)
	}
	if present(fixed.Amount) {
		amount, err := readWritten("amount", "price", fixed.Amount, &decoded.Currency)
		if err != nil {
			return fmt.Errorf("fixed: %w", err)
		}
		fixed.ApplyFixedPrice.UnitAmount = Value(amount)
	}
	if fixed.CustomerAmount.Set {
		if fixed.CustomerAmount.Null {
			fixed.ApplyFixedPrice.CustomerAmount = Null[CustomerAmount]()
		} else {
			bounds, err := fixed.CustomerAmount.Value.native(&decoded.Currency)
			if err != nil {
				return fmt.Errorf("fixed: %w", err)
			}
			fixed.ApplyFixedPrice.CustomerAmount = Value(bounds)
		}
	}
	if fixed.BillingInterval.Set {
		if fixed.BillingIntervalHours.Set || fixed.BillingIntervalMonths.Set {
			return fmt.Errorf("billing_interval cannot be combined with billing_interval_hours or billing_interval_months")
		}
		fixed.BillingIntervalHours = Null[int]()
		if !fixed.BillingInterval.Null {
			hours, months, err := syntax.ParseBillingInterval(fixed.BillingInterval.Value)
			if err != nil {
				return err
			}
			if months > 0 {
				fixed.BillingIntervalMonths = Value(months)
			} else {
				fixed.BillingIntervalHours = Value(hours)
			}
		}
	}
	if fixed.AccessDuration.Set {
		if fixed.AccessDurationHours.Set {
			return fmt.Errorf("access_duration and access_duration_hours cannot both be set")
		}
		hours, err := parseAccessDuration(fixed.AccessDuration)
		if err != nil {
			return err
		}
		fixed.AccessDurationHours = hours
		if fixed.BillingIntervalMonths.Set && !fixed.BillingIntervalMonths.Null && hours.Null {
			return fmt.Errorf("a calendar price cannot grant access forever; omit access_duration to follow its billing period")
		}
	}
	decoded.ApplyFixedPrice = &fixed.ApplyFixedPrice
	*p = ApplyPrice(decoded.price)
	return nil
}

// MarshalJSON writes the price as a document does: every amount written with
// its currency.
func (p ApplyPrice) MarshalJSON() ([]byte, error) {
	type price ApplyPrice
	out := struct {
		price
		Fixed   any             `json:"fixed,omitempty"`
		Metered json.RawMessage `json:"metered,omitempty"`
	}{price: price(p)}
	if p.Metered != nil {
		metered, err := encodeMetered(*p.Metered, p.Currency.Value)
		if err != nil {
			return nil, fmt.Errorf("metered: %w", err)
		}
		out.Metered = metered
	}
	if f := p.ApplyFixedPrice; f != nil {
		fixed := struct {
			ApplyFixedPrice
			UnitAmount     Field[Decimal]     `json:"unit_amount,omitzero"`
			Amount         string             `json:"amount,omitempty"`
			CustomerAmount *map[string]string `json:"customer_amount,omitempty"`
		}{ApplyFixedPrice: *f}
		if f.UnitAmount.Set && !f.UnitAmount.Null {
			amount, err := written(f.UnitAmount.Value, p.Currency.Value)
			if err != nil {
				return nil, fmt.Errorf("fixed: %w", err)
			}
			fixed.Amount = amount
		}
		if f.CustomerAmount.Set && !f.CustomerAmount.Null {
			bounds, err := writtenCustomerAmount(f.CustomerAmount.Value, p.Currency.Value)
			if err != nil {
				return nil, fmt.Errorf("fixed: %w", err)
			}
			fixed.CustomerAmount = &bounds
		}
		out.Fixed = fixed
		if fixed.Amount != "" {
			out.price.Currency = Field[Currency]{}
		}
	}
	return json.Marshal(out)
}

func present(raw json.RawMessage) bool {
	return len(raw) > 0 && !bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func (w *MeteredPriceInterval) UnmarshalJSON(raw []byte) error {
	type interval MeteredPriceInterval
	var decoded struct {
		interval
		Metered json.RawMessage `json:"metered"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&decoded); err != nil {
		return err
	}
	if present(decoded.Metered) {
		metered, err := decodeMetered(decoded.Metered, &decoded.Currency)
		if err != nil {
			return err
		}
		decoded.interval.Metered = metered
	}
	*w = MeteredPriceInterval(decoded.interval)
	return nil
}

func (w MeteredPriceInterval) MarshalJSON() ([]byte, error) {
	type interval MeteredPriceInterval
	out := struct {
		interval
		Metered json.RawMessage `json:"metered"`
	}{interval: interval(w)}
	for _, b := range []*Field[time.Time]{&out.EffectiveFrom, &out.EffectiveUntil} {
		if b.Set && !b.Null {
			b.Value = b.Value.UTC()
		}
	}
	if w.Metered != nil {
		raw, err := encodeMetered(*w.Metered, w.Currency.Value)
		if err != nil {
			return nil, err
		}
		out.Metered = raw
	}
	return json.Marshal(out)
}
