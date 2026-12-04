package catalog

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/currency"
)

// BalanceAllowance is the built-in allowance of a customer's prepaid balance
// and credit line, per currency. It is never declared.
const BalanceAllowance = "balance"

// RatedSpendMeter is the built-in meter of what usage cost, in the currency
// its allowance's amount names: a spend cap bounds spend and never pays.
const RatedSpendMeter string = "rated-spend"

// BillingPeriodInterval is the usage period interval that follows the
// customer's pricing period.
const BillingPeriodInterval string = "billing_period"

// UsagePeriodAnchor is what an allowance's windows start from.
type UsagePeriodAnchor string

const (
	// AnchorCalendar starts windows on the UTC calendar: weeks from Monday,
	// months from the 1st, and other intervals tiled from the Unix epoch
	// (one that divides a day starts at midnight).
	AnchorCalendar UsagePeriodAnchor = "calendar"
	// AnchorSubscription tiles windows from the customer's subscription
	// start.
	AnchorSubscription UsagePeriodAnchor = "subscription"
	// AnchorFirstUse opens a window at the first use after the previous one
	// closed.
	AnchorFirstUse UsagePeriodAnchor = "first_use"
)

// UsagePeriodKind is a window's shape.
type UsagePeriodKind string

const (
	// PeriodFixed starts over at each window's end.
	PeriodFixed UsagePeriodKind = "fixed"
	// PeriodRolling counts the last interval.
	PeriodRolling UsagePeriodKind = "rolling"
	// PeriodRate refills the amount continuously over the interval.
	PeriodRate UsagePeriodKind = "rate"
)

// Overage is what happens once an allowance is used up.
type Overage string

const (
	// OverageRefuse refuses usage once the allowance is used up.
	OverageRefuse Overage = "refuse"
	// OverageCharge continues usage past the allowance, priced. Not yet
	// available.
	OverageCharge Overage = "charge"
)

// Validate refuses any overage but refuse.
func (o Overage) Validate() error {
	switch o {
	case OverageRefuse:
		return nil
	case OverageCharge:
		return fmt.Errorf("overage charge (an included allowance whose excess is priced) is not available yet; use refuse")
	}
	return fmt.Errorf("overage must be refuse")
}

// Overrun is how a request that would cross an allowance is admitted.
type Overrun string

const (
	// OverrunRequireEstimate admits only when the whole estimate fits.
	OverrunRequireEstimate Overrun = "require_estimate"
	// OverrunAdmitWhilePositive admits while any of the allowance remains;
	// the request that crosses it finishes and the allowance stays negative.
	OverrunAdmitWhilePositive Overrun = "admit_while_positive"
)

// Validate refuses an unknown overrun.
func (o Overrun) Validate() error {
	if o != OverrunRequireEstimate && o != OverrunAdmitWhilePositive {
		return fmt.Errorf("overrun must be require_estimate or admit_while_positive")
	}
	return nil
}

// MaxUsagePeriodSeconds bounds a fixed-length usage period: 366 days.
const MaxUsagePeriodSeconds = 366 * 24 * 60 * 60

// MaxUsagePeriodMonths bounds a calendar usage period: a year.
const MaxUsagePeriodMonths = 12

// UsagePeriod is when an allowance starts over: every Interval ("1 minute",
// "5 hours", "1 week", "1 month", "30 days", or billing_period), its windows
// from Anchor (calendar when omitted), in the shape Kind (fixed when
// omitted). An allowance without one never resets.
type UsagePeriod struct {
	Interval string            `json:"interval"`
	Anchor   UsagePeriodAnchor `json:"anchor,omitempty"`
	Kind     UsagePeriodKind   `json:"kind,omitempty"`
}

// UnmarshalJSON refuses unknown fields, naming what replaced a retired one.
func (p *UsagePeriod) UnmarshalJSON(raw []byte) error {
	type plain UsagePeriod
	var v plain
	if err := strictDecode(raw, &v, retiredUsagePeriodFields); err != nil {
		return err
	}
	*p = UsagePeriod(v)
	return nil
}

var retiredUsagePeriodFields = map[string]string{
	"window_seconds": `usage_period.window_seconds is gone: write interval in words, as in "1 hour"`,
}

