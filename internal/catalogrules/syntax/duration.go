package syntax

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// MaxDurationHours is the largest whole-hour duration that fits time.Duration.
const MaxDurationHours = int((1<<63 - 1) / time.Hour)

// maxIntervalMonths bounds a calendar interval: 100 years.
const maxIntervalMonths = 1200

// Interval is a written interval: a fixed length (Seconds) or calendar
// months (Months), exactly one nonzero.
type Interval struct {
	Seconds int64
	Months  int
}

// String writes the interval as a document does: its count and the largest
// unit that divides it ("1 minute", "5 hours", "2 weeks", "1 month").
func (i Interval) String() string {
	count, unit := int64(i.Months), "month"
	switch {
	case i.Months != 0:
	case i.Seconds%(7*24*3600) == 0:
		count, unit = i.Seconds/(7*24*3600), "week"
	case i.Seconds%(24*3600) == 0:
		count, unit = i.Seconds/(24*3600), "day"
	case i.Seconds%3600 == 0:
		count, unit = i.Seconds/3600, "hour"
	default:
		count, unit = i.Seconds/60, "minute"
	}
	if count != 1 {
		unit += "s"
	}
	return strconv.FormatInt(count, 10) + " " + unit
}

// ISO8601Duration is a parsed positive ISO 8601 duration, either calendar
// (Years, Months) or fixed (Weeks, or Days/Hours/Minutes/Seconds), never mixed.
type ISO8601Duration struct {
	Years   int64
	Months  int64
	Weeks   int64
	Days    int64
	Hours   int64
	Minutes int64
	Seconds int64
	// HasDate and HasTime report whether the input declared any date
	// (Y, M, W, D) or time (T followed by H, M, S) designator.
	HasDate bool
	HasTime bool
}

