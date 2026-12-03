package timeutil

import (
	"time"

	"github.com/jonboulle/clockwork"
)

// businessClock reads Now in UTC at PostgreSQL's microsecond precision, so
// an instant equals the row it is stored in. Timers, tickers, Sleep, Since
// and Until pass through to the clock it wraps.
type businessClock struct{ clockwork.Clock }

func (c businessClock) Now() time.Time { return c.Clock.Now().UTC().Truncate(time.Microsecond) }

// FirstClock is the business clock over the first non-nil clock, or over the
// real clock when none is.
func FirstClock(clocks ...clockwork.Clock) clockwork.Clock {
	for _, c := range clocks {
		switch c := c.(type) {
		case nil:
		case businessClock:
			return c
		default:
			return businessClock{c}
		}
	}
	return businessClock{clockwork.NewRealClock()}
}
