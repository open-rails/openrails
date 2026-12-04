package allowances

import (
	"fmt"
	"math/bits"
	"time"

	"github.com/ccoveille/go-safecast/v2"

	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/eventstore"
)

// Epoch is the start of the one window of a rate allowance or one that
// never resets.
var Epoch = time.Unix(0, 0).UTC()

// RollingBuckets is how many buckets a rolling window is counted in.
const RollingBuckets = 60

// Window is an allowance's window as the server clock places it. A
// first-use window not yet opened is not Open; the one window of a rate
// allowance, or of one that never resets, starts at Epoch and has no end.
type Window struct {
	StartsAt time.Time
	EndsAt   *time.Time
	Open     bool
}

// FirstUse reports an allowance whose window a use opens: at the first use
// after the previous one closed.
func FirstUse(p catalog.UsagePeriod) bool { return p.FirstUse() }

// Anchors place a customer's windows: the start of its subscription (nil:
// none), and its pricing period at an instant.
type Anchors struct {
	Subscription *time.Time
	Period       func(at time.Time) (start, end time.Time, err error)
}

// weekOrigin is a Monday: calendar weeks tile from it.
var weekOrigin = time.Date(1970, 1, 5, 0, 0, 0, 0, time.UTC)

// Locate is the window the clock and anchors place now in; a first-use
// window, which its first use opens, is not Open. A rolling allowance's
// window is the bucket now falls in. Calendar windows tile from the Unix
// epoch (minutes, hours, days), a Monday (weeks) or January (months);
// subscription windows from the subscription's start, else the calendar's.
func Locate(p catalog.UsagePeriod, anchors Anchors, now time.Time) (Window, error) {
	now = now.UTC()
	switch {
	case Never(p), p.Rate():
		return Window{StartsAt: Epoch, Open: true}, nil
	case p.Rolling():
		bucket := BucketWidth(p.Seconds())
		return span(tile(Epoch, now, bucket), bucket), nil
	case p.FirstUse():
		return Window{}, nil
	case p.BillingPeriod():
		if anchors.Period == nil {
			return Window{}, fmt.Errorf("allowance window: no pricing period")
		}
		start, end, err := anchors.Period(now)
		if err != nil {
			return Window{}, err
		}
		return Window{StartsAt: start.UTC(), EndsAt: ptr(end.UTC()), Open: true}, nil
	case p.Months() > 0:
		if p.Anchor == catalog.AnchorSubscription && anchors.Subscription != nil {
			return monthTile(anchors.Subscription.UTC(), p.Months(), now), nil
		}
		return monthTile(time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC), p.Months(), now), nil
	case p.Seconds() > 0:
		width := time.Duration(p.Seconds()) * time.Second
		origin := Epoch
		switch {
		case p.Anchor == catalog.AnchorSubscription && anchors.Subscription != nil:
			origin = *anchors.Subscription
		case p.Seconds()%(7*24*3600) == 0:
			origin = weekOrigin
		}
		return span(tile(origin, now, width), width), nil
	}
	return Window{}, fmt.Errorf("allowance window: unknown usage period %q", p.Interval)
}

// monthTile is the window of every months calendar months from anchor that
// now falls in; a day the month lacks is its last.
func monthTile(anchor time.Time, months int, now time.Time) Window {
	elapsed := (now.Year()-anchor.Year())*12 + int(now.Month()-anchor.Month())
	n := elapsed / months
	if elapsed < 0 && elapsed%months != 0 {
		n--
	}
	start := addMonths(anchor, n*months)
	if start.After(now) {
		n--
		start = addMonths(anchor, n*months)
	}
	return Window{StartsAt: start, EndsAt: ptr(addMonths(anchor, (n+1)*months)), Open: true}
}

// addMonths is t months later, on t's day or the month's last.
func addMonths(t time.Time, months int) time.Time {
	first := time.Date(t.Year(), t.Month()+time.Month(months), 1, t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC)
	last := first.AddDate(0, 1, -1).Day()
	return first.AddDate(0, 0, min(t.Day(), last)-1)
}

// BucketWidth is a rolling window's bucket: a RollingBuckets-th of it, at
// least a second.
func BucketWidth(windowSeconds int) time.Duration {
	return time.Duration(max(windowSeconds/RollingBuckets, 1)) * time.Second
}

// BucketAt is the bucket of a rolling or rate allowance at falls in.
func BucketAt(windowSeconds int, at time.Time) Window {
	width := BucketWidth(windowSeconds)
	return span(tile(Epoch, at.UTC(), width), width)
}

// RollingFrom is the start of the oldest bucket a rolling window counts at
// now: the one the window's start falls in.
func RollingFrom(windowSeconds int, now time.Time) time.Time {
	return tile(Epoch, now.UTC().Add(-time.Duration(windowSeconds)*time.Second), BucketWidth(windowSeconds))
}

// RateBuckets is how many buckets a rate allowance's level is read from: two
// windows' worth, past which a bucket has drained by twice the capacity.
const RateBuckets = 2 * RollingBuckets

// RateFrom is the start of the oldest bucket a rate allowance's level reads at
// now.
func RateFrom(windowSeconds int, now time.Time) time.Time {
	bucket := BucketWidth(windowSeconds)
	return tile(Epoch, now.UTC(), bucket).Add(-RateBuckets * bucket)
}