// retiredKinds name what replaced a kind the usage period no longer takes.
var retiredKinds = map[UsagePeriodKind]string{
	"week":           `usage_period kind week is gone: write interval "1 week"`,
	"month":          `usage_period kind month is gone: write interval "1 month"`,
	"session":        `usage_period kind session is gone: write anchor first_use`,
	"lifetime":       `usage_period kind lifetime is gone: leave out usage_period for an allowance that never resets`,
	"billing_period": `usage_period kind billing_period is gone: write interval billing_period`,
}

// Normalized is the period validated, its interval written as a document
// writes it and its anchor and kind at their defaults when omitted.
func (p UsagePeriod) Normalized() (UsagePeriod, error) {
	if hint, ok := retiredKinds[p.Kind]; ok {
		return p, fmt.Errorf("%s", hint)
	}
	p.Anchor = cmp.Or(p.Anchor, AnchorCalendar)
	p.Kind = cmp.Or(p.Kind, PeriodFixed)
	switch p.Anchor {
	case AnchorCalendar, AnchorSubscription, AnchorFirstUse:
	default:
		return p, fmt.Errorf("usage_period.anchor must be calendar, subscription or first_use")
	}
	switch p.Kind {
	case PeriodFixed, PeriodRolling, PeriodRate:
	default:
		return p, fmt.Errorf("usage_period.kind must be fixed, rolling or rate")
	}
	if strings.TrimSpace(p.Interval) == BillingPeriodInterval {
		p.Interval = BillingPeriodInterval
		if p.Anchor != AnchorCalendar || p.Kind != PeriodFixed {
			return p, fmt.Errorf("usage_period billing_period follows the pricing period: it takes no anchor and no kind")
		}
		return p, nil
	}
	if strings.TrimSpace(p.Interval) == "" {
		return p, fmt.Errorf("usage_period.interval is required, in words (\"1 hour\", \"1 month\") or billing_period")
	}
	i, err := syntax.ParseInterval(p.Interval)
	if err != nil {
		return p, fmt.Errorf("usage_period.interval: %w", err)
	}
	p.Interval = i.String()
	switch {
	case i.Months > MaxUsagePeriodMonths || i.Seconds > MaxUsagePeriodSeconds:
		return p, fmt.Errorf("usage_period.interval must be at most 366 days or 12 months")
	case p.Kind != PeriodFixed && i.Months != 0:
		return p, fmt.Errorf("usage_period %s takes an interval in minutes, hours, days or weeks", p.Kind)
	case p.Kind != PeriodFixed && p.Anchor != AnchorCalendar:
		return p, fmt.Errorf("usage_period %s takes no anchor", p.Kind)
	case p.Anchor == AnchorFirstUse && i.Months != 0:
		return p, fmt.Errorf("usage_period anchor first_use takes an interval in minutes, hours, days or weeks")
	}
	return p, nil
}

// interval is the parsed interval; zero for billing_period or an invalid one.
func (p UsagePeriod) interval() syntax.Interval {
	i, _ := syntax.ParseInterval(p.Interval)
	return i
}

// BillingPeriod reports a period that follows the customer's pricing period.
func (p UsagePeriod) BillingPeriod() bool { return p.Interval == BillingPeriodInterval }

// Seconds is a fixed-length interval's length; 0 for calendar months and
// billing_period.
func (p UsagePeriod) Seconds() int { return int(p.interval().Seconds) }

// Months is a calendar interval's months; 0 otherwise.
func (p UsagePeriod) Months() int { return p.interval().Months }

// FirstUse reports windows opened by a use.
func (p UsagePeriod) FirstUse() bool { return p.Anchor == AnchorFirstUse }

// Rolling reports a window over the last interval.
func (p UsagePeriod) Rolling() bool { return p.Kind == PeriodRolling }

// Rate reports an allowance that refills continuously.
func (p UsagePeriod) Rate() bool { return p.Kind == PeriodRate }

// AllowanceAmount is an amount as a document writes it, in major units: a
// plain decimal counts a meter's units ("10"); a decimal and a currency
// names its currency ("10 CREDITS", a declared unit; "100 USD" on the
// rated-spend meter).
type AllowanceAmount string

