package billing

import "github.com/open-rails/openrails/catalog"

// Limit is an abuse limit every customer of the merchant is held to: at
// most Amount of Meter's units each UsagePeriod, a day at most, or on
// catalog.RatedSpendMeter at most Amount of spend in a real currency
// ("50 USD") each UsagePeriod. Usage past it is refused, never charged. A
// trust system outside OpenRails sets a customer's own amount
// (CustomerLimitUpdate); what customers buy is a catalog allowance, which
// takes none. Its allowance lines and refusals are named limit:<key>.
type Limit struct {
	// Meter is the meter it counts, which the catalog declares, or rated-spend.
	Meter string `json:"meter"`
	// Amount is the most each window admits: the meter's units ("100"), or spend in a real currency ("50 USD").
	Amount catalog.AllowanceAmount `json:"amount"`
	// UsagePeriod is its window: on a meter at most a day.
	UsagePeriod LimitPeriod `json:"usage_period"`
}

// LimitPeriod is a limit's window: Interval in words ("1 minute", "1 day"),
// its windows shaped by Kind (fixed when omitted). It resets as every
// allowance does.
type LimitPeriod struct {
	// Interval is how long a window lasts, in words ("1 minute", "1 hour", "1 day").
	Interval string `json:"interval"`
	// Kind is the window's shape: fixed (the default), rolling or rate.
	Kind catalog.UsagePeriodKind `json:"kind,omitempty"`
}
