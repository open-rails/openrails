package collection

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
)

const (
	// smartMorningSpanMinutes spreads morning retries across a 3-hour window
	// (07:00-09:59 or 08:00-10:59 local) to avoid thundering herds.
	smartMorningSpanMinutes = 180
	// smartTransientJitterMinutes spreads issuer-outage retries across [0, 15)m.
	smartTransientJitterMinutes = 15
	// maxScheduledWindowBytes matches the database CHECK on
	// billing.invoices.dunning_scheduled_window.
	maxScheduledWindowBytes = 128
	// maxRenewalDunningWindow caps how long after a failed renewal OpenRails
	// will continue scheduling smart retries (15 days on monthly+ cycles).
	maxRenewalDunningWindow = 15 * 24 * time.Hour
)

// jitterMinutes returns a deterministic offset in [0, spanMinutes) derived
// solely from SHA-256(seed || attempt). Zero math/rand is used so live
// collection and subscriptionderive replay produce identical timestamps.
func jitterMinutes(seed uuid.UUID, attempt int, spanMinutes int) time.Duration {
	if spanMinutes <= 1 {
		return 0
	}
	var buf [20]byte
	copy(buf[:16], seed[:])
	binary.BigEndian.PutUint32(buf[16:], uint32(max(attempt, 0))) // #nosec G115 -- non-negative ordinal
	sum := sha256.Sum256(buf[:])
	val := binary.BigEndian.Uint64(sum[:8])
	return time.Duration(val%uint64(spanMinutes)) * time.Minute // #nosec G115 -- spanMinutes > 1
}

// smartNextAttempt computes the deterministic smart retry instant, reason, and
// window label for a charged soft decline, clamped strictly inside
// [minWait, latestAllowed] so Mastercard 24h caps and remaining cycle budget
// are always preserved.
func smartNextAttempt(
	policy Policy,
	c Case,
	a Answer,
	cycleHours int,
	declinedAt time.Time,
	fixedNext time.Time,
	loc *time.Location,
	seed uuid.UUID,
) (time.Time, billing.DunningRetryReason, string) {
	if loc == nil {
		loc = time.UTC
	}
	fixedGap := fixedNext.Sub(declinedAt)
	minGap := fixedGap
	if fixedGap > 24*time.Hour {
		// Strictly > 24h keeps consecutive scheduled attempts outside any
		// single 24h sliding window, preserving Policy.Validate's Mastercard
		// 24h cap proof.
		minGap = 24*time.Hour + time.Minute
	}
	minWait := declinedAt.Add(minGap)

	latestAllowed := smartLatestAllowed(policy, c, a, cycleHours, declinedAt, fixedNext)

	var (
		candidate time.Time
		reason    billing.DunningRetryReason
		label     string
		startHour int
	)

	switch a.Decline.Reason {
	case billing.DeclineInsufficientFunds:
		reason = billing.DunningRetryReasonPaydayWindow
		label = "payday"
		startHour = 7
		candidate = nextPaydayMorning(minWait, loc, seed, c.Declines)
	case billing.DeclineOverLimit:
		if c.Declines <= 1 {
			reason = billing.DunningRetryReasonDailyLimitReset
			label = "daily_limit_reset"
			startHour = 7
			candidate = nextDailyLimitResetMorning(declinedAt, minWait, loc, seed, c.Declines)
		} else {
			reason = billing.DunningRetryReasonPaydayWindow
			label = "payday"
			startHour = 7
			candidate = nextPaydayMorning(minWait, loc, seed, c.Declines)
		}
	default:
		reason = billing.DunningRetryReasonBusinessHoursShift
		label = "business_hours"
		startHour = 8
		candidate = nextBusinessWeekdayMorning(declinedAt, minWait, latestAllowed, loc, seed, c.Declines)
	}

	if latestAllowed.Before(minWait) {
		// Running late inside the cycle/window: keep the fixed schedule (which
		// is always >= minWait) rather than violating minWait.
		return fixedNext, "", "fixed"
	}
	if candidate.Before(minWait) {
		candidate = minWait
	}
	if candidate.After(latestAllowed) {
		// Fit inside [minWait, latestAllowed] while preserving a local morning
		// window whenever one exists in the remaining room.
		if morning, ok := latestMorningInRange(minWait, latestAllowed, loc, startHour, seed, c.Declines); ok {
			candidate = morning
			switch morning.In(loc).Weekday() {
			case time.Saturday, time.Sunday:
				reason = ""
				label = "weekend_morning"
			default:
				reason = billing.DunningRetryReasonBusinessHoursShift
				label = "business_hours"
			}
		} else {
			candidate = latestAllowed
			reason = ""
			label = "deadline"
		}
	}
	return candidate.UTC(), reason, label
}

