package catalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/open-rails/openrails/internal/catalogrules/syntax"
)

// BalanceLimit is the built-in limit of a customer's prepaid balance and
// credit line, per currency. It is never declared.
const BalanceLimit = "balance"

// RatedSpendMeter measures the rated amount in a limit's currency.
const RatedSpendMeter string = "rated-spend"

// ResetKind is when a limit's window starts over.
type ResetKind string

const (
	// ResetWeek starts a new window each Monday at UTC midnight.
	ResetWeek ResetKind = "week"
	// ResetMonth starts a new window on the first day of each UTC month.
	ResetMonth ResetKind = "month"

	// ResetFixed tiles windows of WindowSeconds from its Anchor.
	ResetFixed ResetKind = "fixed"
	// ResetBillingPeriod follows the customer's pricing period.
	ResetBillingPeriod ResetKind = "billing_period"
	// ResetSession opens a window of WindowSeconds at the first use after the
	// previous one ended.
	ResetSession ResetKind = "session"
	// ResetRolling counts the last WindowSeconds.
	ResetRolling ResetKind = "rolling"
	// ResetRate refills the capacity continuously over WindowSeconds.
	ResetRate ResetKind = "rate"
	// ResetLifetime never resets.
	ResetLifetime ResetKind = "lifetime"
)

// ResetAnchor is what a fixed window tiles from.
type ResetAnchor string

const (
	// AnchorSubscription tiles from the customer's subscription start.
	AnchorSubscription ResetAnchor = "subscription"
	// AnchorFirstUse tiles from the customer's first use of the limit.
	AnchorFirstUse ResetAnchor = "first_use"
)

// Overrun is how a request that would cross a limit is admitted.
type Overrun string

const (
	// OverrunRequireEstimate admits only when the whole estimate fits.
	OverrunRequireEstimate Overrun = "require_estimate"
	// OverrunAdmitWhilePositive admits while any capacity remains; the
	// request that crosses the limit finishes and the limit stays negative.
	OverrunAdmitWhilePositive Overrun = "admit_while_positive"
)

// MaxLimitWindowSeconds bounds a limit's window: 366 days.
const MaxLimitWindowSeconds = 366 * 24 * 60 * 60

// LimitReset is when a limit's window starts over. WindowSeconds is set for
// fixed, session, rolling and rate; Anchor for fixed only.
type LimitReset struct {
	Kind          ResetKind   `json:"kind"`
	WindowSeconds int         `json:"window_seconds,omitempty"`
	Anchor        ResetAnchor `json:"anchor,omitempty"`
}

// Windowed reports whether the reset kind takes window_seconds.
// Calendar reports whether the window follows the UTC calendar.
func (k ResetKind) Calendar() bool { return k == ResetWeek || k == ResetMonth }

func (k ResetKind) Windowed() bool {
	return k == ResetFixed || k == ResetSession || k == ResetRolling || k == ResetRate
}