// UnmarshalJSON reads a string, or a JSON number as written.
func (a *AllowanceAmount) UnmarshalJSON(raw []byte) error {
	text := string(bytes.TrimSpace(raw))
	if len(text) > 0 && text[0] == '"' {
		if err := json.Unmarshal(raw, &text); err != nil {
			return err
		}
	}
	*a = AllowanceAmount(strings.Join(strings.Fields(text), " "))
	return nil
}

// Split is the amount's decimal and its currency, upper-cased ("" for a
// plain count). It checks the form, not the currency.
func (a AllowanceAmount) Split() (decimal, code string, err error) {
	parts := strings.Fields(string(a))
	switch len(parts) {
	case 1:
		decimal = parts[0]
	case 2:
		decimal, code = parts[0], strings.ToUpper(parts[1])
	default:
		return "", "", fmt.Errorf("amount %q must be a decimal, with its currency when it names one (\"10\", \"10 CREDITS\")", string(a))
	}
	whole, fraction, point := strings.Cut(decimal, ".")
	if whole == "" || point && fraction == "" || !allDigits(whole) || !allDigits(fraction) {
		return "", "", fmt.Errorf("amount %q must be a non-negative plain decimal", string(a))
	}
	return decimal, code, nil
}

// Native is the amount in native units at scale (its unit's decimal
// places), exactly; more decimal places than scale is refused.
func (a AllowanceAmount) Native(scale int) (int64, error) {
	decimal, _, err := a.Split()
	if err != nil {
		return 0, err
	}
	whole, fraction, _ := strings.Cut(decimal, ".")
	if len(fraction) > scale {
		if scale == 0 {
			return 0, fmt.Errorf("amount %q must be a whole number", string(a))
		}
		return 0, fmt.Errorf("amount %q has more than %d decimal places", string(a), scale)
	}
	digits := strings.TrimLeft(whole+fraction+strings.Repeat("0", scale-len(fraction)), "0")
	if digits == "" {
		return 0, nil
	}
	v, err := strconv.ParseInt(digits, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("amount %q is too large", string(a))
	}
	return v, nil
}

// FormatAllowanceAmount writes native units at scale as a document does:
// the shortest exact decimal, then the currency when there is one.
func FormatAllowanceAmount(native int64, code string, scale int) AllowanceAmount {
	digits := strconv.FormatInt(native, 10)
	if native >= 0 && scale > 0 {
		if len(digits) <= scale {
			digits = strings.Repeat("0", scale-len(digits)+1) + digits
		}
		whole, fraction := digits[:len(digits)-scale], strings.TrimRight(digits[len(digits)-scale:], "0")
		digits = whole
		if fraction != "" {
			digits += "." + fraction
		}
	}
	if code == "" {
		return AllowanceAmount(digits)
	}
	return AllowanceAmount(digits + " " + code)
}

func allDigits(s string) bool {
	for _, d := range s {
		if d < '0' || d > '9' {
			return false
		}
	}
	return true
}

// MaxAllowanceLevels bounds an allowance's levels.
const MaxAllowanceLevels = 32

// AllowanceLevel raises an allowance's amount for a customer at or above a
// trust tier (Tier) or holding a boolean entitlement (Entitlement); exactly
// one is set. Its amount takes the base's form and currency, and it may
// override the rollover amounts.
type AllowanceLevel struct {
	Tier              *string          `json:"tier"`
	Entitlement       *string          `json:"entitlement"`
	Amount            AllowanceAmount  `json:"amount"`
	MaxRolloverAmount *AllowanceAmount `json:"max_rollover_amount"`
	MinRolloverAmount *AllowanceAmount `json:"min_rollover_amount"`
}

// Qualifier is the level's tier or entitlement, and which: "tier" or
// "entitlement".
func (l AllowanceLevel) Qualifier() (kind, name string) {
	if l.Tier != nil {
		return "tier", *l.Tier
	}
	if l.Entitlement != nil {
		return "entitlement", *l.Entitlement
	}
	return "", ""
}

// UnmarshalJSON refuses unknown fields.
func (l *AllowanceLevel) UnmarshalJSON(raw []byte) error {
	type plain AllowanceLevel
	var v plain
	if err := strictDecode(raw, &v, nil); err != nil {
		return err
	}
	*l = AllowanceLevel(v)
	return nil
}