// ParseISO8601Duration parses a strict positive ISO 8601 duration of the form
// P<n>W or P[nY][nM][nD][T[nH][nM][nS]]. It rejects negative, zero, signed,
// fractional, lowercase, out-of-order, duplicate, week-combined, and mixed
// calendar+fixed durations (such as P1M2D or P1YT1H).
func ParseISO8601Duration(input string) (ISO8601Duration, error) {
	if len(input) < 2 || input[0] != 'P' {
		return ISO8601Duration{}, fmt.Errorf("invalid ISO 8601 duration %q", input)
	}
	var out ISO8601Duration
	s := input[1:]
	inTime := false
	seenDateOrder, seenTimeOrder := 0, 0
	hasCalendar, hasFixedDate, hasWeeks := false, false, false
	components := 0
	for len(s) > 0 {
		if s[0] == 'T' {
			if inTime {
				return ISO8601Duration{}, fmt.Errorf("invalid ISO 8601 duration %q: duplicate time designator T", input)
			}
			inTime = true
			s = s[1:]
			if len(s) == 0 {
				return ISO8601Duration{}, fmt.Errorf("invalid ISO 8601 duration %q: trailing T with no time components", input)
			}
			continue
		}
		digitsEnd := 0
		for digitsEnd < len(s) && s[digitsEnd] >= '0' && s[digitsEnd] <= '9' {
			digitsEnd++
		}
		if digitsEnd == 0 || digitsEnd >= len(s) {
			return ISO8601Duration{}, fmt.Errorf("invalid ISO 8601 duration %q", input)
		}
		if s[digitsEnd] == '.' || s[digitsEnd] == ',' {
			return ISO8601Duration{}, fmt.Errorf("invalid ISO 8601 duration %q: fractional values are not supported", input)
		}
		n, err := strconv.ParseInt(s[:digitsEnd], 10, 64)
		if err != nil {
			return ISO8601Duration{}, fmt.Errorf("invalid ISO 8601 duration %q: value overflows", input)
		}
		unit := s[digitsEnd]
		s = s[digitsEnd+1:]
		if !inTime {
			var order int
			switch unit {
			case 'Y':
				order, out.Years, hasCalendar = 1, n, true
			case 'M':
				order, out.Months, hasCalendar = 2, n, true
			case 'W':
				order, out.Weeks, hasWeeks, hasFixedDate = 3, n, true, true
			case 'D':
				order, out.Days, hasFixedDate = 4, n, true
			default:
				return ISO8601Duration{}, fmt.Errorf("invalid ISO 8601 duration %q: unsupported date designator %q", input, string(unit))
			}
			if order <= seenDateOrder {
				return ISO8601Duration{}, fmt.Errorf("invalid ISO 8601 duration %q: duplicate or out-of-order designator %q", input, string(unit))
			}
			seenDateOrder = order
			out.HasDate = true
		} else {
			var order int
			switch unit {
			case 'H':
				order, out.Hours = 1, n
			case 'M':
				order, out.Minutes = 2, n
			case 'S':
				order, out.Seconds = 3, n
			default:
				return ISO8601Duration{}, fmt.Errorf("invalid ISO 8601 duration %q: unsupported time designator %q", input, string(unit))
			}
			if order <= seenTimeOrder {
				return ISO8601Duration{}, fmt.Errorf("invalid ISO 8601 duration %q: duplicate or out-of-order designator %q", input, string(unit))
			}
			seenTimeOrder = order
			out.HasTime = true
		}
		components++
	}
	if components == 0 {
		return ISO8601Duration{}, fmt.Errorf("invalid ISO 8601 duration %q", input)
	}
	if hasWeeks && components > 1 {
		return ISO8601Duration{}, fmt.Errorf("invalid ISO 8601 duration %q: week duration cannot be combined with other units", input)
	}
	if hasCalendar && (hasFixedDate || out.HasTime) {
		return ISO8601Duration{}, fmt.Errorf("invalid ISO 8601 duration %q: cannot mix calendar units (Y, M) with fixed units (D, H, M, S)", input)
	}
	if out.Years == 0 && out.Months == 0 && out.Weeks == 0 && out.Days == 0 && out.Hours == 0 && out.Minutes == 0 && out.Seconds == 0 {
		return ISO8601Duration{}, fmt.Errorf("invalid ISO 8601 duration %q: duration must be positive", input)
	}
	return out, nil
}

func parseISO8601Interval(input, trimmed string) (Interval, error) {
	d, err := ParseISO8601Duration(trimmed)
	if err != nil {
		return Interval{}, err
	}
	if d.Years > 0 || d.Months > 0 {
		if d.Years > maxIntervalMonths/12 || d.Months > maxIntervalMonths || d.Years*12 > maxIntervalMonths-d.Months {
			return Interval{}, fmt.Errorf("interval %q exceeds %d calendar months", input, maxIntervalMonths)
		}
		return Interval{Months: int(d.Years*12 + d.Months)}, nil
	}
	maxSeconds := int64(MaxDurationHours) * 3600
	var total int64
	addScaled := func(n, factor int64) bool {
		if n == 0 {
			return true
		}
		if n > (maxSeconds-total)/factor {
			return false
		}
		total += n * factor
		return true
	}
	if !addScaled(d.Weeks, 7*24*3600) ||
		!addScaled(d.Days, 24*3600) ||
		!addScaled(d.Hours, 3600) ||
		!addScaled(d.Minutes, 60) ||
		!addScaled(d.Seconds, 1) {
		return Interval{}, fmt.Errorf("interval %q exceeds %d hours", input, MaxDurationHours)
	}
	if total%60 != 0 {
		return Interval{}, fmt.Errorf("interval %q must be whole minutes", input)
	}
	return Interval{Seconds: total}, nil
}