// Validate refuses an unknown kind, or a window or anchor it does not take.
func (r LimitReset) Validate() error {
	switch r.Kind {
	case ResetWeek, ResetMonth, ResetFixed, ResetBillingPeriod, ResetSession, ResetRolling, ResetRate, ResetLifetime:
	default:
		return fmt.Errorf("reset.kind must be week, month, fixed, billing_period, session, rolling, rate or lifetime")
	}
	if r.Kind.Windowed() != (r.WindowSeconds != 0) {
		if r.Kind.Windowed() {
			return fmt.Errorf("reset %s requires window_seconds", r.Kind)
		}
		return fmt.Errorf("reset %s takes no window_seconds", r.Kind)
	}
	if r.WindowSeconds < 0 || r.WindowSeconds > MaxLimitWindowSeconds {
		return fmt.Errorf("reset.window_seconds must be between 1 and %d", MaxLimitWindowSeconds)
	}
	switch {
	case r.Kind == ResetFixed && r.Anchor != AnchorSubscription && r.Anchor != AnchorFirstUse:
		return fmt.Errorf("reset fixed requires anchor subscription or first_use")
	case r.Kind != ResetFixed && r.Anchor != "":
		return fmt.Errorf("reset %s takes no anchor", r.Kind)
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

// ApplyLimit declares a metered limit: what it counts, its capacity and
// window. A customer holds it while granted its key (default_entitlements,
// tier_entitlements, a product's entitlements). On a named meter it is a
// metered entitlement, an allowance refilled with Capacity each window, or a
// rate limit with a rolling or rate reset; several held on one meter never
// add up, the largest applies. With Rollover an allowance's refill adds
// Capacity up to MaxBalance, which caps its own balance; without, a refill
// resets it to Capacity. A currency limit uses the rated-spend meter and
// caps what usage cost in its window. Unit and Overrun take defaults when
// omitted.
type ApplyLimit struct {
	Meter      Field[string]     `json:"meter,omitzero"`
	Unit       Field[string]     `json:"unit,omitzero"`
	Capacity   Field[Capacity]   `json:"capacity,omitzero"`
	Reset      Field[LimitReset] `json:"reset,omitzero"`
	Overrun    Field[Overrun]    `json:"overrun,omitzero"`
	Rollover   Field[bool]       `json:"rollover,omitzero"`
	MaxBalance Field[Capacity]   `json:"max_balance,omitzero"`
}

// Capacity is a limit's quantity in one window: micro-units (Unit) of a
// named meter's unit, native units of a currency limit's. It travels as a
// decimal string; a document writes a named unit's in the unit ("2.5") and a
// currency's with it ("5 USD").
type Capacity int64

// MarshalJSON writes the capacity as a decimal string.
func (c Capacity) MarshalJSON() ([]byte, error) {
	return json.Marshal(strconv.FormatInt(int64(c), 10))
}

// UnmarshalJSON reads a decimal string or a JSON integer.
func (c *Capacity) UnmarshalJSON(raw []byte) error {
	text := string(bytes.TrimSpace(raw))
	if len(text) > 0 && text[0] == '"' {
		if err := json.Unmarshal(raw, &text); err != nil {
			return err
		}
	}
	v, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return fmt.Errorf("capacity must be an exact int64: %w", err)
	}
	*c = Capacity(v)
	return nil
}

// validate checks the declaration's syntax; meters are checked against the
// catalog when it applies.
func (l ApplyLimit) validate() error {
	if err := validateApplicationFields(l); err != nil {
		return err
	}
	if l.Meter.Null || l.Unit.Null || l.Capacity.Null || l.Reset.Null || l.Overrun.Null || l.Rollover.Null || l.MaxBalance.Null {
		return fmt.Errorf("nonnullable field is null")
	}
	if l.Rollover.Value != l.MaxBalance.Set {
		return fmt.Errorf("rollover and max_balance are declared together")
	}
	if l.MaxBalance.Set && l.Capacity.Set && l.MaxBalance.Value < l.Capacity.Value {
		return fmt.Errorf("max_balance cannot be below capacity")
	}
	if !l.Meter.Set || !l.Capacity.Set || !l.Reset.Set {
		return fmt.Errorf("a limit declares its meter, capacity and reset")
	}
	if l.Unit.Set {
		if err := syntax.ValidateLimitUnit(l.Unit.Value); err != nil {
			return err
		}
	}
	if l.Reset.Set {
		if err := l.Reset.Value.Validate(); err != nil {
			return err
		}
	}
	if l.Overrun.Set {
		if err := l.Overrun.Value.Validate(); err != nil {
			return err
		}
	}
	if l.Capacity.Set && l.Capacity.Value < 0 {
		return fmt.Errorf("capacity cannot be negative")
	}
	if l.Meter.Set {
		if l.Unit.Set {
			return syntax.ValidateLimitMeasurement(l.Meter.Value, l.Unit.Value)
		}
		return syntax.ValidateApplicationKey(l.Meter.Value, "meter")
	}
	return nil
}

// UnmarshalJSON reads a limit as a document writes it: a currency limit's
// capacity and max_balance written with its currency ("5 USD"), which its
// unit takes when it names none; a named unit's are decimals in the unit.
func (l *ApplyLimit) UnmarshalJSON(raw []byte) error {
	type limit ApplyLimit
	var decoded struct {
		limit
		Capacity   json.RawMessage `json:"capacity,omitempty"`
		MaxBalance json.RawMessage `json:"max_balance,omitempty"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&decoded); err != nil {
		return err
	}
	money := decoded.Meter.Value == RatedSpendMeter
	unit := Field[Currency]{}
	if decoded.Unit.Set && !decoded.Unit.Null {
		unit = Value(Currency(decoded.Unit.Value))
	}
	for _, f := range []struct {
		name string
		raw  json.RawMessage
		into *Field[Capacity]
	}{{"capacity", decoded.Capacity, &decoded.limit.Capacity}, {"max_balance", decoded.MaxBalance, &decoded.limit.MaxBalance}} {
		switch {
		case len(f.raw) == 0:
		case !present(f.raw):
			*f.into = Null[Capacity]()
		case money:
			n, err := readWritten(f.name, "limit", f.raw, &unit)
			if err != nil {
				return err
			}
			*f.into = Value(Capacity(n))
		default:
			text := string(bytes.TrimSpace(f.raw))
			if text[0] == '"' {
				if err := json.Unmarshal(f.raw, &text); err != nil {
					return fmt.Errorf("%s: %w", f.name, err)
				}
			}
			n, err := ParseQuantity(text)
			if err != nil {
				return fmt.Errorf("%s: %w", f.name, err)
			}
			*f.into = Value(Capacity(n))
		}
	}
	if money && !decoded.Unit.Set && unit.Set {
		decoded.limit.Unit = Value(string(unit.Value))
	}
	*l = ApplyLimit(decoded.limit)
	return nil
}

// MarshalJSON writes the limit as a document does.
func (l ApplyLimit) MarshalJSON() ([]byte, error) {
	type limit ApplyLimit
	out := struct {
		limit
		Capacity   *string `json:"capacity,omitempty"`
		MaxBalance *string `json:"max_balance,omitempty"`
	}{limit: limit(l)}
	for _, f := range []struct {
		from Field[Capacity]
		into **string
	}{{l.Capacity, &out.Capacity}, {l.MaxBalance, &out.MaxBalance}} {
		if !f.from.Set || f.from.Null {
			continue
		}
		text := FormatQuantity(int64(f.from.Value))
		if l.Meter.Value == RatedSpendMeter {
			var err error
			if text, err = written(int64(f.from.Value), Currency(l.Unit.Value)); err != nil {
				return nil, err
			}
		}
		*f.into = &text
	}
	return json.Marshal(out)
}
