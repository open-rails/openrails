package catalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/open-rails/openrails/internal/catalogrules/syntax"
)

// BalanceAllowance is the built-in allowance of a customer's prepaid balance
// and credit line, per currency. It is never declared.
const BalanceAllowance = "balance"

// RatedSpendMeter measures the rated amount in an allowance's currency.
const RatedSpendMeter string = "rated-spend"

// UsagePeriodKind is when an allowance's window starts over.
type UsagePeriodKind string

const (
	// PeriodWeek starts a new window each Monday at UTC midnight.
	PeriodWeek UsagePeriodKind = "week"
	// PeriodMonth starts a new window on the first day of each UTC month.
	PeriodMonth UsagePeriodKind = "month"

	// PeriodFixed tiles windows of WindowSeconds from its Anchor.
	PeriodFixed UsagePeriodKind = "fixed"
	// PeriodBillingPeriod follows the customer's pricing period.
	PeriodBillingPeriod UsagePeriodKind = "billing_period"
	// PeriodSession opens a window of WindowSeconds at the first use after the
	// previous one ended.
	PeriodSession UsagePeriodKind = "session"
	// PeriodRolling counts the last WindowSeconds.
	PeriodRolling UsagePeriodKind = "rolling"
	// PeriodRate refills the amount continuously over WindowSeconds.
	PeriodRate UsagePeriodKind = "rate"
	// PeriodLifetime never resets.
	PeriodLifetime UsagePeriodKind = "lifetime"
)

// UsagePeriodAnchor is what a fixed window tiles from.
type UsagePeriodAnchor string

const (
	// AnchorSubscription tiles from the customer's subscription start.
	AnchorSubscription UsagePeriodAnchor = "subscription"
	// AnchorFirstUse tiles from the customer's first use of the allowance.
	AnchorFirstUse UsagePeriodAnchor = "first_use"
)

// Overrun is how a request that would cross an allowance is admitted.
type Overrun string

const (
	// OverrunRequireEstimate admits only when the whole estimate fits.
	OverrunRequireEstimate Overrun = "require_estimate"
	// OverrunAdmitWhilePositive admits while any of the allowance remains;
	// the request that crosses it finishes and the allowance stays negative.
	OverrunAdmitWhilePositive Overrun = "admit_while_positive"
)

// MaxUsagePeriodSeconds bounds an allowance's window: 366 days.
const MaxUsagePeriodSeconds = 366 * 24 * 60 * 60

// UsagePeriod is when an allowance's window starts over. WindowSeconds is
// set for fixed, session, rolling and rate; Anchor for fixed only.
type UsagePeriod struct {
	Kind          UsagePeriodKind   `json:"kind"`
	WindowSeconds int               `json:"window_seconds,omitempty"`
	Anchor        UsagePeriodAnchor `json:"anchor,omitempty"`
}

// Windowed reports whether the period kind takes window_seconds.
// Calendar reports whether the window follows the UTC calendar.
func (k UsagePeriodKind) Calendar() bool { return k == PeriodWeek || k == PeriodMonth }

func (k UsagePeriodKind) Windowed() bool {
	return k == PeriodFixed || k == PeriodSession || k == PeriodRolling || k == PeriodRate
}

// Validate refuses an unknown kind, or a window or anchor it does not take.
func (r UsagePeriod) Validate() error {
	switch r.Kind {
	case PeriodWeek, PeriodMonth, PeriodFixed, PeriodBillingPeriod, PeriodSession, PeriodRolling, PeriodRate, PeriodLifetime:
	default:
		return fmt.Errorf("usage_period.kind must be week, month, fixed, billing_period, session, rolling, rate or lifetime")
	}
	if r.Kind.Windowed() != (r.WindowSeconds != 0) {
		if r.Kind.Windowed() {
			return fmt.Errorf("usage_period %s requires window_seconds", r.Kind)
		}
		return fmt.Errorf("usage_period %s takes no window_seconds", r.Kind)
	}
	if r.WindowSeconds < 0 || r.WindowSeconds > MaxUsagePeriodSeconds {
		return fmt.Errorf("usage_period.window_seconds must be between 1 and %d", MaxUsagePeriodSeconds)
	}
	switch {
	case r.Kind == PeriodFixed && r.Anchor != AnchorSubscription && r.Anchor != AnchorFirstUse:
		return fmt.Errorf("usage_period fixed requires anchor subscription or first_use")
	case r.Kind != PeriodFixed && r.Anchor != "":
		return fmt.Errorf("usage_period %s takes no anchor", r.Kind)
	}
	return nil
}