// ApplyAllowance declares an allowance, a metered entitlement: what spends
// it and how much each customer gets per usage period. With Meter, a plain
// Amount counts that meter's units (on rated-spend, an amount in a real
// currency caps spend); without, an Amount in a declared unit ("10
// CREDITS") is credit in that unit's wallet. Every customer gets Amount;
// Levels raise it, the last one the customer qualifies for winning. At each
// reset what is left carries over within MinRolloverAmount and
// MaxRolloverAmount (0 and 0: none), and an overspend is kept only with
// PreserveOverageAtReset. Without UsagePeriod it never resets.
type ApplyAllowance struct {
	Meter                  Field[string]           `json:"meter,omitzero"`
	Amount                 Field[AllowanceAmount]  `json:"amount,omitzero"`
	Levels                 Field[[]AllowanceLevel] `json:"levels,omitzero"`
	UsagePeriod            Field[UsagePeriod]      `json:"usage_period,omitzero"`
	Overage                Field[Overage]          `json:"overage,omitzero"`
	Overrun                Field[Overrun]          `json:"overrun,omitzero"`
	MaxRolloverAmount      Field[AllowanceAmount]  `json:"max_rollover_amount,omitzero"`
	MinRolloverAmount      Field[AllowanceAmount]  `json:"min_rollover_amount,omitzero"`
	PreserveOverageAtReset Field[bool]             `json:"preserve_overage_at_reset,omitzero"`
}

// UnmarshalJSON refuses unknown fields, naming what replaced a retired one.
func (l *ApplyAllowance) UnmarshalJSON(raw []byte) error {
	type plain ApplyAllowance
	var v plain
	if err := strictDecode(raw, &v, retiredAllowanceFields); err != nil {
		return err
	}
	*l = ApplyAllowance(v)
	return nil
}

var retiredAllowanceFields = map[string]string{
	"unit":              `unit is gone: an allowance on a meter counts its meter's units, and a credit allowance names its unit in amount ("10 CREDITS")`,
	"issue_after_reset": `issue_after_reset is gone: write amount`,
	"capacity":          `capacity is gone: write amount`,
	"rollover":          `rollover is gone: write max_rollover_amount (what may carry over at a reset); an overspend carries over only with preserve_overage_at_reset: true`,
	"max_balance":       `max_balance is gone: write max_rollover_amount, max_balance less amount`,
	"reset":             `reset is gone: write usage_period`,
}