func smartLatestAllowed(policy Policy, c Case, a Answer, cycleHours int, declinedAt, fixedNext time.Time) time.Time {
	most, err := policy.MaxFailures(cycleHours)
	if err != nil {
		return fixedNext
	}
	// Reserve minimum inter-attempt spacing for all retries remaining after
	// this one so snapping one retry onto a payday never starves later retries.
	var reserve time.Duration
	for f := c.Declines + 1; f < most; f++ {
		gap, gerr := policy.NextRetryIn(cycleHours, f)
		if gerr != nil || gap <= 0 {
			break
		}
		if gap > 24*time.Hour {
			reserve += 24*time.Hour + time.Minute
		} else {
			reserve += gap
		}
	}

	cycle := time.Duration(cycleHours) * time.Hour
	slack := windowSlack(cycle)

	var deadline time.Time
	if c.Renewal && !c.PeriodEnd.IsZero() {
		deadline = c.PeriodEnd.UTC().Add(-slack)
		if start := c.Start(); !start.IsZero() {
			if capEnd := start.Add(maxRenewalDunningWindow); capEnd.Before(deadline) {
				deadline = capEnd
			}
		}
		if a.ProviderRetries {
			nmiCutoff := c.PeriodEnd.UTC().Add(-NMIDunningCutoffBeforeNextBill).Add(-time.Minute)
			if nmiCutoff.Before(deadline) {
				deadline = nmiCutoff
			}
		}
	} else {
		window, werr := policy.Window(cycleHours)
		if werr != nil {
			return fixedNext
		}
		deadline = c.Start().Add(window)
		if deadline.Before(fixedNext) {
			deadline = fixedNext
		}
	}
	latest := deadline.Add(-reserve)
	if latest.Before(declinedAt) {
		return declinedAt
	}
	return latest
}

// isPaydayDate reports whether local's calendar day is a weekday payroll or
// clearing date: Fridays, weekday 1st/15th/25th, Monday clearing after a
// weekend 1st/15th/25th, or the last business day (Mon-Fri) of the month.
func isPaydayDate(local time.Time) bool {
	wd := local.Weekday()
	if wd == time.Saturday || wd == time.Sunday {
		return false
	}
	if wd == time.Friday {
		return true
	}
	day := local.Day()
	if day == 1 || day == 15 || day == 25 {
		return true
	}
	if wd == time.Monday {
		sun := local.AddDate(0, 0, -1).Day()
		sat := local.AddDate(0, 0, -2).Day()
		if sun == 1 || sun == 15 || sun == 25 || sat == 1 || sat == 15 || sat == 25 {
			return true
		}
	}
	// Last business day of the month (Mon-Thu: tomorrow is next month; Fri
	// already returned true above).
	return local.AddDate(0, 0, 1).Month() != local.Month()
}

// nextPaydayMorning finds the earliest weekday payday morning (1st, 15th, 25th,
// last business day, Friday, or Monday clearing after a weekend 1st/15th/25th
// in loc) at 07:00 + jitter(0..179m) local that is not before after.
func nextPaydayMorning(after time.Time, loc *time.Location, seed uuid.UUID, attempt int) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	jitter := jitterMinutes(seed, attempt, smartMorningSpanMinutes)
	base := after.In(loc)
	y, m, d := base.Date()
	for offset := range 32 {
		day := time.Date(y, m, d+offset, 7, 0, 0, 0, loc)
		cand := day.Add(jitter)
		if !isPaydayDate(cand.In(loc)) {
			continue
		}
		if cand.Before(after) {
			continue
		}
		return cand.UTC()
	}
	return after.UTC()
}

// nextDailyLimitResetMorning finds the earliest local morning (07:00 +
// jitter(0..179m)) that is both >= minWait and >= 24 hours past the next local
// midnight after declinedAt.
func nextDailyLimitResetMorning(declinedAt, minWait time.Time, loc *time.Location, seed uuid.UUID, attempt int) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	dy, dm, dd := declinedAt.In(loc).Date()
	nextMidnight := time.Date(dy, dm, dd+1, 0, 0, 0, 0, loc)
	floor := nextMidnight.Add(24 * time.Hour)
	if minWait.After(floor) {
		floor = minWait
	}
	jitter := jitterMinutes(seed, attempt, smartMorningSpanMinutes)
	fy, fm, fd := floor.In(loc).Date()
	for offset := range 5 {
		cand := time.Date(fy, fm, fd+offset, 7, 0, 0, 0, loc).Add(jitter)
		if !cand.Before(floor) {
			return cand.UTC()
		}
	}
	return floor.UTC()
}

