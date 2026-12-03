package app

import (
	"sync"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river/rivertype"
)

// testRiverTime is River's clock beside a test clock: the test clock's
// reading plus the real time since it last moved, never before the wall
// clock nor before a time it already answered. A wake scheduled on the test
// clock runs once the test clock passes it; retries and snoozes still pass in
// real time; a job just inserted is never stranded by a step back; River's
// rescuer and cleaner, which read the wall clock, never take a live job for a
// stale one.
type testRiverTime struct {
	clock clockwork.Clock

	mu     sync.Mutex
	read   time.Time // the test clock's last reading
	readAt time.Time // when it read so
	last   time.Time // the last time answered
}

func (t *testRiverTime) Now() time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	wall := time.Now().UTC()
	if at := t.clock.Now(); t.readAt.IsZero() || !at.Equal(t.read) {
		t.read, t.readAt = at, wall
	}
	t.last = latest(t.last, wall, t.read.Add(wall.Sub(t.readAt)).UTC())
	return t.last
}

func latest(times ...time.Time) time.Time {
	var out time.Time
	for _, t := range times {
		if t.After(out) {
			out = t
		}
	}
	return out
}

func (t *testRiverTime) NowOrNil() *time.Time {
	now := t.Now()
	return &now
}

// riverTime is River's clock for a host's test clock; nil leaves River on the
// database's.
func riverTime(test clockwork.Clock) rivertype.TimeGenerator {
	if test == nil {
		return nil
	}
	return &testRiverTime{clock: test}
}