// strictDecode decodes raw into v, refusing unknown fields; a retired one is
// refused with its hint.
func strictDecode(raw []byte, v any, retired map[string]string) error {
	if len(retired) > 0 {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err == nil {
			for _, name := range slices.Sorted(maps.Keys(fields)) {
				if hint, ok := retired[name]; ok {
					return fmt.Errorf("%s", hint)
				}
			}
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(v)
}

// Spends is what an allowance's amount counts.
type Spends string

const (
	// SpendsMeter counts a declared meter's units.
	SpendsMeter Spends = "meter"
	// SpendsRatedSpend caps what usage cost, in a real currency.
	SpendsRatedSpend Spends = "rated_spend"
	// SpendsCredit is credit in a declared unit's wallet.
	SpendsCredit Spends = "credit"
)

// AllowanceSpends checks an allowance's meter against its amount's form and
// says what it spends: a plain number with a meter, a real currency with
// rated-spend, a declared unit without a meter. code is the amount's
// currency ("" for a plain count).
func AllowanceSpends(meter, code string) (Spends, error) {
	_, registered := currency.Lookup(code)
	switch {
	case meter == RatedSpendMeter && (code == "" || !registered):
		return "", fmt.Errorf("an allowance on rated-spend caps spend: its amount names a real currency, as in \"100 USD\"")
	case meter == RatedSpendMeter:
		return SpendsRatedSpend, nil
	case meter != "" && code != "":
		return "", fmt.Errorf("an allowance on meter %q counts its units: write amount as a plain number, or leave out meter for credit in %s", meter, code)
	case meter != "":
		return SpendsMeter, nil
	case code == "":
		return "", fmt.Errorf("an allowance names a meter, or an amount in a declared unit (\"10 CREDITS\") for credit")
	case registered:
		return "", fmt.Errorf("a credit allowance's amount names a declared unit, never a real currency (%s): declare a unit in merchant configuration currencies, as CREDITS, and write \"10 CREDITS\"", code)
	case !currency.IsUnitCode(code):
		return "", fmt.Errorf("%q is neither a declared unit's code (4 to 12 upper-case letters or digits) nor a real currency", code)
	}
	return SpendsCredit, nil
}

// Validate checks the declaration's syntax, as every path that declares an
// allowance does; meters, units and trust tiers are checked against the
// merchant when it applies.
func (l ApplyAllowance) Validate() error { return l.validate() }

func (l ApplyAllowance) validate() error {
	if err := validateApplicationFields(l); err != nil {
		return err
	}
	if l.Meter.Null || l.Amount.Null || l.Levels.Null || l.Overage.Null || l.Overrun.Null || l.MaxRolloverAmount.Null || l.MinRolloverAmount.Null || l.PreserveOverageAtReset.Null {
		return fmt.Errorf("nonnullable field is null")
	}
	if !l.Amount.Set {
		return fmt.Errorf("an allowance declares its amount")
	}
	_, code, err := l.Amount.Value.Split()
	if err != nil {
		return err
	}
	if l.Meter.Set {
		if err := syntax.ValidateApplicationKey(l.Meter.Value, "meter"); err != nil {
			return err
		}
	}
	if _, err := AllowanceSpends(l.Meter.Value, code); err != nil {
		return err
	}
	same := func(field string, a AllowanceAmount) error {
		_, c, err := a.Split()
		if err != nil {
			return fmt.Errorf("%s: %w", field, err)
		}
		if c != code {
			return fmt.Errorf("%s %q must take the form of amount %q", field, string(a), string(l.Amount.Value))
		}
		return nil
	}
	for _, f := range []struct {
		name  string
		field Field[AllowanceAmount]
	}{{"max_rollover_amount", l.MaxRolloverAmount}, {"min_rollover_amount", l.MinRolloverAmount}} {
		if f.field.Set {
			if err := same(f.name, f.field.Value); err != nil {
				return err
			}
		}
	}
	if err := validateLevels(l.Levels.Value, same); err != nil {
		return err
	}
	if l.UsagePeriod.Set && !l.UsagePeriod.Null {
		if _, err := l.UsagePeriod.Value.Normalized(); err != nil {
			return err
		}
	}
	if l.Overage.Set {
		if err := l.Overage.Value.Validate(); err != nil {
			return err
		}
	}
	if l.Overrun.Set {
		if err := l.Overrun.Value.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// validateLevels checks each level names one qualifier, once, and amounts
// of the base's form.
func validateLevels(levels []AllowanceLevel, same func(string, AllowanceAmount) error) error {
	if len(levels) > MaxAllowanceLevels {
		return fmt.Errorf("an allowance has at most %d levels", MaxAllowanceLevels)
	}
	seen := map[[2]string]bool{}
	for i, lv := range levels {
		at := fmt.Sprintf("levels[%d]", i)
		kind, name := lv.Qualifier()
		switch {
		case (lv.Tier == nil) == (lv.Entitlement == nil):
			return fmt.Errorf("%s names exactly one of tier and entitlement", at)
		case kind == "tier" && (name == "" || len(name) > 64 || strings.TrimSpace(name) != name):
			return fmt.Errorf("%s.tier %q must be 1 to 64 bytes, unpadded", at, name)
		case kind == "entitlement":
			if _, err := syntax.NormalizeEntitlements([]string{name}); err != nil {
				return fmt.Errorf("%s.entitlement: %w", at, err)
			}
		}
		qualifier := [2]string{kind, name}
		if seen[qualifier] {
			return fmt.Errorf("%s repeats an earlier level's %s %q", at, kind, name)
		}
		seen[qualifier] = true
		if lv.Amount == "" {
			return fmt.Errorf("%s.amount is required", at)
		}
		if err := same(at+".amount", lv.Amount); err != nil {
			return err
		}
		for name, a := range map[string]*AllowanceAmount{"max_rollover_amount": lv.MaxRolloverAmount, "min_rollover_amount": lv.MinRolloverAmount} {
			if a != nil {
				if err := same(at+"."+name, *a); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
