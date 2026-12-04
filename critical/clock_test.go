//go:build integration

package critical_test

import (
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
)

// businessClock is a world's clock. It starts at the wall and only moves
// forward, so River, the fakes and PostgreSQL's now() never lead it. A
// scenario about the past passes past times through the APIs that take them
// (imports, occurred_at, usage event times); behindWall is the one exception.
type businessClock struct {
	clockwork.Clock
	fake *clockwork.FakeClock
	t    testing.TB
}

// newBusinessClock is a clock at the wall, or at start, which may not be
// before it.
func newBusinessClock(t testing.TB, start ...time.Time) *businessClock {
	t.Helper()
	at := time.Now().UTC()
	if len(start) > 0 {
		if start[0].Before(at) {
			t.Fatalf("a business clock starts at the wall or later, not %s before it", at.Sub(start[0]))
		}
		at = start[0]
	}
	return fakeBusinessClock(t, at)
}

func fakeBusinessClock(t testing.TB, at time.Time) *businessClock {
	fake := clockwork.NewFakeClockAt(at)
	return &businessClock{Clock: fake, fake: fake, t: t}
}

// behindWall sets the world's clock by behind the wall, for a scenario
// whose store judges on its own real clock; reason names that store. It
// moves the clock the world's fakes already read.
func behindWall(by time.Duration, reason string) func(*world) {
	return func(w *world) {
		w.clock.t.Helper()
		if by <= 0 || reason == "" {
			w.clock.t.Fatalf("behindWall needs a positive offset and the store that judges on its own clock")
		}
		w.clock.fake.Advance(time.Now().Add(-by).Sub(w.clock.fake.Now()))
	}
}

// Advance moves the clock d forward; a step back fails the test.
func (c *businessClock) Advance(d time.Duration) {
	c.t.Helper()
	if d < 0 {
		c.t.Fatalf("the business clock only moves forward: Advance(%s)", d)
	}
	c.fake.Advance(d)
}

// advanceTo moves the clock forward to at.
func (c *businessClock) advanceTo(at time.Time) {
	c.t.Helper()
	c.Advance(at.Sub(c.Now()))
}

// nextMonthStart is the first instant of the next month in loc.
func (c *businessClock) nextMonthStart(loc *time.Location) time.Time {
	now := c.Now().In(loc)
	return time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, loc)
}

// nextLocalMidnight is the next midnight in loc, after now.
func (c *businessClock) nextLocalMidnight(loc *time.Location) time.Time {
	now := c.Now().In(loc)
	return time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, loc)
}

// nextZoneShift is the next instant after now that loc's UTC offset moves by
// shift (negative: clocks fall back, a day of more hours).
func (c *businessClock) nextZoneShift(loc *time.Location, shift time.Duration) time.Time {
	c.t.Helper()
	at := c.Now().In(loc)
	for range 8 {
		_, end := at.ZoneBounds()
		if end.IsZero() {
			break
		}
		_, before := at.Zone()
		_, after := end.Zone()
		if time.Duration(after-before)*time.Second == shift {
			return end
		}
		at = end
	}
	c.t.Fatalf("%s shifts by %s in no year ahead", loc, shift)
	return time.Time{}
}
