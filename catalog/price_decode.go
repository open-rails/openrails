package catalog

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/open-rails/openrails/internal/catalogrules/syntax"
)

// UnmarshalJSON accepts readable money and duration aliases and normalizes
// them before validation and hashing. The serialized form carries native units.
func (p *ApplyPrice) UnmarshalJSON(raw []byte) error {
	type price ApplyPrice
	var decoded struct {
		price
		Fixed json.RawMessage `json:"fixed"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&decoded); err != nil {
		return err
	}
	if len(decoded.Fixed) == 0 || bytes.Equal(decoded.Fixed, []byte("null")) {
		*p = ApplyPrice(decoded.price)
		return nil
	}
	var fixed struct {
		ApplyFixedPrice
		Amount          Field[string] `json:"amount,omitzero"`
		AccessDuration  Field[string] `json:"access_duration,omitzero"`
		BillingInterval Field[string] `json:"billing_interval,omitzero"`
		TrialDuration   Field[string] `json:"trial_duration,omitzero"`
	}
	decoder = json.NewDecoder(bytes.NewReader(decoded.Fixed))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&fixed); err != nil {
		return err
	}
	if fixed.Amount.Set {
		if fixed.Amount.Null {
			return fmt.Errorf("amount cannot be null")
		}
		if fixed.UnitAmount.Set || decoded.Currency.Set {
			return fmt.Errorf("amount cannot be combined with unit_amount or currency")
		}
		amount, currency, err := parseAmount(fixed.Amount.Value)
		if err != nil {
			return fmt.Errorf("amount: %w", err)
		}
		fixed.UnitAmount = Value(amount)
		decoded.Currency = Value(currency)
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
	for _, field := range []struct {
		name  string
		text  Field[string]
		hours *Field[int]
	}{
		{"trial_duration", fixed.TrialDuration, &fixed.TrialDurationHours},
	} {
		if !field.text.Set {
			continue
		}
		if field.hours.Set {
			return fmt.Errorf("%s and %s_hours cannot both be set", field.name, field.name)
		}
		if field.text.Null {
			*field.hours = Null[int]()
			continue
		}
		hours, err := syntax.ParseDurationHours(field.text.Value)
		if err != nil {
			return fmt.Errorf("%s: %w", field.name, err)
		}
		*field.hours = Value(hours)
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