// nextBusinessWeekdayMorning finds the earliest weekday morning (Mon-Fri,
// 08:00 + jitter(0..179m) local) not before minWait, preferring a different
// weekday from declinedAt whenever room before latestAllowed allows.
func nextBusinessWeekdayMorning(declinedAt, minWait, latestAllowed time.Time, loc *time.Location, seed uuid.UUID, attempt int) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	declinedDay := declinedAt.In(loc).Weekday()
	jitter := jitterMinutes(seed, attempt, smartMorningSpanMinutes)
	base := minWait.In(loc)
	y, m, d := base.Date()
	var firstWeekday time.Time
	for offset := range 14 {
		cand := time.Date(y, m, d+offset, 8, 0, 0, 0, loc).Add(jitter)
		if cand.Before(minWait) {
			continue
		}
		wd := cand.In(loc).Weekday()
		if wd == time.Saturday || wd == time.Sunday {
			continue
		}
		if firstWeekday.IsZero() {
			firstWeekday = cand
		}
		if wd != declinedDay {
			if !latestAllowed.Before(minWait) && cand.After(latestAllowed) && !firstWeekday.After(latestAllowed) {
				return firstWeekday.UTC()
			}
			return cand.UTC()
		}
	}
	if !firstWeekday.IsZero() {
		return firstWeekday.UTC()
	}
	return minWait.UTC()
}

// latestMorningInRange finds the latest local morning window (startHour +
// jitter(0..179m)) that falls within [minWait, latestAllowed], preferring a
// weekday morning whenever one fits in range.
func latestMorningInRange(minWait, latestAllowed time.Time, loc *time.Location, startHour int, seed uuid.UUID, attempt int) (time.Time, bool) {
	if latestAllowed.Before(minWait) {
		return time.Time{}, false
	}
	if loc == nil {
		loc = time.UTC
	}
	jitter := jitterMinutes(seed, attempt, smartMorningSpanMinutes)
	endLocal := latestAllowed.In(loc)
	y, m, d := endLocal.Date()
	var fallback time.Time
	for offset := 0; offset >= -14; offset-- {
		cand := time.Date(y, m, d+offset, startHour, 0, 0, 0, loc).Add(jitter)
		if cand.After(latestAllowed) {
			continue
		}
		if cand.Before(minWait) {
			// If minWait itself falls inside this day's local morning window
			// [startHour, startHour+3), clamping to minWait stays inside the
			// morning window instead of spilling to latestAllowed.
			windowStart := time.Date(y, m, d+offset, startHour, 0, 0, 0, loc)
			windowEnd := windowStart.Add(smartMorningSpanMinutes * time.Minute)
			if !minWait.Before(windowStart) && minWait.Before(windowEnd) {
				wd := minWait.In(loc).Weekday()
				if wd != time.Saturday && wd != time.Sunday {
					return minWait.UTC(), true
				}
				if fallback.IsZero() {
					fallback = minWait.UTC()
				}
			}
			break
		}
		wd := cand.In(loc).Weekday()
		if wd != time.Saturday && wd != time.Sunday {
			return cand.UTC(), true
		}
		if fallback.IsZero() {
			fallback = cand.UTC()
		}
	}
	if !fallback.IsZero() {
		return fallback, true
	}
	return time.Time{}, false
}

// formatScheduledWindow formats a compact, PII-free local window label
// guaranteed to fit within maxScheduledWindowBytes (128 bytes).
func formatScheduledWindow(at time.Time, loc *time.Location, zoneName, label string) string {
	if loc == nil {
		loc = time.UTC
	}
	if zoneName == "" {
		zoneName = loc.String()
		if zoneName == "" {
			zoneName = "UTC"
		}
	}
	local := at.In(loc)
	s := fmt.Sprintf("%s %s (%s)", local.Format("Mon 15:04"), zoneName, label)
	if len(s) > maxScheduledWindowBytes {
		s = s[:maxScheduledWindowBytes]
	}
	return s
}