// Validate refuses an unknown overrun.
func (o Overrun) Validate() error {
	if o != OverrunRequireEstimate && o != OverrunAdmitWhilePositive {
		return fmt.Errorf("overrun must be require_estimate or admit_while_positive")
	}
	return nil
}

// ApplyAllowance declares a metered entitlement, an allowance: what it
// counts, the amount issued each usage period, and the period. A customer
// holds it while granted its key (default_entitlements, tier_entitlements, a
// product's entitlements). On a named meter it is a balance refilled with
// IssueAfterReset's amount each period, or a rate allowance with a rolling
// or rate period; several held on one meter never add up, the largest
// applies. With Rollover a refill adds the amount up to MaxBalance, which
// caps its own balance; without, a refill resets the balance to the amount.
// A currency allowance uses the rated-spend meter and caps what usage cost
// in its window. Unit and Overrun take defaults when omitted.
type ApplyAllowance struct {
	Meter           Field[string]          `json:"meter,omitzero"`
	Unit            Field[string]          `json:"unit,omitzero"`
	IssueAfterReset Field[IssueAfterReset] `json:"issue_after_reset,omitzero"`
	UsagePeriod     Field[UsagePeriod]     `json:"usage_period,omitzero"`
	Overrun         Field[Overrun]         `json:"overrun,omitzero"`
	Rollover        Field[bool]            `json:"rollover,omitzero"`
	MaxBalance      Field[AllowanceAmount] `json:"max_balance,omitzero"`
}

// IssueAfterReset is what an allowance issues at the start of each usage
// period: Amount, in its unit.
type IssueAfterReset struct {
	Amount AllowanceAmount `json:"amount"`
}

// UnmarshalJSON requires amount and refuses unknown fields.
func (i *IssueAfterReset) UnmarshalJSON(raw []byte) error {
	var value struct {
		Amount *AllowanceAmount `json:"amount"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return err
	}
	if value.Amount == nil {
		return fmt.Errorf("issue_after_reset.amount is required")
	}
	i.Amount = *value.Amount
	return nil
}

// AllowanceAmount is an allowance's units, in its unit (native units of a
// currency allowance). It travels as a decimal string.
type AllowanceAmount int64

// MarshalJSON writes the amount as a decimal string.
func (a AllowanceAmount) MarshalJSON() ([]byte, error) {
	return json.Marshal(strconv.FormatInt(int64(a), 10))
}

// UnmarshalJSON reads a decimal string or a JSON integer.
func (a *AllowanceAmount) UnmarshalJSON(raw []byte) error {
	text := string(bytes.TrimSpace(raw))
	if len(text) > 0 && text[0] == '"' {
		if err := json.Unmarshal(raw, &text); err != nil {
			return err
		}
	}
	v, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return fmt.Errorf("amount must be an exact int64: %w", err)
	}
	*a = AllowanceAmount(v)
	return nil
}

// validate checks the declaration's syntax; meters are checked against the
// catalog when it applies.
func (l ApplyAllowance) validate() error {
	if err := validateApplicationFields(l); err != nil {
		return err
	}
	if l.Meter.Null || l.Unit.Null || l.IssueAfterReset.Null || l.UsagePeriod.Null || l.Overrun.Null || l.Rollover.Null || l.MaxBalance.Null {
		return fmt.Errorf("nonnullable field is null")
	}
	if l.Rollover.Value != l.MaxBalance.Set {
		return fmt.Errorf("rollover and max_balance are declared together")
	}
	if l.MaxBalance.Set && l.IssueAfterReset.Set && l.MaxBalance.Value < l.IssueAfterReset.Value.Amount {
		return fmt.Errorf("max_balance cannot be below issue_after_reset.amount")
	}
	if !l.Meter.Set || !l.IssueAfterReset.Set || !l.UsagePeriod.Set {
		return fmt.Errorf("an allowance declares its meter, issue_after_reset and usage_period")
	}
	if l.Unit.Set {
		if err := syntax.ValidateAllowanceUnit(l.Unit.Value); err != nil {
			return err
		}
	}
	if l.UsagePeriod.Set {
		if err := l.UsagePeriod.Value.Validate(); err != nil {
			return err
		}
	}
	if l.Overrun.Set {
		if err := l.Overrun.Value.Validate(); err != nil {
			return err
		}
	}
	if l.IssueAfterReset.Set && l.IssueAfterReset.Value.Amount < 0 {
		return fmt.Errorf("issue_after_reset.amount cannot be negative")
	}
	if l.Meter.Set {
		if l.Unit.Set {
			return syntax.ValidateAllowanceMeasurement(l.Meter.Value, l.Unit.Value)
		}
		return syntax.ValidateApplicationKey(l.Meter.Value, "meter")
	}
	return nil
}
