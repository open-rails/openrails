package catalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/currency"
)

// ApplyProviderPrice declares a price a provider owns and runs, linked to its
// product for entitlements. OpenRails reads its terms and never writes it:
// NMI plans and Stripe prices are read at apply, and CCBill, which has no
// read API, declares its amount and billing interval. An NMI plan may declare
// them too: they stand in, unconfirmed, while NMI does not answer, and NMI's
// own terms win once it does. AccessDurationHours and
// OneOff default to the verified service-period end and recurring. Explicit
// null access is indefinite, while explicit hours override the native boundary. A declaration states
// the provider price whole: omitted Archived is false.
type ApplyProviderPrice struct {
	// PSP is the merchant's PSP key that owns the price.
	PSP string `json:"psp"`
	// PlanID is an NMI recurring plan.
	PlanID string `json:"plan_id,omitempty"`
	// PriceID is a Stripe price.
	PriceID string `json:"price_id,omitempty"`
	// FlexID and RecurringBillingOptionID are a CCBill FlexForm and its
	// recurring billing option.
	FlexID                   string `json:"flex_id,omitempty"`
	RecurringBillingOptionID string `json:"recurring_billing_option_id,omitempty"`
	// Currency prices an NMI plan, whose amount names none; USD when omitted.
	Currency             Currency   `json:"currency,omitempty"`
	UnitAmount           *Decimal   `json:"unit_amount,omitempty"`
	BillingIntervalHours *int       `json:"billing_interval_hours,omitempty"`
	AccessDurationHours  Field[int] `json:"access_duration_hours,omitzero"`
	// OneOff is a provider price that does not renew: its billing interval is
	// the access it sells.
	OneOff   bool        `json:"one_off,omitempty"`
	Archived Field[bool] `json:"archived,omitzero"`
}

// References are the provider identifiers the declaration names.
func (p ApplyProviderPrice) References() map[string]string {
	out := map[string]string{}
	for key, value := range map[string]string{"plan_id": p.PlanID, "price_id": p.PriceID, "flex_id": p.FlexID, "recurring_billing_option_id": p.RecurringBillingOptionID} {
		if value != "" {
			out[key] = value
		}
	}
	return out
}

// DeclaresTerms reports a declaration that states its own money terms.
func (p ApplyProviderPrice) DeclaresTerms() bool {
	return p.UnitAmount != nil || p.BillingIntervalHours != nil
}

type providerPriceNMI struct {
	PlanID string `json:"plan_id,omitempty"`
}

type providerPriceStripe struct {
	PriceID string `json:"price_id,omitempty"`
}

type providerPriceCCBill struct {
	FlexID                   string `json:"flex_id,omitempty"`
	RecurringBillingOptionID string `json:"recurring_billing_option_id,omitempty"`
}

