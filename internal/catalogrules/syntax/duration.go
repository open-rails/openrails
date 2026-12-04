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

// ParseInterval parses a positive whole count of minutes, hours, days,
// weeks, months or years, written in words ("1 minute", "5 hours",
// "30 days", "1 month"). Hours, days and weeks also take one letter (h, d,
// w); minute and month take none, since "1m" reads as either. Days are
// exactly 24 hours; months and years are calendar months.
func ParseInterval(input string) (Interval, error) {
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
		return Interval{}, fmt.Errorf("interval %q must be a positive whole number and a unit, as in \"1 hour\" or \"1 month\"", input)
	}
	count, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || count <= 0 {
		return Interval{}, fmt.Errorf("interval %q must be a positive whole number and a unit, as in \"1 hour\" or \"1 month\"", input)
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