// ParseInterval parses a positive whole count of minutes, hours, days,
// weeks, months or years, written in words ("1 minute", "5 hours",
// "30 days", "1 month") or as an ISO 8601 duration ("P1M", "P30D", "PT1H",
// "PT15M", "PT60S"). Hours, days and weeks also take one letter (h, d,
// w); minute and month take none, since "1m" reads as either. Days are
// exactly 24 hours; months and years are calendar months.
func ParseInterval(input string) (Interval, error) {
	if trimmed := strings.TrimSpace(input); strings.HasPrefix(trimmed, "P") {
		return parseISO8601Interval(input, trimmed)
	}
	parts := strings.Fields(input)
	if len(parts) == 1 {
		if unit := strings.TrimLeft(parts[0], "0123456789"); unit != parts[0] && unit != "" {
			parts = []string{strings.TrimSuffix(parts[0], unit), unit}
			if _, err := strconv.Atoi(parts[0]); err == nil && !ambiguousUnit(unit) {
				return Interval{}, fmt.Errorf("interval %q needs a space: write \"%s %s\"", input, parts[0], unit)
			}
		}
	}
	if len(parts) != 2 {
		return Interval{}, fmt.Errorf("interval %q must be a positive whole number and a unit, as in \"1 hour\" or \"1 month\", or an ISO 8601 duration such as \"PT1H\" or \"P1M\"", input)
	}
	count, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || count <= 0 {
		return Interval{}, fmt.Errorf("interval %q must be a positive whole number and a unit, as in \"1 hour\" or \"1 month\", or an ISO 8601 duration such as \"PT1H\" or \"P1M\"", input)
	}
	var seconds int64
	switch unit := strings.ToLower(parts[1]); unit {
	case "minute", "minutes":
		seconds = 60
	case "hour", "hours", "h":
		seconds = 3600
	case "day", "days", "d":
		seconds = 24 * 3600
	case "week", "weeks", "w":
		seconds = 7 * 24 * 3600
	case "month", "months", "year", "years":
		months := int64(1)
		if unit == "year" || unit == "years" {
			months = 12
		}
		if count > maxIntervalMonths/months {
			return Interval{}, fmt.Errorf("interval %q exceeds %d calendar months", input, maxIntervalMonths)
		}
		return Interval{Months: int(count * months)}, nil
	case "m", "min", "mo":
		return Interval{}, fmt.Errorf("interval unit %q is ambiguous: write minutes or months in words, as in \"1 minute\" or \"1 month\"", parts[1])
	default:
		return Interval{}, fmt.Errorf("unsupported interval unit %q; use minutes, hours, days, weeks, months or years", parts[1])
	}
	if count > int64(MaxDurationHours)*3600/seconds {
		return Interval{}, fmt.Errorf("interval %q exceeds %d hours", input, MaxDurationHours)
	}
	return Interval{Seconds: count * seconds}, nil
}

// ParseDurationHours parses a fixed duration of whole hours (minutes that
// make whole hours, hours, days or weeks). Calendar months and years are not
// durations.
func ParseDurationHours(input string) (int, error) {
	i, err := ParseInterval(input)
	switch {
	case err != nil:
		return 0, err
	case i.Months != 0:
		return 0, fmt.Errorf("duration %q is calendar months; write hours, days or weeks", input)
	case i.Seconds%3600 != 0:
		return 0, fmt.Errorf("duration %q must be whole hours", input)
	}
	return int(i.Seconds / 3600), nil
}

// ParseBillingInterval keeps calendar months separate from fixed durations.
// Exactly one result is nonzero. Access durations remain fixed.
func ParseBillingInterval(input string) (hours, months int, err error) {
	i, err := ParseInterval(input)
	if err != nil {
		return 0, 0, err
	}
	if i.Months != 0 {
		return 0, i.Months, nil
	}
	hours, err = ParseDurationHours(input)
	return hours, 0, err
}

// ambiguousUnit reports a one-letter form that reads as minutes or months.
func ambiguousUnit(unit string) bool {
	switch unit {
	case "m", "min", "mo", "M":
		return true
	}
	return false
}