// UnmarshalJSON reads a provider price as a document writes it: declared
// terms' amount written with its currency, readable durations, and optional
// per-rail reference blocks (nmi, stripe, ccbill).
func (p *ApplyProviderPrice) UnmarshalJSON(raw []byte) error {
	type provider ApplyProviderPrice
	var decoded struct {
		provider
		UnitAmount      json.RawMessage            `json:"unit_amount"`
		Amount          json.RawMessage            `json:"amount"`
		AccessDuration  Field[string]              `json:"access_duration,omitempty"`
		BillingInterval *string                    `json:"billing_interval,omitempty"`
		NMI             Field[providerPriceNMI]    `json:"nmi,omitzero"`
		Stripe          Field[providerPriceStripe] `json:"stripe,omitzero"`
		CCBill          Field[providerPriceCCBill] `json:"ccbill,omitzero"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&decoded); err != nil {
		return err
	}
	blocks := 0
	for _, block := range []struct {
		name string
		set  bool
		null bool
	}{
		{"nmi", decoded.NMI.Set, decoded.NMI.Null},
		{"stripe", decoded.Stripe.Set, decoded.Stripe.Null},
		{"ccbill", decoded.CCBill.Set, decoded.CCBill.Null},
	} {
		if !block.set {
			continue
		}
		if block.null {
			return fmt.Errorf("%s block cannot be null", block.name)
		}
		blocks++
	}
	if blocks > 1 {
		return fmt.Errorf("provider price can declare at most one rail block (nmi, stripe, or ccbill)")
	}
	if blocks == 1 {
		if decoded.PlanID != "" || decoded.PriceID != "" || decoded.FlexID != "" || decoded.RecurringBillingOptionID != "" {
			return fmt.Errorf("rail block cannot be combined with top-level provider reference fields")
		}
		switch {
		case decoded.NMI.Set:
			if strings.TrimSpace(decoded.NMI.Value.PlanID) == "" {
				return fmt.Errorf("nmi block requires plan_id")
			}
			decoded.PlanID = decoded.NMI.Value.PlanID
		case decoded.Stripe.Set:
			if strings.TrimSpace(decoded.Stripe.Value.PriceID) == "" {
				return fmt.Errorf("stripe block requires price_id")
			}
			decoded.PriceID = decoded.Stripe.Value.PriceID
		case decoded.CCBill.Set:
			if strings.TrimSpace(decoded.CCBill.Value.FlexID) == "" && strings.TrimSpace(decoded.CCBill.Value.RecurringBillingOptionID) == "" {
				return fmt.Errorf("ccbill block requires flex_id or recurring_billing_option_id")
			}
			decoded.FlexID = decoded.CCBill.Value.FlexID
			decoded.RecurringBillingOptionID = decoded.CCBill.Value.RecurringBillingOptionID
		}
	}
	in := Field[Currency]{}
	if decoded.Currency != "" {
		in = Value(decoded.Currency)
	}
	if len(decoded.UnitAmount) > 0 {
		return refuseUnitAmount("", "provider price", decoded.UnitAmount, in)
	}
	if present(decoded.Amount) {
		amount, err := readWritten("amount", "price", decoded.Amount, &in)
		if err != nil {
			return err
		}
		decoded.provider.UnitAmount, decoded.Currency = &amount, in.Value
	}
	if decoded.BillingInterval != nil {
		if decoded.BillingIntervalHours != nil {
			return fmt.Errorf("billing_interval and billing_interval_hours cannot both be set")
		}
		hours, err := syntax.ParseDurationHours(*decoded.BillingInterval)
		if err != nil {
			return fmt.Errorf("billing_interval: %w", err)
		}
		decoded.BillingIntervalHours = &hours
	}
	if decoded.AccessDuration.Set {
		if decoded.AccessDurationHours.Set {
			return fmt.Errorf("access_duration and access_duration_hours cannot both be set")
		}
		hours, err := parseAccessDuration(decoded.AccessDuration)
		if err != nil {
			return err
		}
		decoded.AccessDurationHours = hours
	}
	*p = ApplyProviderPrice(decoded.provider)
	return nil
}

// MarshalJSON writes the provider price as a document does: its declared
// terms' amount written with its currency.
func (p ApplyProviderPrice) MarshalJSON() ([]byte, error) {
	type provider ApplyProviderPrice
	out := struct {
		provider
		UnitAmount *Decimal `json:"unit_amount,omitempty"`
		Amount     string   `json:"amount,omitempty"`
	}{provider: provider(p)}
	if p.UnitAmount != nil {
		cur := p.Currency
		if cur == "" {
			cur = "USD"
		}
		amount, err := written(*p.UnitAmount, cur)
		if err != nil {
			return nil, err
		}
		out.Amount, out.provider.Currency = amount, ""
	}
	return json.Marshal(out)
}

// Validate checks the declaration's syntax; which references and terms its
// PSP's rail takes is checked against the merchant's PSPs at apply.
func (p ApplyProviderPrice) Validate() error {
	if strings.TrimSpace(p.PSP) == "" || strings.TrimSpace(p.PSP) != p.PSP {
		return fmt.Errorf("psp must name the PSP that owns the price")
	}
	refs := p.References()
	for key, value := range refs {
		if strings.TrimSpace(value) != value || len(value) > 255 {
			return fmt.Errorf("%s must be the provider's identifier", key)
		}
	}
	switch {
	case p.PlanID != "" && len(refs) == 1, p.PriceID != "" && len(refs) == 1:
	case p.PlanID == "" && p.PriceID == "" && len(refs) > 0:
	default:
		return fmt.Errorf("name the provider's object: plan_id (NMI), price_id (Stripe), or flex_id and recurring_billing_option_id (CCBill)")
	}
	if p.Currency != "" {
		if _, err := currency.ForPrice(string(p.Currency)); err != nil {
			return err
		}
	}
	if (p.UnitAmount != nil) != (p.BillingIntervalHours != nil) || p.UnitAmount != nil && p.Currency == "" {
		return fmt.Errorf("declared terms take amount and billing_interval together")
	}
	if p.UnitAmount != nil {
		if !p.UnitAmount.Valid() {
			return fmt.Errorf("invalid unit_amount %q", *p.UnitAmount)
		}
		if p.UnitAmount.Sign() < 0 {
			return fmt.Errorf("money cannot be negative")
		}
	}
	if hours := p.BillingIntervalHours; hours != nil && (*hours <= 0 || *hours > syntax.MaxDurationHours) {
		return fmt.Errorf("duration must be between 1 and %d hours", syntax.MaxDurationHours)
	}
	if p.AccessDurationHours.Set && !p.AccessDurationHours.Null && (p.AccessDurationHours.Value <= 0 || p.AccessDurationHours.Value > syntax.MaxDurationHours) {
		return fmt.Errorf("access duration must be positive supported hours, or %s", AccessForever)
	}
	if p.AccessDurationHours.Set && p.AccessDurationHours.Null && !p.OneOff {
		return fmt.Errorf("access_duration %s is for a one-off price; a recurring price's access follows its billing", AccessForever)
	}
	return nil
}
