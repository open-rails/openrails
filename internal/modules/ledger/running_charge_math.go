package ledger

import (
	"math"
	"math/bits"
	"time"
)

// microsPerHour converts between an amount drawn at a rate per hour and the
// microseconds it takes.
const microsPerHour = 3_600_000_000

// balanceHorizon is the furthest ahead a run-out is told: a balance that
// lasts longer runs out there.
const balanceHorizon = 100 * 365 * 24 * time.Hour

// walletGrant is a spendable wallet grant: what is left of it and when it lapses.
type walletGrant struct {
	remaining int64
	endsAt    *time.Time
}

// satSub and satAdd keep a projection inside int64: amounts that large are
// not real, and saturating never moves a run-out the wrong side of now.
func satSub(a, b int64) int64 {
	if b > 0 && a < math.MinInt64+b {
		return math.MinInt64
	}
	if b < 0 && a > math.MaxInt64+b {
		return math.MaxInt64
	}
	return a - b
}

func satAdd(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	if b < 0 && a < math.MinInt64-b {
		return math.MinInt64
	}
	return a + b
}

// drawnBy is what ratePerHour draws in d, rounded down.
func drawnBy(ratePerHour int64, d time.Duration) int64 {
	if ratePerHour <= 0 || d <= 0 {
		return 0
	}
	hi, lo := bits.Mul64(uint64(ratePerHour), uint64(d.Microseconds())) // #nosec G115 -- both are positive
	if hi >= microsPerHour {
		return math.MaxInt64
	}
	drawn, _ := bits.Div64(hi, lo, microsPerHour)
	if drawn > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(drawn)
}

// timeToDraw is how long ratePerHour takes to draw amount, rounded up to the
// microsecond and capped at balanceHorizon.
func timeToDraw(ratePerHour, amount int64) time.Duration {
	if amount <= 0 {
		return 0
	}
	hi, lo := bits.Mul64(uint64(amount), microsPerHour) // #nosec G115 -- positive
	rate := uint64(ratePerHour)                         // #nosec G115 -- the caller's rate is positive
	if hi >= rate {
		return balanceHorizon
	}
	micros, rem := bits.Div64(hi, lo, rate)
	if rem > 0 {
		micros++
	}
	if micros > uint64(balanceHorizon.Microseconds()) { // #nosec G115 -- a positive constant
		return balanceHorizon
	}
	return time.Duration(micros) * time.Microsecond // #nosec G115 -- bounded by balanceHorizon
}

// firstInstantAtOrUnder is the first instant a balance that stands at
// available at now is at or under floor, drawn at ratePerHour (positive) from
// its wallet grants soonest-expiring first, each grant dropping what is left of it
// when it lapses: credits.Grants.Spend's order. grants are the spendable grants at
// now in that order. available counts what is already claimed against them
// (holds, accrual), which is drawn first; money no grant holds is not counted.
func firstInstantAtOrUnder(now time.Time, available int64, grants []walletGrant, ratePerHour, floor int64) time.Time {
	left := make([]walletGrant, 0, len(grants))
	var spendable int64
	for _, grant := range grants {
		if grant.remaining > 0 {
			left = append(left, grant)
			spendable = satAdd(spendable, grant.remaining)
		}
	}
	if available > spendable {
		available = spendable
	}
	// What is claimed comes off the front grants; past them it is a deficit.
	claimed := satSub(spendable, available)
	for i := range left {
		take := min(left[i].remaining, claimed)
		left[i].remaining -= take
		claimed -= take
	}
	var drawn int64 // drawn at the rate since now
	for _, grant := range left {
		if available <= floor {
			break
		}
		if grant.remaining == 0 {
			continue
		}
		room := grant.remaining
		lapses := false
		if grant.endsAt != nil {
			byLapse := satSub(drawnBy(ratePerHour, grant.endsAt.Sub(now)), drawn)
			if byLapse < room {
				room, lapses = max(byLapse, 0), true
			}
		}
		if need := satSub(available, floor); need <= room {
			return now.Add(timeToDraw(ratePerHour, satAdd(drawn, need)))
		}
		drawn = satAdd(drawn, room)
		available = satSub(available, grant.remaining)
		if lapses && available <= floor {
			if grant.endsAt.Before(now) {
				return now
			}
			return *grant.endsAt
		}
	}
	if available <= floor {
		return now
	}
	return now.Add(timeToDraw(ratePerHour, satAdd(drawn, satSub(available, floor))))
}