// RateLevelOf is a rate allowance's level at now from its buckets, in order: the
// most any run of the latest buckets holds beyond what drained, at capacity
// per window, since the run's first bucket ended. Counting a bucket's units
// at its end drains them no earlier than they arrived.
func RateLevelOf(buckets []eventstore.LimitRow, capacity int64, windowSeconds int, now time.Time) int64 {
	if len(buckets) == 0 {
		return 0
	}
	width := BucketWidth(windowSeconds)
	window := time.Duration(windowSeconds) * time.Second
	var level, run int64
	for i := len(buckets) - 1; i >= 0; i-- {
		run = addSat(run, buckets[i].Units)
		drained := int64(0)
		if elapsed := now.Sub(buckets[i].WindowStartsAt.Add(width)); elapsed > 0 && capacity > 0 {
			drained = signed(mulDiv(unsigned(capacity), unsigned(int64(elapsed)), unsigned(int64(window))))
		}
		level = max(level, subSat(run, drained))
	}
	return level
}

// RateLevel is a rate allowance's level at now: the level it held at an
// instant, drained at capacity per window since.
func RateLevel(level, capacity int64, windowSeconds int, at, now time.Time) int64 {
	if level <= 0 || capacity <= 0 || !now.After(at) {
		return level
	}
	elapsed := now.Sub(at)
	window := time.Duration(windowSeconds) * time.Second
	if elapsed >= window {
		return max(level-capacity, 0)
	}
	drained := mulDiv(unsigned(capacity), unsigned(int64(elapsed)), unsigned(int64(window)))
	if drained >= unsigned(level) {
		return 0
	}
	return level - signed(drained)
}

// RateRefilledAt is when a rate allowance at level drains to zero.
func RateRefilledAt(level, capacity int64, windowSeconds int, now time.Time) *time.Time {
	if level <= 0 || capacity <= 0 {
		return nil
	}
	window := unsigned(int64(windowSeconds)) * uint64(time.Second)
	seconds := (mulDiv(unsigned(level), window, unsigned(capacity)) + uint64(time.Second) - 1) / uint64(time.Second)
	return ptr(now.UTC().Truncate(time.Second).Add(time.Duration(signed(min(seconds, uint64(1)<<32))) * time.Second))
}

// unsigned is a nonnegative int64 as uint64, zero below it.
func unsigned(v int64) uint64 { return safecast.MustConvert[uint64](max(v, 0)) }

// signed is a uint64 as int64, saturating.
func signed(v uint64) int64 { return safecast.MustConvert[int64](min(v, uint64(maxInt64))) }

// tile is the start of the width-wide tile from anchor that now falls in.
func tile(anchor, now time.Time, width time.Duration) time.Time {
	elapsed := now.Sub(anchor)
	n := elapsed / width
	if elapsed < 0 && elapsed%width != 0 {
		n--
	}
	return anchor.Add(n * width).UTC()
}

// moves reports a usage period whose windows follow the customer's anchors,
// which change after its usage is stamped: a subscription's start, or its
// pricing periods.
func moves(p catalog.UsagePeriod) bool {
	return !Never(p) && !p.FirstUse() && !p.Rolling() && !p.Rate() && (p.BillingPeriod() || p.Anchor == catalog.AnchorSubscription)
}

// grid is the bucket a moving window's usage is stamped in: the largest
// that divides its windows and the day, at most a sixtieth of the shortest.
// Its windows start and end on this grid whatever the anchors, calendar
// ones included, so no bucket straddles one.
func grid(p catalog.UsagePeriod) time.Duration {
	const day = int64(24 * 3600)
	shortest, divides := 28*day*int64(max(p.Months(), 1)), day
	if s := int64(p.Seconds()); s > 0 {
		shortest, divides = s, gcd(s, day)
	}
	b := min(max(shortest/RollingBuckets, 1), divides)
	for divides%b != 0 {
		b--
	}
	return time.Duration(b) * time.Second
}

// longest bounds a moving window's length: where a use's stamp ends, so
// the window it falls in ends by then whatever the anchors.
func longest(p catalog.UsagePeriod) time.Duration {
	if s := p.Seconds(); s > 0 {
		return time.Duration(s) * time.Second
	}
	return time.Duration(max(p.Months(), 1)) * 31 * 24 * time.Hour
}

// onGrid are anchors whose windows of p lie on p's grid: a subscription's
// start, and each pricing period's start and end, floored to it. A use
// stamped by bucket then counts in the window its instant falls in under the
// anchors in force when it is read.
func onGrid(p catalog.UsagePeriod, a Anchors) Anchors {
	if !moves(p) {
		return a
	}
	b := grid(p)
	if a.Subscription != nil {
		a.Subscription = ptr(tile(Epoch, *a.Subscription, b))
	}
	if period := a.Period; period != nil {
		a.Period = func(at time.Time) (time.Time, time.Time, error) {
			// The floored period at falls in is the one holding the end of
			// at's bucket.
			start, end, err := period(tile(Epoch, at, b).Add(b - time.Microsecond))
			if err != nil {
				return start, end, err
			}
			return tile(Epoch, start, b), tile(Epoch, end, b), nil
		}
	}
	return a
}

func gcd(a, b int64) int64 {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

func span(start time.Time, width time.Duration) Window {
	return Window{StartsAt: start, EndsAt: ptr(start.Add(width)), Open: true}
}

// mulDiv is a×b÷c in 128 bits, saturating at the largest uint64.
func mulDiv(a, b, c uint64) uint64 {
	hi, lo := bits.Mul64(a, b)
	if hi >= c {
		return ^uint64(0)
	}
	q, _ := bits.Div64(hi, lo, c)
	return q
}

func ptr[T any](v T) *T { return &v }
