package billing

import (
	"time"

	"github.com/open-rails/openrails/catalog"
)

// CustomerPriceOverride is an immutable bi-temporal per-customer negotiated
// rate override for one usage meter. Valid time is [EffectiveFrom, EffectiveUntil)
// (EffectiveUntil null means open-ended); transaction time is
// [CreatedAt, SupersededAt) (SupersededAt null means currently active).
type CustomerPriceOverride struct {
	ID              CustomerPriceOverrideID  `json:"id"`
	CustomerID      CustomerID               `json:"customer_id"`
	MeterKey        string                   `json:"meter_key"`
	Currency        catalog.Currency         `json:"currency,omitempty"`
	DimensionFilter map[string][]string      `json:"dimension_filter"`
	Pricing         catalog.RatePrice        `json:"pricing"`
	EffectiveFrom   time.Time                `json:"effective_from"`
	EffectiveUntil  *time.Time               `json:"effective_until"`
	SupersededAt    *time.Time               `json:"superseded_at"`
	SupersededBy    *CustomerPriceOverrideID `json:"superseded_by"`
	Reason          *string                  `json:"reason"`
	CreatedAt       time.Time                `json:"created_at"`
	UpdatedAt       time.Time                `json:"updated_at"`
}

// CreateCustomerPriceOverrideParams creates a new bi-temporal per-customer
// negotiated rate override on MeterKey. Currency is required unless Pricing is
// dynamic. DimensionFilter optionally scopes the override to events matching
// every declared dimension predicate.
type CreateCustomerPriceOverrideParams struct {
	MeterKey        string              `json:"meter_key"`
	Currency        catalog.Currency    `json:"currency,omitempty"`
	DimensionFilter map[string][]string `json:"dimension_filter,omitempty"`
	Pricing         catalog.RatePrice   `json:"pricing"`
	EffectiveFrom   time.Time           `json:"effective_from"`
	EffectiveUntil  *time.Time          `json:"effective_until,omitempty"`
	Reason          *string             `json:"reason,omitempty"`
}

// SupersedeCustomerPriceOverrideParams retires an active customer price
// override (stamping superseded_at) and optionally atomically creates a
// replacement override linked via superseded_by.
type SupersedeCustomerPriceOverrideParams struct {
	Replacement *CreateCustomerPriceOverrideParams `json:"replacement,omitempty"`
	Reason      *string                            `json:"reason,omitempty"`
}

// CustomerPriceOverrideListParams filters ListPriceOverrides. By default only
// active (non-superseded) overrides are returned unless IncludeSuperseded is
// true or AsOf is set to query the bi-temporal state as known at that instant.
type CustomerPriceOverrideListParams struct {
	PageRequest
	MeterKey          string     `form:"meter_key"`
	IncludeSuperseded bool       `form:"include_superseded"`
	EffectiveAt       *time.Time `form:"effective_at"`
	AsOf              *time.Time `form:"as_of"`
}
