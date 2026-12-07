// Package shipping implements vendor-neutral shipping cost and delivery-time
// calculation (zero-overhead none, built-in immutable manual zone rates in
// billing.shipping_rates, pluggable external billing.ShippingCalculator, and
// a standalone Standard-Webhooks-signed HTTP webhook adapter).
package shipping

import (
	"time"

	"github.com/open-rails/openrails/billing"
)

// AddBusinessDays returns the calendar date (midnight in loc) that is n
// business days (Monday-Friday) after start. When start falls on a weekend and
// n <= 0, the returned date advances to the following Monday.
func AddBusinessDays(start time.Time, loc *time.Location, n int) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	local := start.In(loc)
	cur := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
	if n <= 0 {
		for cur.Weekday() == time.Saturday || cur.Weekday() == time.Sunday {
			cur = cur.AddDate(0, 0, 1)
		}
		return cur
	}
	for added := 0; added < n; {
		cur = cur.AddDate(0, 0, 1)
		if cur.Weekday() == time.Saturday || cur.Weekday() == time.Sunday {
			continue
		}
		added++
	}
	return cur
}

// ComputeDeliveryWindow computes a DeliveryEstimate with ISO-8601 calendar
// delivery dates (YYYY-MM-DD in loc, skipping Saturdays and Sundays) from
// optional handling-day and transit-day ranges.
//
// Returns nil when all four day pointers are nil. When only handling days are
// present (both transit bounds nil), HandlingDaysMin/Max are populated without
// fabricating delivery dates. When at least one transit bound is present,
// missing handling bounds default to 0 and single-sided min/max pairs mirror
// their counterpart so EstimatedDeliveryMin <= EstimatedDeliveryMax.
func ComputeDeliveryWindow(now time.Time, loc *time.Location, handlingMin, handlingMax, transitMin, transitMax *int) *billing.DeliveryEstimate {
	if handlingMin == nil && handlingMax == nil && transitMin == nil && transitMax == nil {
		return nil
	}
	if loc == nil {
		loc = time.UTC
	}
	est := &billing.DeliveryEstimate{
		HandlingDaysMin: cloneIntPtr(handlingMin),
		HandlingDaysMax: cloneIntPtr(handlingMax),
		TransitDaysMin:  cloneIntPtr(transitMin),
		TransitDaysMax:  cloneIntPtr(transitMax),
	}
	if transitMin == nil && transitMax == nil {
		return est
	}
	hMin, hMax := resolveDayRange(handlingMin, handlingMax)
	tMin, tMax := resolveDayRange(transitMin, transitMax)
	minDate := AddBusinessDays(now, loc, hMin+tMin).Format("2006-01-02")
	maxDate := AddBusinessDays(now, loc, hMax+tMax).Format("2006-01-02")
	est.EstimatedDeliveryMin = &minDate
	est.EstimatedDeliveryMax = &maxDate
	return est
}

func resolveDayRange(minPtr, maxPtr *int) (int, int) {
	switch {
	case minPtr != nil && maxPtr != nil:
		lo, hi := max(*minPtr, 0), max(*maxPtr, 0)
		if hi < lo {
			hi = lo
		}
		return lo, hi
	case minPtr != nil:
		lo := max(*minPtr, 0)
		return lo, lo
	case maxPtr != nil:
		hi := max(*maxPtr, 0)
		return hi, hi
	default:
		return 0, 0
	}
}

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func int32PtrToIntPtr(p *int32) *int {
	if p == nil {
		return nil
	}
	v := int(*p)
	return &v
}
